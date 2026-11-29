package app

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/abenzerps/w8ro/internal/core/accounts"
)

func TestEncodedCredentialPayloadBound(t *testing.T) {
	t.Parallel()
	boundary := bytes.Repeat([]byte{'x'}, maxEncodedCredentialPayload)
	credential, err := NewEncodedCredential(1, boundary)
	if err != nil || credential.Validate() != nil {
		t.Fatalf("maximum credential payload rejected: %v", err)
	}
	boundary[0] = 'y'
	if err := credential.UsePayload(func(payload []byte) error {
		if payload[0] != 'x' || len(payload) != maxEncodedCredentialPayload {
			t.Fatal("credential payload ownership or boundary mismatch")
		}
		return nil
	}); err != nil {
		t.Fatalf("UsePayload() error = %v", err)
	}
	if _, err := NewEncodedCredential(1, bytes.Repeat([]byte{'x'}, maxEncodedCredentialPayload+1)); err == nil {
		t.Fatal("oversized credential payload accepted")
	}
}

var (
	_ ProviderCredential = (*panicCredential)(nil)
)

type panicCredential struct{}

func (*panicCredential) String() string               { panic("credential formatted") }
func (*panicCredential) GoString() string             { panic("credential formatted") }
func (*panicCredential) Format(fmt.State, rune)       { panic("credential formatted") }
func (*panicCredential) MarshalJSON() ([]byte, error) { panic("credential serialized") }
func (*panicCredential) Dispose()                     { panic("credential disposed") }

func TestPlatformIDGrammar(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		value string
		valid bool
	}{
		{name: "minimum", value: "a", valid: true},
		{name: "maximum", value: "a" + strings.Repeat("0", 63), valid: true},
		{name: "hyphen", value: "platform-1", valid: true},
		{name: "empty", value: ""},
		{name: "overflow", value: "a" + strings.Repeat("0", 64)},
		{name: "uppercase", value: "Platform"},
		{name: "digit first", value: "1platform"},
		{name: "underscore", value: "platform_one"},
		{name: "non ascii", value: "platförm"},
		{name: "control", value: "platform\n"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			id, err := ParsePlatformID(test.value)
			if (err == nil) != test.valid {
				t.Fatalf("validity mismatch: %v", err)
			}
			if test.valid && (id.String() != test.value || id.Validate() != nil) {
				t.Fatal("platform ID did not round-trip")
			}
		})
	}
	if (PlatformID{}).Validate() == nil {
		t.Fatal("zero platform ID accepted")
	}
	const sentinel = "SENTINEL_INVALID_PLATFORM"
	_, err := ParsePlatformID(sentinel)
	if err == nil || strings.Contains(err.Error(), sentinel) {
		t.Fatal("platform validation error leaked raw input")
	}
}

func TestGenerationPreconditionMatrix(t *testing.T) {
	t.Parallel()
	accountID, _ := accounts.ParseAccountID("account-1")
	platformID, _ := ParsePlatformID("platform-1")
	one, _ := accounts.NewGeneration(1)
	maximum, _ := accounts.NewGeneration(^uint64(0))
	zero := accounts.Generation(0)

	accountTests := []struct {
		name       string
		presence   bool
		generation *accounts.Generation
		valid      bool
	}{
		{name: "expected absence", valid: true},
		{name: "expected presence", presence: true, generation: &one, valid: true},
		{name: "maximum generation", presence: true, generation: &maximum, valid: true},
		{name: "absence with generation", generation: &one},
		{name: "presence without generation", presence: true},
		{name: "presence with zero generation", presence: true, generation: &zero},
	}
	for _, test := range accountTests {
		t.Run("account "+test.name, func(t *testing.T) {
			t.Parallel()
			precondition := AccountGenerationPrecondition{
				AccountID:          accountID,
				ExpectedPresence:   test.presence,
				ExpectedGeneration: test.generation,
			}
			if (precondition.Validate() == nil) != test.valid {
				t.Fatal("account precondition validity mismatch")
			}
		})
		t.Run("platform "+test.name, func(t *testing.T) {
			t.Parallel()
			precondition := PlatformGenerationPrecondition{
				PlatformID:         platformID,
				ExpectedPresence:   test.presence,
				ExpectedGeneration: test.generation,
			}
			if (precondition.Validate() == nil) != test.valid {
				t.Fatal("platform precondition validity mismatch")
			}
		})
	}
	if (AccountGenerationPrecondition{}).Validate() == nil ||
		(PlatformGenerationPrecondition{}).Validate() == nil {
		t.Fatal("zero precondition accepted")
	}
}

