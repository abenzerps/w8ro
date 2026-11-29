package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	corecatalog "github.com/abenzerps/w8ro/internal/core/catalog"
	"github.com/abenzerps/w8ro/internal/core/models"
	corerouter "github.com/abenzerps/w8ro/internal/core/router"
	"github.com/abenzerps/w8ro/internal/gateway"
	"github.com/abenzerps/w8ro/internal/platforms"
)

type servingParityCredential struct {
	unusable bool
}

func (*servingParityCredential) String() string   { return "[REDACTED]" }
func (*servingParityCredential) GoString() string { return "[REDACTED]" }
func (*servingParityCredential) Format(state fmt.State, _ rune) {
	_, _ = io.WriteString(state, "[REDACTED]")
}
func (*servingParityCredential) MarshalJSON() ([]byte, error) {
	return nil, errors.New("sensitive_value_not_serializable")
}
func (*servingParityCredential) Dispose() {}

type servingParityStateRepository struct {
	snapshot app.StateSnapshot
	loads    atomic.Int64
	commits  atomic.Int64
}

func (repository *servingParityStateRepository) Load(
	context.Context,
) (app.StateSnapshot, error) {
	repository.loads.Add(1)
	snapshot := repository.snapshot
	hasContent := len(snapshot.Accounts) > 0 || len(snapshot.PlatformCredentials) > 0 || len(snapshot.GenericAPIKeys) > 0 || snapshot.ManagementCredential != nil
	if hasContent && snapshot.Revision == 0 {
		snapshot.Revision = 1
	}
	if snapshot.Revision > 0 && snapshot.SchemaVersion == 0 {
		snapshot.SchemaVersion = 2
	}
	mgmt := snapshot.ManagementCredential
	if snapshot.SchemaVersion == 2 && mgmt == nil {
		mgmt, _ = app.NewManagementCredential(bytes.Repeat([]byte{0x5a}, 32))
	}
	return app.StateSnapshot{
		SchemaVersion: snapshot.SchemaVersion,
		Revision:      snapshot.Revision,
		Accounts: append(
			[]app.StateAccount(nil),
			snapshot.Accounts...,
		),
		PlatformCredentials: append(
			[]app.PlatformCredential(nil),
			snapshot.PlatformCredentials...,
		),
		GenericAPIKeys: append(
			[]app.GenericAPIKey(nil),
			snapshot.GenericAPIKeys...,
		),
		ManagementCredential: mgmt,
	}, nil
}

func (repository *servingParityStateRepository) Commit(
	context.Context,
	app.CommitRequest,
) (app.CommitResult, error) {
	repository.commits.Add(1)
	return app.CommitResult{}, errors.New("unexpected state mutation")
}

type servingParityCatalogRepository struct {
	mu       sync.RWMutex
	snapshot app.CatalogSnapshot
	loads    atomic.Int64
	commits  atomic.Int64
}

func (repository *servingParityCatalogRepository) Load(
	context.Context,
) (app.CatalogSnapshot, error) {
	repository.loads.Add(1)
	repository.mu.RLock()
	defer repository.mu.RUnlock()
	return repository.snapshot, nil
}

func (repository *servingParityCatalogRepository) Commit(
	context.Context,
	app.CatalogCommitRequest,
) (app.CatalogCommitResult, error) {
	repository.commits.Add(1)
	return app.CatalogCommitResult{}, errors.New("unexpected catalog mutation")
}

func (repository *servingParityCatalogRepository) replace(
	snapshot app.CatalogSnapshot,
) {
	repository.mu.Lock()
	repository.snapshot = snapshot
	repository.mu.Unlock()
}

type hermeticServingGatewayCredentialProvider struct{ calls atomic.Int64 }

func (*hermeticServingGatewayCredentialProvider) GatewayKeySlots() int { return 1 }

func (provider *hermeticServingGatewayCredentialProvider) CurrentGatewayCredentials(
	context.Context,
) (gateway.GatewayCredentials, error) {
	provider.calls.Add(1)
	return gateway.NewGatewayCredentials([][]byte{[]byte(gatewayHarnessKey)}, nil, bytes.Repeat([]byte{0x5a}, 32))
}

type gatewayKeyRepository struct {
	load    func() app.StateSnapshot
	commits atomic.Int64
}

func (repository *gatewayKeyRepository) Load(context.Context) (app.StateSnapshot, error) {
	return repository.load(), nil
}

func (repository *gatewayKeyRepository) Commit(
	context.Context,
	app.CommitRequest,
) (app.CommitResult, error) {
	repository.commits.Add(1)
	return app.CommitResult{}, errors.New("unexpected state mutation")
}

type gatewayKeyFixture struct {
	platformID app.PlatformID
	key        []byte
	invalid    bool
}

func gatewayKeySnapshot(t *testing.T, fixtures []gatewayKeyFixture) app.StateSnapshot {
	t.Helper()
	generation, err := accounts.NewGeneration(1)
	if err != nil {
		t.Fatal(err)
	}
	mgmt, err := app.NewManagementCredential(bytes.Repeat([]byte{0x5a}, 32))
	if err != nil {
		t.Fatal(err)
	}
	snapshot := app.StateSnapshot{
		SchemaVersion:        2,
		Revision:             1,
		Accounts:             []app.StateAccount{},
		PlatformCredentials:  make([]app.PlatformCredential, len(fixtures)),
		ManagementCredential: mgmt,
	}
	for index, fixture := range fixtures {
		var key *app.PlatformGatewayKey
		if !fixture.invalid {
			key, err = app.NewPlatformGatewayKey(fixture.key)
			if err != nil {
				t.Fatal(err)
			}
		}
		snapshot.PlatformCredentials[index] = app.PlatformCredential{
			PlatformID: fixture.platformID,
			GatewayKey: key,
			Generation: generation,
		}
	}
	return snapshot
}

