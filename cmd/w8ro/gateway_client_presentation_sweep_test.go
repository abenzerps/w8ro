package main

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	corecatalog "github.com/abenzerps/w8ro/internal/core/catalog"
	"github.com/abenzerps/w8ro/internal/core/models"
)

func TestPresentationTargetsComeFromSourceProviderKindCapabilities(t *testing.T) {
	lifecycle, _, _, calls := presentationSweepFixture(t)
	provider, _ := accounts.ParseProviderID("source-provider")
	catalogKind, _ := accounts.ParseAccountKind("catalog-kind")
	quotaKind, _ := accounts.ParseAccountKind("quota-kind")
	otherKind, _ := accounts.ParseAccountKind("other-kind")
	lifecycle.providers[0].descriptor = app.ProviderDescriptor{ProviderID: provider, DisplayName: "Sentinel source", AccountKinds: []app.ProviderKindDescriptor{
		{Kind: catalogKind, Capabilities: []app.ProviderCapability{app.ProviderCapabilityModelDiscovery}},
		{Kind: quotaKind, Capabilities: []app.ProviderCapability{app.ProviderCapabilityQuota}},
		{Kind: otherKind, Capabilities: []app.ProviderCapability{app.ProviderCapabilityExecution}},
	}}
	lifecycle.loadState = func(context.Context) (app.StateSnapshot, error) {
		snapshot, _ := clientPresentationStateSnapshot(t,
			clientPresentationAccountSpec{id: "account-catalog", provider: "source-provider", kind: "catalog-kind"},
			clientPresentationAccountSpec{id: "account-quota", provider: "source-provider", kind: "quota-kind"},
			clientPresentationAccountSpec{id: "account-disabled", provider: "source-provider", kind: "catalog-kind", disabled: true},
			clientPresentationAccountSpec{id: "account-no-target-capability", provider: "source-provider", kind: "other-kind"},
			clientPresentationAccountSpec{id: "account-wrong-provider", provider: "other-provider", kind: "catalog-kind"},
		)
		return snapshot, nil
	}
	lifecycle.providers[0].pendingRevision = 42
	lifecycle.cycle(t.Context())
	if !reflect.DeepEqual(*calls, []string{"catalog:account-catalog", "quota:account-quota"}) ||
		lifecycle.providers[0].pendingRevision != 0 || lifecycle.providers[0].reconciledRevision != 42 {
		t.Fatalf("source descriptor targets/reconciliation changed: calls=%v pending=%d reconciled=%d", *calls, lifecycle.providers[0].pendingRevision, lifecycle.providers[0].reconciledRevision)
	}
}

func presentationSweepFixture(t *testing.T, ids ...string) (*gatewayClientPresentationLifecycle, *app.CatalogSnapshot, *app.QuotaSnapshot, *[]string) {
	t.Helper()
	catalog := &app.CatalogSnapshot{Catalog: corecatalog.NewCatalog()}
	quota := &app.QuotaSnapshot{Owners: []app.QuotaOwnerEnvelope{}}
	calls := new([]string)
	l := &gatewayClientPresentationLifecycle{
		providers: []gatewayProviderPresentationState{{
			descriptor: clientPresentationTargetDescriptor(t),
			update:     func(context.Context) (uint64, bool) { return 0, false },
		}},
		now:    func() time.Time { return time.Unix(1770000000, 0).UTC() },
		logger: newServiceLogger(nil),
		loadState: func(context.Context) (app.StateSnapshot, error) {
			specs := make([]clientPresentationAccountSpec, 0, len(ids))
			for _, id := range ids {
				specs = append(specs, clientPresentationAccountSpec{id: id, provider: "google-gemini", kind: "personal"})
			}
			s, _ := clientPresentationStateSnapshot(t, specs...)
			return s, nil
		},
		loadCatalog: func(context.Context) (app.CatalogSnapshot, error) { return *catalog, nil },
		loadQuota:   func(context.Context) (app.QuotaSnapshot, error) { return *quota, nil },
		refreshCatalog: func(_ context.Context, id accounts.AccountID) error {
			*calls = append(*calls, "catalog:"+id.String())
			return nil
		},
		refreshQuota: func(_ context.Context, id accounts.AccountID) error {
			*calls = append(*calls, "quota:"+id.String())
			return nil
		},
		wait: func(context.Context, time.Duration, <-chan struct{}, func(context.Context)) bool { return false },
	}
	return l, catalog, quota, calls
}

