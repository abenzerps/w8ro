package main

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	corecatalog "github.com/abenzerps/w8ro/internal/core/catalog"
	"github.com/abenzerps/w8ro/internal/core/models"
)

func TestGatewayModelListSyncRunsAfterRefreshOnEveryCycle(t *testing.T) {
	l, c, q, calls := presentationSweepFixture(t, "account-a")
	putPresentationSweepOwner(t, c, q, "account-a", l.now().Add(-61*time.Minute), models.FreshnessFresh)
	l.syncModelLists = func(context.Context) { *calls = append(*calls, "sync") }
	l.cycle(context.Background())
	if len(*calls) != 3 || (*calls)[0] != "catalog:account-a" || (*calls)[1] != "quota:account-a" || (*calls)[2] != "sync" {
		t.Fatalf("order=%v", *calls)
	}
	*calls = nil
	putPresentationSweepOwner(t, c, q, "account-a", l.now(), models.FreshnessFresh)
	l.cycle(context.Background())
	if len(*calls) != 1 || (*calls)[0] != "sync" {
		t.Fatalf("fresh cycle=%v", *calls)
	}
}

func TestGatewayModelListSyncCancellationJoins(t *testing.T) {
	l, _, _, _ := presentationSweepFixture(t)
	entered, exited := make(chan struct{}), make(chan struct{})
	l.syncModelLists = func(ctx context.Context) { close(entered); <-ctx.Done(); close(exited) }
	if !l.start(context.Background()) {
		t.Fatal("start failed")
	}
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("sync not started")
	}
	l.stop()
	select {
	case <-exited:
	default:
		t.Fatal("stop did not join synchronization")
	}
	l.cycle(cancelledModelListContext())
}
func cancelledModelListContext() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}

type lifecycleModelListPort struct {
	descriptor app.PlatformDescriptor
	calls      int
}

func (p *lifecycleModelListPort) Descriptor() app.PlatformDescriptor { return p.descriptor }
func (p *lifecycleModelListPort) Inspect(context.Context) (app.PlatformInspection, error) {
	return nil, errors.New("unexpected inspect")
}
func (p *lifecycleModelListPort) Plan(app.PlatformInspection, app.PlatformDesiredState) (app.PlatformPlan, error) {
	return nil, errors.New("unexpected plan")
}
func (p *lifecycleModelListPort) Apply(context.Context, app.PlatformPlan, app.PlatformCredentialCoordinator) (app.PlatformApplyResult, error) {
	return app.PlatformApplyResult{}, errors.New("unexpected apply")
}
func (p *lifecycleModelListPort) InspectModelList(context.Context, app.PlatformCredentialCoordinator) (app.PlatformInspection, error) {
	return nil, errors.New("unexpected model inspection")
}
func (p *lifecycleModelListPort) SynchronizeModelList(context.Context, app.PlatformCredentialCoordinator) (app.PlatformModelListStatus, error) {
	p.calls++
	return app.PlatformModelListBlocked, errors.New("SENTINEL_ADAPTER_FAILURE")
}

func TestGatewayModelListCapabilityDispatchAndFailureIsolation(t *testing.T) {
	var registrations []app.PlatformRegistration
	var ports []*lifecycleModelListPort
	for _, id := range []string{"hermes", "static-a", "static-b"} {
		descriptor := app.PlatformDescriptor{ID: id, DisplayName: id, CustomEndpointName: "w8ro.com", Protocol: "sentinel", Capabilities: []app.PlatformCapability{app.PlatformCapabilityInspect, app.PlatformCapabilityPlan, app.PlatformCapabilityApply}}
		if id != "hermes" {
			descriptor.Capabilities = append(descriptor.Capabilities, app.PlatformCapabilityStaticModelList)
		}
		port := &lifecycleModelListPort{descriptor: descriptor}
		ports = append(ports, port)
		registrations = append(registrations, app.PlatformRegistration{Descriptor: descriptor, Factory: func() (app.PlatformPort, error) { return port, nil }})
	}
	registry, err := app.NewPlatformRegistry(registrations)
	if err != nil {
		t.Fatal(err)
	}
	service, err := app.NewPlatformService(registry, &statePlatformKeyCoordinator{})
	if err != nil {
		t.Fatal(err)
	}
	reported := 0
	sync := gatewayModelListSynchronization(service, func(descriptor app.PlatformDescriptor, status app.PlatformModelListStatus, err error) {
		reported++
		if descriptor.ID == "hermes" || status != app.PlatformModelListBlocked || err == nil {
			t.Fatal("invalid lifecycle report")
		}
	})
	sync(context.Background())
	if ports[0].calls != 0 || ports[1].calls != 1 || ports[2].calls != 1 {
		t.Fatal("capability dispatch or error isolation failed")
	}
	if reported != 2 {
		t.Fatal("lifecycle swallowed adapter failures")
	}
	sync(cancelledModelListContext())
	if ports[1].calls != 1 || ports[2].calls != 1 {
		t.Fatal("dispatched after cancellation")
	}
}