func TestStateDTOValidationDoesNotFormatSecrets(t *testing.T) {
	t.Parallel()
	snapshot := validStateSnapshot(t)
	mustNotPanic(t, func() {
		if err := snapshot.Validate(); err != nil {
			t.Fatalf("valid snapshot rejected: %v", err)
		}
	})
	request := CommitRequest{
		ExpectedRevision:    snapshot.Revision,
		Accounts:            snapshot.Accounts,
		PlatformCredentials: snapshot.PlatformCredentials,
		AccountGenerationPreconditions: []AccountGenerationPrecondition{{
			AccountID:          snapshot.Accounts[0].Account.ID,
			ExpectedPresence:   true,
			ExpectedGeneration: generationPointer(t, 1),
		}},
		PlatformGenerationPreconditions: []PlatformGenerationPrecondition{{
			PlatformID:       snapshot.PlatformCredentials[0].PlatformID,
			ExpectedPresence: false,
		}},
	}
	if request.ExpectedRevision != snapshot.Revision {
		t.Fatal("top-level expected revision was not independent")
	}
	mustNotPanic(t, func() {
		if err := request.Validate(); err != nil {
			t.Fatalf("valid commit request rejected: %v", err)
		}
		if err := (CommitResult{Snapshot: snapshot}).Validate(); err != nil {
			t.Fatalf("valid commit result rejected: %v", err)
		}
	})
}

func TestStateDTOInvalidValues(t *testing.T) {
	t.Parallel()
	t.Run("nil provider credential", func(t *testing.T) {
		snapshot := validStateSnapshot(t)
		snapshot.Accounts[0].Credential = nil
		if err := snapshot.Validate(); err == nil {
			t.Fatal("nil provider credential accepted")
		}
	})
	t.Run("invalid account", func(t *testing.T) {
		snapshot := validStateSnapshot(t)
		snapshot.Accounts[0].Account = accounts.Account{}
		if err := snapshot.Validate(); err == nil {
			t.Fatal("zero account accepted")
		}
	})
	t.Run("nil gateway key", func(t *testing.T) {
		snapshot := validStateSnapshot(t)
		snapshot.PlatformCredentials[0].GatewayKey = nil
		if err := snapshot.Validate(); err == nil {
			t.Fatal("nil gateway key accepted")
		}
	})
	t.Run("zero platform generation", func(t *testing.T) {
		snapshot := validStateSnapshot(t)
		snapshot.PlatformCredentials[0].Generation = 0
		if err := snapshot.Validate(); err == nil {
			t.Fatal("zero platform generation accepted")
		}
	})
	t.Run("invalid commit account precondition", func(t *testing.T) {
		snapshot := validStateSnapshot(t)
		generation := generationPointer(t, 1)
		request := CommitRequest{
			ExpectedRevision:    snapshot.Revision,
			Accounts:            snapshot.Accounts,
			PlatformCredentials: snapshot.PlatformCredentials,
			AccountGenerationPreconditions: []AccountGenerationPrecondition{{
				AccountID:          snapshot.Accounts[0].Account.ID,
				ExpectedPresence:   false,
				ExpectedGeneration: generation,
			}},
		}
		if err := request.Validate(); err == nil {
			t.Fatal("invalid account precondition accepted")
		}
	})
}

func validStateSnapshot(t *testing.T) StateSnapshot {
	t.Helper()
	accountID, _ := accounts.ParseAccountID("account-1")
	providerID, _ := accounts.ParseProviderID("provider-1")
	kind, _ := accounts.ParseAccountKind("kind-1")
	scope, _ := accounts.ParseScopeKey("scope:1")
	label, _ := accounts.ParseDisplayLabel("Account One")
	generation, _ := accounts.NewGeneration(1)
	createdAt, _ := accounts.ParseTimestamp("2026-07-13T12:00:00Z")
	platformID, _ := ParsePlatformID("platform-1")
	key, err := NewPlatformGatewayKey([]byte("0123456789abcdef"))
	if err != nil {
		t.Fatalf("NewPlatformGatewayKey() error = %v", err)
	}
	account := accounts.Account{
		ID:                   accountID,
		ProviderID:           providerID,
		Kind:                 kind,
		ScopeKey:             scope,
		DisplayLabel:         label,
		AuthenticationState:  accounts.AuthenticationReady,
		SetupState:           accounts.SetupReady,
		CredentialGeneration: generation,
		CreatedAt:            createdAt,
		UpdatedAt:            createdAt,
	}
	return StateSnapshot{
		SchemaVersion: 1,
		Revision:      1,
		Accounts: []StateAccount{{
			Account:    account,
			Credential: &panicCredential{},
		}},
		PlatformCredentials: []PlatformCredential{{
			PlatformID: platformID,
			GatewayKey: key,
			Generation: generation,
		}},
	}
}

func generationPointer(t *testing.T, value uint64) *accounts.Generation {
	t.Helper()
	generation, err := accounts.NewGeneration(value)
	if err != nil {
		t.Fatalf("NewGeneration() error = %v", err)
	}
	return &generation
}