func putPresentationSweepOwner(t *testing.T, catalog *app.CatalogSnapshot, quota *app.QuotaSnapshot, id string, at time.Time, freshness models.Freshness) {
	t.Helper()
	provider, _ := accounts.ParseProviderID("google-gemini")
	account, _ := accounts.ParseAccountID(id)
	kind, _ := accounts.ParseAccountKind("personal")
	scope, _ := accounts.ParseScopeKey("personal")
	gen, _ := accounts.NewGeneration(1)
	timestamp, err := accounts.ParseTimestamp(at.UTC().Format(time.RFC3339Nano))
	if err != nil {
		t.Fatal(err)
	}
	if catalog != nil {
		owner, err := corecatalog.NewOwner(provider, account, kind, scope)
		if err != nil {
			t.Fatal(err)
		}
		variants, _ := models.NewServingVariants(nil)
		s, err := corecatalog.NewSnapshot(owner, gen, timestamp, freshness, variants)
		if err != nil {
			t.Fatal(err)
		}
		if err := catalog.Catalog.Put(s); err != nil {
			t.Fatal(err)
		}
	}
	if quota != nil {
		envelope := app.QuotaOwnerEnvelope{ProviderID: provider, AccountID: account, CredentialGeneration: gen, CapturedAt: timestamp, Freshness: freshness, Buckets: []app.QuotaBucketRow{}}
		if err := envelope.Validate(); err != nil {
			t.Fatal(err)
		}
		replaced := false
		for i := range quota.Owners {
			if quota.Owners[i].AccountID == account {
				quota.Owners[i] = envelope
				replaced = true
			}
		}
		if !replaced {
			quota.Owners = append(quota.Owners, envelope)
		}
	}
}

func TestGatewayPresentationSweepFreshnessBoundariesAndMissingOwners(t *testing.T) {
	for _, test := range []struct {
		name      string
		age       time.Duration
		freshness models.Freshness
		want      bool
	}{
		{"fresh-59m", 59 * time.Minute, models.FreshnessFresh, false},
		{"exact-1h", time.Hour, models.FreshnessFresh, false},
		{"older-than-1h", 61 * time.Minute, models.FreshnessFresh, true},
		{"explicit-stale", time.Hour, models.FreshnessStale, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			l, c, q, calls := presentationSweepFixture(t, "account-a", "account-missing")
			putPresentationSweepOwner(t, c, q, "account-a", l.now().Add(-test.age), test.freshness)
			l.cycle(context.Background())
			expected := []string(nil)
			if test.want {
				expected = []string{"catalog:account-a", "quota:account-a"}
			}
			if !reflect.DeepEqual(*calls, expected) {
				t.Fatalf("refresh=%v want %v", *calls, expected)
			}
		})
	}
	t.Run("only-stale-surface", func(t *testing.T) {
		l, c, q, calls := presentationSweepFixture(t, "account-a", "account-b", "account-missing")
		putPresentationSweepOwner(t, c, nil, "account-a", l.now().Add(-25*time.Hour), models.FreshnessFresh)
		putPresentationSweepOwner(t, nil, q, "account-b", l.now().Add(-25*time.Hour), models.FreshnessFresh)
		l.cycle(context.Background())
		if !reflect.DeepEqual(*calls, []string{"catalog:account-a", "quota:account-b"}) {
			t.Fatalf("independent surfaces=%v", *calls)
		}
	})
}

func TestGatewayPresentationPendingFailureIsolationCompletionAndIndependentSweep(t *testing.T) {
	l, c, q, calls := presentationSweepFixture(t, "account-a", "account-b", "account-c")
	l.providers[0].pendingRevision = 10
	// The first account permanently fails; later targets must still finish.
	l.refreshCatalog = func(_ context.Context, id accounts.AccountID) error {
		*calls = append(*calls, "catalog:"+id.String())
		if id.String() == "account-a" {
			return app.ErrCatalogCoordinatorCapacityExceeded
		}
		return nil
	}
	l.cycle(context.Background())
	expected := []string{"catalog:account-a", "quota:account-a", "catalog:account-b", "quota:account-b", "catalog:account-c", "quota:account-c"}
	if !reflect.DeepEqual(*calls, expected) || l.providers[0].pendingRevision != 10 {
		t.Fatalf("first cycle=%v pending=%d", *calls, l.providers[0].pendingRevision)
	}
	*calls = nil
	l.cycle(context.Background())
	if !reflect.DeepEqual(*calls, []string{"catalog:account-a"}) {
		t.Fatalf("completed accounts or surfaces retried=%v", *calls)
	}
	// While revision 10 is still pending, completed b acquires stale content.
	putPresentationSweepOwner(t, c, q, "account-b", l.now().Add(-25*time.Hour), models.FreshnessFresh)
	*calls = nil
	l.cycle(context.Background())
	if !reflect.DeepEqual(*calls, []string{"catalog:account-a", "catalog:account-b", "quota:account-b"}) || l.providers[0].reconciledRevision != 0 {
		t.Fatalf("pending suppressed sweep=%v", *calls)
	}
	l.refreshCatalog = func(_ context.Context, id accounts.AccountID) error {
		*calls = append(*calls, "catalog:"+id.String())
		return nil
	}
	putPresentationSweepOwner(t, c, q, "account-b", l.now(), models.FreshnessFresh)
	*calls = nil
	l.cycle(context.Background())
	if !reflect.DeepEqual(*calls, []string{"catalog:account-a"}) || l.providers[0].pendingRevision != 0 || l.providers[0].reconciledRevision != 10 {
		t.Fatalf("retry/reconciliation=%v %d/%d", *calls, l.providers[0].pendingRevision, l.providers[0].reconciledRevision)
	}
	// A new revision deliberately refreshes all targets, including absent owners.
	l.providers[0].update = func(context.Context) (uint64, bool) { return 11, true }
	*calls = nil
	l.cycle(context.Background())
	if !reflect.DeepEqual(*calls, expected) || l.providers[0].reconciledRevision != 11 {
		t.Fatalf("new revision=%v", *calls)
	}
}

