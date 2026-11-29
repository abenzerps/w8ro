package accounts

import (
	"strings"
	"testing"
	"time"
)

func TestProviderIDAndAccountKindGrammar(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		value string
		valid bool
	}{
		{name: "minimum", value: "a", valid: true},
		{name: "maximum", value: "a" + strings.Repeat("0", 63), valid: true},
		{name: "hyphen", value: "provider-1", valid: true},
		{name: "empty", value: ""},
		{name: "over maximum", value: "a" + strings.Repeat("0", 64)},
		{name: "uppercase first", value: "Provider"},
		{name: "digit first", value: "1provider"},
		{name: "underscore", value: "provider_one"},
		{name: "non ascii", value: "provıder"},
		{name: "control", value: "provider\n"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			provider, providerErr := ParseProviderID(test.value)
			kind, kindErr := ParseAccountKind(test.value)
			if (providerErr == nil) != test.valid || (kindErr == nil) != test.valid {
				t.Fatalf("validity mismatch: provider_err=%v kind_err=%v", providerErr, kindErr)
			}
			if test.valid {
				if provider.String() != test.value || kind.String() != test.value {
					t.Fatal("validated value changed")
				}
				if provider.Validate() != nil || kind.Validate() != nil {
					t.Fatal("validated value did not revalidate")
				}
			}
		})
	}
	if (ProviderID{}).Validate() == nil || (AccountKind{}).Validate() == nil {
		t.Fatal("zero value must be invalid")
	}
}

func TestAccountIDAndScopeKeyGrammar(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		value      string
		accountOK  bool
		scopeKeyOK bool
	}{
		{name: "minimum", value: "A", accountOK: true, scopeKeyOK: true},
		{name: "all separators", value: "A.b_c:d@e-f", accountOK: true, scopeKeyOK: true},
		{name: "account maximum", value: "a" + strings.Repeat("0", 127), accountOK: true, scopeKeyOK: true},
		{name: "account overflow", value: "a" + strings.Repeat("0", 128), scopeKeyOK: true},
		{name: "scope maximum", value: "a" + strings.Repeat("0", 255), scopeKeyOK: true},
		{name: "scope overflow", value: "a" + strings.Repeat("0", 256)},
		{name: "empty", value: ""},
		{name: "separator first", value: "_account"},
		{name: "slash", value: "account/value"},
		{name: "space", value: "account value"},
		{name: "non ascii", value: "accöunt"},
		{name: "control", value: "account\r"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			account, accountErr := ParseAccountID(test.value)
			scope, scopeErr := ParseScopeKey(test.value)
			if (accountErr == nil) != test.accountOK || (scopeErr == nil) != test.scopeKeyOK {
				t.Fatalf("validity mismatch: account_err=%v scope_err=%v", accountErr, scopeErr)
			}
			if test.accountOK && account.String() != test.value {
				t.Fatal("account ID changed")
			}
			if test.scopeKeyOK && scope.String() != test.value {
				t.Fatal("scope key changed")
			}
		})
	}
	if (AccountID{}).Validate() == nil || (ScopeKey{}).Validate() == nil {
		t.Fatal("zero value must be invalid")
	}
}

func TestDisplayLabelValidation(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		value string
		valid bool
	}{
		{name: "minimum", value: "a", valid: true},
		{name: "internal unicode whitespace", value: "one\u2003two", valid: true},
		{name: "maximum ascii bytes", value: strings.Repeat("a", 256), valid: true},
		{name: "maximum utf8 bytes", value: strings.Repeat("é", 128), valid: true},
		{name: "empty", value: ""},
		{name: "ascii overflow", value: strings.Repeat("a", 257)},
		{name: "utf8 overflow", value: strings.Repeat("é", 129)},
		{name: "invalid utf8", value: string([]byte{0xff})},
		{name: "nul", value: "one\x00two"},
		{name: "newline", value: "one\ntwo"},
		{name: "unicode control", value: "one\u0085two"},
		{name: "leading ascii whitespace", value: " label"},
		{name: "trailing unicode whitespace", value: "label\u2003"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			label, err := ParseDisplayLabel(test.value)
			if (err == nil) != test.valid {
				t.Fatalf("validity mismatch: %v", err)
			}
			if test.valid && (label.String() != test.value || label.Validate() != nil) {
				t.Fatal("valid label did not round-trip")
			}
		})
	}
	if (DisplayLabel{}).Validate() == nil {
		t.Fatal("zero value must be invalid")
	}
}