func TestManagementCredentialLifecycleAndConcurrency(t *testing.T) {
	t.Parallel()

	// 1. Valid initialization, Validate, Clone, UseBytes
	raw := make([]byte, 32)
	for i := range raw {
		raw[i] = byte(i + 1)
	}
	cred, err := NewManagementCredential(raw)
	if err != nil {
		t.Fatalf("NewManagementCredential failed: %v", err)
	}
	if err := cred.Validate(); err != nil {
		t.Fatalf("Validate failed: %v", err)
	}

	// 2. Clone independence
	cloned, err := cred.Clone()
	if err != nil {
		t.Fatalf("Clone failed: %v", err)
	}
	if !cred.Equal(cloned) {
		t.Fatal("expected cred to equal cloned")
	}

	// 3. Redaction
	if cred.String() != "[REDACTED]" {
		t.Fatalf("expected [REDACTED], got %s", cred.String())
	}
	if fmt.Sprintf("%v", cred) != "[REDACTED]" {
		t.Fatalf("expected [REDACTED], got %s", fmt.Sprintf("%v", cred))
	}
	if fmt.Sprintf("%+v", cred) != "[REDACTED]" {
		t.Fatalf("expected [REDACTED], got %s", fmt.Sprintf("%+v", cred))
	}
	if _, err := json.Marshal(cred); err == nil {
		t.Fatal("expected json.Marshal to fail for ManagementCredential")
	}

	// 4. Concurrency race test across Validate, Clone, UseBytes, Equal
	var wg sync.WaitGroup
	const workers = 16
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				_ = cred.Validate()
				_ = cred.Equal(cloned)
				_ = cred.UseBytes(func(b []byte) error {
					if len(b) != 32 {
						return fmt.Errorf("unexpected length %d", len(b))
					}
					return nil
				})
				c, err := cred.Clone()
				if err == nil && c != nil {
					_ = c.Validate()
					c.Dispose()
				}
			}
		}()
	}
	wg.Wait()

	// 5. Disposal and post-disposal failure
	cred.Dispose()
	if err := cred.Validate(); err == nil {
		t.Fatal("expected disposed credential Validate() to fail")
	}
	if err := cred.UseBytes(func([]byte) error { return nil }); err == nil {
		t.Fatal("expected disposed credential UseBytes() to fail")
	}
	if _, err := cred.Clone(); err == nil {
		t.Fatal("expected disposed credential Clone() to fail")
	}
	// Cloned copy must still be valid (isolation)
	if err := cloned.Validate(); err != nil {
		t.Fatalf("cloned credential should still be valid after original disposed: %v", err)
	}
	cloned.Dispose()

	// 6. Nil and invalid lengths
	var nilCred *ManagementCredential
	if err := nilCred.Validate(); err == nil {
		t.Fatal("nil credential Validate() should fail")
	}
	if _, err := NewManagementCredential(make([]byte, 15)); err == nil {
		t.Fatal("under-length credential should fail (< 32)")
	}
	if _, err := NewManagementCredential(make([]byte, 65)); err == nil {
		t.Fatal("over-length credential should fail (> 64)")
	}
}

func TestGenericAPIKeyValidationAndRedaction(t *testing.T) {
	t.Parallel()

	// Valid verifier from raw
	rawKey := bytes.Repeat([]byte("a"), 32)
	verifier, err := NewGenericAPIKeyVerifierFromRaw(rawKey)
	if err != nil {
		t.Fatalf("NewGenericAPIKeyVerifierFromRaw failed: %v", err)
	}
	if err := verifier.Validate(); err != nil {
		t.Fatalf("verifier.Validate failed: %v", err)
	}
	if !verifier.EqualRaw(rawKey) {
		t.Fatal("verifier.EqualRaw failed")
	}

	// Redaction
	if verifier.String() != "[REDACTED]" {
		t.Fatalf("expected [REDACTED], got %s", verifier.String())
	}
	if fmt.Sprintf("%v", verifier) != "[REDACTED]" {
		t.Fatalf("expected [REDACTED], got %s", fmt.Sprintf("%v", verifier))
	}
	if _, err := json.Marshal(verifier); err == nil {
		t.Fatal("expected json.Marshal to fail for GenericAPIKeyVerifier")
	}

	// Parse hex
	hexStr := verifier.PersistedHex()
	if len(hexStr) != 64 {
		t.Fatalf("expected 64 hex chars, got %d", len(hexStr))
	}
	parsed, err := ParseGenericAPIKeyVerifierHex(hexStr)
	if err != nil {
		t.Fatalf("ParseGenericAPIKeyVerifierHex failed: %v", err)
	}
	if !verifier.Equal(parsed) {
		t.Fatal("parsed verifier does not equal original")
	}

	// Hex validation errors
	if _, err := ParseGenericAPIKeyVerifierHex(strings.ToUpper(hexStr)); err == nil {
		t.Fatal("uppercase hex should fail")
	}
	if _, err := ParseGenericAPIKeyVerifierHex(hexStr[:63]); err == nil {
		t.Fatal("short hex should fail")
	}

	// GenericAPIKey struct
	keyID, err := ParseGenericAPIKeyID("valid-key-id-123")
	if err != nil {
		t.Fatalf("ParseGenericAPIKeyID failed: %v", err)
	}
	name, _ := accounts.ParseDisplayLabel("Test Key")
	now, _ := accounts.ParseTimestamp("2026-10-10T00:00:00Z")
	apiKey := GenericAPIKey{
		ID:        keyID,
		Name:      name,
		CreatedAt: now,
		Verifier:  verifier,
	}
	if err := apiKey.Validate(); err != nil {
		t.Fatalf("apiKey.Validate failed: %v", err)
	}
	if apiKey.String() != "[REDACTED]" {
		t.Fatalf("expected [REDACTED], got %s", apiKey.String())
	}
	if _, err := json.Marshal(apiKey); err == nil {
		t.Fatal("expected json.Marshal to fail for GenericAPIKey")
	}
}

