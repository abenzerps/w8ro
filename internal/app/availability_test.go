package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/abenzerps/w8ro/internal/core/accounts"
	corecatalog "github.com/abenzerps/w8ro/internal/core/catalog"
	"github.com/abenzerps/w8ro/internal/core/models"
)

type availabilityCredentialProbe struct {
	formatCalls   int
	stringCalls   int
	goStringCalls int
	marshalCalls  int
	disposeCalls  int
}

func (credential *availabilityCredentialProbe) String() string {
	credential.stringCalls++
	return "[REDACTED]"
}

func (credential *availabilityCredentialProbe) GoString() string {
	credential.goStringCalls++
	return "[REDACTED]"
}

func (credential *availabilityCredentialProbe) Format(state fmt.State, _ rune) {
	credential.formatCalls++
	_, _ = io.WriteString(state, "[REDACTED]")
}

func (credential *availabilityCredentialProbe) MarshalJSON() ([]byte, error) {
	credential.marshalCalls++
	return nil, errors.New("sensitive_value_not_serializable")
}

func (credential *availabilityCredentialProbe) Dispose() {
	credential.disposeCalls++
}

type availabilityExecutionResolver struct {
	unavailable       map[string]bool
	resolves          int
	semanticResolves  int
	semanticRevisions map[string]string
	executor          *providerTestExecutor
}

func (resolver *availabilityExecutionResolver) ResolveModelCatalogSemanticRevision(
	providerID accounts.ProviderID,
) (ModelCatalogSemanticRevision, error) {
	resolver.semanticResolves++
	value := "model-catalog-v1"
	if resolver.semanticRevisions != nil {
		configured, present := resolver.semanticRevisions[providerID.String()]
		if !present {
			return ModelCatalogSemanticRevision{}, errors.New("provider_unavailable")
		}
		value = configured
	}
	return ParseModelCatalogSemanticRevision(value)
}

func (resolver *availabilityExecutionResolver) ResolveExecutor(
	providerID accounts.ProviderID,
	kind accounts.AccountKind,
) (Executor, error) {
	resolver.resolves++
	if resolver.unavailable[providerID.String()+"\x00"+kind.String()] {
		return nil, errors.New("provider_capability_unavailable")
	}
	return resolver.executor, nil
}

