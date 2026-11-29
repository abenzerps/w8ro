package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	"github.com/abenzerps/w8ro/internal/localfs"
	"github.com/abenzerps/w8ro/internal/platforms/hermes"
	"github.com/abenzerps/w8ro/internal/state"
)

type v2PresTestCredential struct {
	value []byte
}

func (c *v2PresTestCredential) String() string   { return "[REDACTED]" }
func (c *v2PresTestCredential) GoString() string { return "[REDACTED]" }
func (c *v2PresTestCredential) Format(s fmt.State, verb rune) {
	_, _ = io.WriteString(s, "[REDACTED]")
}
func (c *v2PresTestCredential) Dispose() { c.value = nil }
func (*v2PresTestCredential) MarshalJSON() ([]byte, error) {
	return nil, fmt.Errorf("sensitive value cannot be serialized")
}

type v2PresTestCodec struct{}

func (*v2PresTestCodec) Encode(account accounts.Account, cred app.ProviderCredential) (*app.EncodedCredential, error) {
	if tc, ok := cred.(*v2PresTestCredential); ok && len(tc.value) > 0 {
		return app.NewEncodedCredential(1, []byte(fmt.Sprintf(`{"token":%q}`, string(tc.value))))
	}
	return app.NewEncodedCredential(1, []byte(`{"token":"sentinel"}`))
}

func (*v2PresTestCodec) Decode(account accounts.Account, enc *app.EncodedCredential) (app.ProviderCredential, error) {
	var tokenVal string
	_ = enc.UsePayload(func(b []byte) error {
		var m map[string]string
		if err := json.Unmarshal(b, &m); err == nil {
			tokenVal = m["token"]
		}
		return nil
	})
	if tokenVal == "" {
		tokenVal = "decoded-token"
	}
	return &v2PresTestCredential{value: []byte(tokenVal)}, nil
}

func (*v2PresTestCodec) Validate(account accounts.Account, cred app.ProviderCredential) error {
	return nil
}

type v2PresTestResolver struct {
	codec app.CredentialCodec
}

func (r *v2PresTestResolver) ResolveCredentialCodec(accounts.ProviderID) (app.CredentialCodec, error) {
	return r.codec, nil
}

type v2PresTestConnector struct {
	connectFunc func() *app.AccountConnection
}

func (c *v2PresTestConnector) Add(context.Context, app.AddAccountRequest, app.SetupInteraction) (*app.AccountConnection, error) {
	if c.connectFunc != nil {
		return c.connectFunc(), nil
	}
	return nil, fmt.Errorf("unexpected connect call")
}

func (c *v2PresTestConnector) Reauthenticate(context.Context, accounts.Account, app.SetupInteraction) (*app.AccountConnection, error) {
	if c.connectFunc != nil {
		return c.connectFunc(), nil
	}
	return nil, fmt.Errorf("unexpected reauthenticate call")
}

type v2PresMockRefresher struct {
	refreshFunc func(ctx context.Context, account accounts.Account, cred app.ProviderCredential, consumer app.AccessTokenConsumer) (*app.CredentialRefreshResult, error)
}

func (m *v2PresMockRefresher) Refresh(ctx context.Context, account accounts.Account, cred app.ProviderCredential, consumer app.AccessTokenConsumer) (*app.CredentialRefreshResult, error) {
	if m.refreshFunc != nil {
		return m.refreshFunc(ctx, account, cred, consumer)
	}
	return nil, errors.New("unexpected refresh")
}

type v2PresTestInteraction struct{}

func (*v2PresTestInteraction) Present(context.Context, app.SetupPresentation) error {
	return nil
}

func (*v2PresTestInteraction) ReadInput(context.Context, app.SetupInputRequest) ([]byte, error) {
	return []byte("test-input"), nil
}

type commitObservingRepository struct {
	real    app.StateRepository
	mu      sync.Mutex
	commits []app.CommitRequest
}

func (o *commitObservingRepository) Load(ctx context.Context) (app.StateSnapshot, error) {
	return o.real.Load(ctx)
}

func (o *commitObservingRepository) Commit(ctx context.Context, req app.CommitRequest) (app.CommitResult, error) {
	o.mu.Lock()
	o.commits = append(o.commits, req)
	o.mu.Unlock()
	return o.real.Commit(ctx, req)
}