func TestGatewayPresentationSweepFailureIsolationAndNextCycleRetry(t *testing.T) {
	l, c, q, calls := presentationSweepFixture(t, "account-a", "account-b")
	for _, id := range []string{"account-a", "account-b"} {
		putPresentationSweepOwner(t, c, q, id, l.now().Add(-25*time.Hour), models.FreshnessFresh)
	}
	failed := true
	l.refreshCatalog = func(_ context.Context, id accounts.AccountID) error {
		*calls = append(*calls, "catalog:"+id.String())
		if id.String() == "account-a" && failed {
			return errors.New("SENTINEL_REFRESH_FAILURE")
		}
		putPresentationSweepOwner(t, c, nil, id.String(), l.now(), models.FreshnessFresh)
		return nil
	}
	l.refreshQuota = func(_ context.Context, id accounts.AccountID) error {
		*calls = append(*calls, "quota:"+id.String())
		putPresentationSweepOwner(t, nil, q, id.String(), l.now(), models.FreshnessFresh)
		return nil
	}
	l.cycle(context.Background())
	if !reflect.DeepEqual(*calls, []string{"catalog:account-a", "quota:account-a", "catalog:account-b", "quota:account-b"}) {
		t.Fatalf("account failure suppressed work=%v", *calls)
	}
	*calls = nil
	failed = false
	l.cycle(context.Background())
	if !reflect.DeepEqual(*calls, []string{"catalog:account-a"}) {
		t.Fatalf("next cycle retry=%v", *calls)
	}
}

func TestGatewayPresentationCancellationStopsRemainingSurfacesAndAccounts(t *testing.T) {
	l, _, _, calls := presentationSweepFixture(t, "account-a", "account-b")
	l.providers[0].pendingRevision = 1
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	l.refreshCatalog = func(context.Context, accounts.AccountID) error {
		*calls = append(*calls, "catalog:account-a")
		cancel()
		return nil
	}
	l.cycle(ctx)
	if !reflect.DeepEqual(*calls, []string{"catalog:account-a"}) || l.providers[0].reconciledRevision != 0 {
		t.Fatalf("cancel continued work=%v", *calls)
	}
}

// Done is observed only inside the coordinator's waiter select. Err delegates
// without signaling, so the test releases the upstream job after the sweep has
// actually joined it, without sleeps or scheduling assumptions.
type presentationWaitObservedContext struct {
	context.Context
	joined chan struct{}
	once   sync.Once
}

func (ctx *presentationWaitObservedContext) Done() <-chan struct{} {
	ctx.once.Do(func() { close(ctx.joined) })
	return ctx.Context.Done()
}

