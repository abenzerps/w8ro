package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/config"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	corecatalog "github.com/abenzerps/w8ro/internal/core/catalog"
	"github.com/abenzerps/w8ro/internal/core/models"
	"github.com/abenzerps/w8ro/internal/localfs"
	"github.com/abenzerps/w8ro/internal/quota"
)

type clientPresentationTestCredential struct {
	disposed atomic.Bool
}

func (*clientPresentationTestCredential) String() string   { return "[REDACTED]" }
func (*clientPresentationTestCredential) GoString() string { return "[REDACTED]" }
func (*clientPresentationTestCredential) Format(state fmt.State, _ rune) {
	_, _ = state.Write([]byte("[REDACTED]"))
}
func (*clientPresentationTestCredential) MarshalJSON() ([]byte, error) {
	return nil, errors.New("sensitive_value_not_serializable")
}
func (credential *clientPresentationTestCredential) Dispose() {
	credential.disposed.Store(true)
}

func TestGatewayClientPresentationImmediateHourlyAndPersonalOnly(t *testing.T) {
	ticks := make(chan struct{}, 2)
	waits := make(chan time.Duration, 3)
	var updateCalls atomic.Int32
	var active atomic.Int32
	var maxActive atomic.Int32
	var refreshMu sync.Mutex
	var refreshed []string
	var loadedCredentials []*clientPresentationTestCredential

	lifecycle := &gatewayClientPresentationLifecycle{
		providers: []gatewayProviderPresentationState{{
			descriptor: clientPresentationTargetDescriptor(t),
			update: func(context.Context) (uint64, bool) {
				current := active.Add(1)
				defer active.Add(-1)
				for {
					maximum := maxActive.Load()
					if current <= maximum || maxActive.CompareAndSwap(maximum, current) {
						break
					}
				}
				if updateCalls.Add(1) == 1 {
					return 7, true
				}
				return 0, false
			},
		}},
		now:         func() time.Time { return time.Unix(1770000000, 0) },
		logger:      newServiceLogger(nil),
		loadCatalog: func(context.Context) (app.CatalogSnapshot, error) { return app.CatalogSnapshot{}, nil },
		loadQuota: func(context.Context) (app.QuotaSnapshot, error) {
			return app.QuotaSnapshot{Owners: []app.QuotaOwnerEnvelope{}}, nil
		},
		refreshQuota: func(context.Context, accounts.AccountID) error { return nil },
		loadState: func(context.Context) (app.StateSnapshot, error) {
			snapshot, credentials := clientPresentationStateSnapshot(t,
				clientPresentationAccountSpec{id: "account-z", provider: "google-gemini", kind: "personal"},
				clientPresentationAccountSpec{id: "account-a", provider: "google-gemini", kind: "personal"},
				clientPresentationAccountSpec{id: "account-disabled", provider: "google-gemini", kind: "personal", disabled: true},
				clientPresentationAccountSpec{id: "account-other", provider: "google-gemini", kind: "other-kind"},
				clientPresentationAccountSpec{id: "account-other", provider: "other-provider", kind: "personal"},
			)
			loadedCredentials = append(loadedCredentials, credentials...)
			return snapshot, nil
		},
		refreshCatalog: func(_ context.Context, accountID accounts.AccountID) error {
			refreshMu.Lock()
			defer refreshMu.Unlock()
			refreshed = append(refreshed, accountID.String())
			return nil
		},
		wait: func(ctx context.Context, interval time.Duration, _ <-chan struct{}, _ func(context.Context)) bool {
			waits <- interval
			select {
			case <-ctx.Done():
				return false
			case <-ticks:
				return true
			}
		},
	}
	ctx, cancel := context.WithCancel(context.Background())
	if !lifecycle.start(ctx) {
		t.Fatal("lifecycle did not start")
	}
	if interval := receiveClientPresentationWait(t, waits); interval != time.Hour {
		t.Fatalf("first interval = %s", interval)
	}
	refreshMu.Lock()
	if len(refreshed) != 2 || refreshed[0] != "account-a" || refreshed[1] != "account-z" {
		t.Fatalf("immediate refresh targets = %v", refreshed)
	}
	refreshMu.Unlock()
	for _, credential := range loadedCredentials {
		if !credential.disposed.Load() {
			t.Fatal("state credential not disposed after immediate cycle")
		}
	}

	ticks <- struct{}{}
	if interval := receiveClientPresentationWait(t, waits); interval != time.Hour {
		t.Fatalf("second interval = %s", interval)
	}
	refreshMu.Lock()
	if len(refreshed) != 2 {
		t.Fatalf("reconciled revision refreshed again = %v", refreshed)
	}
	refreshMu.Unlock()
	if updateCalls.Load() != 2 || maxActive.Load() != 1 {
		t.Fatalf("update calls/max overlap = %d/%d", updateCalls.Load(), maxActive.Load())
	}

	cancel()
	lifecycle.stop()
	lifecycle.stop()
	if updateCalls.Load() != 2 {
		t.Fatalf("shutdown triggered extra update = %d", updateCalls.Load())
	}
}

