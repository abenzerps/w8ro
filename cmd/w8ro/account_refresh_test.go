package main

import (
	"context"
	"errors"
	"testing"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	corecatalog "github.com/abenzerps/w8ro/internal/core/catalog"
	"github.com/abenzerps/w8ro/internal/core/models"
)

type accountRefreshCoordinatorFake struct {
	calls           []string
	catalogSnapshot app.CatalogSnapshot
	catalogErr      error
	quotaErr        error
}

func (fake *accountRefreshCoordinatorFake) RefreshAccountCatalog(
	_ context.Context,
	accountID accounts.AccountID,
) (app.CatalogSnapshot, error) {
	fake.calls = append(fake.calls, "catalog:"+accountID.String())
	return fake.catalogSnapshot, fake.catalogErr
}

func (fake *accountRefreshCoordinatorFake) RefreshAccountQuota(
	_ context.Context,
	accountID accounts.AccountID,
) (app.QuotaSnapshot, error) {
	fake.calls = append(fake.calls, "quota:"+accountID.String())
	return app.QuotaSnapshot{}, fake.quotaErr
}

type accountRefreshCatalogRepositoryFake struct {
	snapshot app.CatalogSnapshot
	err      error
	loads    int
	commits  int
}

func (fake *accountRefreshCatalogRepositoryFake) Load(
	context.Context,
) (app.CatalogSnapshot, error) {
	fake.loads++
	return fake.snapshot, fake.err
}

func (fake *accountRefreshCatalogRepositoryFake) Commit(
	context.Context,
	app.CatalogCommitRequest,
) (app.CatalogCommitResult, error) {
	fake.commits++
	return app.CatalogCommitResult{}, errors.New("unexpected_commit")
}

type accountRefreshCapabilityResolverFake struct {
	model bool
	quota bool
}

func (fake accountRefreshCapabilityResolverFake) ResolveModelSource(
	accounts.ProviderID,
	accounts.AccountKind,
) (app.ModelSource, error) {
	if !fake.model {
		return nil, errors.New("capability_unavailable")
	}
	return nil, nil
}

func (fake accountRefreshCapabilityResolverFake) ResolveQuotaReader(
	accounts.ProviderID,
	accounts.AccountKind,
) (app.QuotaReader, error) {
	if !fake.quota {
		return nil, errors.New("capability_unavailable")
	}
	return nil, nil
}

func TestAccountSuccessRefreshProducesExactTerminalReadiness(t *testing.T) {
	account := accountCLIAccount(t, "account-readiness-refresh")
	reauthenticatedGeneration, _ := accounts.NewGeneration(2)
	account.CredentialGeneration = reauthenticatedGeneration
	empty := app.CatalogSnapshot{Revision: 1, Catalog: corecatalog.NewCatalog()}
	lkg := evidenceGatewayCatalogSnapshot(t, account.ID, true)
	nonEmptySuccess := evidenceGatewayCatalogSnapshot(t, account.ID, true)

	for _, test := range []struct {
		name         string
		catalog      app.CatalogSnapshot
		catalogErr   error
		quotaErr     error
		lkg          app.CatalogSnapshot
		capabilities accountRefreshCapabilityResolverFake
		want         app.AccountReadinessOutcome
		wantCalls    []string
		wantLoads    int
	}{
		{
			name: "fresh no LKG refresh failure",
			lkg:  empty, catalogErr: errors.New("SENTINEL_CATALOG_FAILURE"),
			capabilities: accountRefreshCapabilityResolverFake{model: true},
			want:         app.AccountModelsNotReady,
			wantCalls:    []string{"catalog:" + account.ID.String()},
			wantLoads:    1,
		},
		{
			name: "valid LKG reauth refresh failure",
			lkg:  lkg, catalogErr: errors.New("SENTINEL_CATALOG_FAILURE"),
			capabilities: accountRefreshCapabilityResolverFake{model: true},
			want:         app.AccountCatalogRefreshNeeded,
			wantCalls:    []string{"catalog:" + account.ID.String()},
			wantLoads:    1,
		},
		{
			name: "authoritative non-empty success",
			lkg:  empty, catalog: nonEmptySuccess,
			capabilities: accountRefreshCapabilityResolverFake{model: true},
			want:         app.AccountCatalogReady,
			wantCalls:    []string{"catalog:" + account.ID.String()},
		},
		{
			name: "authoritative empty success",
			lkg:  empty, catalog: empty,
			capabilities: accountRefreshCapabilityResolverFake{model: true},
			want:         app.AccountCatalogReady,
			wantCalls:    []string{"catalog:" + account.ID.String()},
		},
		{
			name: "quota-only failure cannot change catalog ready",
			lkg:  empty, catalog: nonEmptySuccess,
			quotaErr:     errors.New("SENTINEL_QUOTA_FAILURE"),
			capabilities: accountRefreshCapabilityResolverFake{model: true, quota: true},
			want:         app.AccountCatalogReady,
			wantCalls: []string{
				"catalog:" + account.ID.String(),
				"quota:" + account.ID.String(),
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			coordinator := &accountRefreshCoordinatorFake{
				catalogSnapshot: test.catalog,
				catalogErr:      test.catalogErr,
				quotaErr:        test.quotaErr,
			}
			repository := &accountRefreshCatalogRepositoryFake{snapshot: test.lkg}
			stateRepository := &servingParityStateRepository{snapshot: app.StateSnapshot{
				Revision: 1,
				Accounts: []app.StateAccount{{
					Account: account, Credential: &servingParityCredential{},
				}},
			}}
			models := testModelServingProjection(
				t,
				repository,
				stateRepository,
				&testModelCatalogSemanticResolver{},
			)
			trigger := &catalogAccountRefreshTrigger{
				coordinator: coordinator,
				registry:    test.capabilities,
				models:      models,
			}
			if got := trigger.AfterAccountSuccess(
				context.Background(),
				account,
			); got != test.want {
				t.Fatalf("terminal readiness = %q, want %q", got, test.want)
			}
			if len(coordinator.calls) != len(test.wantCalls) {
				t.Fatalf("refresh calls = %v", coordinator.calls)
			}
			for index := range test.wantCalls {
				if coordinator.calls[index] != test.wantCalls[index] {
					t.Fatalf("refresh calls = %v", coordinator.calls)
				}
			}
			if repository.loads != test.wantLoads || repository.commits != 0 {
				t.Fatalf(
					"readiness repository loads/commits = %d/%d",
					repository.loads,
					repository.commits,
				)
			}
			if stateRepository.commits.Load() != 0 {
				t.Fatal("readiness projection mutated state")
			}
		})
	}
}

