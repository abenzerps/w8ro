package accounts

import (
	"strings"
	"testing"
)

func TestProviderIdentityKeyGrammarAndRedaction(t *testing.T) {
	t.Parallel()
	for _, value := range []string{
		"!",
		strings.Repeat("~", 255),
		`Subject-01_:@/\\"`,
	} {
		key, err := ParseProviderIdentityKey(value)
		if err != nil || key.String() != value || key.Validate() != nil {
			t.Fatalf("valid identity rejected: %v", err)
		}
	}

	for _, value := range []string{
		"",
		" ",
		"subject key",
		"subject\x00key",
		"subject\nkey",
		"subject-é",
		strings.Repeat("x", 256),
	} {
		if _, err := ParseProviderIdentityKey(value); err == nil {
			t.Fatalf("invalid identity accepted")
		}
	}
	if (ProviderIdentityKey{}).Validate() == nil {
		t.Fatal("zero identity accepted")
	}
	const sentinel = "SENTINEL_IDENTITY_DO_NOT_ECHO "
	_, err := ParseProviderIdentityKey(sentinel)
	if err == nil || strings.Contains(err.Error(), sentinel) {
		t.Fatal("invalid identity error leaked raw value")
	}
}

func TestDeriveAccountIDGoldenIsolationAndDeterminism(t *testing.T) {
	t.Parallel()
	provider := mustProviderID(t, "google-gemini")
	kind := mustAccountKind(t, "personal")
	identity := mustIdentity(t, "subject-123")
	scope := mustScope(t, "personal")

	first, err := DeriveAccountID(provider, kind, identity, scope)
	if err != nil {
		t.Fatal(err)
	}
	if first.String() != "acct_WNOfWalnRAQgqZLfLMkLXoX-QVSx4L00tOTXdZAhH7o" {
		t.Fatalf("golden AccountID mismatch: %s", first.String())
	}
	second, err := DeriveAccountID(provider, kind, identity, scope)
	if err != nil || second != first {
		t.Fatal("AccountID derivation was not deterministic")
	}

	variants := []AccountID{
		mustDeriveAccountID(t, mustProviderID(t, "google-gemini-alt"), kind, identity, scope),
		mustDeriveAccountID(t, provider, mustAccountKind(t, "other-kind"), identity, scope),
		mustDeriveAccountID(t, provider, kind, mustIdentity(t, "subject-124"), scope),
		mustDeriveAccountID(t, provider, kind, identity, mustScope(t, "Personal")),
	}
	for _, variant := range variants {
		if variant == first {
			t.Fatal("identity material change did not isolate AccountID")
		}
	}

	left := mustDeriveAccountID(
		t,
		mustProviderID(t, "a-b"),
		mustAccountKind(t, "c"),
		mustIdentity(t, "d"),
		mustScope(t, "e"),
	)
	right := mustDeriveAccountID(
		t,
		mustProviderID(t, "a"),
		mustAccountKind(t, "b-c"),
		mustIdentity(t, "d"),
		mustScope(t, "e"),
	)
	if left == right {
		t.Fatal("NUL-delimited identity material was ambiguous")
	}
}

func TestDeriveAccountIDRejectsInvalidInputs(t *testing.T) {
	t.Parallel()
	provider := mustProviderID(t, "provider-a")
	kind := mustAccountKind(t, "personal")
	identity := mustIdentity(t, "subject")
	scope := mustScope(t, "personal")
	for _, test := range []struct {
		provider ProviderID
		kind     AccountKind
		identity ProviderIdentityKey
		scope    ScopeKey
	}{
		{kind: kind, identity: identity, scope: scope},
		{provider: provider, identity: identity, scope: scope},
		{provider: provider, kind: kind, scope: scope},
		{provider: provider, kind: kind, identity: identity},
	} {
		if _, err := DeriveAccountID(test.provider, test.kind, test.identity, test.scope); err == nil {
			t.Fatal("invalid derivation material accepted")
		}
	}
}

func mustProviderID(t *testing.T, value string) ProviderID {
	t.Helper()
	parsed, err := ParseProviderID(value)
	if err != nil {
		t.Fatal(err)
	}
	return parsed
}

func mustAccountKind(t *testing.T, value string) AccountKind {
	t.Helper()
	parsed, err := ParseAccountKind(value)
	if err != nil {
		t.Fatal(err)
	}
	return parsed
}

func mustIdentity(t *testing.T, value string) ProviderIdentityKey {
	t.Helper()
	parsed, err := ParseProviderIdentityKey(value)
	if err != nil {
		t.Fatal(err)
	}
	return parsed
}

func mustScope(t *testing.T, value string) ScopeKey {
	t.Helper()
	parsed, err := ParseScopeKey(value)
	if err != nil {
		t.Fatal(err)
	}
	return parsed
}

func mustDeriveAccountID(
	t *testing.T,
	provider ProviderID,
	kind AccountKind,
	identity ProviderIdentityKey,
	scope ScopeKey,
) AccountID {
	t.Helper()
	derived, err := DeriveAccountID(provider, kind, identity, scope)
	if err != nil {
		t.Fatal(err)
	}
	return derived
}