func TestGatewayModelListSyncRunsAfterSemanticRevisionUpgradeOnFirstCycle(t *testing.T) {
	l, _, _, calls := presentationSweepFixture(t, "account-a")
	oldRevision, err := app.ParseModelCatalogSemanticRevision("model-catalog-v2")
	if err != nil {
		t.Fatal(err)
	}
	currentRevision, err := app.ParseModelCatalogSemanticRevision("model-catalog-v3")
	if err != nil {
		t.Fatal(err)
	}
	l.providers[0].semanticRevision = currentRevision
	stateSnapshot, _ := clientPresentationStateSnapshot(t, clientPresentationAccountSpec{
		id: "account-a", provider: "google-gemini", kind: "personal",
	})
	account := stateSnapshot.Accounts[0].Account
	owner, err := corecatalog.NewOwner(account.ProviderID, account.ID, account.Kind, account.ScopeKey)
	if err != nil {
		t.Fatal(err)
	}
	fetchedAt, err := accounts.ParseTimestamp(l.now().UTC().Format(time.RFC3339Nano))
	if err != nil {
		t.Fatal(err)
	}
	variants, err := models.NewServingVariants([]models.ServingVariant{
		gatewayHarnessVariant(t, "gemini-semantic-revision-upgrade"),
	})
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := corecatalog.NewSnapshot(
		owner, account.CredentialGeneration, fetchedAt, models.FreshnessFresh, variants,
	)
	if err != nil {
		t.Fatal(err)
	}
	digest, err := app.ParseCatalogSnapshotDigest("sha256:" + strings.Repeat("0", 64))
	if err != nil {
		t.Fatal(err)
	}
	oldBinding, err := app.NewCatalogProvenanceBinding(
		owner, oldRevision, account.CredentialGeneration, fetchedAt, digest,
	)
	if err != nil {
		t.Fatal(err)
	}
	currentBinding, err := app.NewCatalogProvenanceBinding(
		owner, currentRevision, account.CredentialGeneration, fetchedAt, digest,
	)
	if err != nil {
		t.Fatal(err)
	}
	oldProvenance, err := app.NewCatalogProvenance(
		app.CatalogProvenanceDocumentValid, []app.CatalogProvenanceBinding{oldBinding},
	)
	if err != nil {
		t.Fatal(err)
	}
	currentProvenance, err := app.NewCatalogProvenance(
		app.CatalogProvenanceDocumentValid, []app.CatalogProvenanceBinding{currentBinding},
	)
	if err != nil {
		t.Fatal(err)
	}
	initialCatalog := corecatalog.NewCatalog()
	if err := initialCatalog.Put(snapshot); err != nil {
		t.Fatal(err)
	}
	catalogRepository := &servingParityCatalogRepository{snapshot: app.CatalogSnapshot{
		Revision: 1, Catalog: initialCatalog, Provenance: oldProvenance,
	}}
	stateRepository := &servingParityStateRepository{snapshot: stateSnapshot}
	semantic := &testModelCatalogSemanticResolver{
		revisions: map[string]string{"google-gemini": "model-catalog-v3"},
	}
	projection := testModelServingProjection(t, catalogRepository, stateRepository, semantic)
	resolver := &productionPlatformModelResolver{
		models: projection, catalog: catalogRepository, now: l.now,
	}
	l.loadCatalog = catalogRepository.Load
	l.refreshCatalog = func(_ context.Context, id accounts.AccountID) error {
		*calls = append(*calls, "catalog:"+id.String())
		catalogRepository.mu.Lock()
		catalogRepository.snapshot.Provenance = currentProvenance
		catalogRepository.mu.Unlock()
		return nil
	}
	var syncUnavailable *bool
	l.syncModelLists = func(ctx context.Context) {
		*calls = append(*calls, "sync")
		resolved, resolveErr := resolver.ResolveModelSnapshot(ctx)
		if resolveErr != nil {
			t.Errorf("model snapshot resolution failed: %v", resolveErr)
			return
		}
		value := resolved.ModelSyncUnavailable
		syncUnavailable = &value
	}
	l.cycle(context.Background())
	if len(*calls) != 2 || (*calls)[0] != "catalog:account-a" || (*calls)[1] != "sync" {
		t.Fatalf("first-cycle calls = %v", *calls)
	}
	if syncUnavailable == nil || *syncUnavailable {
		t.Fatal("first-cycle model sync stayed unavailable after the semantic revision upgrade")
	}
}