func TestStateSnapshotV2Validation(t *testing.T) {
	t.Parallel()

	raw := make([]byte, 32)
	_, _ = rand.Read(raw)
	mgmt, err := NewManagementCredential(raw)
	if err != nil {
		t.Fatal(err)
	}

	keyID, _ := ParseGenericAPIKeyID("key-1")
	name, _ := accounts.ParseDisplayLabel("Key 1")
	now, _ := accounts.ParseTimestamp("2026-10-10T00:00:00Z")
	verifier, _ := NewGenericAPIKeyVerifierFromRaw(bytes.Repeat([]byte("k"), 32))

	v2Snap := StateSnapshot{
		SchemaVersion:        2,
		Revision:             1,
		ManagementCredential: mgmt,
		GenericAPIKeys: []GenericAPIKey{{
			ID:        keyID,
			Name:      name,
			CreatedAt: now,
			Verifier:  verifier,
		}},
	}
	if err := v2Snap.Validate(); err != nil {
		t.Fatalf("valid v2 snapshot rejected: %v", err)
	}

	// v2 missing ManagementCredential
	v2NoMgmt := v2Snap
	v2NoMgmt.ManagementCredential = nil
	if err := v2NoMgmt.Validate(); err == nil {
		t.Fatal("v2 snapshot without management credential accepted")
	}

	// v1 with GenericAPIKeys
	v1WithKeys := v2Snap
	v1WithKeys.SchemaVersion = 1
	v1WithKeys.ManagementCredential = nil
	if err := v1WithKeys.Validate(); err == nil {
		t.Fatal("v1 snapshot with generic api keys accepted")
	}

	// v1 with ManagementCredential
	v1WithMgmt := v2Snap
	v1WithMgmt.SchemaVersion = 1
	v1WithMgmt.GenericAPIKeys = nil
	if err := v1WithMgmt.Validate(); err == nil {
		t.Fatal("v1 snapshot with management credential accepted")
	}

	// Duplicate GenericAPIKey IDs
	v2DupKeys := v2Snap
	v2DupKeys.GenericAPIKeys = []GenericAPIKey{v2Snap.GenericAPIKeys[0], v2Snap.GenericAPIKeys[0]}
	if err := v2DupKeys.Validate(); err == nil {
		t.Fatal("v2 snapshot with duplicate generic api keys accepted")
	}
}

