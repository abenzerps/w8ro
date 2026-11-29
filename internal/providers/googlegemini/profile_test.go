package googlegemini

import (
	"bytes"
	"encoding/json"
	"fmt"
	"testing"
)

const (
	clientIDSentinel     = "SENTINEL_CLIENT_ID"
	clientSecretSentinel = "SENTINEL_CLIENT_SECRET"
)

// TestPersonalProfileBindingOwnershipAndCleanup proves that the singular binding
// clones the caller-owned profile, never mutates or disposes it, and zeroizes only
// its own copy on Dispose.
func TestPersonalProfileBindingOwnershipAndCleanup(t *testing.T) {
	personal := mustProfile(t, personalKind, personalProfile)
	defer personal.Dispose()
	binding, err := NewPersonalProfileBinding(personal)
	if err != nil || binding.Validate() != nil {
		t.Fatalf("NewPersonalProfileBinding() = %v", err)
	}
	owned := binding.personal.clientSecret
	if &owned[0] == &personal.clientSecret[0] {
		t.Fatal("binding shared caller-owned client secret storage")
	}
	profile, err := binding.profile()
	if err != nil || profile.ProfileID() != personalProfile || profile.Version() != profileVersion ||
		profile.Kind().String() != personalKind {
		t.Fatalf("Personal binding lookup mismatch: %v", err)
	}
	var retainedID, retainedSecret []byte
	if err := profile.UseClientValues(func(id, secret []byte) error {
		retainedID, retainedSecret = id, secret
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if !allZero(retainedID) || !allZero(retainedSecret) {
		t.Fatal("borrowed profile values were not cleared")
	}

	clone, err := binding.clone()
	if err != nil || clone.Validate() != nil || clone.personal == binding.personal {
		t.Fatalf("binding clone is not independent: %v", err)
	}
	clone.Dispose()
	if binding.Validate() != nil {
		t.Fatal("clone disposal invalidated the source binding")
	}

	binding.Dispose()
	binding.Dispose()
	if !allZero(owned) || binding.Validate() == nil || personal.Validate() != nil {
		t.Fatal("binding cleanup ownership mismatch")
	}
}

func TestProfileRejectsIncompleteDuplicateAndMismatchedBindings(t *testing.T) {
	personal := mustProfile(t, personalKind, personalProfile)
	defer personal.Dispose()
	// A non-Personal profile cannot even be constructed any more: the runtime kind
	// mapping is Personal-only, so the binding surface has a single valid input.
	if profile, err := NewOAuthProfile(mustKind(t, "other-kind"), "antigravity-other", profileVersion,
		[]byte(clientIDSentinel), []byte(clientSecretSentinel)); err == nil || profile != nil {
		t.Fatal("non-Personal profile constructed on the runtime surface")
	}
	if binding, err := NewPersonalProfileBinding(nil); err == nil || binding != nil {
		t.Fatal("nil binding accepted")
	}
	if profile, err := NewOAuthProfile(mustKind(t, personalKind), "antigravity-other", profileVersion,
		[]byte(clientIDSentinel), []byte(clientSecretSentinel)); err == nil || profile != nil {
		t.Fatal("kind/profile mismatch accepted")
	}
	if profile, err := NewOAuthProfile(mustKind(t, personalKind), personalProfile, "wrong-version",
		[]byte(clientIDSentinel), []byte(clientSecretSentinel)); err == nil || profile != nil {
		t.Fatal("version mismatch accepted")
	}
}

func TestProfileFormattingAndSerializationAreSecretSafe(t *testing.T) {
	profile := mustProfile(t, personalKind, personalProfile)
	defer profile.Dispose()
	for _, rendered := range []string{fmt.Sprint(profile), fmt.Sprintf("%v", profile), fmt.Sprintf("%#v", profile)} {
		if rendered != redactedValue || bytes.Contains([]byte(rendered), []byte(clientSecretSentinel)) {
			t.Fatal("profile formatting was not redacted")
		}
	}
	if _, err := json.Marshal(profile); err == nil {
		t.Fatal("profile serialization unexpectedly succeeded")
	}
}

func mustProfile(t *testing.T, kindValue, profileID string) *OAuthProfile {
	t.Helper()
	profile, err := NewOAuthProfile(mustKind(t, kindValue), profileID, profileVersion,
		[]byte(clientIDSentinel), []byte(clientSecretSentinel))
	if err != nil {
		t.Fatal(err)
	}
	return profile
}

func TestOAuthProfileEnforcesPrintableASCIIValues(t *testing.T) {
	kind := mustKind(t, personalKind)
	for _, invalid := range [][]byte{
		[]byte("client id"),
		[]byte("client\x00id"),
		[]byte("client\nid"),
		[]byte("client\x1fid"),
		[]byte("client\x7fid"),
		[]byte("client\x80id"),
		[]byte("client\xc3\xa9id"),
	} {
		if profile, err := NewOAuthProfile(kind, personalProfile, profileVersion, invalid, []byte(clientSecretSentinel)); err == nil || profile != nil {
			profile.Dispose()
			t.Fatalf("invalid clientID %q accepted", invalid)
		}
		if profile, err := NewOAuthProfile(kind, personalProfile, profileVersion, []byte(clientIDSentinel), invalid); err == nil || profile != nil {
			profile.Dispose()
			t.Fatalf("invalid clientSecret %q accepted", invalid)
		}
	}

	boundary := []byte("!~09AZaz-_.")
	profile, err := NewOAuthProfile(kind, personalProfile, profileVersion, boundary, boundary)
	if err != nil || profile == nil || profile.Validate() != nil {
		t.Fatalf("printable ASCII boundary values rejected: %v", err)
	}
	profile.Dispose()
}