func TestGatewayClientPresentationPendingRevisionRetriesOnlyNextHour(t *testing.T) {
	ticks := make(chan struct{}, 3)
	waits := make(chan time.Duration, 4)
	var refreshMu sync.Mutex
	var refreshed []string
	var attempt atomic.Int32
	var loadCalls atomic.Int32
	var loadedCredentials []*clientPresentationTestCredential
	lifecycle := &gatewayClientPresentationLifecycle{
		providers: []gatewayProviderPresentationState{{
			descriptor:      clientPresentationTargetDescriptor(t),
			pendingRevision: 11,
			update: func(context.Context) (uint64, bool) {
				return 0, false
			},
		}},
		now:         func() time.Time { return time.Unix(1770000000, 0) },
		logger:      newServiceLogger(nil),
		loadCatalog: func(context.Context) (app.CatalogSnapshot, error) { return app.CatalogSnapshot{}, nil },
		loadQuota: func(context.Context) (app.QuotaSnapshot, error) {
			return app.QuotaSnapshot{Owners: []app.QuotaOwnerEnvelope{}}, nil
		},
		refreshQuota: func(context.Context, accounts.AccountID) error { return nil },
		loadState: func(context.Context) (app.StateSnapshot, error) {
			loadCalls.Add(1)
			snapshot, credentials := clientPresentationStateSnapshot(t,
				clientPresentationAccountSpec{id: "account-a", provider: "google-gemini", kind: "personal"},
				clientPresentationAccountSpec{id: "account-b", provider: "google-gemini", kind: "personal"},
			)
			loadedCredentials = append(loadedCredentials, credentials...)
			return snapshot, nil
		},
		refreshCatalog: func(_ context.Context, accountID accounts.AccountID) error {
			refreshMu.Lock()
			refreshed = append(refreshed, accountID.String())
			refreshMu.Unlock()
			if accountID.String() == "account-b" && attempt.Add(1) == 1 {
				return errors.New("SENTINEL_PRIVATE_REFRESH_FAILURE")
			}
			return nil
		},
		wait: func(ctx context.Context, interval time.Duration, _ <-chan struct{}, _ func(context.Context)) bool {
			waits <- interval
			select {
			case <-ctx.Done():
				return false
			case <-ticks:
				return true
			}
		},
	}
	ctx, cancel := context.WithCancel(context.Background())
	if !lifecycle.start(ctx) {
		t.Fatal("lifecycle did not start")
	}
	receiveClientPresentationWait(t, waits)
	refreshMu.Lock()
	if got := append([]string(nil), refreshed...); len(got) != 2 ||
		got[0] != "account-a" || got[1] != "account-b" {
		refreshMu.Unlock()
		t.Fatalf("first attempt = %v", got)
	}
	refreshMu.Unlock()
	for _, credential := range loadedCredentials {
		if !credential.disposed.Load() {
			t.Fatal("state credential not disposed after failed refresh")
		}
	}

	// No failure-driven retry occurs before an explicit hourly tick.
	if loadCalls.Load() != 1 {
		t.Fatalf("interval-external retry load calls = %d", loadCalls.Load())
	}
	ticks <- struct{}{}
	receiveClientPresentationWait(t, waits)
	refreshMu.Lock()
	if got := append([]string(nil), refreshed...); len(got) != 3 ||
		got[2] != "account-b" {
		refreshMu.Unlock()
		t.Fatalf("hourly retry = %v", got)
	}
	refreshMu.Unlock()

	// Successful reconciliation suppresses the same revision thereafter.
	ticks <- struct{}{}
	receiveClientPresentationWait(t, waits)
	if loadCalls.Load() != 3 {
		t.Fatalf("successful revision retried = %d", loadCalls.Load())
	}
	for _, credential := range loadedCredentials {
		if !credential.disposed.Load() {
			t.Fatal("state credential not disposed after retry")
		}
	}
	cancel()
	lifecycle.stop()
}

func TestGatewayClientPresentationNoEligibleTargetClosesPendingRevision(t *testing.T) {
	var loads atomic.Int32
	var refreshes atomic.Int32
	lifecycle := &gatewayClientPresentationLifecycle{
		providers: []gatewayProviderPresentationState{{
			descriptor:      clientPresentationTargetDescriptor(t),
			pendingRevision: 13,
			update: func(context.Context) (uint64, bool) {
				return 0, false
			},
		}},
		now:         func() time.Time { return time.Unix(1770000000, 0) },
		logger:      newServiceLogger(nil),
		loadCatalog: func(context.Context) (app.CatalogSnapshot, error) { return app.CatalogSnapshot{}, nil },
		loadQuota: func(context.Context) (app.QuotaSnapshot, error) {
			return app.QuotaSnapshot{Owners: []app.QuotaOwnerEnvelope{}}, nil
		},
		refreshQuota: func(context.Context, accounts.AccountID) error { return nil },
		loadState: func(context.Context) (app.StateSnapshot, error) {
			loads.Add(1)
			snapshot, _ := clientPresentationStateSnapshot(t,
				clientPresentationAccountSpec{id: "account-disabled", provider: "google-gemini", kind: "personal", disabled: true},
				clientPresentationAccountSpec{id: "account-other", provider: "google-gemini", kind: "other-kind"},
			)
			return snapshot, nil
		},
		refreshCatalog: func(context.Context, accounts.AccountID) error {
			refreshes.Add(1)
			return nil
		},
		wait: func(context.Context, time.Duration, <-chan struct{}, func(context.Context)) bool { return false },
	}
	lifecycle.cycle(context.Background())
	lifecycle.cycle(context.Background())
	if loads.Load() != 2 || refreshes.Load() != 0 || lifecycle.providers[0].pendingRevision != 0 ||
		lifecycle.providers[0].reconciledRevision != 13 {
		t.Fatalf(
			"no-target reconciliation loads/refreshes/pending/reconciled = %d/%d/%d/%d",
			loads.Load(),
			refreshes.Load(),
			lifecycle.providers[0].pendingRevision,
			lifecycle.providers[0].reconciledRevision,
		)
	}
}