func TestGatewayAdapterProjectsCurrentRegisteredPlatformKeysAndFailsClosed(t *testing.T) {
	registry, err := platforms.NewRegistry("")
	if err != nil {
		t.Fatal(err)
	}
	descriptors := registry.Descriptors()
	platformIDs, err := registeredGatewayPlatformIDs()
	if err != nil || len(platformIDs) != len(descriptors) {
		t.Fatalf("registered gateway platforms = %v/%d", err, len(platformIDs))
	}
	fixtures := make([]gatewayKeyFixture, len(descriptors))
	for index, descriptor := range descriptors {
		if platformIDs[index].String() != descriptor.ID {
			t.Fatalf("platform slot %d = %q, want %q", index, platformIDs[index], descriptor.ID)
		}
		fixtures[index] = gatewayKeyFixture{
			platformID: platformIDs[index],
			key:        []byte("SENTINEL_" + descriptor.ID + "_CURRENT_GATEWAY_KEY"),
		}
	}
	repository := &gatewayKeyRepository{}
	adapter := &gatewayStateCatalogAdapter{state: repository, platformIDs: platformIDs}
	if adapter.GatewayKeySlots() != len(descriptors) {
		t.Fatalf("gateway key slots = %d, want %d", adapter.GatewayKeySlots(), len(descriptors))
	}

	t.Run("all registered current keys", func(t *testing.T) {
		repository.load = func() app.StateSnapshot { return gatewayKeySnapshot(t, fixtures) }
		creds, loadErr := adapter.CurrentGatewayCredentials(context.Background())
		defer creds.Dispose()
		if loadErr != nil || creds.Validate() != nil || creds.PlatformKeyCount() != len(fixtures) {
			t.Fatalf("CurrentGatewayCredentials() = count:%d validate:%v err:%v", creds.PlatformKeyCount(), creds.Validate(), loadErr)
		}
		for index := range fixtures {
			var got []byte
			if useErr := creds.UsePlatformKey(index, func(value []byte) error {
				got = bytes.Clone(value)
				return nil
			}); useErr != nil {
				t.Fatalf("UsePlatformKey(%d) = %v", index, useErr)
			}
			defer clear(got)
			if !reflect.DeepEqual(got, fixtures[index].key) {
				t.Fatalf("slot %d did not return its current registered key", index)
			}
		}
	})

	t.Run("absent state returns ErrCredentialsUninitialized", func(t *testing.T) {
		repository.load = func() app.StateSnapshot { return app.StateSnapshot{} }
		creds, loadErr := adapter.CurrentGatewayCredentials(context.Background())
		defer creds.Dispose()
		if !errors.Is(loadErr, gateway.ErrCredentialsUninitialized) || creds.PlatformKeyCount() != 0 {
			t.Fatalf("absent state = (%d, %v), want (0, ErrCredentialsUninitialized)", creds.PlatformKeyCount(), loadErr)
		}
	})

	t.Run("valid v1 state returns ErrCredentialsUninitialized", func(t *testing.T) {
		repository.load = func() app.StateSnapshot {
			snap := gatewayKeySnapshot(t, fixtures)
			snap.SchemaVersion = 1
			snap.ManagementCredential.Dispose()
			snap.ManagementCredential = nil
			return snap
		}
		creds, loadErr := adapter.CurrentGatewayCredentials(context.Background())
		defer creds.Dispose()
		if !errors.Is(loadErr, gateway.ErrCredentialsUninitialized) || creds.PlatformKeyCount() != 0 {
			t.Fatalf("valid v1 state = (%d, %v), want (0, ErrCredentialsUninitialized)", creds.PlatformKeyCount(), loadErr)
		}
	})

	t.Run("valid v2 state with empty platform credentials succeeds", func(t *testing.T) {
		repository.load = func() app.StateSnapshot { return gatewayKeySnapshot(t, nil) }
		creds, loadErr := adapter.CurrentGatewayCredentials(context.Background())
		defer creds.Dispose()
		if loadErr != nil || creds.Validate() != nil || creds.PlatformKeyCount() != len(descriptors) {
			t.Fatalf("empty v2 state = count:%d validate:%v err:%v", creds.PlatformKeyCount(), creds.Validate(), loadErr)
		}
		for index := range descriptors {
			if useErr := creds.UsePlatformKey(index, func(value []byte) error {
				if value != nil {
					t.Fatalf("slot %d unexpectedly populated", index)
				}
				return nil
			}); useErr != nil {
				t.Fatalf("UsePlatformKey(%d) = %v", index, useErr)
			}
		}
	})

	invalidCases := []struct {
		name      string
		adapter   *gatewayStateCatalogAdapter
		buildSnap func() app.StateSnapshot
	}{
		{
			name:    "duplicate platform v2",
			adapter: adapter,
			buildSnap: func() app.StateSnapshot {
				return gatewayKeySnapshot(t, append(append([]gatewayKeyFixture(nil), fixtures...), gatewayKeyFixture{
					platformID: fixtures[0].platformID,
					key:        []byte("SENTINEL_DUPLICATE_PLATFORM_GATEWAY_KEY"),
				}))
			},
		},
		{
			name:    "invalid credential v2",
			adapter: adapter,
			buildSnap: func() app.StateSnapshot {
				return gatewayKeySnapshot(t, []gatewayKeyFixture{{
					platformID: fixtures[0].platformID,
					invalid:    true,
				}})
			},
		},
		{
			name:    "duplicate platform v1",
			adapter: adapter,
			buildSnap: func() app.StateSnapshot {
				snap := gatewayKeySnapshot(t, append(append([]gatewayKeyFixture(nil), fixtures...), gatewayKeyFixture{
					platformID: fixtures[0].platformID,
					key:        []byte("SENTINEL_DUPLICATE_V1_PLATFORM_GATEWAY_KEY"),
				}))
				snap.SchemaVersion = 1
				snap.ManagementCredential.Dispose()
				snap.ManagementCredential = nil
				return snap
			},
		},
		{
			name:    "invalid credential v1",
			adapter: adapter,
			buildSnap: func() app.StateSnapshot {
				snap := gatewayKeySnapshot(t, []gatewayKeyFixture{{
					platformID: fixtures[0].platformID,
					invalid:    true,
				}})
				snap.SchemaVersion = 1
				snap.ManagementCredential.Dispose()
				snap.ManagementCredential = nil
				return snap
			},
		},
		{
			name:    "corrupt v2 nil management credential",
			adapter: adapter,
			buildSnap: func() app.StateSnapshot {
				snap := gatewayKeySnapshot(t, fixtures)
				snap.ManagementCredential.Dispose()
				snap.ManagementCredential = nil
				return snap
			},
		},
		{
			name:    "absent state with zero slots",
			adapter: &gatewayStateCatalogAdapter{state: repository, platformIDs: nil},
			buildSnap: func() app.StateSnapshot {
				return app.StateSnapshot{}
			},
		},
		{
			name: "absent state with oversized slots",
			adapter: func() *gatewayStateCatalogAdapter {
				oversized := make([]app.PlatformID, maxGatewayCredentialSlots+1)
				for i := range oversized {
					id, parseErr := app.ParsePlatformID(fmt.Sprintf("platform-%02d", i))
					if parseErr != nil {
						t.Fatal(parseErr)
					}
					oversized[i] = id
				}
				return &gatewayStateCatalogAdapter{state: repository, platformIDs: oversized}
			}(),
			buildSnap: func() app.StateSnapshot {
				return app.StateSnapshot{}
			},
		},
	}
	for _, test := range invalidCases {
		t.Run(test.name, func(t *testing.T) {
			repository.load = test.buildSnap
			creds, loadErr := test.adapter.CurrentGatewayCredentials(context.Background())
			defer creds.Dispose()
			if !errors.Is(loadErr, errGatewayComposition) || errors.Is(loadErr, gateway.ErrCredentialsUninitialized) {
				t.Fatalf("fail-closed result = (%d, %v), want errGatewayComposition (not ErrCredentialsUninitialized)", creds.PlatformKeyCount(), loadErr)
			}
			if creds.PlatformKeyCount() != 0 {
				t.Fatalf("fail-closed credentials retained %d platform slots", creds.PlatformKeyCount())
			}
		})
	}
	if repository.commits.Load() != 0 {
		t.Fatal("gateway key reads mutated durable state")
	}
}

type gatewayKeyModelListResolver struct{}

func (*gatewayKeyModelListResolver) ListHostModels(
	context.Context,
) (gateway.ModelListResult, error) {
	return gateway.ModelListResult{Listings: []gateway.HostModelListing{}}, nil
}

