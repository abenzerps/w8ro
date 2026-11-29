package googlegemini

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	"github.com/abenzerps/w8ro/internal/state"
)

const refreshTokenSentinel = "SENTINEL_REFRESH_TOKEN_DO_NOT_ECHO"

type wrongCredential struct{}

func (*wrongCredential) String() string               { return redactedValue }
func (*wrongCredential) GoString() string             { return redactedValue }
func (*wrongCredential) Format(fmt.State, rune)       {}
func (*wrongCredential) MarshalJSON() ([]byte, error) { return nil, errors.New(serializationErr) }
func (*wrongCredential) Dispose()                     {}

type credentialResolver struct{ codec *CredentialCodec }

func (resolver credentialResolver) ResolveCredentialCodec(providerID accounts.ProviderID) (app.CredentialCodec, error) {
	if providerID.String() != providerIDValue {
		return nil, errors.New("credential_codec_unavailable")
	}
	return resolver.codec, nil
}

func TestCredentialPersonalCanonicalRoundTrip(t *testing.T) {
	t.Parallel()
	codec := NewCredentialCodec()
	for _, kindValue := range []string{personalKind} {
		t.Run(kindValue, func(t *testing.T) {
			t.Parallel()
			kind := mustKind(t, kindValue)
			subject := mustSubject(t, "subject-123")
			scope := "personal"
			account := testAccount(t, kind, subject, scope)
			credential, err := NewCredential(kind, subject, []byte(refreshTokenSentinel))
			if err != nil {
				t.Fatal(err)
			}
			if credential.ProfileVersion() != profileVersion ||
				credential.ProfileID() != expectedProfile(kindValue) || credential.Subject() != subject {
				t.Fatal("credential safe metadata mismatch")
			}

			encoded, err := codec.Encode(account, credential)
			if err != nil || encoded.Version() != credentialVersion {
				t.Fatalf("Encode() failed: %v", err)
			}
			decodedValue, err := codec.Decode(account, encoded)
			if err != nil {
				t.Fatalf("Decode() failed: %v", err)
			}
			decoded, ok := decodedValue.(*Credential)
			if !ok || codec.Validate(account, decoded) != nil {
				t.Fatal("decoded credential was invalid")
			}
			reencoded, err := codec.Encode(account, decoded)
			if err != nil || !encodedEqual(t, encoded, reencoded) {
				t.Fatal("credential canonical round-trip was not byte-stable")
			}
		})
	}
}

func TestCredentialTokenByteExactRoundTripAndCanonicalEscaping(t *testing.T) {
	t.Parallel()
	kind := mustKind(t, personalKind)
	subject := mustSubject(t, "subject-123")
	account := testAccount(t, kind, subject, personalScope)
	token := []byte{'q', '"', '\\', 0, '\b', '\f', '\n', '\r', '\t', '<', '>', '&'}
	token = append(token, []byte("-雪-\u2028-\u2029")...)
	credential, err := NewCredential(kind, subject, token)
	if err != nil {
		t.Fatal(err)
	}
	codec := NewCredentialCodec()
	if err := codec.Validate(account, credential); err != nil {
		t.Fatal(err)
	}
	encoded, err := codec.Encode(account, credential)
	if err != nil {
		t.Fatal(err)
	}
	defer encoded.Dispose()
	payload := encodedPayloadBytes(t, encoded)
	defer clear(payload)
	for _, escaped := range [][]byte{[]byte(`\"`), []byte(`\\`), []byte(`\u0000`), []byte(`\u003c`), []byte(`\u003e`), []byte(`\u0026`), []byte(`\u2028`), []byte(`\u2029`)} {
		if !bytes.Contains(payload, escaped) {
			t.Fatal("canonical token escape missing")
		}
	}
	decodedValue, err := codec.Decode(account, encoded)
	if err != nil {
		t.Fatal(err)
	}
	decoded := decodedValue.(*Credential)
	defer decoded.Dispose()
	assertRefreshTokenBytes(t, decoded, token)
	reencoded, err := codec.Encode(account, decoded)
	if err != nil || !encodedEqual(t, encoded, reencoded) {
		t.Fatal("byte-exact credential re-encode failed")
	}
	reencoded.Dispose()
	assertRefreshTokenBytes(t, credential, token)
}