func TestGatewayClientPresentationCancellationJoinsBlockedCycle(t *testing.T) {
	entered := make(chan struct{})
	exited := make(chan struct{})
	lifecycle := &gatewayClientPresentationLifecycle{
		providers: []gatewayProviderPresentationState{{
			descriptor: clientPresentationTargetDescriptor(t),
			update: func(ctx context.Context) (uint64, bool) {
				close(entered)
				<-ctx.Done()
				close(exited)
				return 0, false
			},
		}},
		now:         func() time.Time { return time.Unix(1770000000, 0) },
		logger:      newServiceLogger(nil),
		loadCatalog: func(context.Context) (app.CatalogSnapshot, error) { return app.CatalogSnapshot{}, nil },
		loadQuota: func(context.Context) (app.QuotaSnapshot, error) {
			return app.QuotaSnapshot{Owners: []app.QuotaOwnerEnvelope{}}, nil
		},
		refreshQuota: func(context.Context, accounts.AccountID) error { return nil },
		loadState: func(context.Context) (app.StateSnapshot, error) {
			t.Fatal("canceled update reached state load")
			return app.StateSnapshot{}, nil
		},
		refreshCatalog: func(context.Context, accounts.AccountID) error {
			t.Fatal("canceled update reached catalog refresh")
			return nil
		},
		wait: func(ctx context.Context, interval time.Duration, _ <-chan struct{}, _ func(context.Context)) bool {
			if ctx.Err() == nil || interval != time.Hour {
				t.Error("post-cancel wait did not observe canceled hourly context")
			}
			return false
		},
	}
	ctx, cancel := context.WithCancel(context.Background())
	if !lifecycle.start(ctx) {
		t.Fatal("lifecycle did not start")
	}
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("immediate cycle did not start")
	}
	cancel()
	lifecycle.stop()
	select {
	case <-exited:
	default:
		t.Fatal("stop returned before blocked cycle joined")
	}
	if lifecycle.start(context.Background()) {
		t.Fatal("stopped lifecycle restarted")
	}
}

func TestGatewayClientPresentationStopContextBoundsStuckWorker(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	lifecycle := &gatewayClientPresentationLifecycle{
		providers: []gatewayProviderPresentationState{{
			descriptor: clientPresentationTargetDescriptor(t),
			update: func(context.Context) (uint64, bool) {
				close(entered)
				<-release
				return 0, false
			},
		}},
		now:            func() time.Time { return time.Date(2026, 7, 27, 10, 0, 0, 0, time.UTC) },
		logger:         newServiceLogger(nil),
		loadState:      func(context.Context) (app.StateSnapshot, error) { return app.StateSnapshot{}, nil },
		loadCatalog:    func(context.Context) (app.CatalogSnapshot, error) { return app.CatalogSnapshot{}, nil },
		loadQuota:      func(context.Context) (app.QuotaSnapshot, error) { return app.QuotaSnapshot{}, nil },
		refreshCatalog: func(context.Context, accounts.AccountID) error { return nil },
		refreshQuota:   func(context.Context, accounts.AccountID) error { return nil },
		wait:           func(context.Context, time.Duration, <-chan struct{}, func(context.Context)) bool { return false },
	}
	if !lifecycle.start(context.Background()) {
		t.Fatal("lifecycle did not start")
	}
	select {
	case <-entered:
	case <-time.After(time.Second):
		close(release)
		t.Fatal("worker did not start")
	}

	shortCtx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := lifecycle.stopContext(shortCtx); !errors.Is(err, context.DeadlineExceeded) {
		close(release)
		t.Fatalf("stopContext on stuck worker = %v, want context.DeadlineExceeded", err)
	}

	close(release)
	if err := lifecycle.stopContext(context.Background()); err != nil {
		t.Fatalf("stopContext after unblock = %v, want nil", err)
	}
	canceledCtx, cancelDone := context.WithCancel(context.Background())
	cancelDone()
	if err := lifecycle.stopContext(canceledCtx); err != nil {
		t.Fatalf("stopContext after completion with canceled ctx = %v, want nil", err)
	}
}

type clientPresentationAccountSpec struct {
	id       string
	provider string
	kind     string
	disabled bool
}

func clientPresentationStateSnapshot(
	t *testing.T,
	specs ...clientPresentationAccountSpec,
) (app.StateSnapshot, []*clientPresentationTestCredential) {
	t.Helper()
	stateAccounts := make([]app.StateAccount, 0, len(specs))
	credentials := make([]*clientPresentationTestCredential, 0, len(specs))
	for _, spec := range specs {
		accountID, err := accounts.ParseAccountID(spec.id)
		if err != nil {
			t.Fatal(err)
		}
		providerID, err := accounts.ParseProviderID(spec.provider)
		if err != nil {
			t.Fatal(err)
		}
		kind, err := accounts.ParseAccountKind(spec.kind)
		if err != nil {
			t.Fatal(err)
		}
		scope, _ := accounts.ParseScopeKey(spec.kind)
		label, _ := accounts.ParseDisplayLabel("Client presentation test")
		generation, _ := accounts.NewGeneration(1)
		timestamp, _ := accounts.ParseTimestamp("2026-08-17T00:00:00Z")
		credential := &clientPresentationTestCredential{}
		credentials = append(credentials, credential)
		stateAccounts = append(stateAccounts, app.StateAccount{
			Account: accounts.Account{
				ID: accountID, ProviderID: providerID, Kind: kind, ScopeKey: scope,
				DisplayLabel: label, ManualInactive: spec.disabled,
				AuthenticationState:  accounts.AuthenticationReady,
				SetupState:           accounts.SetupReady,
				CredentialGeneration: generation,
				CreatedAt:            timestamp, UpdatedAt: timestamp,
			},
			Credential: credential,
		})
	}
	return app.StateSnapshot{
		SchemaVersion:       1,
		Revision:            1,
		Accounts:            stateAccounts,
		PlatformCredentials: []app.PlatformCredential{},
	}, credentials
}

func receiveClientPresentationWait(
	t *testing.T,
	waits <-chan time.Duration,
) time.Duration {
	t.Helper()
	select {
	case interval := <-waits:
		return interval
	case <-time.After(time.Second):
		t.Fatal("lifecycle did not reach interval wait")
		return 0
	}
}

