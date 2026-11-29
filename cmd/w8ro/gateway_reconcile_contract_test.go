package main

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	"github.com/abenzerps/w8ro/internal/core/models"
)

type reconcileCountingCredential struct {
	clientPresentationTestCredential
	disposals int
	unusable  bool
}

func (credential *reconcileCountingCredential) Dispose()     { credential.disposals++ }
func (credential *reconcileCountingCredential) Usable() bool { return !credential.unusable }

func TestReconcileDisposesSnapshotExactlyOnceAtEveryReturn(t *testing.T) {
	for _, stop := range []string{"success", "load-error", "invalid-state", "state", "catalog", "quota", "loop", "catalog-refresh", "quota-refresh", "invalid-provider", "catalog-compatibility", "quota-compatibility"} {
		t.Run(stop, func(t *testing.T) {
			l, _, _, calls := presentationSweepFixture(t, "account-a")
			l.providers[0].pendingRevision = 9
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			credential := &reconcileCountingCredential{}
			var stages []string
			visit := func(stage string) {
				t.Helper()
				if credential.disposals != 0 {
					t.Fatalf("snapshot disposed before %s", stage)
				}
				stages = append(stages, stage)
				if stop == stage {
					cancel()
				}
			}
			load := l.loadState
			l.loadState = func(ctx context.Context) (app.StateSnapshot, error) {
				visit("state")
				snapshot, _ := load(ctx)
				snapshot.Accounts[0].Credential.Dispose()
				snapshot.Accounts[0].Credential = credential
				if stop == "invalid-state" {
					snapshot.SchemaVersion = 99
				}
				if stop == "load-error" {
					return snapshot, errors.New("SENTINEL_LOAD_FAILURE")
				}
				return snapshot, nil
			}
			loadCatalog, loadQuota, now := l.loadCatalog, l.loadQuota, l.now
			l.loadCatalog = func(ctx context.Context) (app.CatalogSnapshot, error) { visit("catalog"); return loadCatalog(ctx) }
			l.loadQuota = func(ctx context.Context) (app.QuotaSnapshot, error) { visit("quota"); return loadQuota(ctx) }
			l.now = func() time.Time { visit("loop"); return now() }
			l.refreshCatalog = func(context.Context, accounts.AccountID) error {
				visit("catalog-refresh")
				*calls = append(*calls, "catalog")
				if stop == "catalog-compatibility" {
					return mustLifecycleError(t, app.ProviderLifecycleCompatibilityUpdateRequired)
				}
				return nil
			}
			l.refreshQuota = func(context.Context, accounts.AccountID) error {
				visit("quota-refresh")
				*calls = append(*calls, "quota")
				if stop == "quota-compatibility" {
					return mustLifecycleError(t, app.ProviderLifecycleCompatibilityUpdateRequired)
				}
				return nil
			}
			if stop == "invalid-provider" {
				l.providers[0].descriptor.ProviderID = accounts.ProviderID{}
			}
			l.reconcilePersonalContent(ctx)
			if credential.disposals != 1 {
				t.Fatalf("disposals=%d", credential.disposals)
			}
			want := []string{"state", "catalog", "quota", "loop", "catalog-refresh", "quota-refresh"}
			end := map[string]int{"load-error": 1, "invalid-state": 1, "state": 1, "catalog": 2, "quota": 3, "loop": 4, "invalid-provider": 4, "catalog-refresh": 5, "catalog-compatibility": 5}
			if n, ok := end[stop]; ok {
				want = want[:n]
			}
			if !reflect.DeepEqual(stages, want) {
				t.Fatalf("stages=%v want=%v", stages, want)
			}
			if stop == "success" {
				if l.providers[0].pendingRevision != 0 || l.providers[0].reconciledRevision != 9 || l.providers[0].completed != nil {
					t.Fatal("successful work did not promote revision")
				}
			} else if l.providers[0].pendingRevision != 9 || l.providers[0].reconciledRevision != 0 || len(l.providers[0].completed) != 0 {
				t.Fatal("early return recorded partial completion")
			}
		})
	}
}