func TestCredentialStrictUnicodeEscapeRejection(t *testing.T) {
	t.Parallel()
	codec := NewCredentialCodec()
	kind := mustKind(t, personalKind)
	subject := mustSubject(t, "subject-123")
	account := testAccount(t, kind, subject, personalScope)
	tests := []struct {
		name      string
		tokenJSON string
	}{
		{name: "lone high surrogate", tokenJSON: `"\ud800"`},
		{name: "lone low surrogate", tokenJSON: `"\udc00"`},
		{name: "reversed surrogate pair", tokenJSON: `"\udc00\ud800"`},
		{name: "high followed by non-low", tokenJSON: `"\ud800\u0041"`},
		{name: "malformed unicode escape", tokenJSON: `"\u12g4"`},
		{name: "malformed short escape", tokenJSON: `"\u123"`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			encoded, err := app.NewEncodedCredential(credentialVersion, credentialPayloadWithToken(test.tokenJSON))
			if err != nil {
				t.Fatal(err)
			}
			defer encoded.Dispose()
			_, err = codec.Decode(account, encoded)
			assertSafeCredentialError(t, err)
		})
	}
	invalidUTF8 := credentialPayloadWithToken(`"valid"`)
	marker := bytes.Index(invalidUTF8, []byte("valid"))
	invalidUTF8[marker] = 0xff
	encoded, err := app.NewEncodedCredential(credentialVersion, invalidUTF8)
	clear(invalidUTF8)
	if err != nil {
		t.Fatal(err)
	}
	defer encoded.Dispose()
	_, err = codec.Decode(account, encoded)
	assertSafeCredentialError(t, err)

	paired, err := app.NewEncodedCredential(credentialVersion, credentialPayloadWithToken(`"\ud83d\ude00"`))
	if err != nil {
		t.Fatal(err)
	}
	defer paired.Dispose()
	pairedValue, err := codec.Decode(account, paired)
	if err != nil {
		t.Fatalf("valid surrogate pair rejected: %v", err)
	}
	pairedCredential := pairedValue.(*Credential)
	defer pairedCredential.Dispose()
	assertRefreshTokenBytes(t, pairedCredential, []byte("😀"))
	pairedCanonical, err := codec.Encode(account, pairedCredential)
	if err != nil {
		t.Fatalf("valid surrogate pair could not be canonically encoded: %v", err)
	}
	pairedCanonical.Dispose()
}

func TestCredentialPersistenceInvariantAndExactPayloadBounds(t *testing.T) {
	t.Parallel()
	kind := mustKind(t, personalKind)
	subject := mustSubject(t, "subject-123")
	account := testAccount(t, kind, subject, personalScope)
	codec := NewCredentialCodec()
	overheadCredential, err := NewCredential(kind, subject, []byte{'x'})
	if err != nil {
		t.Fatal(err)
	}
	overheadEncoded, err := codec.Encode(account, overheadCredential)
	if err != nil {
		t.Fatal(err)
	}
	overheadPayload := encodedPayloadBytes(t, overheadEncoded)
	overhead := len(overheadPayload) - 1
	clear(overheadPayload)
	overheadEncoded.Dispose()
	overheadCredential.Dispose()

	plainExact := bytes.Repeat([]byte{'x'}, credentialPayloadLimit-overhead)
	assertCredentialPersistenceInvariant(t, codec, account, kind, subject, plainExact, credentialPayloadLimit)
	assertCredentialPersistenceInvariant(t, codec, account, kind, subject, plainExact[:len(plainExact)-1], credentialPayloadLimit-1)
	plainAbove := append(bytes.Clone(plainExact), 'x')
	if credential, err := NewCredential(kind, subject, plainAbove); err == nil {
		credential.Dispose()
		t.Fatal("constructor accepted payload just above exact bound")
	}
	clear(plainAbove)

	unit := []byte{'"', '\\', 0, '<', '>', '&'}
	const unitEncodedWidth = 28
	contribution := credentialPayloadLimit - overhead
	escapingHeavy := bytes.Repeat(unit, contribution/unitEncodedWidth)
	escapingHeavy = append(escapingHeavy, bytes.Repeat([]byte{'x'}, contribution%unitEncodedWidth)...)
	assertCredentialPersistenceInvariant(t, codec, account, kind, subject, escapingHeavy, credentialPayloadLimit)
	escapingAbove := append(bytes.Clone(escapingHeavy), 'x')
	if credential, err := NewCredential(kind, subject, escapingAbove); err == nil {
		credential.Dispose()
		t.Fatal("constructor accepted escaping-heavy payload above bound")
	}
	clear(plainExact)
	clear(escapingHeavy)
	clear(escapingAbove)
}