func seedProductionClientPresentationLKG(t *testing.T, home string) ([]byte, string) {
	t.Helper()
	document := []byte("SENTINEL_INVALID_CLIENT_PRESENTATION\n")
	root := filepath.Join(home, config.StateDirName)
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(root, 0o700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(root, config.ClientPresentationV3FileName)
	if err := os.WriteFile(target, document, 0o600); err != nil {
		t.Fatal(err)
	}
	return document, target
}

func clientPresentationTargetDescriptor(t *testing.T) app.ProviderDescriptor {
	t.Helper()
	provider, _ := accounts.ParseProviderID("google-gemini")
	kind, _ := accounts.ParseAccountKind("personal")
	return app.ProviderDescriptor{ProviderID: provider, DisplayName: "Google Gemini", AccountKinds: []app.ProviderKindDescriptor{
		{Kind: kind, Capabilities: []app.ProviderCapability{app.ProviderCapabilityModelDiscovery, app.ProviderCapabilityQuota}},
	}}
}

func TestGatewayPresentationQuotaFallbackSkipsRefreshAndClosesRevision(t *testing.T) {
	home := gatewayHarnessHome(t)
	root := filepath.Join(home, config.StateDirName)
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	quotaPath := filepath.Join(root, config.QuotaFileName)
	if err := os.WriteFile(quotaPath, []byte("SENTINEL_UNREADABLE_QUOTA{{{"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(quotaPath, 0200); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(quotaPath, 0600) })
	name, _ := localfs.NewEntryName(config.QuotaFileName)
	lock, _ := localfs.NewEntryName(config.MutationLockFileName)
	entry, err := localfs.NewScopedEntry(root, name, lock)
	if err != nil {
		t.Fatal(err)
	}
	serving := quota.NewServingRepository(quota.NewRepository(entry, nil))
	catalogCalls, quotaCalls := 0, 0
	lifecycle := &gatewayClientPresentationLifecycle{
		providers: []gatewayProviderPresentationState{{
			descriptor:      clientPresentationTargetDescriptor(t),
			update:          func(context.Context) (uint64, bool) { return 0, false },
			pendingRevision: 17,
		}},
		now:         func() time.Time { return time.Unix(1770000000, 0) },
		loadCatalog: func(context.Context) (app.CatalogSnapshot, error) { return app.CatalogSnapshot{}, nil },
		loadQuota:   serving.Load, quotaFallbackActive: serving.FallbackActive,
		loadState: func(context.Context) (app.StateSnapshot, error) {
			snapshot, _ := clientPresentationStateSnapshot(t, clientPresentationAccountSpec{id: "account-a", provider: "google-gemini", kind: "personal"}, clientPresentationAccountSpec{id: "account-b", provider: "google-gemini", kind: "personal"})
			return snapshot, nil
		},
		refreshCatalog: func(context.Context, accounts.AccountID) error { catalogCalls++; return nil },
		refreshQuota: func(context.Context, accounts.AccountID) error {
			quotaCalls++
			return errors.New("unexpected_upstream_quota")
		},
	}
	for tick := 0; tick < 8; tick++ {
		lifecycle.cycle(t.Context())
	}
	if quotaCalls != 0 || catalogCalls != 2 || lifecycle.providers[0].pendingRevision != 0 || lifecycle.providers[0].reconciledRevision != 17 {
		t.Fatalf("quota=%d catalog=%d pending=%d reconciled=%d", quotaCalls, catalogCalls, lifecycle.providers[0].pendingRevision, lifecycle.providers[0].reconciledRevision)
	}
	counts := serving.ExecutionObservations().Counts
	if len(counts) != 1 || counts[0].Count != 1 {
		t.Fatal("fallback ticks inflated unavailable counter")
	}
}

func (*clientPresentationTestCredential) Usable() bool { return true }

func TestGatewayClientPresentationMultiProviderIsolationAndNilSource(t *testing.T) {
	t.Parallel()
	providerA, _ := accounts.ParseProviderID("provider-a")
	providerB, _ := accounts.ParseProviderID("provider-b")
	personalKind, _ := accounts.ParseAccountKind("personal")
	workspaceKind, _ := accounts.ParseAccountKind("workspace")
	revA, _ := app.ParseModelCatalogSemanticRevision("rev-a-v2")
	revB, _ := app.ParseModelCatalogSemanticRevision("rev-b-v1")
	now := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)

	sharedID, _ := accounts.ParseAccountID("shared-account")
	onlyBID, _ := accounts.ParseAccountID("account-b-only")
	personalScope, _ := accounts.ParseScopeKey("personal")
	workspaceScope, _ := accounts.ParseScopeKey("workspace")
	gen, _ := accounts.NewGeneration(1)

	freshTS, _ := accounts.ParseTimestamp(now.Format(time.RFC3339Nano))
	staleTS, _ := accounts.ParseTimestamp(now.Add(-2 * time.Hour).Format(time.RFC3339Nano))

	cat := corecatalog.NewCatalog()
	variants, _ := models.NewServingVariants(nil)
	ownerA, _ := corecatalog.NewOwner(providerA, sharedID, personalKind, personalScope)
	ownerB, _ := corecatalog.NewOwner(providerB, sharedID, workspaceKind, workspaceScope)
	snapA, _ := corecatalog.NewSnapshot(ownerA, gen, freshTS, models.FreshnessFresh, variants)
	snapB, _ := corecatalog.NewSnapshot(ownerB, gen, staleTS, models.FreshnessFresh, variants)
	if err := cat.Put(snapA); err != nil {
		t.Fatal(err)
	}
	if err := cat.Put(snapB); err != nil {
		t.Fatal(err)
	}
	digest, err := app.ParseCatalogSnapshotDigest("sha256:" + strings.Repeat("0", 64))
	if err != nil {
		t.Fatal(err)
	}
	provenanceA, err := app.NewCatalogProvenanceBinding(ownerA, revA, gen, freshTS, digest)
	if err != nil {
		t.Fatal(err)
	}
	provenanceB, err := app.NewCatalogProvenanceBinding(ownerB, revB, gen, staleTS, digest)
	if err != nil {
		t.Fatal(err)
	}
	provenanceDoc, err := app.NewCatalogProvenance(
		app.CatalogProvenanceDocumentValid,
		[]app.CatalogProvenanceBinding{provenanceA, provenanceB},
	)
	if err != nil {
		t.Fatal(err)
	}
	catalogSnap := app.CatalogSnapshot{Revision: 1, Catalog: cat, Provenance: provenanceDoc}
	quotaSnap := app.QuotaSnapshot{
		Revision: 1,
		Owners: []app.QuotaOwnerEnvelope{
			{ProviderID: providerA, AccountID: sharedID, CredentialGeneration: gen, CapturedAt: freshTS, Freshness: models.FreshnessFresh, Buckets: []app.QuotaBucketRow{}},
			{ProviderID: providerB, AccountID: sharedID, CredentialGeneration: gen, CapturedAt: staleTS, Freshness: models.FreshnessFresh, Buckets: []app.QuotaBucketRow{}},
		},
	}

	var catalogCalls []string
	var quotaCalls []string
	var updateACalls int
	lifecycle := &gatewayClientPresentationLifecycle{
		providers: []gatewayProviderPresentationState{
			{
				descriptor: app.ProviderDescriptor{
					ProviderID:  providerA,
					DisplayName: "Provider A",
					AccountKinds: []app.ProviderKindDescriptor{{
						Kind:         personalKind,
						Capabilities: []app.ProviderCapability{app.ProviderCapabilityModelDiscovery, app.ProviderCapabilityQuota},
					}},
				},
				semanticRevision: revA,
				update: func(context.Context) (uint64, bool) {
					updateACalls++
					if updateACalls == 1 {
						return 9, true
					}
					return 0, false
				},
			},
			{
				descriptor: app.ProviderDescriptor{
					ProviderID:  providerB,
					DisplayName: "Provider B",
					AccountKinds: []app.ProviderKindDescriptor{{
						Kind:         workspaceKind,
						Capabilities: []app.ProviderCapability{app.ProviderCapabilityModelDiscovery, app.ProviderCapabilityQuota},
					}},
				},
				semanticRevision: revB,
				update:           nil, // Provider B has ClientPresentation == nil.
			},
		},
		now:         func() time.Time { return now },
		logger:      newServiceLogger(nil),
		loadCatalog: func(context.Context) (app.CatalogSnapshot, error) { return catalogSnap, nil },
		loadQuota:   func(context.Context) (app.QuotaSnapshot, error) { return quotaSnap, nil },
		loadState: func(context.Context) (app.StateSnapshot, error) {
			snapshot, _ := clientPresentationStateSnapshot(t,
				clientPresentationAccountSpec{id: sharedID.String(), provider: providerA.String(), kind: personalKind.String()},
				clientPresentationAccountSpec{id: sharedID.String(), provider: providerB.String(), kind: workspaceKind.String()},
				clientPresentationAccountSpec{id: onlyBID.String(), provider: providerB.String(), kind: workspaceKind.String()},
			)
			return snapshot, nil
		},
		refreshCatalog: func(_ context.Context, id accounts.AccountID) error {
			catalogCalls = append(catalogCalls, id.String())
			return nil
		},
		refreshQuota: func(_ context.Context, id accounts.AccountID) error {
			quotaCalls = append(quotaCalls, id.String())
			return nil
		},
		wait: func(context.Context, time.Duration, <-chan struct{}, func(context.Context)) bool { return false },
	}

	// Cycle 1: provider-a reconciles pendingRevision 9 for shared-account;
	// provider-b (nil update) reconciles stale shared-account without being masked
	// by provider-a's fresh shared-account snapshot, and skips fresh/missing onlyBID.
	lifecycle.cycle(t.Context())
	if lifecycle.providers[0].pendingRevision != 0 || lifecycle.providers[0].reconciledRevision != 9 {
		t.Fatalf("provider-a revision state = pending:%d reconciled:%d", lifecycle.providers[0].pendingRevision, lifecycle.providers[0].reconciledRevision)
	}
	if lifecycle.providers[1].pendingRevision != 0 || lifecycle.providers[1].reconciledRevision != 0 {
		t.Fatalf("provider-b revision state = pending:%d reconciled:%d", lifecycle.providers[1].pendingRevision, lifecycle.providers[1].reconciledRevision)
	}
	if len(catalogCalls) != 2 || catalogCalls[0] != sharedID.String() || catalogCalls[1] != sharedID.String() {
		t.Fatalf("catalogCalls = %v, want [shared-account shared-account]", catalogCalls)
	}
	if len(quotaCalls) != 2 || quotaCalls[0] != sharedID.String() || quotaCalls[1] != sharedID.String() {
		t.Fatalf("quotaCalls = %v, want [shared-account shared-account]", quotaCalls)
	}

	// Compatibility rejection on provider-a must abort only provider-a and still reconcile provider-b.
	catalogCalls, quotaCalls = nil, nil
	lifecycle.providers[0].pendingRevision = 12
	lifecycle.providers[1].pendingRevision = 5
	firstShared := true
	lifecycle.refreshCatalog = func(_ context.Context, id accounts.AccountID) error {
		catalogCalls = append(catalogCalls, id.String())
		if id == sharedID && firstShared {
			firstShared = false
			return mustLifecycleError(t, app.ProviderLifecycleCompatibilityUpdateRequired)
		}
		return nil
	}
	lifecycle.cycle(t.Context())
	if lifecycle.providers[0].pendingRevision != 12 || lifecycle.providers[0].reconciledRevision != 9 {
		t.Fatalf("rejected provider-a promoted: pending=%d reconciled=%d", lifecycle.providers[0].pendingRevision, lifecycle.providers[0].reconciledRevision)
	}
	if lifecycle.providers[1].pendingRevision != 0 || lifecycle.providers[1].reconciledRevision != 5 {
		t.Fatalf("provider-b blocked by provider-a rejection: pending=%d reconciled=%d", lifecycle.providers[1].pendingRevision, lifecycle.providers[1].reconciledRevision)
	}
}