func TestStateSnapshotValidateAbsentAndSchemaRegressions(t *testing.T) {
	t.Parallel()

	validSnap := validStateSnapshot(t)
	raw := bytes.Repeat([]byte("m"), 32)
	mgmt, err := NewManagementCredential(raw)
	if err != nil {
		t.Fatal(err)
	}

	keyID, _ := ParseGenericAPIKeyID("key-reg-1")
	name, _ := accounts.ParseDisplayLabel("Key Reg")
	now, _ := accounts.ParseTimestamp("2026-10-10T00:00:00Z")
	verifier, _ := NewGenericAPIKeyVerifierFromRaw(bytes.Repeat([]byte("k"), 32))
	validKey := GenericAPIKey{
		ID:        keyID,
		Name:      name,
		CreatedAt: now,
		Verifier:  verifier,
	}

	// Absent snapshot (Revision: 0, SchemaVersion: 0) is valid when collections are empty and mgmt is nil
	absent := StateSnapshot{}
	if err := absent.Validate(); err != nil {
		t.Fatalf("clean absent snapshot rejected: %v", err)
	}

	// SchemaVersion=0 & Revision=1 must be rejected
	if err := (StateSnapshot{SchemaVersion: 0, Revision: 1}).Validate(); err == nil {
		t.Fatal("SchemaVersion=0 & Revision=1 accepted")
	}

	// SchemaVersion=1 & Revision=0 must be rejected
	if err := (StateSnapshot{SchemaVersion: 1, Revision: 0}).Validate(); err == nil {
		t.Fatal("SchemaVersion=1 & Revision=0 accepted")
	}

	// SchemaVersion=2 & Revision=0 must be rejected
	if err := (StateSnapshot{SchemaVersion: 2, Revision: 0, ManagementCredential: mgmt}).Validate(); err == nil {
		t.Fatal("SchemaVersion=2 & Revision=0 accepted")
	}

	// SchemaVersion=3 & Revision=1 must be rejected
	if err := (StateSnapshot{SchemaVersion: 3, Revision: 1}).Validate(); err == nil {
		t.Fatal("SchemaVersion=3 & Revision=1 accepted")
	}

	// Revision=0 with non-empty Accounts must be rejected
	if err := (StateSnapshot{Revision: 0, SchemaVersion: 0, Accounts: validSnap.Accounts}).Validate(); err == nil {
		t.Fatal("Revision=0 with Accounts accepted")
	}

	// Revision=0 with non-empty PlatformCredentials must be rejected
	if err := (StateSnapshot{Revision: 0, SchemaVersion: 0, PlatformCredentials: validSnap.PlatformCredentials}).Validate(); err == nil {
		t.Fatal("Revision=0 with PlatformCredentials accepted")
	}

	// Revision=0 with non-empty GenericAPIKeys must be rejected
	if err := (StateSnapshot{Revision: 0, SchemaVersion: 0, GenericAPIKeys: []GenericAPIKey{validKey}}).Validate(); err == nil {
		t.Fatal("Revision=0 with GenericAPIKeys accepted")
	}

	// Revision=0 with non-nil ManagementCredential must be rejected
	if err := (StateSnapshot{Revision: 0, SchemaVersion: 0, ManagementCredential: mgmt}).Validate(); err == nil {
		t.Fatal("Revision=0 with ManagementCredential accepted")
	}
}

func TestGenericAPIKeyVerifierNonASCIIRejection(t *testing.T) {
	t.Parallel()

	// 32-byte non-ASCII sequence (0xFF repeated)
	nonASCIIBytes := bytes.Repeat([]byte{0xFF}, 32)
	if _, err := NewGenericAPIKeyVerifierFromRaw(nonASCIIBytes); err == nil {
		t.Fatal("NewGenericAPIKeyVerifierFromRaw accepted 32-byte 0xFF")
	}

	// Valid length (32 bytes) with a UTF-8 multi-byte character (ä is 2 bytes: 0xC3, 0xA4)
	nonASCIIString := []byte("valid-length-key-with-ä-inside!")
	if len(nonASCIIString) != 32 {
		t.Fatalf("test setup error: length is %d", len(nonASCIIString))
	}
	if _, err := NewGenericAPIKeyVerifierFromRaw(nonASCIIString); err == nil {
		t.Fatal("NewGenericAPIKeyVerifierFromRaw accepted non-ASCII UTF-8 string")
	}

	// Raw generic API key boundary lengths (15, 16, 256, 257)
	if _, err := NewGenericAPIKeyVerifierFromRaw(bytes.Repeat([]byte("k"), 15)); err == nil {
		t.Fatal("15 bytes accepted for raw key")
	}
	raw16, err := NewGenericAPIKeyVerifierFromRaw(bytes.Repeat([]byte("k"), 16))
	if err != nil {
		t.Fatalf("16 bytes rejected for raw key: %v", err)
	}
	if !raw16.EqualRaw(bytes.Repeat([]byte("k"), 16)) {
		t.Fatal("EqualRaw returned false for 16-byte raw key")
	}
	if raw16.EqualRaw(bytes.Repeat([]byte("k"), 15)) {
		t.Fatal("EqualRaw returned true for 15-byte raw key")
	}

	raw256, err := NewGenericAPIKeyVerifierFromRaw(bytes.Repeat([]byte("k"), 256))
	if err != nil {
		t.Fatalf("256 bytes rejected for raw key: %v", err)
	}
	if !raw256.EqualRaw(bytes.Repeat([]byte("k"), 256)) {
		t.Fatal("EqualRaw returned false for 256-byte raw key")
	}
	if raw256.EqualRaw(bytes.Repeat([]byte("k"), 257)) {
		t.Fatal("EqualRaw returned true for 257-byte raw key")
	}
	if _, err := NewGenericAPIKeyVerifierFromRaw(bytes.Repeat([]byte("k"), 257)); err == nil {
		t.Fatal("257 bytes accepted for raw key")
	}

	// Valid ASCII verifier
	validRaw := bytes.Repeat([]byte("a"), 32)
	verifier, err := NewGenericAPIKeyVerifierFromRaw(validRaw)
	if err != nil {
		t.Fatalf("valid raw rejected: %v", err)
	}

	// EqualRaw with non-ASCII input must return false
	if verifier.EqualRaw(nonASCIIBytes) {
		t.Fatal("EqualRaw returned true for non-ASCII bytes")
	}
	if verifier.EqualRaw(nonASCIIString) {
		t.Fatal("EqualRaw returned true for non-ASCII string")
	}

	// EqualRaw with matching valid ASCII
	if !verifier.EqualRaw(validRaw) {
		t.Fatal("EqualRaw returned false for matching valid ASCII")
	}
}