func TestCredentialStateRoundTripDeterminism(t *testing.T) {
	t.Parallel()
	kind := mustKind(t, personalKind)
	subject := mustSubject(t, "subject-123")
	account := testAccount(t, kind, subject, personalScope)
	credential, err := NewCredential(kind, subject, []byte(refreshTokenSentinel))
	if err != nil {
		t.Fatal(err)
	}
	codec := NewCredentialCodec()
	stateCodec, err := state.NewCodec(credentialResolver{codec: codec})
	if err != nil {
		t.Fatal(err)
	}
	mgmt, err := app.NewManagementCredential(bytes.Repeat([]byte("M"), 32))
	if err != nil {
		t.Fatal(err)
	}
	defer mgmt.Dispose()
	snapshot := app.StateSnapshot{
		SchemaVersion:        2,
		Revision:             1,
		Accounts:             []app.StateAccount{{Account: account, Credential: credential}},
		PlatformCredentials:  []app.PlatformCredential{},
		ManagementCredential: mgmt,
	}

	first, err := stateCodec.Encode(snapshot)
	if err != nil {
		t.Fatalf("state Encode() failed: %v", err)
	}
	decoded, err := stateCodec.Decode(first)
	if err != nil {
		t.Fatalf("state Decode() failed: %v", err)
	}
	second, err := stateCodec.Encode(decoded)
	if err != nil || !bytes.Equal(first, second) {
		t.Fatal("Google credential state round-trip was not byte-stable")
	}
}

func TestCredentialContextMismatchRejection(t *testing.T) {
	t.Parallel()
	codec := NewCredentialCodec()
	personal := mustKind(t, personalKind)
	unsupported := mustKind(t, "other-kind")
	subject := mustSubject(t, "subject-123")
	credential, err := NewCredential(personal, subject, []byte(refreshTokenSentinel))
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name       string
		account    accounts.Account
		credential *Credential
	}{
		{name: "wrong provider", account: testAccountWithProvider(t, "other-provider", personal, subject, "personal"), credential: credential},
		{name: "unsupported kind", account: testAccount(t, unsupported, subject, "scope-123"), credential: credential},
		{name: "wrong personal scope", account: testAccount(t, personal, subject, "other-scope"), credential: credential},
		{name: "wrong identity", account: testAccount(t, personal, mustSubject(t, "other-subject"), "personal"), credential: credential},
		{name: "wrong account id", account: withAccountID(t, testAccount(t, personal, subject, "personal"), "acct_other"), credential: credential},
		{name: "wrong profile id", account: testAccount(t, personal, subject, "personal"), credential: cloneCredential(credential, "antigravity-other", profileVersion)},
		{name: "malformed profile version", account: testAccount(t, personal, subject, "personal"), credential: cloneCredential(credential, personalProfile, "INVALID_VERSION")},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			assertCredentialRejected(t, codec, test.account, test.credential)
		})
	}
}