func TestGatewayCompatibilityRecheckPerProviderRoutingAndConcurrency(t *testing.T) {
	t.Parallel()
	providerA, _ := accounts.ParseProviderID("provider-a")
	providerB, _ := accounts.ParseProviderID("provider-b")
	personalKind, _ := accounts.ParseAccountKind("personal")

	var clock atomic.Int64
	clock.Store(time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC).UnixNano())
	recheck := &gatewayCompatibilityRecheck{
		now:  func() time.Time { return time.Unix(0, clock.Load()) },
		wake: make(chan struct{}, 1),
	}

	var callsA, callsB, syncCalls atomic.Int32
	inUpdateA := make(chan struct{})
	releaseUpdateA := make(chan struct{})

	lifecycle := &gatewayClientPresentationLifecycle{
		providers: []gatewayProviderPresentationState{
			{
				descriptor: app.ProviderDescriptor{
					ProviderID:   providerA,
					DisplayName:  "Provider A",
					AccountKinds: []app.ProviderKindDescriptor{{Kind: personalKind}},
				},
				update: func(context.Context) (uint64, bool) {
					if callsA.Add(1) == 1 {
						close(inUpdateA)
						<-releaseUpdateA
						return 10, true
					}
					return 0, false
				},
			},
			{
				descriptor: app.ProviderDescriptor{
					ProviderID:   providerB,
					DisplayName:  "Provider B",
					AccountKinds: []app.ProviderKindDescriptor{{Kind: personalKind}},
				},
				update: func(context.Context) (uint64, bool) {
					callsB.Add(1)
					return 20, true
				},
			},
		},
		now:      func() time.Time { return time.Unix(0, clock.Load()) },
		logger:   newServiceLogger(nil),
		recheck:  recheck,
		rechecks: recheck.wake,
		loadState: func(context.Context) (app.StateSnapshot, error) {
			return app.StateSnapshot{SchemaVersion: 1, Revision: 1}, nil
		},
		loadCatalog:    func(context.Context) (app.CatalogSnapshot, error) { return app.CatalogSnapshot{}, nil },
		loadQuota:      func(context.Context) (app.QuotaSnapshot, error) { return app.QuotaSnapshot{}, nil },
		refreshCatalog: func(context.Context, accounts.AccountID) error { return nil },
		refreshQuota:   func(context.Context, accounts.AccountID) error { return nil },
		syncModelLists: func(context.Context) { syncCalls.Add(1) },
	}

	// Notify only provider-a; while provider-a's Update is running, notify provider-b
	// concurrently and verify provider-b's wake is preserved without loss.
	recheck.notifyProvider(providerA)
	<-recheck.wake
	doneA := make(chan struct{})
	go func() {
		defer close(doneA)
		lifecycle.recheckCompatibility(t.Context())
	}()
	<-inUpdateA
	// Duplicate notification for provider-a within the hour is suppressed, while
	// provider-b's independent hourly latch admits a fresh wake.
	recheck.notifyProvider(providerA)
	recheck.notifyProvider(providerB)
	close(releaseUpdateA)
	<-doneA

	if callsA.Load() != 1 || callsB.Load() != 0 {
		t.Fatalf("targeted recheck for provider-a called A=%d B=%d, want 1/0", callsA.Load(), callsB.Load())
	}
	select {
	case <-recheck.wake:
	default:
		t.Fatal("concurrent notifyProvider(provider-b) wake was lost")
	}
	lifecycle.recheckCompatibility(t.Context())
	if callsA.Load() != 1 || callsB.Load() != 1 || syncCalls.Load() != 2 {
		t.Fatalf("second targeted recheck called A=%d B=%d sync=%d, want 1/1/2", callsA.Load(), callsB.Load(), syncCalls.Load())
	}
	if lifecycle.providers[0].reconciledRevision != 10 || lifecycle.providers[1].reconciledRevision != 20 {
		t.Fatalf("reconciled revisions = A:%d B:%d, want 10/20", lifecycle.providers[0].reconciledRevision, lifecycle.providers[1].reconciledRevision)
	}

	// Zero-provider lifecycle starts, runs syncModelLists, and stops cleanly.
	zeroSync := make(chan struct{}, 1)
	zeroLifecycle := &gatewayClientPresentationLifecycle{
		now:    func() time.Time { return time.Unix(0, clock.Load()) },
		logger: newServiceLogger(nil),
		loadState: func(context.Context) (app.StateSnapshot, error) {
			return app.StateSnapshot{SchemaVersion: 1, Revision: 1}, nil
		},
		loadCatalog:    func(context.Context) (app.CatalogSnapshot, error) { return app.CatalogSnapshot{}, nil },
		loadQuota:      func(context.Context) (app.QuotaSnapshot, error) { return app.QuotaSnapshot{}, nil },
		refreshCatalog: func(context.Context, accounts.AccountID) error { return nil },
		refreshQuota:   func(context.Context, accounts.AccountID) error { return nil },
		syncModelLists: func(context.Context) {
			select {
			case zeroSync <- struct{}{}:
			default:
			}
		},
		wait: func(context.Context, time.Duration, <-chan struct{}, func(context.Context)) bool { return false },
	}
	if !zeroLifecycle.start(t.Context()) {
		t.Fatal("zero-provider lifecycle did not start")
	}
	select {
	case <-zeroSync:
	case <-time.After(time.Second):
		t.Fatal("zero-provider lifecycle did not invoke syncModelLists")
	}
	zeroLifecycle.stop()
}