func TestReconcileMissingDependenciesAndCanceledContextDoNotLoad(t *testing.T) {
	for _, dependency := range []string{"state", "catalog-refresh", "quota-refresh", "catalog", "quota", "clock", "canceled"} {
		t.Run(dependency, func(t *testing.T) {
			l, _, _, _ := presentationSweepFixture(t)
			l.loadState = func(context.Context) (app.StateSnapshot, error) {
				t.Fatal("state loaded")
				return app.StateSnapshot{}, nil
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			switch dependency {
			case "state":
				l.loadState = nil
			case "catalog-refresh":
				l.refreshCatalog = nil
			case "quota-refresh":
				l.refreshQuota = nil
			case "catalog":
				l.loadCatalog = nil
			case "quota":
				l.loadQuota = nil
			case "clock":
				l.now = nil
			case "canceled":
				cancel()
			}
			l.reconcilePersonalContent(ctx)
		})
	}
}

func TestReconcileReadFailuresRemainIndependent(t *testing.T) {
	for _, failed := range []string{"catalog-error", "catalog-invalid", "quota-error", "quota-invalid"} {
		t.Run(failed, func(t *testing.T) {
			l, catalog, quota, calls := presentationSweepFixture(t, "account-a")
			putPresentationSweepOwner(t, catalog, quota, "account-a", l.now().Add(-2*time.Hour), models.FreshnessFresh)
			switch failed {
			case "catalog-error":
				l.loadCatalog = func(context.Context) (app.CatalogSnapshot, error) { return *catalog, errors.New("SENTINEL_CATALOG") }
			case "catalog-invalid":
				catalog.Catalog = nil
			case "quota-error":
				l.loadQuota = func(context.Context) (app.QuotaSnapshot, error) { return *quota, errors.New("SENTINEL_QUOTA") }
			case "quota-invalid":
				quota.Owners[0].CapturedAt = accounts.Timestamp{}
			}
			l.reconcilePersonalContent(t.Context())
			want := "catalog:account-a"
			if failed == "catalog-error" || failed == "catalog-invalid" {
				want = "quota:account-a"
			}
			if !reflect.DeepEqual(*calls, []string{want}) {
				t.Fatalf("calls=%v", *calls)
			}
		})
	}
}

func TestReconcileRejectsMismatchedOwnersAndUnusableCredentials(t *testing.T) {
	for _, mismatch := range []string{"provider", "kind", "scope", "generation", "unknown-account", "unusable", "semantic-current", "semantic-outdated"} {
		t.Run(mismatch, func(t *testing.T) {
			l, catalog, quota, calls := presentationSweepFixture(t, "account-a")
			putPresentationSweepOwner(t, catalog, quota, "account-a", l.now().Add(-2*time.Hour), models.FreshnessFresh)
			snapshot, _ := l.loadState(t.Context())
			defer snapshot.Dispose()
			a := &snapshot.Accounts[0].Account
			switch mismatch {
			case "provider":
				a.ProviderID, _ = accounts.ParseProviderID("other-provider")
				l.providers[0].descriptor.ProviderID = a.ProviderID
			case "kind":
				a.Kind, _ = accounts.ParseAccountKind("other-kind")
				l.providers[0].descriptor.AccountKinds[0].Kind = a.Kind
			case "scope":
				a.ScopeKey, _ = accounts.ParseScopeKey("other-scope")
			case "generation":
				a.CredentialGeneration, _ = accounts.NewGeneration(2)
			case "unknown-account":
				a.ID, _ = accounts.ParseAccountID("account-other")
			case "unusable":
				snapshot.Accounts[0].Credential = &reconcileCountingCredential{unusable: true}
			case "semantic-current", "semantic-outdated":
				putPresentationSweepOwner(t, catalog, quota, "account-a", l.now(), models.FreshnessFresh)
				*catalog = testCatalogSnapshot(t, catalog.Catalog)
				revision := "model-catalog-v1"
				if mismatch == "semantic-outdated" {
					revision = "model-catalog-v2"
				}
				l.providers[0].semanticRevision, _ = app.ParseModelCatalogSemanticRevision(revision)
			}
			l.loadState = func(context.Context) (app.StateSnapshot, error) { return snapshot, nil }
			l.reconcilePersonalContent(t.Context())
			want := []string(nil)
			if mismatch == "kind" || mismatch == "scope" {
				want = []string{"quota:account-a"}
			}
			if mismatch == "semantic-outdated" {
				want = []string{"catalog:account-a"}
			}
			if !reflect.DeepEqual(*calls, want) {
				t.Fatalf("calls=%v want=%v", *calls, want)
			}
		})
	}
}

func TestReconcileCompletionPrunesRemovedTargetsAndResetsGeneration(t *testing.T) {
	l, _, _, calls := presentationSweepFixture(t, "account-z", "account-a")
	l.providers[0].pendingRevision = 8
	generation, _ := accounts.NewGeneration(1)
	old, _ := accounts.ParseAccountID("account-old")
	a, _ := accounts.ParseAccountID("account-a")
	z, _ := accounts.ParseAccountID("account-z")
	l.providers[0].completed = map[accounts.AccountID]gatewayPresentationCompletion{
		old: {generation: generation, catalog: true, quota: true},
		a:   {generation: generation, catalog: true, quota: true},
		z:   {catalog: true, quota: true},
	}
	l.refreshQuota = func(_ context.Context, id accounts.AccountID) error {
		*calls = append(*calls, "quota:"+id.String())
		return errors.New("SENTINEL_QUOTA")
	}
	l.reconcilePersonalContent(t.Context())
	if !reflect.DeepEqual(*calls, []string{"catalog:account-z", "quota:account-z"}) || len(l.providers[0].completed) != 2 || !l.providers[0].completed[z].catalog || l.providers[0].completed[z].quota || l.providers[0].completed[z].generation != generation {
		t.Fatalf("calls=%v completed=%v", *calls, l.providers[0].completed)
	}
	if _, exists := l.providers[0].completed[old]; exists {
		t.Fatal("removed target retained")
	}
	if l.providers[0].pendingRevision != 8 || l.providers[0].reconciledRevision != 0 {
		t.Fatal("failed quota promoted revision")
	}
}

func TestReconcileCancellationBeforeNextAccountKeepsOnlyFinishedCompletion(t *testing.T) {
	l, _, _, calls := presentationSweepFixture(t, "account-b", "account-a")
	l.providers[0].pendingRevision = 8
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	l.quotaFallbackActive = func() bool { cancel(); return true }
	l.reconcilePersonalContent(ctx)
	a, _ := accounts.ParseAccountID("account-a")
	if !reflect.DeepEqual(*calls, []string{"catalog:account-a"}) || len(l.providers[0].completed) != 1 || !l.providers[0].completed[a].quota || !l.providers[0].completed[a].catalog || l.providers[0].pendingRevision != 8 {
		t.Fatalf("calls=%v completed=%v", *calls, l.providers[0].completed)
	}
}