func TestCredentialStrictPayloadAndVersionRejection(t *testing.T) {
	t.Parallel()
	codec := NewCredentialCodec()
	kind := mustKind(t, personalKind)
	subject := mustSubject(t, "subject-123")
	account := testAccount(t, kind, subject, "personal")
	valid := `{"subject":"subject-123","profile_id":"antigravity-personal","profile_version":"` + profileVersion + `","refresh_token":"` + refreshTokenSentinel + `"}`

	tests := []struct {
		name    string
		payload string
	}{
		{name: "unknown", payload: strings.Replace(valid, `"subject":`, `"unknown":"x","subject":`, 1)},
		{name: "duplicate", payload: strings.Replace(valid, `"subject":"subject-123"`, `"subject":"subject-123","subject":"subject-123"`, 1)},
		{name: "missing", payload: strings.Replace(valid, `"subject":"subject-123",`, "", 1)},
		{name: "null", payload: strings.Replace(valid, `"subject":"subject-123"`, `"subject":null`, 1)},
		{name: "trailing", payload: valid + `{}`},
		{name: "non object", payload: `[]`},
		{name: "empty refresh token", payload: strings.Replace(valid, refreshTokenSentinel, "", 1)},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			encoded, err := app.NewEncodedCredential(credentialVersion, []byte(test.payload))
			if err != nil {
				t.Fatal(err)
			}
			_, err = codec.Decode(account, encoded)
			assertSafeCredentialError(t, err)
		})
	}
	invalidUTF8, err := app.NewEncodedCredential(credentialVersion, append([]byte(valid[:len(valid)-2]), 0xff, '"', '}'))
	if err != nil {
		t.Fatal(err)
	}
	_, err = codec.Decode(account, invalidUTF8)
	assertSafeCredentialError(t, err)

	unsupported, err := app.NewEncodedCredential(2, []byte(valid))
	if err != nil {
		t.Fatal(err)
	}
	_, err = codec.Decode(account, unsupported)
	assertSafeCredentialError(t, err)
}

func TestCredentialBoundsConcreteTypesAndFormatting(t *testing.T) {
	t.Parallel()
	codec := NewCredentialCodec()
	kind := mustKind(t, personalKind)
	subject := mustSubject(t, "subject-123")
	account := testAccount(t, kind, subject, "personal")

	if _, err := NewCredential(kind, subject, nil); err == nil {
		t.Fatal("empty refresh token accepted")
	}
	if _, err := NewCredential(kind, subject, bytes.Repeat([]byte("x"), maxRefreshToken+1)); err == nil {
		t.Fatal("oversize refresh token accepted")
	}
	if boundary, err := NewCredential(kind, subject, bytes.Repeat([]byte("x"), maxRefreshToken)); err == nil {
		boundary.Dispose()
		t.Fatal("constructor accepted a token whose canonical payload overflows")
	}

	var typedNil *Credential
	for _, value := range []app.ProviderCredential{typedNil, &wrongCredential{}} {
		if codec.Validate(account, value) == nil {
			t.Fatal("wrong concrete credential accepted")
		}
		if _, err := codec.Encode(account, value); err == nil {
			t.Fatal("wrong concrete credential encoded")
		}
	}

	credential, err := NewCredential(kind, subject, []byte(refreshTokenSentinel))
	if err != nil {
		t.Fatal(err)
	}
	formatted := fmt.Sprintf("%v|%+v|%#v|%s|%q", credential, credential, credential, credential, credential)
	if strings.Contains(formatted, refreshTokenSentinel) || formatted != "[REDACTED]|[REDACTED]|[REDACTED]|[REDACTED]|\"[REDACTED]\"" {
		t.Fatal("credential formatting was not exactly redacted")
	}
	serialized, err := json.Marshal(credential)
	if err == nil || err.Error() != "json: error calling MarshalJSON for type *googlegemini.Credential: "+serializationErr || serialized != nil {
		t.Fatalf("generic JSON serialization contract mismatch: %v", err)
	}
}