func TestGatewayCompatibilityRecheckCoalescedWakeIsNoOp(t *testing.T) {
	t.Parallel()
	providerA, _ := accounts.ParseProviderID("provider-a")
	providerB, _ := accounts.ParseProviderID("provider-b")
	personalKind, _ := accounts.ParseAccountKind("personal")
	now := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)

	recheck := &gatewayCompatibilityRecheck{
		now:  func() time.Time { return now },
		wake: make(chan struct{}, 1),
	}
	var callsA, callsB atomic.Int32
	lifecycle := &gatewayClientPresentationLifecycle{
		providers: []gatewayProviderPresentationState{
			{
				descriptor: app.ProviderDescriptor{
					ProviderID:   providerA,
					DisplayName:  "Provider A",
					AccountKinds: []app.ProviderKindDescriptor{{Kind: personalKind}},
				},
				update: func(context.Context) (uint64, bool) {
					callsA.Add(1)
					return 0, false
				},
			},
			{
				descriptor: app.ProviderDescriptor{
					ProviderID:   providerB,
					DisplayName:  "Provider B",
					AccountKinds: []app.ProviderKindDescriptor{{Kind: personalKind}},
				},
				update: func(context.Context) (uint64, bool) {
					callsB.Add(1)
					return 0, false
				},
			},
		},
		now:      func() time.Time { return now },
		logger:   newServiceLogger(nil),
		recheck:  recheck,
		rechecks: recheck.wake,
		loadState: func(context.Context) (app.StateSnapshot, error) {
			return app.StateSnapshot{SchemaVersion: 1, Revision: 1}, nil
		},
		loadCatalog:    func(context.Context) (app.CatalogSnapshot, error) { return app.CatalogSnapshot{}, nil },
		loadQuota:      func(context.Context) (app.QuotaSnapshot, error) { return app.QuotaSnapshot{}, nil },
		refreshCatalog: func(context.Context, accounts.AccountID) error { return nil },
		refreshQuota:   func(context.Context, accounts.AccountID) error { return nil },
	}

	// Provider A queues wake #1, wait loop drains wake #1, then Provider B notifies
	// before consumeTargets runs, leaving wake #2 queued while both A and B are in pending.
	recheck.notifyProvider(providerA)
	<-recheck.wake
	recheck.notifyProvider(providerB)

	lifecycle.recheckCompatibility(t.Context())
	if callsA.Load() != 1 || callsB.Load() != 1 {
		t.Fatalf("first recheckCompatibility calls = A:%d B:%d, want 1/1", callsA.Load(), callsB.Load())
	}

	// Drain leftover wake #2 and invoke recheckCompatibility: already consumed, so 0 Update calls.
	select {
	case <-recheck.wake:
	default:
		t.Fatal("expected leftover wake #2 to be queued")
	}
	lifecycle.recheckCompatibility(t.Context())
	if callsA.Load() != 1 || callsB.Load() != 1 {
		t.Fatalf("stale coalesced wake re-ran Update: calls = A:%d B:%d, want 1/1", callsA.Load(), callsB.Load())
	}
}