func TestAvailabilityProjectionCountsOnlyRoutingEligibleAccounts(t *testing.T) {
	specs := []modelReadAccountSpec{
		{provider: "provider-a", account: "ready-a", kind: "personal", scope: "personal", generation: 1},
		{provider: "provider-a", account: "ready-b", kind: "other-kind", scope: "project-b", generation: 1},
		{provider: "provider-a", account: "disabled", kind: "personal", scope: "personal", generation: 1, manualInactive: true},
		{provider: "provider-a", account: "auth", kind: "personal", scope: "personal", generation: 1, authenticationNotReady: true},
		{provider: "provider-a", account: "setup", kind: "personal", scope: "personal", generation: 1, setupIncomplete: true},
		{provider: "provider-b", account: "unresolved", kind: "personal", scope: "personal", generation: 1},
		{provider: "provider-a", account: "empty", kind: "personal", scope: "personal", generation: 1},
		{provider: "provider-a", account: "wrong-scope", kind: "personal", scope: "state-scope", generation: 1},
	}
	stateSnapshot, credentials := availabilityStateSnapshot(t, specs)
	snapshots := []corecatalog.Snapshot{
		availabilitySnapshot(t, "provider-a", "ready-a", "personal", "personal", "model-a"),
		availabilitySnapshot(t, "provider-a", "ready-b", "other-kind", "project-b", "model-b"),
		availabilitySnapshot(t, "provider-a", "disabled", "personal", "personal", "model-disabled"),
		availabilitySnapshot(t, "provider-a", "auth", "personal", "personal", "model-auth"),
		availabilitySnapshot(t, "provider-a", "setup", "personal", "personal", "model-setup"),
		availabilitySnapshot(t, "provider-b", "unresolved", "personal", "personal", "model-unresolved"),
		modelReadSnapshot(t, "provider-a", "empty", "personal", "personal", 1, models.FreshnessFresh, nil),
		availabilitySnapshot(t, "provider-a", "wrong-scope", "personal", "catalog-scope", "model-scope"),
	}
	catalogRepository := &modelReadCatalogRepository{
		snapshot:  modelReadCatalogSnapshot(t, snapshots),
		transport: &modelReadTransportProbe{},
	}
	stateRepository := &modelReadStateRepository{snapshot: stateSnapshot}
	executor := &providerTestExecutor{}
	resolver := &availabilityExecutionResolver{
		unavailable: map[string]bool{"provider-b\x00personal": true},
		executor:    executor,
	}
	projection := newAvailabilityProjection(
		t,
		catalogRepository,
		stateRepository,
		resolver,
	)

	count, err := projection.AvailableAccountCount(context.Background())
	if err != nil || count != 2 {
		t.Fatalf("available count = %d/%v, want 2/nil", count, err)
	}
	if catalogRepository.loads != 1 || stateRepository.loads != 1 ||
		catalogRepository.commits != 0 || stateRepository.commits != 0 ||
		catalogRepository.transport.calls != 0 || executor.calls != 0 ||
		resolver.resolves != 3 || resolver.semanticResolves != 2 {
		t.Fatalf(
			"read-only calls = catalog-load:%d state-load:%d catalog-commit:%d state-commit:%d network:%d execute:%d resolve:%d semantic-resolve:%d",
			catalogRepository.loads,
			stateRepository.loads,
			catalogRepository.commits,
			stateRepository.commits,
			catalogRepository.transport.calls,
			executor.calls,
			resolver.resolves,
			resolver.semanticResolves,
		)
	}
	for index, credential := range credentials {
		if credential.disposeCalls != 1 {
			t.Fatalf("credential %d dispose calls = %d, want 1", index, credential.disposeCalls)
		}
		if credential.formatCalls != 0 || credential.stringCalls != 0 ||
			credential.goStringCalls != 0 || credential.marshalCalls != 0 {
			t.Fatalf("credential %d was observed: %#v", index, credential)
		}
	}
}

func TestAvailabilityProjectionOmitsOnlySemanticallyIneligibleOwner(t *testing.T) {
	snapshots := []corecatalog.Snapshot{
		availabilitySnapshot(t, "provider-a", "account-a", "personal", "personal", "model-a"),
		availabilitySnapshot(t, "provider-b", "account-b", "personal", "personal", "model-b"),
	}
	catalogSnapshot := modelReadCatalogSnapshot(t, snapshots)
	secondBinding, found := catalogSnapshot.Provenance.Binding(snapshots[1].Owner())
	if !found {
		t.Fatal("healthy binding missing")
	}
	provenance, err := NewCatalogProvenance(
		CatalogProvenanceDocumentValid,
		[]CatalogProvenanceBinding{secondBinding},
	)
	if err != nil {
		t.Fatal(err)
	}
	catalogSnapshot.Provenance = provenance
	stateSnapshot, credentials := availabilityStateSnapshot(t, []modelReadAccountSpec{
		{provider: "provider-a", account: "account-a", kind: "personal", scope: "personal", generation: 1},
		{provider: "provider-b", account: "account-b", kind: "personal", scope: "personal", generation: 1},
	})
	catalogRepository := &modelReadCatalogRepository{
		snapshot:  catalogSnapshot,
		transport: &modelReadTransportProbe{},
	}
	stateRepository := &modelReadStateRepository{snapshot: stateSnapshot}
	resolver := &availabilityExecutionResolver{executor: &providerTestExecutor{}}
	projection := newAvailabilityProjection(t, catalogRepository, stateRepository, resolver)
	count, err := projection.AvailableAccountCount(context.Background())
	if err != nil || count != 1 {
		t.Fatalf("availability = %d/%v, want 1/nil", count, err)
	}
	if catalogRepository.commits != 0 || stateRepository.commits != 0 ||
		catalogRepository.transport.calls != 0 || resolver.semanticResolves != 2 {
		t.Fatalf("availability semantic side effects: catalog=%#v state=%#v resolver=%#v", catalogRepository, stateRepository, resolver)
	}
	for _, credential := range credentials {
		if credential.disposeCalls != 1 {
			t.Fatal("availability did not dispose credential")
		}
	}
}