func TestGatewayAuthorizationIgnoresUnregisteredPlatformCredential(t *testing.T) {
	platformIDs, err := registeredGatewayPlatformIDs()
	if err != nil || len(platformIDs) == 0 {
		t.Fatalf("registered gateway platforms = %v/%d", err, len(platformIDs))
	}
	unknownID, err := app.ParsePlatformID("unregistered-platform")
	if err != nil {
		t.Fatal(err)
	}
	registeredKeys := make([][]byte, len(platformIDs))
	fixtures := make([]gatewayKeyFixture, 0, len(platformIDs)+1)
	for index, platformID := range platformIDs {
		registeredKeys[index] = []byte(
			"SENTINEL_" + platformID.String() + "_REGISTERED_GATEWAY_KEY",
		)
		fixtures = append(fixtures, gatewayKeyFixture{
			platformID: platformID,
			key:        registeredKeys[index],
		})
	}
	unknownKey := []byte("SENTINEL_UNREGISTERED_PLATFORM_GATEWAY_KEY")
	fixtures = append(fixtures, gatewayKeyFixture{
		platformID: unknownID,
		key:        unknownKey,
	})
	repository := &gatewayKeyRepository{
		load: func() app.StateSnapshot {
			return gatewayKeySnapshot(t, fixtures)
		},
	}
	adapter := &gatewayStateCatalogAdapter{
		state:       repository,
		platformIDs: platformIDs,
	}
	listener := newGatewayHarnessListener()
	server, err := listener.newServer(
		adapter,
		adapter,
		&hermeticServingAccountActivator{},
		adapter,
		&gatewayKeyModelListResolver{},
		&hermeticServingChatExecution{},
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := server.MarkReady(); err != nil {
		t.Fatal(err)
	}
	serveResult := make(chan error, 1)
	go func() {
		serveResult <- server.Start()
	}()
	serverStopped := false
	t.Cleanup(func() {
		if serverStopped {
			return
		}
		shutdownContext, cancel := context.WithTimeout(
			context.Background(),
			gatewayShutdownTimeout,
		)
		defer cancel()
		if err := server.Shutdown(shutdownContext); err != nil {
			t.Errorf("gateway cleanup: %v", err)
		}
	})

	address := listener.waitAddress(t)
	client := &http.Client{Timeout: gatewayShutdownTimeout}
	for index, registeredKey := range registeredKeys {
		registeredStatus, registeredBody := gatewayHarnessRequestWithStatus(
			t,
			client,
			address,
			http.MethodGet,
			"/v1/models",
			"",
			string(registeredKey),
		)
		if registeredStatus != http.StatusOK {
			t.Fatalf(
				"registered platform %q key status = %d, body = %q",
				platformIDs[index],
				registeredStatus,
				registeredBody,
			)
		}
	}
	unknownStatus, unknownBody := gatewayHarnessRequestWithStatus(
		t,
		client,
		address,
		http.MethodGet,
		"/v1/models",
		"",
		string(unknownKey),
	)
	if unknownStatus != http.StatusUnauthorized ||
		unknownBody != "{\"error\":{\"message\":\"Gateway authorization failed for this request.\",\"type\":\"authentication_error\",\"code\":\"gateway_unauthorized\"}}\n" {
		t.Fatalf(
			"unregistered platform key authorization = %d/%q",
			unknownStatus,
			unknownBody,
		)
	}
	if err := server.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := <-serveResult; err != nil {
		t.Fatal(err)
	}
	serverStopped = true
}

type hermeticServingAccountActivator struct{ calls atomic.Int64 }

func (activator *hermeticServingAccountActivator) ApplyActivation(
	accounts.Account,
) error {
	activator.calls.Add(1)
	return errors.New("unexpected activation")
}

type hermeticServingChatExecution struct{ calls atomic.Int64 }

func (execution *hermeticServingChatExecution) Execute(
	context.Context,
	app.ExecutionRequest,
	[]accounts.Account,
	corerouter.VariantAccessor,
	app.ExecutionEventConsumer,
) app.ExecutionFailure {
	execution.calls.Add(1)
	return app.NoExecutionFailure()
}

func TestGatewayServingAndModelListShareAccountEligibility(t *testing.T) {
	tests := []struct {
		name            string
		statePresent    bool
		stateMutate     func(*app.StateAccount)
		ownerMutate     func(*accounts.Account)
		snapshotGen     uint64
		freshness       models.Freshness
		wantAvailable   bool
		wantFailClosed  bool
		wantUnavailable app.ModelHostDisposition
	}{
		{
			name:         "current generation snapshot",
			statePresent: true, snapshotGen: 1,
			freshness: models.FreshnessFresh, wantAvailable: true,
		},
		{
			name:         "stale generation mismatch",
			statePresent: true,
			stateMutate: func(stateAccount *app.StateAccount) {
				stateAccount.Account.CredentialGeneration = servingParityGeneration(t, 2)
			},
			snapshotGen:   1,
			freshness:     models.FreshnessStale,
			wantAvailable: true,
		},
		{
			name:            "manual inactive",
			wantUnavailable: app.ModelHostNoAccount,
			statePresent:    true,
			stateMutate: func(stateAccount *app.StateAccount) {
				stateAccount.Account.ManualInactive = true
			},
			snapshotGen: 1, freshness: models.FreshnessFresh,
		},
		{
			name:            "reauth required",
			wantUnavailable: app.ModelHostAccountActionRequired,
			statePresent:    true,
			stateMutate: func(stateAccount *app.StateAccount) {
				stateAccount.Account.AuthenticationState = accounts.AuthenticationReauthRequired
			},
			snapshotGen: 1, freshness: models.FreshnessFresh,
		},
		{
			name:            "setup incomplete",
			wantUnavailable: app.ModelHostAccountActionRequired,
			statePresent:    true,
			stateMutate: func(stateAccount *app.StateAccount) {
				stateAccount.Account.SetupState = accounts.SetupIncomplete
				stateAccount.Account.SetupReason = accounts.SetupReasonScopeUnavailable
			},
			snapshotGen: 1, freshness: models.FreshnessFresh,
		},
		{
			name:            "unusable credential",
			wantUnavailable: app.ModelHostAccountActionRequired,
			statePresent:    true,
			stateMutate: func(stateAccount *app.StateAccount) {
				stateAccount.Credential = &servingParityCredential{unusable: true}
			},
			snapshotGen: 1, freshness: models.FreshnessFresh,
		},
		{
			name:           "structurally invalid credential",
			wantFailClosed: true,
			statePresent:   true,
			stateMutate: func(stateAccount *app.StateAccount) {
				var credential *servingParityCredential
				stateAccount.Credential = credential
			},
			snapshotGen: 1, freshness: models.FreshnessFresh,
		},
		{
			name:         "provider mismatch",
			statePresent: true,
			ownerMutate: func(owner *accounts.Account) {
				owner.ProviderID, _ = accounts.ParseProviderID("other-provider")
			},
			snapshotGen: 1, freshness: models.FreshnessFresh,
		},
		{
			name:         "account kind mismatch",
			statePresent: true,
			ownerMutate: func(owner *accounts.Account) {
				owner.Kind, _ = accounts.ParseAccountKind("other-kind")
			},
			snapshotGen: 1, freshness: models.FreshnessFresh,
		},
		{
			name:         "scope mismatch",
			statePresent: true,
			ownerMutate: func(owner *accounts.Account) {
				owner.ScopeKey, _ = accounts.ParseScopeKey("other-scope")
			},
			snapshotGen: 1, freshness: models.FreshnessFresh,
		},
		{
			name:            "removed account",
			wantUnavailable: app.ModelHostNoAccount,
			snapshotGen:     1, freshness: models.FreshnessStale,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			stateAccount := servingParityStateAccount(t)
			if test.stateMutate != nil {
				test.stateMutate(&stateAccount)
			}
			owner := servingParityStateAccount(t).Account
			if test.ownerMutate != nil {
				test.ownerMutate(&owner)
			}
			stateAccounts := []app.StateAccount(nil)
			if test.statePresent {
				stateAccounts = []app.StateAccount{stateAccount}
			}
			stateRepository := &servingParityStateRepository{
				snapshot: app.StateSnapshot{
					Revision: 1, Accounts: stateAccounts,
					PlatformCredentials: []app.PlatformCredential{},
				},
			}
			catalogRepository := &servingParityCatalogRepository{
				snapshot: servingParityCatalogSnapshot(
					t, owner, test.snapshotGen, test.freshness,
				),
			}
			if test.wantFailClosed {
				semantic := &testModelCatalogSemanticResolver{}
				readUseCase, err := app.NewModelReadUseCase(catalogRepository, stateRepository, semantic)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := readUseCase.Execute(t.Context()); !errors.Is(err, app.ErrCatalogUnavailable) {
					t.Fatalf("ModelReadUseCase.Execute() err = %v, want ErrCatalogUnavailable", err)
				}
				projection := testModelServingProjection(t, catalogRepository, stateRepository, semantic)
				if _, err := projection.Execute(t.Context()); !errors.Is(err, app.ErrCatalogUnavailable) {
					t.Fatalf("ModelServingProjectionUseCase.Execute() err = %v, want ErrCatalogUnavailable", err)
				}
				if _, err := projection.ExecuteForChat(t.Context()); !errors.Is(err, app.ErrCatalogUnavailable) {
					t.Fatalf("ModelServingProjectionUseCase.ExecuteForChat() err = %v, want ErrCatalogUnavailable", err)
				}
				adapter := &gatewayStateCatalogAdapter{models: projection}
				if _, err := adapter.ListHostModels(t.Context()); err == nil {
					t.Fatal("ListHostModels() succeeded on structurally invalid credential")
				}
				host, _ := models.ParseHostModelID("parity-host")
				if _, _, err := adapter.ResolveHostModel(t.Context(), host); !errors.Is(err, app.ErrCatalogUnavailable) {
					t.Fatalf("ResolveHostModel() err = %v, want ErrCatalogUnavailable", err)
				}
			} else {
				assertServingParity(
					t,
					stateRepository,
					catalogRepository,
					test.wantAvailable,
					test.wantUnavailable,
				)
			}
			if stateRepository.commits.Load() != 0 ||
				catalogRepository.commits.Load() != 0 {
				t.Fatalf(
					"read path mutated repositories: state=%d catalog=%d",
					stateRepository.commits.Load(),
					catalogRepository.commits.Load(),
				)
			}
		})
	}
}