func TestGatewayCompatibilityRecheckReconcilesOnlyAppliedProviders(t *testing.T) {
	t.Parallel()
	providerA, _ := accounts.ParseProviderID("provider-a")
	providerB, _ := accounts.ParseProviderID("provider-b")
	personalKind, _ := accounts.ParseAccountKind("personal")
	personalScope, _ := accounts.ParseScopeKey("personal")
	now := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	staleTS, _ := accounts.ParseTimestamp(now.Add(-2 * time.Hour).Format(time.RFC3339Nano))
	gen, _ := accounts.NewGeneration(1)

	acctA, _ := accounts.ParseAccountID("account-a")
	acctB, _ := accounts.ParseAccountID("account-b")

	cat := corecatalog.NewCatalog()
	variants, _ := models.NewServingVariants(nil)
	ownerB, _ := corecatalog.NewOwner(providerB, acctB, personalKind, personalScope)
	snapB, _ := corecatalog.NewSnapshot(ownerB, gen, staleTS, models.FreshnessFresh, variants)
	if err := cat.Put(snapB); err != nil {
		t.Fatal(err)
	}
	catalogSnap := app.CatalogSnapshot{Revision: 1, Catalog: cat}
	quotaSnap := app.QuotaSnapshot{
		Revision: 1,
		Owners: []app.QuotaOwnerEnvelope{
			{ProviderID: providerB, AccountID: acctB, CredentialGeneration: gen, CapturedAt: staleTS, Freshness: models.FreshnessFresh, Buckets: []app.QuotaBucketRow{}},
		},
	}

	recheck := &gatewayCompatibilityRecheck{
		now:  func() time.Time { return now },
		wake: make(chan struct{}, 1),
	}
	var catalogRefreshes, quotaRefreshes []string
	lifecycle := &gatewayClientPresentationLifecycle{
		providers: []gatewayProviderPresentationState{
			{
				descriptor: app.ProviderDescriptor{
					ProviderID:  providerA,
					DisplayName: "Provider A",
					AccountKinds: []app.ProviderKindDescriptor{{
						Kind:         personalKind,
						Capabilities: []app.ProviderCapability{app.ProviderCapabilityModelDiscovery, app.ProviderCapabilityQuota},
					}},
				},
				update: func(context.Context) (uint64, bool) { return 10, true },
			},
			{
				descriptor: app.ProviderDescriptor{
					ProviderID:  providerB,
					DisplayName: "Provider B",
					AccountKinds: []app.ProviderKindDescriptor{{
						Kind:         personalKind,
						Capabilities: []app.ProviderCapability{app.ProviderCapabilityModelDiscovery, app.ProviderCapabilityQuota},
					}},
				},
				pendingRevision: 7,
				update:          func(context.Context) (uint64, bool) { return 0, false },
			},
		},
		now:         func() time.Time { return now },
		logger:      newServiceLogger(nil),
		recheck:     recheck,
		rechecks:    recheck.wake,
		loadCatalog: func(context.Context) (app.CatalogSnapshot, error) { return catalogSnap, nil },
		loadQuota:   func(context.Context) (app.QuotaSnapshot, error) { return quotaSnap, nil },
		loadState: func(context.Context) (app.StateSnapshot, error) {
			snapshot, _ := clientPresentationStateSnapshot(t,
				clientPresentationAccountSpec{id: acctA.String(), provider: providerA.String(), kind: personalKind.String()},
				clientPresentationAccountSpec{id: acctB.String(), provider: providerB.String(), kind: personalKind.String()},
			)
			return snapshot, nil
		},
		refreshCatalog: func(_ context.Context, id accounts.AccountID) error {
			catalogRefreshes = append(catalogRefreshes, id.String())
			return nil
		},
		refreshQuota: func(_ context.Context, id accounts.AccountID) error {
			quotaRefreshes = append(quotaRefreshes, id.String())
			return nil
		},
	}

	recheck.notify()
	<-recheck.wake
	lifecycle.recheckCompatibility(t.Context())

	if len(catalogRefreshes) != 1 || catalogRefreshes[0] != acctA.String() {
		t.Fatalf("catalogRefreshes = %v, want only [account-a]", catalogRefreshes)
	}
	if len(quotaRefreshes) != 1 || quotaRefreshes[0] != acctA.String() {
		t.Fatalf("quotaRefreshes = %v, want only [account-a]", quotaRefreshes)
	}
	if lifecycle.providers[0].pendingRevision != 0 || lifecycle.providers[0].reconciledRevision != 10 {
		t.Fatalf("provider-a revision state = pending:%d reconciled:%d, want 0/10", lifecycle.providers[0].pendingRevision, lifecycle.providers[0].reconciledRevision)
	}
	if lifecycle.providers[1].pendingRevision != 7 || lifecycle.providers[1].reconciledRevision != 0 {
		t.Fatalf("provider-b revision state mutated by provider-a recheck: pending:%d reconciled:%d", lifecycle.providers[1].pendingRevision, lifecycle.providers[1].reconciledRevision)
	}
}