func TestAvailabilityProjectionUsesOnlyFinalCollisionFreeAccountFamilies(t *testing.T) {
	variant := func(host, providerModel, family string) models.ServingVariant {
		return modelReadVariant(
			t,
			host,
			providerModel,
			providerModel+"-upstream",
			family,
			"",
			[]models.Capability{models.CapabilityText},
			0,
			0,
			models.FreshnessFresh,
		)
	}
	sharedOffering := variant("shared-offering-host", "shared-offering", "shared-family")
	snapshots := []corecatalog.Snapshot{
		availabilitySnapshot(t, "provider-a", "collision-a", "personal", "personal", "global-collision"),
		modelReadSnapshot(
			t, "provider-b", "collision-b", "personal", "personal", 1,
			models.FreshnessFresh,
			[]models.ServingVariant{variant("global-collision", "different-model", "collision-family")},
		),
		modelReadSnapshot(
			t, "provider-c", "healthy", "personal", "personal", 1,
			models.FreshnessFresh,
			[]models.ServingVariant{variant("healthy-host", "healthy-model", "healthy-family")},
		),
		modelReadSnapshot(
			t, "provider-d", "merge-a", "personal", "personal", 1,
			models.FreshnessFresh, []models.ServingVariant{sharedOffering},
		),
		modelReadSnapshot(
			t, "provider-d", "merge-b", "personal", "personal", 1,
			models.FreshnessFresh, []models.ServingVariant{sharedOffering},
		),
		modelReadSnapshot(
			t, "provider-e", "derived-a", "personal", "personal", 1,
			models.FreshnessFresh,
			[]models.ServingVariant{variant("derived-host-a", "derived-model", "derived-family")},
		),
		modelReadSnapshot(
			t, "provider-e", "derived-b", "personal", "personal", 1,
			models.FreshnessFresh,
			[]models.ServingVariant{variant("derived-host-b", "derived-model", "derived-family")},
		),
	}
	specs := []modelReadAccountSpec{
		{provider: "provider-a", account: "collision-a", kind: "personal", scope: "personal", generation: 1},
		{provider: "provider-b", account: "collision-b", kind: "personal", scope: "personal", generation: 1},
		{provider: "provider-c", account: "healthy", kind: "personal", scope: "personal", generation: 1},
		{provider: "provider-d", account: "merge-a", kind: "personal", scope: "personal", generation: 1},
		{provider: "provider-d", account: "merge-b", kind: "personal", scope: "personal", generation: 1},
		{provider: "provider-e", account: "derived-a", kind: "personal", scope: "personal", generation: 1},
		{provider: "provider-e", account: "derived-b", kind: "personal", scope: "personal", generation: 1},
	}

	for _, reverse := range []bool{false, true} {
		candidateSnapshots := append([]corecatalog.Snapshot(nil), snapshots...)
		candidateSpecs := append([]modelReadAccountSpec(nil), specs...)
		if reverse {
			for left, right := 0, len(candidateSnapshots)-1; left < right; left, right = left+1, right-1 {
				candidateSnapshots[left], candidateSnapshots[right] = candidateSnapshots[right], candidateSnapshots[left]
			}
			for left, right := 0, len(candidateSpecs)-1; left < right; left, right = left+1, right-1 {
				candidateSpecs[left], candidateSpecs[right] = candidateSpecs[right], candidateSpecs[left]
			}
		}
		stateSnapshot, credentials := availabilityStateSnapshot(t, candidateSpecs)
		catalogRepository := &modelReadCatalogRepository{
			snapshot:  modelReadCatalogSnapshot(t, candidateSnapshots),
			transport: &modelReadTransportProbe{},
		}
		stateRepository := &modelReadStateRepository{snapshot: stateSnapshot}
		resolver := &availabilityExecutionResolver{executor: &providerTestExecutor{}}
		projection := newAvailabilityProjection(t, catalogRepository, stateRepository, resolver)

		count, err := projection.AvailableAccountCount(context.Background())
		if err != nil || count != 3 {
			t.Fatalf("reverse=%v availability = %d/%v, want 3/nil", reverse, count, err)
		}
		if resolver.resolves != 3 || resolver.semanticResolves != 5 ||
			catalogRepository.loads != 1 || catalogRepository.commits != 0 ||
			catalogRepository.transport.calls != 0 || catalogRepository.enqueues != 0 ||
			catalogRepository.workers != 0 || stateRepository.loads != 1 ||
			stateRepository.commits != 0 || resolver.executor.calls != 0 {
			t.Fatalf(
				"reverse=%v final projection side effects = catalog:%#v state:%#v resolver:%#v",
				reverse,
				catalogRepository,
				stateRepository,
				resolver,
			)
		}
		for index, credential := range credentials {
			if credential.disposeCalls != 1 {
				t.Fatalf("reverse=%v credential %d dispose calls = %d", reverse, index, credential.disposeCalls)
			}
		}
	}
}