func TestManagementCredentialCloneAndBoundaries(t *testing.T) {
	t.Parallel()

	// Nil receiver Clone must fail closed
	var nilMgmt *ManagementCredential
	if _, err := nilMgmt.Clone(); err == nil {
		t.Fatal("nil receiver Clone returned nil error")
	}

	// Boundary length tests:
	// 31 bytes -> error (minimum is 32)
	if _, err := NewManagementCredential(bytes.Repeat([]byte("a"), 31)); err == nil {
		t.Fatal("31 bytes accepted for ManagementCredential")
	}

	// 32 bytes -> valid
	mgmt32, err := NewManagementCredential(bytes.Repeat([]byte("a"), 32))
	if err != nil {
		t.Fatalf("32 bytes rejected for ManagementCredential: %v", err)
	}
	if err := mgmt32.Validate(); err != nil {
		t.Fatalf("32 bytes Validate failed: %v", err)
	}

	// 64 bytes -> valid
	mgmt64, err := NewManagementCredential(bytes.Repeat([]byte("b"), 64))
	if err != nil {
		t.Fatalf("64 bytes rejected for ManagementCredential: %v", err)
	}
	if err := mgmt64.Validate(); err != nil {
		t.Fatalf("64 bytes Validate failed: %v", err)
	}

	// 65 bytes -> error (maximum is 64)
	if _, err := NewManagementCredential(bytes.Repeat([]byte("c"), 65)); err == nil {
		t.Fatal("65 bytes accepted for ManagementCredential")
	}

	// Clone works for valid credential
	cloned, err := mgmt32.Clone()
	if err != nil {
		t.Fatalf("Clone failed: %v", err)
	}
	if err := cloned.Validate(); err != nil {
		t.Fatalf("Cloned credential Validate failed: %v", err)
	}

	// Disposed credential fails closed
	mgmt32.Dispose()
	if err := mgmt32.Validate(); err == nil {
		t.Fatal("Validate passed on disposed ManagementCredential")
	}
	if _, err := mgmt32.Clone(); err == nil {
		t.Fatal("Clone passed on disposed ManagementCredential")
	}
	if err := mgmt32.UseBytes(func(b []byte) error { return nil }); err == nil {
		t.Fatal("UseBytes passed on disposed ManagementCredential")
	}
}

func TestManagementCredentialConcurrentDispose(t *testing.T) {
	t.Parallel()

	for iter := 0; iter < 10; iter++ {
		raw := bytes.Repeat([]byte("s"), 32)
		mgmt, err := NewManagementCredential(raw)
		if err != nil {
			t.Fatal(err)
		}

		var wg sync.WaitGroup
		concurrency := 8
		wg.Add(concurrency + 1)

		for i := 0; i < concurrency; i++ {
			go func() {
				defer wg.Done()
				for j := 0; j < 50; j++ {
					_ = mgmt.Validate()
					if cloned, err := mgmt.Clone(); err == nil && cloned != nil {
						cloned.Dispose()
					}
					_ = mgmt.UseBytes(func(b []byte) error {
						return nil
					})
				}
			}()
		}

		go func() {
			defer wg.Done()
			mgmt.Dispose()
		}()

		wg.Wait()

		// Post-condition: mgmt must be disposed
		if err := mgmt.Validate(); err == nil {
			t.Fatal("expected disposed credential after concurrent execution")
		}
	}
}