func TestGatewayPresentationAbortedProviderStillPrunesRemovedTargets(t *testing.T) {
	t.Parallel()
	providerA, _ := accounts.ParseProviderID("provider-a")
	personalKind, _ := accounts.ParseAccountKind("personal")
	now := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	gen, _ := accounts.NewGeneration(1)

	removedID, _ := accounts.ParseAccountID("account-removed")
	doneID, _ := accounts.ParseAccountID("account-done")
	rejectedID, _ := accounts.ParseAccountID("account-rejected")

	lifecycle := &gatewayClientPresentationLifecycle{
		providers: []gatewayProviderPresentationState{{
			descriptor: app.ProviderDescriptor{
				ProviderID:  providerA,
				DisplayName: "Provider A",
				AccountKinds: []app.ProviderKindDescriptor{{
					Kind:         personalKind,
					Capabilities: []app.ProviderCapability{app.ProviderCapabilityModelDiscovery, app.ProviderCapabilityQuota},
				}},
			},
			pendingRevision: 9,
			completed: map[accounts.AccountID]gatewayPresentationCompletion{
				removedID: {generation: gen, catalog: true, quota: true},
				doneID:    {generation: gen, catalog: true, quota: true},
			},
		}},
		now:         func() time.Time { return now },
		logger:      newServiceLogger(nil),
		loadCatalog: func(context.Context) (app.CatalogSnapshot, error) { return app.CatalogSnapshot{}, nil },
		loadQuota: func(context.Context) (app.QuotaSnapshot, error) {
			return app.QuotaSnapshot{Owners: []app.QuotaOwnerEnvelope{}}, nil
		},
		loadState: func(context.Context) (app.StateSnapshot, error) {
			snapshot, _ := clientPresentationStateSnapshot(t,
				clientPresentationAccountSpec{id: doneID.String(), provider: providerA.String(), kind: personalKind.String()},
				clientPresentationAccountSpec{id: rejectedID.String(), provider: providerA.String(), kind: personalKind.String()},
			)
			return snapshot, nil
		},
		refreshCatalog: func(_ context.Context, id accounts.AccountID) error {
			if id == rejectedID {
				return mustLifecycleError(t, app.ProviderLifecycleCompatibilityUpdateRequired)
			}
			return nil
		},
		refreshQuota: func(context.Context, accounts.AccountID) error { return nil },
	}

	lifecycle.reconcilePersonalContent(t.Context())

	if lifecycle.providers[0].pendingRevision != 9 || lifecycle.providers[0].reconciledRevision != 0 {
		t.Fatalf("aborted provider promoted revision: pending=%d reconciled=%d", lifecycle.providers[0].pendingRevision, lifecycle.providers[0].reconciledRevision)
	}
	if _, retained := lifecycle.providers[0].completed[removedID]; retained {
		t.Fatal("removed account was not pruned from aborted provider completed map")
	}
	if got, exists := lifecycle.providers[0].completed[doneID]; !exists || !got.catalog || !got.quota {
		t.Fatalf("eligible completed account lost on abort: exists=%t entry=%+v", exists, got)
	}
	if _, recorded := lifecycle.providers[0].completed[rejectedID]; recorded {
		t.Fatal("compatibility-rejected account recorded in completed map")
	}
}