func TestAuthenticationAndSetupEnums(t *testing.T) {
	t.Parallel()
	for _, value := range []string{"ready", "reauth_required"} {
		state, err := ParseAuthenticationState(value)
		if err != nil || state.Validate() != nil {
			t.Fatalf("authentication state %q rejected", value)
		}
	}
	for _, value := range []string{"", "READY", "reauth-required", "unknown"} {
		if _, err := ParseAuthenticationState(value); err == nil {
			t.Fatalf("authentication state %q accepted", value)
		}
	}
	for _, value := range []string{"ready", "setup_incomplete"} {
		state, err := ParseSetupState(value)
		if err != nil || state.Validate() != nil {
			t.Fatalf("setup state %q rejected", value)
		}
	}
	for _, value := range []string{"", "incomplete", "setup-incomplete"} {
		if _, err := ParseSetupState(value); err == nil {
			t.Fatalf("setup state %q accepted", value)
		}
	}
	if reason, err := ParseSetupReason("scope_unavailable"); err != nil || reason != SetupReasonScopeUnavailable {
		t.Fatal("allowed setup reason rejected")
	}
	for _, value := range []string{"", "other", "project_unavailable", "SCOPE_UNAVAILABLE"} {
		if _, err := ParseSetupReason(value); err == nil {
			t.Fatalf("setup reason %q accepted", value)
		}
	}
}

func TestGenerationBounds(t *testing.T) {
	t.Parallel()
	if _, err := NewGeneration(0); err == nil {
		t.Fatal("zero generation accepted")
	}
	for _, value := range []uint64{1, ^uint64(0)} {
		generation, err := NewGeneration(value)
		if err != nil || generation.Uint64() != value || generation.Validate() != nil {
			t.Fatalf("generation %d rejected", value)
		}
	}
	if (Generation(0)).Validate() == nil {
		t.Fatal("zero value generation accepted")
	}
}

func TestTimestampCanonicalUTC(t *testing.T) {
	t.Parallel()
	for _, value := range []string{
		"2026-07-13T12:34:56Z",
		"2026-07-13T12:34:56.1Z",
		"2026-07-13T12:34:56.123456789Z",
	} {
		timestamp, err := ParseTimestamp(value)
		if err != nil || timestamp.String() != value || timestamp.Validate() != nil {
			t.Fatalf("canonical timestamp %q rejected: %v", value, err)
		}
	}
	for _, value := range []string{
		"",
		"2026-07-13T12:34:56+00:00",
		"2026-07-13T15:34:56+03:00",
		"2026-07-13T12:34:56.100Z",
		"2026-07-13T12:34:56.000Z",
		"2026-07-13t12:34:56Z",
	} {
		if _, err := ParseTimestamp(value); err == nil {
			t.Fatalf("noncanonical timestamp %q accepted", value)
		}
	}
	if (Timestamp{}).Validate() == nil {
		t.Fatal("zero timestamp accepted")
	}
}

func TestTimestampO1ValidationAndValueEquality(t *testing.T) {
	first, err := ParseTimestamp("2026-07-13T12:34:56.123456789Z")
	if err != nil {
		t.Fatalf("ParseTimestamp() error = %v", err)
	}
	second, err := ParseTimestamp(time.Date(2026, 7, 13, 12, 34, 56, 123456789, time.UTC).Format(time.RFC3339Nano))
	if err != nil {
		t.Fatalf("ParseTimestamp(formatted) error = %v", err)
	}
	if first != second {
		t.Fatalf("canonical timestamps not equal via ==: %#v != %#v", first, second)
	}

	if allocs := testing.AllocsPerRun(100, func() {
		if err := first.Validate(); err != nil {
			t.Fatalf("Validate() error = %v", err)
		}
	}); allocs != 0 {
		t.Fatalf("Timestamp.Validate() allocs = %v, want 0", allocs)
	}

	zeroParsed, err := ParseTimestamp("0001-01-01T00:00:00Z")
	if err != nil {
		t.Fatalf("ParseTimestamp(zero UTC) error = %v", err)
	}
	if zeroParsed.String() != "" {
		t.Fatalf("zeroParsed.String() = %q, want empty", zeroParsed.String())
	}
	if err := zeroParsed.Validate(); err == nil || err.Error() != "timestamp: must not be zero" {
		t.Fatalf("zeroParsed.Validate() = %v, want timestamp: must not be zero", err)
	}

	unconstructed := Timestamp{value: time.Date(2026, 7, 13, 12, 0, 0, 0, time.UTC)}
	if unconstructed.Validate() == nil || unconstructed.String() != "" {
		t.Fatalf("unconstructed Timestamp accepted: validate=%v string=%q", unconstructed.Validate(), unconstructed.String())
	}

	nonUTC := Timestamp{value: time.Date(2026, 7, 13, 12, 0, 0, 0, time.FixedZone("UTC+3", 3*3600)), valid: true}
	if nonUTC.Validate() == nil {
		t.Fatal("non-UTC Timestamp accepted")
	}
}