func TestCredentialRefreshTokenCallbackOwnershipAndSafeFailures(t *testing.T) {
	t.Parallel()
	kind := mustKind(t, personalKind)
	credential, err := NewCredential(kind, mustSubject(t, "subject-123"), []byte(refreshTokenSentinel))
	if err != nil {
		t.Fatal(err)
	}
	var borrowed []byte
	if err := credential.UseRefreshToken(func(value []byte) error {
		borrowed = value
		value[0] = 'x'
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if !allZero(borrowed) {
		t.Fatal("callback token copy was not zeroed")
	}
	if err := credential.UseRefreshToken(func(value []byte) error {
		if string(value) != refreshTokenSentinel {
			t.Fatal("callback mutated stored refresh token")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	cause := errors.New("provider failure " + refreshTokenSentinel)
	var failedCopy []byte
	err = credential.UseRefreshToken(func(value []byte) error {
		failedCopy = value
		return cause
	})
	if err == nil || err.Error() != "refresh_token_callback_failed" || errors.Is(err, cause) ||
		errors.Unwrap(err) != nil || strings.Contains(err.Error(), refreshTokenSentinel) {
		t.Fatal("callback failure classification was unsafe")
	}
	for _, format := range []string{"%v", "%+v", "%#v", "%s", "%q"} {
		formatted := fmt.Sprintf(format, err)
		if strings.Contains(formatted, refreshTokenSentinel) || strings.Contains(formatted, cause.Error()) {
			t.Fatal("callback error formatting exposed raw cause")
		}
	}
	if !allZero(failedCopy) {
		t.Fatal("callback failure token copy was not zeroed")
	}
	var panicCopy []byte
	panicked := false
	func() {
		defer func() {
			if recover() != nil {
				panicked = true
			}
		}()
		_ = credential.UseRefreshToken(func(value []byte) error {
			panicCopy = value
			panic(refreshTokenSentinel)
		})
	}()
	if !panicked {
		t.Fatal("callback panic did not propagate")
	}
	if !allZero(panicCopy) {
		t.Fatal("callback panic token copy was not zeroed")
	}
}

func assertCredentialRejected(t *testing.T, codec *CredentialCodec, account accounts.Account, credential *Credential) {
	t.Helper()
	assertSafeCredentialError(t, codec.Validate(account, credential))
	_, err := codec.Encode(account, credential)
	assertSafeCredentialError(t, err)
}

func assertSafeCredentialError(t *testing.T, err error) {
	t.Helper()
	if err == nil || err.Error() != "google_credential_invalid" || strings.Contains(err.Error(), refreshTokenSentinel) {
		t.Fatalf("unsafe credential error: %v", err)
	}
}

func encodedEqual(t *testing.T, left, right *app.EncodedCredential) bool {
	t.Helper()
	if left.Version() != right.Version() {
		return false
	}
	var leftPayload, rightPayload []byte
	defer func() {
		clear(leftPayload)
		clear(rightPayload)
	}()
	if left.UsePayload(func(value []byte) error { leftPayload = bytes.Clone(value); return nil }) != nil ||
		right.UsePayload(func(value []byte) error { rightPayload = bytes.Clone(value); return nil }) != nil {
		return false
	}
	return bytes.Equal(leftPayload, rightPayload)
}

func testAccount(t *testing.T, kind accounts.AccountKind, subject accounts.ProviderIdentityKey, scope string) accounts.Account {
	t.Helper()
	return testAccountWithProvider(t, providerIDValue, kind, subject, scope)
}

func testAccountWithProvider(
	t *testing.T,
	providerValue string,
	kind accounts.AccountKind,
	subject accounts.ProviderIdentityKey,
	scopeValue string,
) accounts.Account {
	t.Helper()
	provider, err := accounts.ParseProviderID(providerValue)
	if err != nil {
		t.Fatal(err)
	}
	scope, err := accounts.ParseScopeKey(scopeValue)
	if err != nil {
		t.Fatal(err)
	}
	id, err := accounts.DeriveAccountID(provider, kind, subject, scope)
	if err != nil {
		t.Fatal(err)
	}
	label, _ := accounts.ParseDisplayLabel("Test Account")
	generation, _ := accounts.NewGeneration(1)
	timestamp, _ := accounts.ParseTimestamp("2026-07-16T00:00:00Z")
	return accounts.Account{
		ID: id, ProviderID: provider, Kind: kind, ScopeKey: scope, DisplayLabel: label,
		AuthenticationState: accounts.AuthenticationReady, SetupState: accounts.SetupReady,
		CredentialGeneration: generation, CreatedAt: timestamp, UpdatedAt: timestamp,
	}
}

func withAccountID(t *testing.T, account accounts.Account, value string) accounts.Account {
	t.Helper()
	id, err := accounts.ParseAccountID(value)
	if err != nil {
		t.Fatal(err)
	}
	account.ID = id
	return account
}

func cloneCredential(value *Credential, profileID, version string) *Credential {
	return &Credential{
		subject:        value.subject,
		profileID:      profileID,
		profileVersion: version,
		refreshToken:   bytes.Clone(value.refreshToken),
	}
}

func mustKind(t *testing.T, value string) accounts.AccountKind {
	t.Helper()
	parsed, err := accounts.ParseAccountKind(value)
	if err != nil {
		t.Fatal(err)
	}
	return parsed
}

func mustSubject(t *testing.T, value string) accounts.ProviderIdentityKey {
	t.Helper()
	parsed, err := accounts.ParseProviderIdentityKey(value)
	if err != nil {
		t.Fatal(err)
	}
	return parsed
}

func expectedProfile(kind string) string {
	if kind == personalKind {
		return personalProfile
	}
	return "antigravity-other"
}

func allZero(value []byte) bool {
	for _, item := range value {
		if item != 0 {
			return false
		}
	}
	return true
}

func credentialPayloadWithToken(tokenJSON string) []byte {
	return []byte(`{"subject":"subject-123","profile_id":"antigravity-personal","profile_version":"` +
		profileVersion + `","refresh_token":` + tokenJSON + `}`)
}

func encodedPayloadBytes(t *testing.T, encoded *app.EncodedCredential) []byte {
	t.Helper()
	var payload []byte
	if err := encoded.UsePayload(func(value []byte) error {
		payload = bytes.Clone(value)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return payload
}

func assertRefreshTokenBytes(t *testing.T, credential *Credential, expected []byte) {
	t.Helper()
	if err := credential.UseRefreshToken(func(value []byte) error {
		if !bytes.Equal(value, expected) {
			t.Fatal("refresh token bytes changed")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func assertCredentialPersistenceInvariant(
	t *testing.T,
	codec *CredentialCodec,
	account accounts.Account,
	kind accounts.AccountKind,
	subject accounts.ProviderIdentityKey,
	token []byte,
	wantPayloadSize int,
) {
	t.Helper()
	credential, err := NewCredential(kind, subject, token)
	if err != nil {
		t.Fatalf("NewCredential() rejected persistable token: %v", err)
	}
	defer credential.Dispose()
	if err := codec.Validate(account, credential); err != nil {
		t.Fatalf("Validate() rejected constructed credential: %v", err)
	}
	encoded, err := codec.Encode(account, credential)
	if err != nil {
		t.Fatalf("Encode() rejected validated credential: %v", err)
	}
	defer encoded.Dispose()
	payload := encodedPayloadBytes(t, encoded)
	if len(payload) != wantPayloadSize {
		clear(payload)
		t.Fatalf("canonical payload size = %d, want %d", len(payload), wantPayloadSize)
	}
	clear(payload)
	decodedValue, err := codec.Decode(account, encoded)
	if err != nil {
		t.Fatalf("Decode() rejected canonical credential: %v", err)
	}
	decoded := decodedValue.(*Credential)
	defer decoded.Dispose()
	reencoded, err := codec.Encode(account, decoded)
	if err != nil {
		t.Fatalf("successful Decode could not be re-encoded: %v", err)
	}
	defer reencoded.Dispose()
	if !encodedEqual(t, encoded, reencoded) {
		t.Fatal("canonical payload was not byte-stable")
	}
	assertRefreshTokenBytes(t, credential, token)
	assertRefreshTokenBytes(t, decoded, token)
}

func (*wrongCredential) Usable() bool { return true }