func TestAccountRefreshFailureRequiresTargetSurvivingFinalFamily(t *testing.T) {
	target := accountCLIAccount(t, "account-refresh-final-target")

	for _, test := range []struct {
		name          string
		targetHealthy bool
		projectionErr bool
		want          app.AccountReadinessOutcome
	}{
		{
			name: "collision-only target with healthy sibling",
			want: app.AccountModelsNotReady,
		},
		{
			name:          "target healthy sibling survives collision",
			targetHealthy: true,
			want:          app.AccountCatalogRefreshNeeded,
		},
		{
			name:          "projection failure",
			targetHealthy: true,
			projectionErr: true,
			want:          app.AccountModelsNotReady,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			catalogSnapshot, stateSnapshot := accountRefreshFinalProjectionFixture(
				t,
				target,
				test.targetHealthy,
			)
			catalogRepository := &accountRefreshCatalogRepositoryFake{
				snapshot: catalogSnapshot,
			}
			if test.projectionErr {
				catalogRepository.err = errors.New("SENTINEL_PROJECTION_FAILURE")
			}
			stateRepository := &servingParityStateRepository{snapshot: stateSnapshot}
			semantic := &testModelCatalogSemanticResolver{}
			models := testModelServingProjection(
				t,
				catalogRepository,
				stateRepository,
				semantic,
			)
			coordinator := &accountRefreshCoordinatorFake{
				catalogErr: errors.New("SENTINEL_REFRESH_FAILURE"),
			}
			trigger := &catalogAccountRefreshTrigger{
				coordinator: coordinator,
				registry: accountRefreshCapabilityResolverFake{
					model: true,
					quota: true,
				},
				models: models,
			}

			if got := trigger.AfterAccountSuccess(context.Background(), target); got != test.want {
				t.Fatalf("readiness = %q, want %q", got, test.want)
			}
			wantCalls := []string{
				"catalog:" + target.ID.String(),
				"quota:" + target.ID.String(),
			}
			if len(coordinator.calls) != len(wantCalls) {
				t.Fatalf("refresh calls = %v", coordinator.calls)
			}
			for index := range wantCalls {
				if coordinator.calls[index] != wantCalls[index] {
					t.Fatalf("refresh calls = %v", coordinator.calls)
				}
			}
			if catalogRepository.loads != 1 || catalogRepository.commits != 0 ||
				stateRepository.commits.Load() != 0 {
				t.Fatalf(
					"projection repository use = catalog:%d/%d state:%d/%d",
					catalogRepository.loads,
					catalogRepository.commits,
					stateRepository.loads.Load(),
					stateRepository.commits.Load(),
				)
			}
			if test.projectionErr {
				if stateRepository.loads.Load() != 0 || semantic.resolves.Load() != 0 {
					t.Fatalf("failed projection continued = state:%d semantic:%d", stateRepository.loads.Load(), semantic.resolves.Load())
				}
			} else if stateRepository.loads.Load() != 1 || semantic.resolves.Load() != 2 {
				t.Fatalf("final projection reads = state:%d semantic:%d", stateRepository.loads.Load(), semantic.resolves.Load())
			}
		})
	}
}

func accountRefreshFinalProjectionFixture(
	t *testing.T,
	target accounts.Account,
	targetHealthy bool,
) (app.CatalogSnapshot, app.StateSnapshot) {
	t.Helper()
	other := globalServingStateAccount(
		t,
		"provider-refresh-sibling",
		"account-refresh-sibling",
	)
	targetVariants := []models.ServingVariant{
		gatewayConflictVariant(t, "refresh-collision", "target-collision-model"),
	}
	if targetHealthy {
		targetVariants = append(
			targetVariants,
			gatewayConflictVariant(t, "target-healthy", "target-healthy-model"),
		)
	}
	targetSnapshot := gatewayConflictSnapshot(
		t,
		target,
		"2026-08-04T00:00:00Z",
		targetVariants,
	)
	otherSnapshot := gatewayConflictSnapshot(
		t,
		other.Account,
		"2026-08-04T00:00:00Z",
		[]models.ServingVariant{
			gatewayConflictVariant(t, "refresh-collision", "sibling-collision-model"),
			gatewayConflictVariant(t, "sibling-healthy", "sibling-healthy-model"),
		},
	)
	catalog := corecatalog.NewCatalog()
	if err := catalog.Put(targetSnapshot); err != nil {
		t.Fatal(err)
	}
	if err := catalog.Put(otherSnapshot); err != nil {
		t.Fatal(err)
	}
	return testCatalogSnapshot(t, catalog), app.StateSnapshot{
		SchemaVersion: 1,
		Revision:      1,
		Accounts: []app.StateAccount{
			{Account: target, Credential: &servingParityCredential{}},
			other,
		},
	}
}