func TestAccountValidation(t *testing.T) {
	t.Parallel()
	account := validAccount(t)
	if err := account.Validate(); err != nil {
		t.Fatalf("valid account rejected: %v", err)
	}

	tests := []struct {
		name   string
		mutate func(*Account)
	}{
		{name: "zero account", mutate: func(account *Account) { *account = Account{} }},
		{name: "ready with reason", mutate: func(account *Account) { account.SetupReason = SetupReasonScopeUnavailable }},
		{name: "incomplete without reason", mutate: func(account *Account) { account.SetupState = SetupIncomplete }},
		{name: "incomplete wrong reason", mutate: func(account *Account) {
			account.SetupState = SetupIncomplete
			account.SetupReason = SetupReason("other")
		}},
		{name: "created after updated", mutate: func(account *Account) {
			account.CreatedAt = mustTimestamp(t, "2026-07-13T12:00:01Z")
			account.UpdatedAt = mustTimestamp(t, "2026-07-13T12:00:00Z")
		}},
		{name: "zero generation", mutate: func(account *Account) { account.CredentialGeneration = 0 }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			candidate := validAccount(t)
			test.mutate(&candidate)
			if err := candidate.Validate(); err == nil {
				t.Fatal("invalid account accepted")
			}
		})
	}

	incomplete := validAccount(t)
	incomplete.SetupState = SetupIncomplete
	incomplete.SetupReason = SetupReasonScopeUnavailable
	if err := incomplete.Validate(); err != nil {
		t.Fatalf("valid incomplete setup rejected: %v", err)
	}
}

func TestValidationErrorsDoNotLeakRawValues(t *testing.T) {
	t.Parallel()
	const sentinel = "SENTINEL_INVALID_VALUE"
	constructors := []func() error{
		func() error { _, err := ParseAccountID(sentinel + "/"); return err },
		func() error { _, err := ParseProviderID(sentinel); return err },
		func() error { _, err := ParseAccountKind(sentinel); return err },
		func() error { _, err := ParseScopeKey(sentinel + "/"); return err },
		func() error { _, err := ParseDisplayLabel(sentinel + "\n"); return err },
		func() error { _, err := ParseTimestamp(sentinel); return err },
	}
	for _, constructor := range constructors {
		err := constructor()
		if err == nil {
			t.Fatal("invalid value accepted")
		}
		if strings.Contains(err.Error(), sentinel) {
			t.Fatal("validation error leaked raw value")
		}
	}
}

func validAccount(t *testing.T) Account {
	t.Helper()
	id, _ := ParseAccountID("account-1")
	provider, _ := ParseProviderID("provider-1")
	kind, _ := ParseAccountKind("kind-1")
	scope, _ := ParseScopeKey("scope:1")
	label, _ := ParseDisplayLabel("Account One")
	generation, _ := NewGeneration(1)
	return Account{
		ID:                   id,
		ProviderID:           provider,
		Kind:                 kind,
		ScopeKey:             scope,
		DisplayLabel:         label,
		AuthenticationState:  AuthenticationReady,
		SetupState:           SetupReady,
		CredentialGeneration: generation,
		CreatedAt:            mustTimestamp(t, "2026-07-13T12:00:00Z"),
		UpdatedAt:            mustTimestamp(t, "2026-07-13T12:00:00Z"),
	}
}

func mustTimestamp(t *testing.T, value string) Timestamp {
	t.Helper()
	timestamp, err := ParseTimestamp(value)
	if err != nil {
		t.Fatalf("ParseTimestamp() error = %v", err)
	}
	return timestamp
}