func TestSecretTypesFormattingAndJSONSentinel(t *testing.T) {
	t.Parallel()

	raw := bytes.Repeat([]byte("s"), 32)
	mgmt, err := NewManagementCredential(raw)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { mgmt.Dispose() })

	verifier, err := NewGenericAPIKeyVerifierFromRaw(bytes.Repeat([]byte("k"), 32))
	if err != nil {
		t.Fatal(err)
	}

	// 1. Formatting matrix for ManagementCredential (pointer, value, nested)
	type nestedMgmt struct {
		Cred *ManagementCredential
	}
	type nestedMgmtVal struct {
		Cred ManagementCredential
	}
	verbs := []string{"%v", "%+v", "%#v", "%s"}
	for _, verb := range verbs {
		if formatted := fmt.Sprintf(verb, mgmt); formatted != "[REDACTED]" {
			t.Fatalf("ManagementCredential pointer formatted with %s was %q, want [REDACTED]", verb, formatted)
		}
		if formatted := fmt.Sprintf(verb, *mgmt); formatted != "[REDACTED]" {
			t.Fatalf("ManagementCredential value formatted with %s was %q, want [REDACTED]", verb, formatted)
		}
		if formatted := fmt.Sprintf(verb, nestedMgmt{Cred: mgmt}); !strings.Contains(formatted, "[REDACTED]") {
			t.Fatalf("nested ManagementCredential pointer with %s did not contain [REDACTED]: %q", verb, formatted)
		}
		if formatted := fmt.Sprintf(verb, nestedMgmtVal{Cred: *mgmt}); !strings.Contains(formatted, "[REDACTED]") {
			t.Fatalf("nested ManagementCredential value with %s did not contain [REDACTED]: %q", verb, formatted)
		}
	}
	if qFormatted := fmt.Sprintf("%q", mgmt); qFormatted != `"[REDACTED]"` {
		t.Fatalf("ManagementCredential pointer %%q was %q", qFormatted)
	}
	if qFormatted := fmt.Sprintf("%q", *mgmt); qFormatted != `"[REDACTED]"` {
		t.Fatalf("ManagementCredential value %%q was %q", qFormatted)
	}

	// 2. Formatting matrix for GenericAPIKeyVerifier (pointer, value, nested)
	type nestedVerifier struct {
		V GenericAPIKeyVerifier
	}
	type nestedVerifierPtr struct {
		V *GenericAPIKeyVerifier
	}
	for _, verb := range verbs {
		if formatted := fmt.Sprintf(verb, verifier); formatted != "[REDACTED]" {
			t.Fatalf("GenericAPIKeyVerifier value formatted with %s was %q, want [REDACTED]", verb, formatted)
		}
		if formatted := fmt.Sprintf(verb, &verifier); formatted != "[REDACTED]" {
			t.Fatalf("GenericAPIKeyVerifier pointer formatted with %s was %q, want [REDACTED]", verb, formatted)
		}
		if formatted := fmt.Sprintf(verb, nestedVerifier{V: verifier}); !strings.Contains(formatted, "[REDACTED]") {
			t.Fatalf("nested GenericAPIKeyVerifier value with %s did not contain [REDACTED]: %q", verb, formatted)
		}
		if formatted := fmt.Sprintf(verb, nestedVerifierPtr{V: &verifier}); !strings.Contains(formatted, "[REDACTED]") {
			t.Fatalf("nested GenericAPIKeyVerifier pointer with %s did not contain [REDACTED]: %q", verb, formatted)
		}
	}
	if qFormatted := fmt.Sprintf("%q", verifier); qFormatted != `"[REDACTED]"` {
		t.Fatalf("GenericAPIKeyVerifier value %%q was %q", qFormatted)
	}
	if qFormatted := fmt.Sprintf("%q", &verifier); qFormatted != `"[REDACTED]"` {
		t.Fatalf("GenericAPIKeyVerifier pointer %%q was %q", qFormatted)
	}

	// 3. JSON serialization must fail
	if _, err := json.Marshal(mgmt); err == nil {
		t.Fatal("json.Marshal(ManagementCredential pointer) did not fail")
	}
	if _, err := json.Marshal(*mgmt); err == nil {
		t.Fatal("json.Marshal(ManagementCredential value) did not fail")
	}
	if _, err := json.Marshal(nestedMgmt{Cred: mgmt}); err == nil {
		t.Fatal("json.Marshal(nested ManagementCredential) did not fail")
	}
	if _, err := json.Marshal(verifier); err == nil {
		t.Fatal("json.Marshal(GenericAPIKeyVerifier value) did not fail")
	}
	if _, err := json.Marshal(&verifier); err == nil {
		t.Fatal("json.Marshal(GenericAPIKeyVerifier pointer) did not fail")
	}
	if _, err := json.Marshal(nestedVerifier{V: verifier}); err == nil {
		t.Fatal("json.Marshal(nested GenericAPIKeyVerifier) did not fail")
	}

	// 4. Borrow error and buffer isolation
	borrowErr := mgmt.UseBytes(func(b []byte) error {
		// Mutate borrowed bytes
		b[0] = 0xFF
		return errors.New("borrowed_error")
	})
	if borrowErr == nil || !strings.Contains(borrowErr.Error(), "sensitive_value_callback_failed") {
		t.Fatalf("UseBytes error = %v", borrowErr)
	}

	// Verify mutating borrowed buffer did not affect internal secret
	_ = mgmt.UseBytes(func(b []byte) error {
		if b[0] == 0xFF {
			t.Fatal("mutation in previous UseBytes leaked to underlying secret")
		}
		return nil
	})

	// Constructor buffer isolation
	input := bytes.Repeat([]byte("z"), 32)
	mgmtIso, err := NewManagementCredential(input)
	if err != nil {
		t.Fatal(err)
	}
	defer mgmtIso.Dispose()
	input[0] = 0xAA
	_ = mgmtIso.UseBytes(func(b []byte) error {
		if b[0] == 0xAA {
			t.Fatal("mutating input buffer mutated constructed ManagementCredential")
		}
		return nil
	})
}