func TestGatewayAndModelReadShareSemanticProvenanceEligibility(t *testing.T) {
	stateAccount := servingParityStateAccount(t)
	stateRepository := &servingParityStateRepository{snapshot: app.StateSnapshot{
		Revision:            1,
		Accounts:            []app.StateAccount{stateAccount},
		PlatformCredentials: []app.PlatformCredential{},
	}}
	base := servingParityCatalogSnapshot(
		t,
		stateAccount.Account,
		1,
		models.FreshnessFresh,
	)

	for _, test := range []struct {
		name      string
		status    app.CatalogProvenanceDocumentStatus
		revisions map[string]string
		want      bool
	}{
		{name: "exact-valid", status: app.CatalogProvenanceDocumentValid, want: true},
		{name: "missing", status: app.CatalogProvenanceDocumentMissing},
		{name: "malformed", status: app.CatalogProvenanceDocumentMalformed},
		{name: "unknown document", status: app.CatalogProvenanceDocumentUnsupported},
		{name: "forward document", status: app.CatalogProvenanceDocumentUnsupported},
		{
			name:   "current revision mismatch",
			status: app.CatalogProvenanceDocumentValid,
			revisions: map[string]string{
				"parity-provider": "model-catalog-v2",
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			candidate := base
			if test.status != app.CatalogProvenanceDocumentValid {
				provenance, err := app.NewCatalogProvenance(test.status, nil)
				if err != nil {
					t.Fatal(err)
				}
				candidate.Provenance = provenance
			}
			catalogRepository := &servingParityCatalogRepository{snapshot: candidate}
			semantic := &testModelCatalogSemanticResolver{revisions: test.revisions}
			if err := servingParityResultWithSemantic(
				stateRepository,
				catalogRepository,
				semantic,
				test.want,
				!test.want,
				app.ModelHostUnknown,
			); err != nil {
				t.Fatal(err)
			}
			if stateRepository.commits.Load() != 0 || catalogRepository.commits.Load() != 0 {
				t.Fatal("semantic serving read mutated a repository")
			}
			if !test.want && semantic.resolves.Load() == 0 {
				t.Fatal("excluded diagnostic owner skipped semantic registration resolution")
			}
		})
	}
}

