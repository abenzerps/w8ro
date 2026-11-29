package googlegemini

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/state"
)

const olderProfileSentinel = "sentinel-profile:older-v0"

func TestCredentialProfileVersionGrammarAndStateFailureClasses(t *testing.T) {
	if !validProfileVersion(profileVersion) {
		t.Fatal("active profile label violates its grammar")
	}
	credential, err := NewCredential(mustKind(t, personalKind), mustSubject(t, "subject-123"), []byte(refreshTokenSentinel))
	if err != nil {
		t.Fatal(err)
	}
	defer credential.Dispose()
	account := testAccount(t, mustKind(t, personalKind), credential.Subject(), personalScope)
	codec, err := state.NewCodec(credentialResolver{codec: NewCredentialCodec()})
	if err != nil {
		t.Fatal(err)
	}
	mgmt, err := app.NewManagementCredential(bytes.Repeat([]byte("M"), 32))
	if err != nil {
		t.Fatal(err)
	}
	defer mgmt.Dispose()
	canonical, err := codec.Encode(app.StateSnapshot{
		SchemaVersion:        2,
		Revision:             1,
		Accounts:             []app.StateAccount{{Account: account, Credential: credential}},
		ManagementCredential: mgmt,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer clear(canonical)
	for _, version := range []string{olderProfileSentinel, "a", strings.Repeat("a", 128), "0:.-"} {
		document := bytes.Replace(canonical, []byte(profileVersion), []byte(version), 1)
		snapshot, err := codec.Decode(document)
		clear(document)
		if err != nil {
			t.Fatal("valid stored label rejected", err)
		}
		stored := snapshot.Accounts[0].Credential.(*Credential)
		if stored.ProfileVersion() != version || stored.Usable() {
			t.Fatal("old label was upgraded or usable")
		}
		encoded, err := codec.Encode(snapshot)
		snapshot.Dispose()
		if err != nil || !bytes.Contains(encoded, []byte(version)) {
			t.Fatal("stored label was not preserved")
		}
		clear(encoded)
	}
	tests := []struct{ name, old, replacement string }{}
	for _, test := range []struct{ name, version string }{
		{"empty", ""}, {"long", strings.Repeat("a", 129)}, {"uppercase", "OLD"},
		{"space", "old label"}, {"slash", "old/label"}, {"underscore", "old_label"},
		{"nul", "old\x00label"}, {"utf8", "old-é"},
	} {
		encoded, _ := json.Marshal(test.version)
		tests = append(tests, struct{ name, old, replacement string }{test.name, `"` + profileVersion + `"`, string(encoded)})
	}
	tests = append(tests, []struct{ name, old, replacement string }{
		{"subject", `"subject-123"`, `""`},
		{"token", refreshTokenSentinel, ""},
		{"profile id", personalProfile, "wrong-profile"},
		{"kind", `"account_kind": "personal"`, `"account_kind": "other-kind"`},
		{"scope", `"scope_key": "personal"`, `"scope_key": "other-scope"`},
		{"account id", account.ID.String(), "acct_wrong"},
	}...)
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if !bytes.Contains(canonical, []byte(test.old)) {
				t.Fatal("mutation did not target fixture")
			}
			document := bytes.Replace(canonical, []byte(test.old), []byte(test.replacement), 1)
			defer clear(document)
			snapshot, err := codec.Decode(document)
			snapshot.Dispose()
			var classified *state.Error
			if !errors.As(err, &classified) || classified.Code() != state.CodeStateCredentialInvalid {
				t.Fatalf("invalid credential classification = %v", err)
			}
		})
	}
}

func TestOlderProfileCannotBorrowTokenOrRefresh(t *testing.T) {
	credential, err := NewCredential(mustKind(t, personalKind), mustSubject(t, "subject-123"), []byte(refreshTokenSentinel))
	if err != nil {
		t.Fatal(err)
	}
	defer credential.Dispose()
	credential.profileVersion = olderProfileSentinel
	calls := 0
	callback := func([]byte) error { calls++; return nil }
	for _, borrow := range []func(func([]byte) error) error{credential.UseRefreshToken, credential.withRefreshToken} {
		if err := borrow(callback); err == nil {
			t.Fatal("older credential allowed token borrowing")
		}
	}
	transportCalls := 0
	connector := refreshTestConnector(t, roundTripFunc(func(*http.Request) (*http.Response, error) {
		transportCalls++
		return nil, errors.New("unexpected network")
	}))
	defer connector.Dispose()
	account := testAccount(t, mustKind(t, personalKind), credential.Subject(), personalScope)
	result, err := connector.Refresh(context.Background(), account, credential, callback)
	defer result.Dispose()
	var failure app.ProviderLifecycleError
	if !errors.As(err, &failure) || failure.Classification() != app.ProviderLifecycleReauthRequired || calls != 0 || transportCalls != 0 {
		t.Fatalf("older credential boundary: err=%v callback=%d transport=%d", err, calls, transportCalls)
	}
}