func TestAvailabilityProjectionEmptyAndFailurePaths(t *testing.T) {
	emptyOwner := modelReadSnapshot(
		t, "provider-empty", "account-empty", "personal", "personal", 1,
		models.FreshnessFresh, nil,
	)
	validCatalog := modelReadCatalogSnapshot(t, []corecatalog.Snapshot{emptyOwner})
	validState, _ := availabilityStateSnapshot(t, []modelReadAccountSpec{{
		provider: "provider-empty", account: "account-empty", kind: "personal",
		scope: "personal", generation: 1,
	}})
	tests := []struct {
		name        string
		catalogRepo *modelReadCatalogRepository
		stateRepo   *modelReadStateRepository
		wantCount   int
		wantErr     error
	}{
		{
			name:        "empty",
			catalogRepo: &modelReadCatalogRepository{snapshot: validCatalog},
			stateRepo:   &modelReadStateRepository{snapshot: validState},
		},
		{
			name:        "catalog failure",
			catalogRepo: &modelReadCatalogRepository{loadErr: errors.New("SENTINEL /private/catalog.json")},
			stateRepo:   &modelReadStateRepository{snapshot: validState},
			wantErr:     ErrAvailabilityUnavailable,
		},
		{
			name:        "state failure",
			catalogRepo: &modelReadCatalogRepository{snapshot: validCatalog},
			stateRepo:   &modelReadStateRepository{loadErr: errors.New("SENTINEL /private/state.json")},
			wantErr:     ErrAvailabilityUnavailable,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			projection := newAvailabilityProjection(
				t,
				test.catalogRepo,
				test.stateRepo,
				&availabilityExecutionResolver{executor: &providerTestExecutor{}},
			)
			count, gotErr := projection.AvailableAccountCount(context.Background())
			if count != test.wantCount || !errors.Is(gotErr, test.wantErr) {
				t.Fatalf("result = %d/%v, want %d/%v", count, gotErr, test.wantCount, test.wantErr)
			}
			if gotErr != nil && (strings.Contains(gotErr.Error(), "SENTINEL") ||
				strings.Contains(gotErr.Error(), "/private/")) {
				t.Fatalf("failure leaked detail: %v", gotErr)
			}
			if test.catalogRepo.commits != 0 || test.stateRepo.commits != 0 {
				t.Fatal("failure path mutated a repository")
			}
		})
	}
}