func TestGatewayLifecycleSkipsRefreshWhenAnotherJobAlreadyUpdatedOwner(t *testing.T) {
	l, catalog, _, calls := presentationSweepFixture(t, "account-a", "account-b")
	putPresentationSweepOwner(t, catalog, nil, "account-a", l.now().Add(-61*time.Minute), models.FreshnessFresh)
	putPresentationSweepOwner(t, catalog, nil, "account-b", l.now().Add(-61*time.Minute), models.FreshnessFresh)
	var refreshed []string
	l.refreshCatalog = func(_ context.Context, id accounts.AccountID) error {
		refreshed = append(refreshed, id.String())
		if id.String() == "account-a" {
			// B's in-flight startup refresh completes while A is awaited.
			putPresentationSweepOwner(t, catalog, nil, "account-b", l.now(), models.FreshnessFresh)
		}
		return nil
	}
	l.refreshQuota = func(_ context.Context, id accounts.AccountID) error {
		*calls = append(*calls, "quota:"+id.String())
		return nil
	}
	l.syncModelLists = func(context.Context) { *calls = append(*calls, "sync") }
	l.cycle(context.Background())
	if len(refreshed) != 1 || refreshed[0] != "account-a" {
		t.Fatalf("catalog refresh calls = %v, want only account-a", refreshed)
	}
	if len(*calls) != 1 || (*calls)[0] != "sync" {
		t.Fatalf("cycle calls = %v, want only sync", *calls)
	}
}

func TestModelListWarningWithoutEligibilityAlwaysGuidesStatus(t *testing.T) {
	syntheticDesc := app.PlatformDescriptor{
		ID:                 "synthetic",
		DisplayName:        "Synthetic",
		CustomEndpointName: "w8ro.com",
		Protocol:           "sentinel",
		Capabilities:       []app.PlatformCapability{app.PlatformCapabilityInspect, app.PlatformCapabilityPlan, app.PlatformCapabilityApply, app.PlatformCapabilityStaticModelList},
	}
	for _, status := range []app.PlatformModelListStatus{app.PlatformModelListBlocked, app.PlatformModelListUnavailable, app.PlatformModelListActionRequired} {
		var out bytes.Buffer
		logModelListWarning(newServiceLogger(&out), syntheticDesc, status, errors.New("SENTINEL_KEY /private/config"))
		line := strings.TrimSpace(out.String())
		wantSuffix := "level=WARN msg=platform_model_sync_failed platform=synthetic models=" + string(status) + " reason=platform_model_sync_unavailable next=\"w8ro platform status synthetic\""
		if !strings.HasSuffix(line, wantSuffix) || strings.Contains(line, "SENTINEL") || strings.Contains(line, "/private/") {
			t.Fatalf("warning=%q", out.String())
		}
	}

	openclawDesc := app.PlatformDescriptor{
		ID:                  "openclaw",
		DisplayName:         "OpenClaw",
		CustomEndpointName:  "w8ro.com",
		Protocol:            "sentinel",
		Capabilities:        []app.PlatformCapability{app.PlatformCapabilityInspect, app.PlatformCapabilityPlan, app.PlatformCapabilityApply, app.PlatformCapabilityStaticModelList},
		ModelSyncErrorCodes: []app.PlatformErrorCode{"openclaw_cli_unavailable"},
	}
	for _, tc := range []struct {
		name       string
		code       app.PlatformErrorCode
		wantReason string
	}{
		{"declared_code_preserved", "openclaw_cli_unavailable", "openclaw_cli_unavailable"},
		{"foreign_code_masked", "hermes_apply_stale", "platform_model_sync_unavailable"},
		{"unknown_code_masked", "openclaw_unknown_code", "platform_model_sync_unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			typed, err := app.NewPlatformError(tc.code, errors.New("SENTINEL_PRIVATE"))
			if err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			logModelListWarning(newServiceLogger(&out), openclawDesc, app.PlatformModelListPending, typed)
			line := strings.TrimSpace(out.String())
			wantSuffix := `level=WARN msg=platform_model_sync_failed platform=openclaw models=pending reason=` + tc.wantReason + ` next="w8ro platform status openclaw"`
			if !strings.HasSuffix(line, wantSuffix) || strings.Contains(line, "SENTINEL") {
				t.Fatalf("warning=%q want suffix %q", out.String(), wantSuffix)
			}
		})
	}
}