func TestEightRealWritersPreserveV2State(t *testing.T) {
	t.Parallel()

	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	temporary, err := os.MkdirTemp(home, ".w8ro-v2-pres-test-")
	if err != nil {
		t.Fatal(err)
	}
	absolute, err := filepath.Abs(temporary)
	if err != nil {
		_ = os.RemoveAll(temporary)
		t.Fatal(err)
	}
	if err := os.Chmod(absolute, 0o700); err != nil {
		_ = os.RemoveAll(absolute)
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.Chmod(absolute, 0o700)
		_ = os.RemoveAll(absolute)
	})
	stateRoot := filepath.Join(absolute, "state-root")
	if err := os.MkdirAll(stateRoot, 0o700); err != nil {
		t.Fatal(err)
	}

	target, err := localfs.NewEntryName("state.json")
	if err != nil {
		t.Fatal(err)
	}
	lock, err := localfs.NewEntryName("state.lock")
	if err != nil {
		t.Fatal(err)
	}
	scoped, err := localfs.NewScopedEntry(stateRoot, target, lock)
	if err != nil {
		t.Fatal(err)
	}

	testCodec := &v2PresTestCodec{}
	testResolver := &v2PresTestResolver{codec: testCodec}
	realRepo, err := state.NewRepository(scoped, testResolver)
	if err != nil {
		t.Fatal(err)
	}

	// Prepare initial V2 state:
	// - SchemaVersion: 2
	// - Revision: 1
	// - 2 accounts
	// - 1 platform credential
	// - 2 generic API keys
	// - 1 management credential
	mgmtBytes := bytes.Repeat([]byte("m"), 32)
	mgmt, err := app.NewManagementCredential(mgmtBytes)
	if err != nil {
		t.Fatal(err)
	}

	keyID1, _ := app.ParseGenericAPIKeyID("key-v2-001")
	keyID2, _ := app.ParseGenericAPIKeyID("key-v2-002")
	kName1, _ := accounts.ParseDisplayLabel("Key 1")
	kName2, _ := accounts.ParseDisplayLabel("Key 2")
	currentTime := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	kNow, _ := accounts.ParseTimestamp(currentTime.Format(time.RFC3339))
	clock := func() time.Time {
		currentTime = currentTime.Add(time.Hour)
		return currentTime
	}
	verifier1, _ := app.NewGenericAPIKeyVerifierFromRaw(bytes.Repeat([]byte("1"), 32))
	verifier2, _ := app.NewGenericAPIKeyVerifierFromRaw(bytes.Repeat([]byte("2"), 32))

	gen1, _ := accounts.NewGeneration(1)
	gen2, _ := accounts.NewGeneration(1)
	pGen, _ := accounts.NewGeneration(1)

	accID1, _ := accounts.ParseAccountID("acc-v2-001")
	accID2, _ := accounts.ParseAccountID("acc-v2-002")
	provID, _ := accounts.ParseProviderID("google-gemini")
	kind, _ := accounts.ParseAccountKind("personal")
	scope1, _ := accounts.ParseScopeKey("scope-001")
	scope2, _ := accounts.ParseScopeKey("scope-002")
	label1, _ := accounts.ParseDisplayLabel("Account 1")
	label2, _ := accounts.ParseDisplayLabel("Account 2")

	platID, _ := app.ParsePlatformID(hermes.PlatformID)
	platKey, _ := app.NewPlatformGatewayKey(bytes.Repeat([]byte("p"), 16))

	initialSnapshot := app.StateSnapshot{
		SchemaVersion:        2,
		Revision:             1,
		ManagementCredential: mgmt,
		GenericAPIKeys: []app.GenericAPIKey{
			{ID: keyID1, Name: kName1, CreatedAt: kNow, Verifier: verifier1},
			{ID: keyID2, Name: kName2, CreatedAt: kNow, Verifier: verifier2},
		},
		PlatformCredentials: []app.PlatformCredential{{
			PlatformID: platID,
			Generation: pGen,
			GatewayKey: platKey,
		}},
		Accounts: []app.StateAccount{
			{
				Account: accounts.Account{
					ID:                   accID1,
					ProviderID:           provID,
					Kind:                 kind,
					ScopeKey:             scope1,
					DisplayLabel:         label1,
					CredentialGeneration: gen1,
					AuthenticationState:  accounts.AuthenticationReady,
					SetupState:           accounts.SetupReady,
					CreatedAt:            kNow,
					UpdatedAt:            kNow,
				},
				Credential: &v2PresTestCredential{value: []byte("token-1")},
			},
			{
				Account: accounts.Account{
					ID:                   accID2,
					ProviderID:           provID,
					Kind:                 kind,
					ScopeKey:             scope2,
					DisplayLabel:         label2,
					CredentialGeneration: gen2,
					AuthenticationState:  accounts.AuthenticationReady,
					SetupState:           accounts.SetupReady,
					CreatedAt:            kNow,
					UpdatedAt:            kNow,
				},
				Credential: &v2PresTestCredential{value: []byte("token-2")},
			},
		},
	}

	stateCodec, err := state.NewCodec(testResolver)
	if err != nil {
		t.Fatal(err)
	}
	initialEncoded, err := stateCodec.Encode(initialSnapshot)
	if err != nil {
		t.Fatalf("failed to encode initial v2 snapshot: %v", err)
	}
	if err := os.WriteFile(filepath.Join(stateRoot, "state.json"), initialEncoded, 0600); err != nil {
		t.Fatalf("failed to write initial state.json: %v", err)
	}

	// Wrap real repository in spy observer
	spy := &commitObservingRepository{real: realRepo}

	assertV2Preserved := func(writerName string) {
		t.Helper()
		snap, err := spy.Load(context.Background())
		if err != nil {
			t.Fatalf("[%s] Load failed: %v", writerName, err)
		}
		defer snap.Dispose()

		if snap.SchemaVersion != 2 {
			t.Fatalf("[%s] SchemaVersion = %d, want 2", writerName, snap.SchemaVersion)
		}
		if snap.ManagementCredential == nil {
			t.Fatalf("[%s] ManagementCredential is nil", writerName)
		}
		if err := snap.ManagementCredential.Validate(); err != nil {
			t.Fatalf("[%s] ManagementCredential invalid: %v", writerName, err)
		}
		var mgmtBytesEqual bool
		_ = snap.ManagementCredential.UseBytes(func(b []byte) error {
			mgmtBytesEqual = bytes.Equal(b, mgmtBytes)
			return nil
		})
		if !mgmtBytesEqual {
			t.Fatalf("[%s] ManagementCredential bytes do not match expected", writerName)
		}
		if len(snap.GenericAPIKeys) != 2 {
			t.Fatalf("[%s] GenericAPIKeys count = %d, want 2", writerName, len(snap.GenericAPIKeys))
		}
		if snap.GenericAPIKeys[0].ID.String() != "key-v2-001" ||
			snap.GenericAPIKeys[0].Name.String() != "Key 1" ||
			snap.GenericAPIKeys[0].Verifier != verifier1 {
			t.Fatalf("[%s] GenericAPIKey[0] altered: %#v", writerName, snap.GenericAPIKeys[0])
		}
		if snap.GenericAPIKeys[1].ID.String() != "key-v2-002" ||
			snap.GenericAPIKeys[1].Name.String() != "Key 2" ||
			snap.GenericAPIKeys[1].Verifier != verifier2 {
			t.Fatalf("[%s] GenericAPIKey[1] altered: %#v", writerName, snap.GenericAPIKeys[1])
		}
	}

	ctx := context.Background()

	// Provider setup for lifecycle & credential lifecycle
	connector := &v2PresTestConnector{}
	mockRefresher := &v2PresMockRefresher{}
	registration := app.ProviderRegistration{
		ProviderID: provID,
		Descriptor: app.ProviderDescriptor{
			ProviderID:  provID,
			DisplayName: "Google Gemini",
			AccountKinds: []app.ProviderKindDescriptor{{
				Kind: kind,
				Capabilities: []app.ProviderCapability{
					app.ProviderCapabilityAdd,
					app.ProviderCapabilityReauthenticate,
					app.ProviderCapabilityRefresh,
				},
			}},
		},
		CredentialCodec:     testCodec,
		AccountConnector:    connector,
		CredentialRefresher: mockRefresher,
	}
	registry, err := app.NewProviderRegistry([]app.ProviderRegistration{registration})
	if err != nil {
		t.Fatal(err)
	}

	accountLifecycle, err := app.NewAccountLifecycle(spy, registry, clock)
	if err != nil {
		t.Fatal(err)
	}
	accountManagement, err := app.NewAccountManagement(spy, clock)
	if err != nil {
		t.Fatal(err)
	}
	credLifecycle, err := app.NewCredentialLifecycle(spy, registry, clock)
	if err != nil {
		t.Fatal(err)
	}
	coordinator := &statePlatformKeyCoordinator{repository: spy}

	// --- 1. Writer 1: AccountLifecycle.Add ---
	identity3, _ := accounts.ParseProviderIdentityKey("user-003")
	label3, _ := accounts.ParseDisplayLabel("Account 3")
	scope3, _ := accounts.ParseScopeKey("scope-003")
	connector.connectFunc = func() *app.AccountConnection {
		conn, _ := app.NewAccountConnection(identity3, scope3, label3, &v2PresTestCredential{value: []byte("token-3")})
		return conn
	}
	addReq, _ := app.NewAddAccountRequest(kind)
	added, err := accountLifecycle.Add(ctx, provID, addReq, &v2PresTestInteraction{})
	if err != nil {
		t.Fatalf("Add failed: %v", err)
	}
	assertV2Preserved("AccountLifecycle.Add")

	// --- 2. Writer 2: AccountLifecycle.Reauthenticate ---
	connector.connectFunc = func() *app.AccountConnection {
		conn, _ := app.NewAccountConnection(identity3, scope3, label3, &v2PresTestCredential{value: []byte("token-3-reauth")})
		return conn
	}
	if _, err := accountLifecycle.Reauthenticate(ctx, added.ID, &v2PresTestInteraction{}); err != nil {
		t.Fatalf("Reauthenticate failed: %v", err)
	}
	assertV2Preserved("AccountLifecycle.Reauthenticate")

	// --- 3. Writer 3: AccountManagement.Delete ---
	if err := accountManagement.Delete(ctx, accID2); err != nil {
		t.Fatalf("Delete failed: %v", err)
	}
	assertV2Preserved("AccountManagement.Delete")

	// --- 4. Writer 4: AccountManagement.Disable ---
	if err := accountManagement.Disable(ctx, accID1); err != nil {
		t.Fatalf("Disable failed: %v", err)
	}
	assertV2Preserved("AccountManagement.Disable")

	// --- 5. Writer 5: CredentialLifecycle token refresh replacement ---
	mockRefresher.refreshFunc = func(ctx context.Context, account accounts.Account, cred app.ProviderCredential, consumer app.AccessTokenConsumer) (*app.CredentialRefreshResult, error) {
		if err := consumer([]byte("access-token-step5")); err != nil {
			return nil, err
		}
		return app.NewReplacementCredentialRefreshWithLifetime(
			&v2PresTestCredential{value: []byte("token-3-replaced")},
			1*time.Minute,
		)
	}
	err = credLifecycle.UseAccessToken(ctx, added.ID, func(token []byte) error {
		if !bytes.Equal(token, []byte("access-token-step5")) {
			return fmt.Errorf("unexpected token bytes: %s", token)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("CredentialLifecycle replacement failed: %v", err)
	}
	assertV2Preserved("CredentialLifecycle.Replacement")

	// --- 6. Writer 6: CredentialLifecycle token refresh reauth required ---
	// Advance clock past token expiration so cached token is expired
	currentTime = currentTime.Add(10 * time.Minute)
	mockRefresher.refreshFunc = func(ctx context.Context, account accounts.Account, cred app.ProviderCredential, consumer app.AccessTokenConsumer) (*app.CredentialRefreshResult, error) {
		errReauth, _ := app.NewProviderLifecycleError(app.ProviderLifecycleReauthRequired)
		return nil, errReauth
	}
	err = credLifecycle.UseAccessToken(ctx, added.ID, func(token []byte) error {
		return nil
	})
	if err == nil {
		t.Fatal("expected reauth required error, got nil")
	}
	assertV2Preserved("CredentialLifecycle.ReauthRequired")

	// --- 7. Writer 7: statePlatformKeyCoordinator.WithGatewayKey ---
	action, err := coordinator.WithGatewayKey(
		ctx,
		hermes.PlatformID,
		func(key *app.PlatformGatewayKey) error {
			var isOld bool
			_ = key.UseBytes(func(b []byte) error {
				if bytes.Equal(b, bytes.Repeat([]byte("p"), 16)) {
					isOld = true
				}
				return nil
			})
			if isOld {
				return errors.New("old key needs rotation")
			}
			return validatePrintablePlatformKey(key)
		},
		func() (*app.PlatformGatewayKey, error) {
			return app.NewPlatformGatewayKey(bytes.Repeat([]byte("g"), 16))
		},
		func(*app.PlatformGatewayKey, app.PlatformCredentialAction) error {
			return nil
		},
	)
	if err != nil {
		t.Fatalf("WithGatewayKey failed: %v", err)
	}
	if action != app.PlatformCredentialGenerated {
		t.Fatalf("WithGatewayKey action = %v, want %v", action, app.PlatformCredentialGenerated)
	}
	assertV2Preserved("statePlatformKeyCoordinator.WithGatewayKey")

	// --- 8. Writer 8: statePlatformKeyCoordinator.RemoveGatewayKeyAfter ---
	_, err = coordinator.RemoveGatewayKeyAfter(
		ctx,
		hermes.PlatformID,
		func() error {
			return nil
		},
	)
	if err != nil {
		t.Fatalf("RemoveGatewayKeyAfter failed: %v", err)
	}
	assertV2Preserved("statePlatformKeyCoordinator.RemoveGatewayKeyAfter")

	// Verify exact count of commits observed across all 8 writers
	if len(spy.commits) != 8 {
		t.Fatalf("expected exactly 8 commits, got %d", len(spy.commits))
	}
}

func (*v2PresTestCredential) Usable() bool { return true }