func TestGatewayModelListUsesApplicationHostPresentationOrder(t *testing.T) {
	want := []string{
		"claude-opus-4-6-thinking",
		"claude-sonnet-4-6",
		"gemini-3.1-pro-low",
		"gemini-3.1-pro-high",
		"gemini-3.5-flash-low",
		"gemini-3.5-flash-medium",
		"gemini-3.5-flash-high",
		"gemini-3.6-flash-low",
		"gemini-3.6-flash-medium",
		"gemini-3.6-flash-high",
		"gemini-3.7-flash-low",
		"gemini-3.7-flash-medium",
		"gemini-3.7-flash-high",
		"gpt-oss-120b-medium",
	}
	stateAccount := servingParityStateAccount(t)
	stateRepository := &servingParityStateRepository{snapshot: app.StateSnapshot{
		Revision: 1, Accounts: []app.StateAccount{stateAccount},
		PlatformCredentials: []app.PlatformCredential{},
	}}
	catalogRepository := &servingParityCatalogRepository{snapshot: servingParityCatalogSnapshotWithHosts(
		t,
		stateAccount.Account,
		want,
	)}

	semantic := &testModelCatalogSemanticResolver{}
	readUseCase, err := app.NewModelReadUseCase(catalogRepository, stateRepository, semantic)
	if err != nil {
		t.Fatal(err)
	}
	modelResult, err := readUseCase.Execute(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if modelResult.OmittedVariants != 0 {
		t.Fatalf("unexpected model omissions: %d", modelResult.OmittedVariants)
	}
	rows := modelResult.Rows
	gotRows := make([]string, len(rows))
	for index, row := range rows {
		gotRows[index] = row.HostModelID.String()
	}

	adapter := &gatewayStateCatalogAdapter{
		state:  stateRepository,
		models: testModelServingProjection(t, catalogRepository, stateRepository, semantic),
	}
	listResult, err := adapter.ListHostModels(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	listings := listResult.Listings
	gotListings := make([]string, len(listings))
	for index, listing := range listings {
		gotListings[index] = listing.Primary.String()
	}
	if !reflect.DeepEqual(gotRows, want) ||
		!reflect.DeepEqual(gotListings, want) ||
		!reflect.DeepEqual(gotRows, gotListings) {
		t.Fatalf(
			"presentation parity = rows:%#v listings:%#v, want %#v",
			gotRows,
			gotListings,
			want,
		)
	}
}

func TestGatewayModelListContextLimitSharesServingSource(t *testing.T) {
	stateAccount := servingParityStateAccount(t)
	stateRepository := &servingParityStateRepository{snapshot: app.StateSnapshot{
		Revision: 1, Accounts: []app.StateAccount{stateAccount},
		PlatformCredentials: []app.PlatformCredential{},
	}}
	catalogRepository := &servingParityCatalogRepository{}
	projection := testModelServingProjection(t, catalogRepository, stateRepository, &testModelCatalogSemanticResolver{})
	adapter := &gatewayStateCatalogAdapter{state: stateRepository, models: projection}
	modelResolver := &productionPlatformModelResolver{models: projection}
	hosts := []string{"synthetic-large", "synthetic-absent", "synthetic-small"}
	for _, size := range []uint64{131072, 262144} {
		large, err := models.NewTokenLimit(size)
		if err != nil {
			t.Fatal(err)
		}
		small, err := models.NewTokenLimit(1)
		if err != nil {
			t.Fatal(err)
		}
		catalogRepository.replace(testCatalogSnapshotWithContextLimits(t, stateAccount.Account, hosts, map[string]models.TokenLimit{
			"synthetic-large": large,
			"synthetic-small": small,
		}))
		beforeCatalogLoads := catalogRepository.loads.Load()
		beforeStateLoads := stateRepository.loads.Load()
		result, err := adapter.ListHostModels(context.Background())
		if err != nil || len(result.Listings) != len(hosts) {
			t.Fatalf("listing = %+v/%v", result, err)
		}
		if catalogRepository.loads.Load() != beforeCatalogLoads+1 || stateRepository.loads.Load() != beforeStateLoads+1 ||
			catalogRepository.commits.Load() != 0 || stateRepository.commits.Load() != 0 {
			t.Fatal("listing did not stay a single read-only projection")
		}
		openClaw, err := modelResolver.ResolveModelSnapshot(context.Background())
		if err != nil || !openClaw.Available || len(openClaw.Models) != len(hosts) {
			t.Fatalf("OpenClaw snapshot = %+v/%v", openClaw, err)
		}
		want := map[string]models.TokenLimit{
			"synthetic-large":  large,
			"synthetic-small":  small,
			"synthetic-absent": models.AbsentTokenLimit(),
		}
		for index, listing := range result.Listings {
			if listing.ContextTokenLimit != want[listing.Primary.String()] {
				t.Fatalf("%s context limit differs from catalog variant", listing.Primary)
			}
			value, present := listing.ContextTokenLimit.Value()
			openClawValue, openClawPresent := openClaw.Models[index].ContextWindow.Value()
			if listing.Primary.String() != openClaw.Models[index].ID || value != openClawValue || present != openClawPresent {
				t.Fatalf("%s context limit differs between gateway and OpenClaw", listing.Primary)
			}
		}
	}
}

func TestGatewayModelListOutputLimitSharesServingSource(t *testing.T) {
	mustLimit := func(value uint64) models.TokenLimit {
		t.Helper()
		limit, err := models.NewTokenLimit(value)
		if err != nil {
			t.Fatal(err)
		}
		return limit
	}

	stateAccount := servingParityStateAccount(t)
	stateRepository := &servingParityStateRepository{snapshot: app.StateSnapshot{
		Revision:            1,
		Accounts:            []app.StateAccount{stateAccount},
		PlatformCredentials: []app.PlatformCredential{},
	}}
	hosts := []string{
		"synthetic-large",
		"synthetic-small",
		"synthetic-output-only",
		"synthetic-context-only",
		"synthetic-absent",
	}
	contextLimits := map[string]models.TokenLimit{
		"synthetic-large":        mustLimit(1048576),
		"synthetic-small":        mustLimit(131072),
		"synthetic-context-only": mustLimit(131072),
	}
	outputLimits := map[string]models.TokenLimit{
		"synthetic-large":       mustLimit(262144),
		"synthetic-small":       mustLimit(4096),
		"synthetic-output-only": mustLimit(1),
	}
	catalogRepository := &servingParityCatalogRepository{
		snapshot: testCatalogSnapshotWithTokenLimits(
			t,
			stateAccount.Account,
			hosts,
			contextLimits,
			outputLimits,
		),
	}
	semantic := &testModelCatalogSemanticResolver{}
	projection := testModelServingProjection(t, catalogRepository, stateRepository, semantic)
	adapter := &gatewayStateCatalogAdapter{state: stateRepository, models: projection}
	readUseCase, err := app.NewModelReadUseCase(catalogRepository, stateRepository, semantic)
	if err != nil {
		t.Fatal(err)
	}

	projected, err := projection.Execute(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	variants := projected.Variants()
	if len(variants) != len(hosts) {
		t.Fatalf("variant count = %d, want %d", len(variants), len(hosts))
	}

	beforeCatalogLoads := catalogRepository.loads.Load()
	beforeStateLoads := stateRepository.loads.Load()
	listResult, err := adapter.ListHostModels(t.Context())
	if err != nil || len(listResult.Listings) != len(variants) {
		t.Fatalf("ListHostModels() = %+v/%v", listResult, err)
	}
	if catalogRepository.loads.Load() != beforeCatalogLoads+1 ||
		stateRepository.loads.Load() != beforeStateLoads+1 ||
		catalogRepository.commits.Load() != 0 ||
		stateRepository.commits.Load() != 0 {
		t.Fatal("ListHostModels did not stay a single read-only projection")
	}

	client, baseURL := startAccountErrorGateway(t, adapter, &hermeticServingChatExecution{})
	address := strings.TrimPrefix(baseURL, "http://")
	status, rawBody := gatewayHarnessRequestWithStatus(
		t,
		client,
		address,
		http.MethodGet,
		"/v1/models",
		"",
		gatewayHarnessKey,
	)
	if status != http.StatusOK {
		t.Fatalf("GET /v1/models status = %d, body = %q", status, rawBody)
	}
	var modelsEnvelope struct {
		Data []map[string]json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal([]byte(rawBody), &modelsEnvelope); err != nil {
		t.Fatal(err)
	}
	if len(modelsEnvelope.Data) != len(variants) {
		t.Fatalf("/v1/models entry count = %d, want %d", len(modelsEnvelope.Data), len(variants))
	}

	var cliJSONOut, cliJSONErr bytes.Buffer
	if code := runModelsCommand([]string{"list", "--json"}, &cliJSONOut, &cliJSONErr, &modelsCLIFakeComposer{service: readUseCase}); code != 0 || cliJSONErr.Len() != 0 {
		t.Fatalf("models list --json = %d/%q", code, cliJSONErr.String())
	}
	var cliList modelsListJSON
	if err := json.Unmarshal(cliJSONOut.Bytes(), &cliList); err != nil {
		t.Fatal(err)
	}
	if len(cliList.Models) != len(variants) {
		t.Fatalf("models list --json count = %d, want %d", len(cliList.Models), len(variants))
	}

	var cliTextOut, cliTextErr bytes.Buffer
	if code := runModelsCommand([]string{"list"}, &cliTextOut, &cliTextErr, &modelsCLIFakeComposer{service: readUseCase}); code != 0 || cliTextErr.Len() != 0 {
		t.Fatalf("models list text = %d/%q", code, cliTextErr.String())
	}
	textLines := strings.Split(strings.TrimSuffix(cliTextOut.String(), "\n"), "\n")
	if len(textLines) != len(variants) {
		t.Fatalf("models list text line count = %d, want %d", len(textLines), len(variants))
	}

	wantContextLimits := map[string]models.TokenLimit{
		"synthetic-large":        contextLimits["synthetic-large"],
		"synthetic-small":        contextLimits["synthetic-small"],
		"synthetic-output-only":  models.AbsentTokenLimit(),
		"synthetic-context-only": contextLimits["synthetic-context-only"],
		"synthetic-absent":       models.AbsentTokenLimit(),
	}
	wantOutputLimits := map[string]models.TokenLimit{
		"synthetic-large":        outputLimits["synthetic-large"],
		"synthetic-small":        outputLimits["synthetic-small"],
		"synthetic-output-only":  outputLimits["synthetic-output-only"],
		"synthetic-context-only": models.AbsentTokenLimit(),
		"synthetic-absent":       models.AbsentTokenLimit(),
	}
	seenHosts := make(map[string]struct{}, len(hosts))
	for index, candidate := range variants {
		variant := candidate.Variant()
		hostID := variant.HostModelID().String()
		wantContextLimit, knownContextHost := wantContextLimits[hostID]
		wantOutputLimit, knownOutputHost := wantOutputLimits[hostID]
		if !knownContextHost || !knownOutputHost {
			t.Fatalf("unexpected host %q in serving projection", hostID)
		}
		if _, duplicate := seenHosts[hostID]; duplicate {
			t.Fatalf("duplicate host %q in serving projection", hostID)
		}
		seenHosts[hostID] = struct{}{}
		if variant.ContextTokenLimit() != wantContextLimit {
			t.Fatalf("%s merged variant context limit = %v, want %v", hostID, variant.ContextTokenLimit(), wantContextLimit)
		}
		if variant.OutputTokenLimit() != wantOutputLimit {
			t.Fatalf("%s merged variant output limit = %v, want %v", hostID, variant.OutputTokenLimit(), wantOutputLimit)
		}
		wantContext, wantContextPresent := wantContextLimit.Value()
		wantOutput, wantOutputPresent := wantOutputLimit.Value()

		listing := listResult.Listings[index]
		if listing.Primary != variant.HostModelID() ||
			listing.ContextTokenLimit != wantContextLimit ||
			listing.OutputTokenLimit != wantOutputLimit {
			t.Fatalf("%s gateway listing differs from catalog input: got=%+v wantContext=%v wantOutput=%v",
				hostID, listing, wantContextLimit, wantOutputLimit)
		}

		entry := modelsEnvelope.Data[index]
		var entryID string
		if err := json.Unmarshal(entry["id"], &entryID); err != nil || entryID != hostID {
			t.Fatalf("/v1/models[%d].id = %q/%v, want %q", index, entryID, err, hostID)
		}
		if rawContext, present := entry["context_length"]; present != wantContextPresent {
			t.Fatalf("%s /v1/models context_length present = %t, want %t", hostID, present, wantContextPresent)
		} else if present {
			var gotContext uint64
			if err := json.Unmarshal(rawContext, &gotContext); err != nil || gotContext != wantContext {
				t.Fatalf("%s /v1/models context_length = %d/%v, want %d", hostID, gotContext, err, wantContext)
			}
		}

		rawTopProvider, hasTopProvider := entry["top_provider"]
		wantTopProvider := wantContextPresent || wantOutputPresent
		if hasTopProvider != wantTopProvider {
			t.Fatalf("%s /v1/models top_provider present = %t, want %t (raw=%s)", hostID, hasTopProvider, wantTopProvider, rawTopProvider)
		}
		if hasTopProvider {
			var topProvider map[string]json.RawMessage
			if err := json.Unmarshal(rawTopProvider, &topProvider); err != nil {
				t.Fatalf("%s /v1/models top_provider decode: %v", hostID, err)
			}
			expectedInnerCount := 0
			if rawTPContext, present := topProvider["context_length"]; present != wantContextPresent {
				t.Fatalf("%s top_provider.context_length present = %t, want %t", hostID, present, wantContextPresent)
			} else if present {
				var gotContext uint64
				if err := json.Unmarshal(rawTPContext, &gotContext); err != nil || gotContext != wantContext {
					t.Fatalf("%s top_provider.context_length = %d/%v, want %d", hostID, gotContext, err, wantContext)
				}
				expectedInnerCount++
			}
			if rawTPOutput, present := topProvider["max_completion_tokens"]; present != wantOutputPresent {
				t.Fatalf("%s top_provider.max_completion_tokens present = %t, want %t", hostID, present, wantOutputPresent)
			} else if present {
				var gotOutput uint64
				if err := json.Unmarshal(rawTPOutput, &gotOutput); err != nil || gotOutput != wantOutput {
					t.Fatalf("%s top_provider.max_completion_tokens = %d/%v, want %d", hostID, gotOutput, err, wantOutput)
				}
				expectedInnerCount++
			}
			if len(topProvider) != expectedInnerCount {
				t.Fatalf("%s top_provider field count = %d, want %d (raw=%s)", hostID, len(topProvider), expectedInnerCount, rawTopProvider)
			}
		}

		cliRow := cliList.Models[index]
		if cliRow.HostModelID != hostID {
			t.Fatalf("models list --json[%d].host_model_id = %q, want %q", index, cliRow.HostModelID, hostID)
		}
		if (cliRow.OutputTokenLimit != nil) != wantOutputPresent ||
			(wantOutputPresent && *cliRow.OutputTokenLimit != wantOutput) {
			t.Fatalf("%s models list --json output_token_limit = %v, want %t/%d",
				hostID, cliRow.OutputTokenLimit, wantOutputPresent, wantOutput)
		}
		if (cliRow.ContextTokenLimit != nil) != wantContextPresent ||
			(wantContextPresent && *cliRow.ContextTokenLimit != wantContext) {
			t.Fatalf("%s models list --json context_token_limit = %v, want %t/%d",
				hostID, cliRow.ContextTokenLimit, wantContextPresent, wantContext)
		}

		textLine := textLines[index]
		if !strings.Contains(textLine, " "+hostID+" ") {
			t.Fatalf("models list text[%d] = %q does not contain %q", index, textLine, hostID)
		}
		wantTextOutput := " output_token_limit=" + strconv.FormatUint(wantOutput, 10) + " "
		if wantOutputPresent && !strings.Contains(textLine, wantTextOutput) {
			t.Fatalf("%s models list text %q missing %q", hostID, textLine, wantTextOutput)
		}
		if !wantOutputPresent && strings.Contains(textLine, " output_token_limit=") {
			t.Fatalf("%s models list text %q unexpectedly includes output_token_limit", hostID, textLine)
		}
	}
	if len(seenHosts) != len(hosts) {
		t.Fatalf("verified hosts = %d, want %d", len(seenHosts), len(hosts))
	}
}

func TestGatewayCatalogConflictsServeSurvivingVariants(t *testing.T) {
	for _, test := range []struct {
		name             string
		secondFetchedAt  string
		wantHosts        []string
		wantOmittedCount uint64
		wantResolved     bool
	}{
		{
			name:            "unique newer authority",
			secondFetchedAt: "2026-08-04T01:00:00Z",
			wantHosts: []string{
				"healthy-host",
				"mapped-new-host",
			},
			wantResolved: true,
		},
		{
			name:             "equal timestamp omits only conflict",
			secondFetchedAt:  "2026-08-04T00:00:00Z",
			wantHosts:        []string{"healthy-host"},
			wantOmittedCount: 1,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			firstAccount := servingParityStateAccount(t)
			firstAccount.Account.ID, _ = accounts.ParseAccountID("parity-account-a")
			secondAccount := servingParityStateAccount(t)
			secondAccount.Account.ID, _ = accounts.ParseAccountID("parity-account-b")
			stateRepository := &servingParityStateRepository{snapshot: app.StateSnapshot{
				Revision:            1,
				Accounts:            []app.StateAccount{firstAccount, secondAccount},
				PlatformCredentials: []app.PlatformCredential{},
			}}
			catalogRepository := &servingParityCatalogRepository{snapshot: gatewayConflictCatalogSnapshot(
				t,
				firstAccount.Account,
				secondAccount.Account,
				test.secondFetchedAt,
			)}

			semantic := &testModelCatalogSemanticResolver{}
			readUseCase, err := app.NewModelReadUseCase(catalogRepository, stateRepository, semantic)
			if err != nil {
				t.Fatal(err)
			}
			modelResult, err := readUseCase.Execute(context.Background())
			if err != nil || modelResult.OmittedVariants != test.wantOmittedCount ||
				modelResult.ModelCatalogIdentityConflicts != 0 {
				t.Fatalf("model read result = %#v, %v", modelResult, err)
			}
			modelHosts := make([]string, len(modelResult.Rows))
			for index, row := range modelResult.Rows {
				modelHosts[index] = row.HostModelID.String()
			}

			adapter := &gatewayStateCatalogAdapter{
				state:  stateRepository,
				models: testModelServingProjection(t, catalogRepository, stateRepository, semantic),
			}
			listResult, err := adapter.ListHostModels(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if listResult.ModelCatalogIdentityConflict {
				t.Fatalf("provider-local omission became identity conflict: %#v", listResult)
			}
			listings := listResult.Listings
			gatewayHosts := make([]string, len(listings))
			for index, listing := range listings {
				gatewayHosts[index] = listing.Primary.String()
			}
			if !reflect.DeepEqual(modelHosts, test.wantHosts) ||
				!reflect.DeepEqual(gatewayHosts, test.wantHosts) {
				t.Fatalf(
					"surviving hosts = model:%#v gateway:%#v, want %#v",
					modelHosts,
					gatewayHosts,
					test.wantHosts,
				)
			}
			mappedHost, parseErr := models.ParseHostModelID("mapped-new-host")
			if parseErr != nil {
				t.Fatal(parseErr)
			}
			resolution, disposition, resolveErr := adapter.ResolveHostModel(
				context.Background(),
				mappedHost,
			)
			wantDisposition := app.ModelHostUnknown
			if test.wantResolved {
				wantDisposition = app.ModelHostServing
			}
			if resolveErr != nil || disposition != wantDisposition {
				t.Fatalf("newer-authority resolution = %#v/%v/%v", resolution, disposition, resolveErr)
			}
			if test.wantResolved {
				assertGatewayConflictExecutionFacts(
					t,
					resolution,
					firstAccount.Account.ID,
					secondAccount.Account.ID,
				)
			}
			if stateRepository.commits.Load() != 0 ||
				catalogRepository.commits.Load() != 0 {
				t.Fatal("gateway conflict read mutated durable state")
			}
		})
	}
}

func TestGatewayServingAndModelListRemainAvailableDuringCatalogRefresh(t *testing.T) {
	stateAccount := servingParityStateAccount(t)
	stateAccount.Account.CredentialGeneration = servingParityGeneration(t, 2)
	stateRepository := &servingParityStateRepository{snapshot: app.StateSnapshot{
		Revision: 1, Accounts: []app.StateAccount{stateAccount},
		PlatformCredentials: []app.PlatformCredential{},
	}}
	current := servingParityCatalogSnapshot(
		t,
		stateAccount.Account,
		2,
		models.FreshnessFresh,
	)
	stale := servingParityCatalogSnapshot(
		t,
		stateAccount.Account,
		1,
		models.FreshnessStale,
	)
	catalogRepository := &servingParityCatalogRepository{snapshot: stale}

	const iterations = 100
	failures := make(chan string, 4)
	var workers sync.WaitGroup
	workers.Add(5)
	go func() {
		defer workers.Done()
		for index := 0; index < iterations; index++ {
			if index%2 == 0 {
				catalogRepository.replace(current)
			} else {
				catalogRepository.replace(stale)
			}
		}
	}()
	for range 4 {
		go func() {
			defer workers.Done()
			for range iterations {
				if err := servingParityAvailable(
					stateRepository,
					catalogRepository,
				); err != nil {
					failures <- err.Error()
					return
				}
			}
		}()
	}
	workers.Wait()
	close(failures)
	for failure := range failures {
		t.Error(failure)
	}
	if stateRepository.loads.Load() == 0 || catalogRepository.loads.Load() == 0 ||
		stateRepository.commits.Load() != 0 || catalogRepository.commits.Load() != 0 {
		t.Fatalf(
			"concurrent read calls: state-load=%d catalog-load=%d state-commit=%d catalog-commit=%d",
			stateRepository.loads.Load(),
			catalogRepository.loads.Load(),
			stateRepository.commits.Load(),
			catalogRepository.commits.Load(),
		)
	}
}

func assertServingParity(
	t *testing.T,
	stateRepository *servingParityStateRepository,
	catalogRepository *servingParityCatalogRepository,
	wantAvailable bool,
	wantUnavailable app.ModelHostDisposition,
) {
	t.Helper()
	err := servingParityResultWithSemantic(stateRepository, catalogRepository, &testModelCatalogSemanticResolver{}, wantAvailable, false, wantUnavailable)
	if err != nil {
		t.Fatal(err)
	}
}

func servingParityAvailable(
	stateRepository *servingParityStateRepository,
	catalogRepository *servingParityCatalogRepository,
) error {
	return servingParityResult(stateRepository, catalogRepository, true)
}

func servingParityResult(
	stateRepository *servingParityStateRepository,
	catalogRepository *servingParityCatalogRepository,
	wantAvailable bool,
) error {
	return servingParityResultWithSemantic(
		stateRepository,
		catalogRepository,
		&testModelCatalogSemanticResolver{},
		wantAvailable,
		false,
		app.ModelHostUnknown,
	)
}

func servingParityResultWithSemantic(
	stateRepository *servingParityStateRepository,
	catalogRepository *servingParityCatalogRepository,
	semantic *testModelCatalogSemanticResolver,
	wantAvailable bool,
	wantRefresh bool,
	wantUnavailable app.ModelHostDisposition,
) error {
	readUseCase, err := app.NewModelReadUseCase(catalogRepository, stateRepository, semantic)
	if err != nil {
		return err
	}
	modelProjection, err := app.NewModelServingProjectionUseCase(
		catalogRepository,
		stateRepository,
		semantic,
	)
	if err != nil {
		return err
	}
	modelResult, err := readUseCase.Execute(context.Background())
	if err != nil {
		return err
	}
	if modelResult.OmittedVariants != 0 {
		return fmt.Errorf("model omissions = %d, want 0", modelResult.OmittedVariants)
	}
	if modelResult.ModelCatalogIdentityConflicts != 0 {
		return fmt.Errorf(
			"model identity conflicts = %d, want 0",
			modelResult.ModelCatalogIdentityConflicts,
		)
	}
	if modelResult.ModelCatalogRefreshRequired != wantRefresh {
		return fmt.Errorf(
			"model catalog refresh required = %v, want %v",
			modelResult.ModelCatalogRefreshRequired,
			wantRefresh,
		)
	}
	wantCount := 0
	if wantAvailable {
		wantCount = 1
	}
	if len(modelResult.Rows) != wantCount {
		return fmt.Errorf("model rows = %d, want %d", len(modelResult.Rows), wantCount)
	}

	adapter := &gatewayStateCatalogAdapter{
		state:  stateRepository,
		models: modelProjection,
	}
	listResult, err := adapter.ListHostModels(context.Background())
	if err != nil {
		return err
	}
	listings := listResult.Listings
	if listResult.ModelCatalogRefreshRequired != wantRefresh {
		return fmt.Errorf(
			"gateway refresh required = %v, want %v",
			listResult.ModelCatalogRefreshRequired,
			wantRefresh,
		)
	}
	if listResult.ModelCatalogIdentityConflict {
		return fmt.Errorf("gateway identity conflict = true, want false")
	}
	if len(listings) != wantCount {
		return fmt.Errorf("gateway listings = %d, want %d", len(listings), wantCount)
	}
	host, _ := models.ParseHostModelID("parity-host")
	resolution, disposition, err := adapter.ResolveHostModel(context.Background(), host)
	if err != nil {
		return err
	}
	wantDisposition := wantUnavailable
	if wantAvailable {
		wantDisposition = app.ModelHostServing
	} else if wantRefresh {
		wantDisposition = app.ModelHostRefreshRequired
	}
	if disposition != wantDisposition {
		return fmt.Errorf("gateway resolution disposition = %v, want %v", disposition, wantDisposition)
	}
	if !wantAvailable && len(resolution.AvailableAccounts) != 0 {
		return fmt.Errorf("non-serving account became executable")
	}
	if wantAvailable && len(resolution.AvailableAccounts) != 1 {
		return fmt.Errorf(
			"gateway available accounts = %d, want 1",
			len(resolution.AvailableAccounts),
		)
	}
	return nil
}

func servingParityStateAccount(t *testing.T) app.StateAccount {
	t.Helper()
	accountID, _ := accounts.ParseAccountID("parity-account")
	providerID, _ := accounts.ParseProviderID("parity-provider")
	kind, _ := accounts.ParseAccountKind("personal")
	scope, _ := accounts.ParseScopeKey("personal")
	label, _ := accounts.ParseDisplayLabel("Parity account")
	timestamp, _ := accounts.ParseTimestamp("2026-08-04T00:00:00Z")
	return app.StateAccount{
		Account: accounts.Account{
			ID: accountID, ProviderID: providerID, Kind: kind, ScopeKey: scope,
			DisplayLabel: label, AuthenticationState: accounts.AuthenticationReady,
			SetupState:           accounts.SetupReady,
			CredentialGeneration: servingParityGeneration(t, 1),
			CreatedAt:            timestamp, UpdatedAt: timestamp,
		},
		Credential: &servingParityCredential{},
	}
}

func TestGatewayChatResolutionPreservesAccountImageCapabilities(t *testing.T) {
	const provider = "parity-provider"
	text := modelsCLIVariant(t, "parity-host", "parity-model", "parity-upstream", "parity-family", "",
		[]models.Capability{models.CapabilityText}, 0, 0, models.FreshnessFresh)
	image := modelsCLIVariant(t, "parity-host", "parity-model", "parity-upstream", "parity-family", "",
		[]models.Capability{models.CapabilityText, models.CapabilityImageInput}, 0, 0, models.FreshnessFresh)
	host := text.HostModelID()

	for _, tt := range []struct {
		name             string
		secondaryVariant models.ServingVariant
		inactive, reauth bool
		wantUnavailable  app.ModelHostDisposition
	}{
		{name: "mixed ready accounts", secondaryVariant: image},
		{name: "only image account is inactive", secondaryVariant: image, inactive: true, wantUnavailable: app.ModelHostNoAccount},
		{name: "only image account needs action", secondaryVariant: image, reauth: true, wantUnavailable: app.ModelHostAccountActionRequired},
		{name: "known model is text only", secondaryVariant: text, inactive: true, wantUnavailable: app.ModelHostImageInputUnsupported},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ready := globalServingStateAccount(t, provider, "text-account")
			secondary := globalServingStateAccount(t, provider, "secondary-account")
			secondary.Account.ManualInactive = tt.inactive
			if tt.reauth {
				secondary.Account.AuthenticationState = accounts.AuthenticationReauthRequired
			}
			state := &servingParityStateRepository{snapshot: modelsCLIStateSnapshot(ready, secondary)}
			catalog := &servingParityCatalogRepository{snapshot: modelsCLICatalogSnapshot(t,
				modelsCLISnapshot(t, provider, ready.Account.ID.String(), models.FreshnessFresh, []models.ServingVariant{text}),
				modelsCLISnapshot(t, provider, secondary.Account.ID.String(), models.FreshnessFresh, []models.ServingVariant{tt.secondaryVariant}),
			)}
			adapter := &gatewayStateCatalogAdapter{
				state: state, models: testModelServingProjection(t, catalog, state, &testModelCatalogSemanticResolver{}),
			}

			resolution, disposition, err := adapter.ResolveHostModel(t.Context(), host)
			if err != nil || disposition != app.ModelHostServing {
				t.Fatalf("host resolution = %v, %v", disposition, err)
			}
			if resolution.UnavailableImageDisposition != tt.wantUnavailable {
				t.Fatalf("image disposition = %v, want %v", resolution.UnavailableImageDisposition, tt.wantUnavailable)
			}
			if resolution.Variants == nil || resolution.Variants.HostModelID() != host {
				t.Fatal("resolution lost its variant accessor")
			}

			want := map[accounts.AccountID]bool{ready.Account.ID: false}
			if tt.inactive || tt.reauth {
				if resolution.Variants.Variants(secondary.Account.ID).Len() != 0 {
					t.Fatal("unavailable account supplied an executable variant")
				}
			} else {
				want[secondary.Account.ID] = true
				if !resolution.Identity.Variant().HasCapability(models.CapabilityImageInput) {
					t.Fatal("mixed catalog fixture did not merge image capability")
				}
			}
			for _, account := range resolution.AvailableAccounts {
				hasImage, expected := want[account.ID]
				if !expected {
					t.Fatalf("unexpected executable account %v", account.ID)
				}
				variants := resolution.Variants.Variants(account.ID).Values()
				if len(variants) != 1 || variants[0].HasCapability(models.CapabilityImageInput) != hasImage {
					t.Fatalf("account %v did not keep its image capability", account.ID)
				}
				delete(want, account.ID)
			}
			if len(want) != 0 {
				t.Fatal("resolution omitted an executable account")
			}
		})
	}
}

func globalServingStateAccount(
	t *testing.T,
	providerValue string,
	accountValue string,
) app.StateAccount {
	t.Helper()
	stateAccount := servingParityStateAccount(t)
	providerID, err := accounts.ParseProviderID(providerValue)
	if err != nil {
		t.Fatal(err)
	}
	accountID, err := accounts.ParseAccountID(accountValue)
	if err != nil {
		t.Fatal(err)
	}
	stateAccount.Account.ProviderID = providerID
	stateAccount.Account.ID = accountID
	return stateAccount
}

func servingParityCatalogSnapshot(
	t *testing.T,
	ownerAccount accounts.Account,
	generationValue uint64,
	freshness models.Freshness,
) app.CatalogSnapshot {
	t.Helper()
	owner, err := corecatalog.NewOwner(
		ownerAccount.ProviderID,
		ownerAccount.ID,
		ownerAccount.Kind,
		ownerAccount.ScopeKey,
	)
	if err != nil {
		t.Fatal(err)
	}
	host, _ := models.ParseHostModelID("parity-host")
	providerModel, _ := models.ParseProviderModelID("parity-provider-model")
	upstream, _ := models.ParseUpstreamExecutionModelID("parity-upstream-model")
	family, _ := models.ParseFamilyID("parity-family")
	variant, err := models.NewServingVariant(models.ServingVariantInput{
		HostModelID: host, ProviderModelID: providerModel,
		UpstreamExecutionModelID: upstream, FamilyID: family,
		Capabilities:      []models.Capability{models.CapabilityText},
		ContextTokenLimit: models.AbsentTokenLimit(),
		OutputTokenLimit:  models.AbsentTokenLimit(),
		Freshness:         freshness,
	})
	if err != nil {
		t.Fatal(err)
	}
	variants, err := models.NewServingVariants([]models.ServingVariant{variant})
	if err != nil {
		t.Fatal(err)
	}
	timestamp, _ := accounts.ParseTimestamp("2026-08-04T00:00:00Z")
	snapshot, err := corecatalog.NewSnapshot(
		owner,
		servingParityGeneration(t, generationValue),
		timestamp,
		freshness,
		variants,
	)
	if err != nil {
		t.Fatal(err)
	}
	catalog := corecatalog.NewCatalog()
	if err := catalog.Put(snapshot); err != nil {
		t.Fatal(err)
	}
	return testCatalogSnapshot(t, catalog)
}

func servingParityCatalogSnapshotWithHosts(
	t *testing.T,
	ownerAccount accounts.Account,
	hostValues []string,
) app.CatalogSnapshot {
	t.Helper()
	owner, err := corecatalog.NewOwner(
		ownerAccount.ProviderID,
		ownerAccount.ID,
		ownerAccount.Kind,
		ownerAccount.ScopeKey,
	)
	if err != nil {
		t.Fatal(err)
	}
	family, err := models.ParseFamilyID("presentation-family")
	if err != nil {
		t.Fatal(err)
	}
	variantsInput := make([]models.ServingVariant, 0, len(hostValues))
	for index := len(hostValues) - 1; index >= 0; index-- {
		host, parseErr := models.ParseHostModelID(hostValues[index])
		if parseErr != nil {
			t.Fatal(parseErr)
		}
		providerModel, parseErr := models.ParseProviderModelID(hostValues[index])
		if parseErr != nil {
			t.Fatal(parseErr)
		}
		upstream, parseErr := models.ParseUpstreamExecutionModelID(hostValues[index])
		if parseErr != nil {
			t.Fatal(parseErr)
		}
		variant, variantErr := models.NewServingVariant(models.ServingVariantInput{
			HostModelID: host, ProviderModelID: providerModel,
			UpstreamExecutionModelID: upstream, FamilyID: family,
			Capabilities:      []models.Capability{models.CapabilityText},
			ContextTokenLimit: models.AbsentTokenLimit(),
			OutputTokenLimit:  models.AbsentTokenLimit(),
			Freshness:         models.FreshnessFresh,
		})
		if variantErr != nil {
			t.Fatal(variantErr)
		}
		variantsInput = append(variantsInput, variant)
	}
	variants, err := models.NewServingVariants(variantsInput)
	if err != nil {
		t.Fatal(err)
	}
	timestamp, _ := accounts.ParseTimestamp("2026-08-04T00:00:00Z")
	snapshot, err := corecatalog.NewSnapshot(
		owner,
		ownerAccount.CredentialGeneration,
		timestamp,
		models.FreshnessFresh,
		variants,
	)
	if err != nil {
		t.Fatal(err)
	}
	catalog := corecatalog.NewCatalog()
	if err := catalog.Put(snapshot); err != nil {
		t.Fatal(err)
	}
	return testCatalogSnapshot(t, catalog)
}

func gatewayConflictCatalogSnapshot(
	t *testing.T,
	firstAccount accounts.Account,
	secondAccount accounts.Account,
	secondFetchedAt string,
) app.CatalogSnapshot {
	t.Helper()
	conflictOld := gatewayConflictVariantWithExecution(
		t,
		"mapped-old-host",
		"shared-model",
		"shared-old-upstream",
		"shared-old-family",
	)
	conflictNew := gatewayConflictVariantWithExecution(
		t,
		"mapped-new-host",
		"shared-model",
		"shared-new-upstream",
		"shared-new-family",
	)
	healthy := gatewayConflictVariant(t, "healthy-host", "healthy-model")
	first := gatewayConflictSnapshot(
		t,
		firstAccount,
		"2026-08-04T00:00:00Z",
		[]models.ServingVariant{conflictOld, healthy},
	)
	second := gatewayConflictSnapshot(
		t,
		secondAccount,
		secondFetchedAt,
		[]models.ServingVariant{conflictNew},
	)
	catalog := corecatalog.NewCatalog()
	if err := catalog.Put(first); err != nil {
		t.Fatal(err)
	}
	if err := catalog.Put(second); err != nil {
		t.Fatal(err)
	}
	return testCatalogSnapshot(t, catalog)
}

func gatewayConflictSnapshot(
	t *testing.T,
	account accounts.Account,
	fetchedAt string,
	variantsInput []models.ServingVariant,
) corecatalog.Snapshot {
	t.Helper()
	owner, err := corecatalog.NewOwner(
		account.ProviderID,
		account.ID,
		account.Kind,
		account.ScopeKey,
	)
	if err != nil {
		t.Fatal(err)
	}
	variants, err := models.NewServingVariants(variantsInput)
	if err != nil {
		t.Fatal(err)
	}
	timestamp, err := accounts.ParseTimestamp(fetchedAt)
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := corecatalog.NewSnapshot(
		owner,
		account.CredentialGeneration,
		timestamp,
		models.FreshnessFresh,
		variants,
	)
	if err != nil {
		t.Fatal(err)
	}
	return snapshot
}

func gatewayConflictVariant(
	t *testing.T,
	hostValue string,
	providerModelValue string,
) models.ServingVariant {
	t.Helper()
	return gatewayConflictVariantWithExecution(
		t,
		hostValue,
		providerModelValue,
		providerModelValue+"-upstream",
		providerModelValue+"-family",
	)
}

func gatewayConflictVariantWithExecution(
	t *testing.T,
	hostValue string,
	providerModelValue string,
	upstreamValue string,
	familyValue string,
) models.ServingVariant {
	t.Helper()
	host, err := models.ParseHostModelID(hostValue)
	if err != nil {
		t.Fatal(err)
	}
	providerModel, err := models.ParseProviderModelID(providerModelValue)
	if err != nil {
		t.Fatal(err)
	}
	upstream, err := models.ParseUpstreamExecutionModelID(upstreamValue)
	if err != nil {
		t.Fatal(err)
	}
	family, err := models.ParseFamilyID(familyValue)
	if err != nil {
		t.Fatal(err)
	}
	variant, err := models.NewServingVariant(models.ServingVariantInput{
		HostModelID:              host,
		ProviderModelID:          providerModel,
		UpstreamExecutionModelID: upstream,
		FamilyID:                 family,
		Capabilities:             []models.Capability{models.CapabilityText},
		ContextTokenLimit:        models.AbsentTokenLimit(),
		OutputTokenLimit:         models.AbsentTokenLimit(),
		Freshness:                models.FreshnessFresh,
	})
	if err != nil {
		t.Fatal(err)
	}
	return variant
}

func assertGatewayConflictExecutionFacts(
	t *testing.T,
	resolution gateway.HostModelResolution,
	oldAccountID accounts.AccountID,
	newAccountID accounts.AccountID,
) {
	t.Helper()
	identity := resolution.Identity.Variant()
	if identity.HostModelID().String() != "mapped-new-host" ||
		identity.ProviderModelID().String() != "shared-model" ||
		identity.UpstreamExecutionModelID().String() != "shared-new-upstream" ||
		identity.FamilyID().String() != "shared-new-family" {
		t.Fatalf("newer-authority identity = %#v", identity)
	}
	if len(resolution.AvailableAccounts) != 2 {
		t.Fatalf("newer-authority accounts = %d, want 2", len(resolution.AvailableAccounts))
	}
	for _, test := range []struct {
		accountID    accounts.AccountID
		wantUpstream string
	}{
		{accountID: oldAccountID, wantUpstream: "shared-old-upstream"},
		{accountID: newAccountID, wantUpstream: "shared-new-upstream"},
	} {
		values := resolution.Variants.Variants(test.accountID).Values()
		if len(values) != 1 {
			t.Fatalf("account %q execution variants = %d, want 1", test.accountID.String(), len(values))
		}
		variant := values[0]
		if variant.HostModelID().String() != "mapped-new-host" ||
			variant.ProviderModelID().String() != "shared-model" ||
			variant.UpstreamExecutionModelID().String() != test.wantUpstream ||
			variant.FamilyID().String() != "shared-new-family" {
			t.Fatalf("account %q execution variant = %#v", test.accountID.String(), variant)
		}
	}
}

func servingParityGeneration(t *testing.T, value uint64) accounts.Generation {
	t.Helper()
	generation, err := accounts.NewGeneration(value)
	if err != nil {
		t.Fatal(err)
	}
	return generation
}

func (c *servingParityCredential) Usable() bool { return c != nil && !c.unusable }