func (*panicCredential) Usable() bool { return true }

type trackingDisposeCredential struct {
	panicOnDispose bool
	disposed       bool
	secret         []byte
}

func (*trackingDisposeCredential) String() string         { return "[REDACTED]" }
func (*trackingDisposeCredential) GoString() string       { return "[REDACTED]" }
func (*trackingDisposeCredential) Format(fmt.State, rune) {}
func (*trackingDisposeCredential) MarshalJSON() ([]byte, error) {
	return nil, errors.New("not_serializable")
}
func (*trackingDisposeCredential) Usable() bool { return true }
func (c *trackingDisposeCredential) Dispose() {
	clear(c.secret)
	c.disposed = true
	if c.panicOnDispose {
		panic("SENTINEL_DISPOSE_PANIC")
	}
}

func TestStateSnapshotDisposeContinuesAcrossAccountCredentialPanic(t *testing.T) {
	first := &trackingDisposeCredential{
		secret: []byte("SENTINEL_FIRST_SECRET"),
	}
	middle := &trackingDisposeCredential{
		panicOnDispose: true,
		secret:         []byte("SENTINEL_MIDDLE_SECRET"),
	}
	third := &trackingDisposeCredential{
		secret: []byte("SENTINEL_THIRD_SECRET"),
	}
	snapshot := StateSnapshot{
		SchemaVersion: 1,
		Revision:      1,
		Accounts: []StateAccount{
			{Credential: first},
			{Credential: middle},
			{Credential: third},
		},
	}

	panicked := false
	func() {
		defer func() {
			if recover() != nil {
				panicked = true
			}
		}()
		snapshot.Dispose()
	}()
	if !panicked {
		t.Fatal("expected middle credential Dispose panic to propagate")
	}
	if !first.disposed || !middle.disposed || !third.disposed {
		t.Fatalf(
			"dispose did not cover all three accounts: first=%v middle=%v third=%v",
			first.disposed, middle.disposed, third.disposed,
		)
	}
	for name, secret := range map[string][]byte{
		"first":  first.secret,
		"middle": middle.secret,
		"third":  third.secret,
	} {
		for i, b := range secret {
			if b != 0 {
				t.Fatalf("%s credential byte %d not zeroed: %d", name, i, b)
			}
		}
	}
}

func TestCommitRequestValidateRejectsInvalidKeyMutation(t *testing.T) {
	t.Parallel()
	validID, _ := ParseGenericAPIKeyID("valid-key-id")
	tests := []struct {
		name     string
		mutation *KeyMutation
	}{
		{name: "unknown type", mutation: &KeyMutation{Type: KeyMutationType(99)}},
		{name: "none with delete id", mutation: &KeyMutation{Type: KeyMutationNone, DeleteID: &validID}},
		{name: "create without created key", mutation: &KeyMutation{Type: KeyMutationCreate}},
		{name: "delete without delete id", mutation: &KeyMutation{Type: KeyMutationDelete}},
		{name: "delete with invalid id", mutation: &KeyMutation{Type: KeyMutationDelete, DeleteID: &GenericAPIKeyID{}}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			req := CommitRequest{KeyMutation: tc.mutation}
			if err := req.Validate(); err == nil {
				t.Fatalf("CommitRequest.Validate() accepted invalid key mutation (%s)", tc.name)
			}
		})
	}
}

func TestStateAccountValidateAndDisposeHandleTypedNilCredential(t *testing.T) {
	t.Parallel()
	validSnap := validStateSnapshot(t)
	var typedNil *trackingDisposeCredential
	account := validSnap.Accounts[0]
	account.Credential = typedNil

	if err := account.Validate(); err == nil {
		t.Fatal("StateAccount.Validate() accepted typed-nil ProviderCredential")
	}

	first := &trackingDisposeCredential{secret: []byte("SENTINEL_FIRST")}
	third := &trackingDisposeCredential{secret: []byte("SENTINEL_THIRD")}
	snapshot := StateSnapshot{
		SchemaVersion: 1,
		Revision:      1,
		Accounts: []StateAccount{
			{Credential: first},
			{Credential: typedNil},
			{Credential: third},
		},
	}
	// Dispose must skip the typed-nil credential without panicking and still dispose non-nil credentials.
	snapshot.Dispose()
	if !first.disposed || !third.disposed {
		t.Fatalf("Dispose() missed non-nil credentials: first=%v third=%v", first.disposed, third.disposed)
	}
	for _, b := range first.secret {
		if b != 0 {
			t.Fatalf("first secret not zeroed")
		}
	}
	for _, b := range third.secret {
		if b != 0 {
			t.Fatalf("third secret not zeroed")
		}
	}
}