func TestAvailabilityProjectionInvocationValidation(t *testing.T) {
	var nilModels *ModelServingProjectionUseCase
	var nilResolver *availabilityExecutionResolver
	validCatalog := &modelReadCatalogRepository{
		snapshot: modelReadCatalogSnapshot(t, nil),
	}
	validState := &modelReadStateRepository{snapshot: StateSnapshot{SchemaVersion: 1, Revision: 1}}
	validResolver := &availabilityExecutionResolver{executor: &providerTestExecutor{}}
	validModels, err := NewModelServingProjectionUseCase(
		validCatalog,
		validState,
		validResolver,
	)
	if err != nil {
		t.Fatal(err)
	}

	for _, test := range []struct {
		models  *ModelServingProjectionUseCase
		resolve ExecutionCapabilityResolver
	}{
		{models: nil, resolve: validResolver},
		{models: nilModels, resolve: validResolver},
		{models: validModels, resolve: nil},
		{models: validModels, resolve: nilResolver},
	} {
		if projection, err := NewAvailabilityProjection(
			test.models,
			test.resolve,
		); projection != nil || !errors.Is(err, ErrAvailabilityProjectionInvalid) {
			t.Fatalf("invalid constructor result = %#v/%v", projection, err)
		}
	}

	projection, err := NewAvailabilityProjection(validModels, validResolver)
	if err != nil {
		t.Fatal(err)
	}
	if count, err := projection.AvailableAccountCount(nil); count != 0 ||
		!errors.Is(err, ErrAvailabilityProjectionInvalid) {
		t.Fatalf("nil context result = %d/%v", count, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if count, err := projection.AvailableAccountCount(ctx); count != 0 ||
		!errors.Is(err, ErrAvailabilityProjectionInvalid) {
		t.Fatalf("canceled context result = %d/%v", count, err)
	}
	var nilProjection *AvailabilityProjection
	if count, err := nilProjection.AvailableAccountCount(context.Background()); count != 0 ||
		!errors.Is(err, ErrAvailabilityProjectionInvalid) {
		t.Fatalf("nil receiver result = %d/%v", count, err)
	}
}

func newAvailabilityProjection(
	t *testing.T,
	catalogRepository CatalogRepository,
	stateRepository StateRepository,
	resolver *availabilityExecutionResolver,
) *AvailabilityProjection {
	t.Helper()
	models, err := NewModelServingProjectionUseCase(
		catalogRepository,
		stateRepository,
		resolver,
	)
	if err != nil {
		t.Fatal(err)
	}
	projection, err := NewAvailabilityProjection(models, resolver)
	if err != nil {
		t.Fatal(err)
	}
	return projection
}

func availabilityStateSnapshot(
	t *testing.T,
	specs []modelReadAccountSpec,
) (StateSnapshot, []*availabilityCredentialProbe) {
	t.Helper()
	snapshot, _ := modelReadStateSnapshotWithCredentials(t, specs)
	credentials := make([]*availabilityCredentialProbe, len(snapshot.Accounts))
	for index := range snapshot.Accounts {
		credential := &availabilityCredentialProbe{}
		snapshot.Accounts[index].Credential = credential
		credentials[index] = credential
	}
	return snapshot, credentials
}

func availabilitySnapshot(
	t *testing.T,
	provider, account, kind, scope, model string,
) corecatalog.Snapshot {
	t.Helper()
	return modelReadSnapshot(
		t,
		provider,
		account,
		kind,
		scope,
		1,
		models.FreshnessFresh,
		[]models.ServingVariant{modelReadSimpleVariant(t, model, models.FreshnessFresh)},
	)
}

func (*availabilityCredentialProbe) Usable() bool { return true }