func TestGatewayPresentationSweepJoinsInflightStartupCatalogAndQuotaJobs(t *testing.T) {
	home := gatewayHarnessHome(t)
	account := seedGatewayHarnessStateAndCatalog(t, home, false)
	now := time.Date(2026, 10, 19, 12, 0, 0, 0, time.UTC)
	old := now.Add(-25 * time.Hour)
	updateGatewayKeylessCatalogHosts(t, home, account, old.Format(time.RFC3339Nano), []string{gatewayHarnessHostModel})
	state := gatewayKeylessStateRepository(t, home)
	_, quotaRepository, err := composeGatewayRepositories(home, state)
	if err != nil {
		t.Fatal(err)
	}
	captured, _ := accounts.ParseTimestamp(old.Format(time.RFC3339Nano))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := quotaRepository.Commit(ctx, app.QuotaCommitRequest{ExpectedRevision: 0, Envelope: app.QuotaOwnerEnvelope{ProviderID: account.ProviderID, AccountID: account.ID, CredentialGeneration: account.CredentialGeneration, CapturedAt: captured, Freshness: models.FreshnessFresh, Buckets: []app.QuotaBucketRow{}}, OwnerPreconditions: []app.QuotaOwnerPrecondition{{ProviderID: account.ProviderID, AccountID: account.ID, ExpectedPresence: false}}}); err != nil {
		t.Fatal(err)
	}
	catalogEntered, quotaEntered := make(chan struct{}, 1), make(chan struct{}, 1)
	releaseCatalog, releaseQuota := make(chan struct{}), make(chan struct{})
	var catalogReleaseOnce, quotaReleaseOnce sync.Once
	releaseAll := func() {
		catalogReleaseOnce.Do(func() { close(releaseCatalog) })
		quotaReleaseOnce.Do(func() { close(releaseQuota) })
	}
	defer releaseAll()
	var catalogCalls, quotaCalls atomic.Int32
	provider := activationRoundTripperFunc(func(r *http.Request) (*http.Response, error) {
		switch {
		case strings.Contains(r.URL.Host, "oauth2.googleapis.com"):
			return gatewayHarnessResponse(200, `{"access_token":"SENTINEL_STARTUP_ACCESS_TOKEN","token_type":"Bearer","expires_in":3600}`, "application/json"), nil
		case strings.Contains(r.URL.Path, "loadCodeAssist"):
			return gatewayHarnessResponse(200, `{"cloudaicompanionProject":"sentinel-project"}`, "application/json"), nil
		case strings.Contains(r.URL.Path, "fetchAvailableModels"):
			catalogCalls.Add(1)
			catalogEntered <- struct{}{}
			select {
			case <-releaseCatalog:
			case <-r.Context().Done():
				return nil, r.Context().Err()
			}
			return gatewayHarnessResponse(200, `{"models":{"gemini-keyless-refresh":{}},"agentModelSorts":[{"groups":[{"modelIds":["gemini-keyless-refresh"]}]}]}`, "application/json"), nil
		case strings.Contains(r.URL.Path, "retrieveUserQuotaSummary"):
			quotaCalls.Add(1)
			quotaEntered <- struct{}{}
			select {
			case <-releaseQuota:
			case <-r.Context().Done():
				return nil, r.Context().Err()
			}
			return gatewayHarnessResponse(200, `{"groups":[]}`, "application/json"), nil
		default:
			return nil, errors.New("SENTINEL_UNEXPECTED_ENDPOINT")
		}
	})
	listener := newGatewayHarnessListener()
	input := gatewayKeylessCompositionInput(t, home, provider, strings.NewReader(strings.Repeat("P", 4096)), listener.newServer)
	input.clock = func() time.Time { return now }
	input.clientPresentation = true
	input.manifestRoundTripper = activationRoundTripperFunc(func(*http.Request) (*http.Response, error) { return nil, errors.New("SENTINEL_OFFLINE") })
	runtime, err := composeGatewayServe(input)
	if err != nil {
		t.Fatal(err)
	}
	defer runtime.dispose()
	// Both startup jobs are in flight before the hourly sweep reads the old data.
	if _, err := runtime.coordinator.ScheduleStartupRefresh(ctx, now); err != nil {
		t.Fatal(err)
	}
	if _, err := runtime.coordinator.ScheduleStartupQuotaRefresh(ctx, now); err != nil {
		t.Fatal(err)
	}
	for _, entered := range []chan struct{}{catalogEntered, quotaEntered} {
		select {
		case <-entered:
		case <-ctx.Done():
			t.Fatal("startup job did not enter")
		}
	}
	lifecycle := runtime.clientPresentationLifecycle
	catalogJoined, quotaJoined := make(chan struct{}), make(chan struct{})
	lifecycle.refreshCatalog = func(ctx context.Context, id accounts.AccountID) error {
		_, err := runtime.coordinator.RefreshAccountCatalog(&presentationWaitObservedContext{Context: ctx, joined: catalogJoined}, id)
		return err
	}
	lifecycle.refreshQuota = func(ctx context.Context, id accounts.AccountID) error {
		_, err := runtime.coordinator.RefreshAccountQuota(&presentationWaitObservedContext{Context: ctx, joined: quotaJoined}, id)
		return err
	}
	finished := make(chan struct{})
	go func() { defer close(finished); lifecycle.cycle(ctx) }()
	defer func() { cancel(); releaseAll(); <-finished }()
	select {
	case <-catalogJoined:
	case <-ctx.Done():
		t.Fatal("sweep did not join catalog job")
	}
	catalogReleaseOnce.Do(func() { close(releaseCatalog) })
	select {
	case <-quotaJoined:
	case <-ctx.Done():
		t.Fatal("sweep did not join quota job")
	}
	quotaReleaseOnce.Do(func() { close(releaseQuota) })
	select {
	case <-finished:
	case <-ctx.Done():
		t.Fatal("sweep did not complete")
	}
	if catalogCalls.Load() != 1 || quotaCalls.Load() != 1 {
		t.Fatalf("duplicate startup/sweep calls=%d/%d", catalogCalls.Load(), quotaCalls.Load())
	}
}
