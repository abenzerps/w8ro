package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/abenzerps/w8ro/internal/core/accounts"
	corecatalog "github.com/abenzerps/w8ro/internal/core/catalog"
	"github.com/abenzerps/w8ro/internal/core/models"
)

type modelReadTransportProbe struct{ calls int }

type modelReadSemanticResolver struct {
	revisions map[string]string
	resolves  int
}

func (resolver *modelReadSemanticResolver) ResolveModelCatalogSemanticRevision(
	providerID accounts.ProviderID,
) (ModelCatalogSemanticRevision, error) {
	resolver.resolves++
	value := "model-catalog-v1"
	if resolver.revisions != nil {
		configured, present := resolver.revisions[providerID.String()]
		if !present {
			return ModelCatalogSemanticRevision{}, errors.New("provider_unavailable")
		}
		value = configured
	}
	return ParseModelCatalogSemanticRevision(value)
}

func (transport *modelReadTransportProbe) RoundTrip(
	*http.Request,
) (*http.Response, error) {
	transport.calls++
	return nil, errors.New("unexpected network")
}

type modelReadCatalogRepository struct {
	snapshot  CatalogSnapshot
	loadErr   error
	loads     int
	commits   int
	transport *modelReadTransportProbe
	enqueues  int
	workers   int
}

func (repository *modelReadCatalogRepository) Load(
	context.Context,
) (CatalogSnapshot, error) {
	repository.loads++
	if repository.loadErr != nil {
		return CatalogSnapshot{}, repository.loadErr
	}
	return repository.snapshot, nil
}

func (repository *modelReadCatalogRepository) Commit(
	context.Context,
	CatalogCommitRequest,
) (CatalogCommitResult, error) {
	repository.commits++
	return CatalogCommitResult{}, errors.New("unexpected catalog mutation")
}

type modelReadStateRepository struct {
	snapshot StateSnapshot
	loadErr  error
	loads    int
	commits  int
}

func (repository *modelReadStateRepository) Load(
	context.Context,
) (StateSnapshot, error) {
	repository.loads++
	if repository.loadErr != nil {
		return StateSnapshot{}, repository.loadErr
	}
	snapshot := repository.snapshot
	snapshot.Accounts = append([]StateAccount(nil), snapshot.Accounts...)
	snapshot.PlatformCredentials = append([]PlatformCredential(nil), snapshot.PlatformCredentials...)
	snapshot.GenericAPIKeys = append([]GenericAPIKey(nil), snapshot.GenericAPIKeys...)
	return snapshot, nil
}

func (repository *modelReadStateRepository) Commit(
	context.Context,
	CommitRequest,
) (CommitResult, error) {
	repository.commits++
	return CommitResult{}, errors.New("unexpected state mutation")
}

type modelReadCredential struct {
	sentinel string
	unusable bool
	disposed bool
}

func (*modelReadCredential) String() string   { return "[REDACTED]" }
func (*modelReadCredential) GoString() string { return "[REDACTED]" }
func (*modelReadCredential) Format(state fmt.State, _ rune) {
	_, _ = io.WriteString(state, "[REDACTED]")
}
func (*modelReadCredential) MarshalJSON() ([]byte, error) {
	return nil, errors.New("sensitive_value_not_serializable")
}
func (credential *modelReadCredential) Dispose() {
	if credential != nil {
		credential.disposed = true
	}
}

type modelReadFixture struct {
	useCase     *ModelReadUseCase
	catalogRepo *modelReadCatalogRepository
	stateRepo   *modelReadStateRepository
	credentials []*modelReadCredential
}

func TestModelReadUseCaseCanonicalPresentationAndEligibility(t *testing.T) {
	fixture := newModelReadFixture(t)
	result, err := fixture.useCase.Execute(context.Background())
	if err != nil || result.OmittedVariants != 0 ||
		result.ModelCatalogIdentityConflicts != 0 {
		t.Fatal(err)
	}
	rows := result.Rows
	got := make([]string, len(rows))
	for index, row := range rows {
		if err := row.Validate(); err != nil {
			t.Fatalf("row %d invalid: %v", index, err)
		}
		got[index] = modelReadRowGolden(row)
	}
	want := []string{
		"zeta-provider|host-a|provider-a|upstream-a|family-a|display=-|capabilities=text|context=-|output=25|freshness=fresh",
		"zeta-provider|host-b|provider-b|upstream-b|family-b|display=Model B|capabilities=image_input,text,thinking|context=100|output=50|freshness=stale",
		"zeta-provider|host-c|provider-c|upstream-c|family-c|display=Model C|capabilities=text|context=200|output=-|freshness=fresh",
		"alpha-provider|host-z|provider-alpha|upstream-alpha|family-alpha|display=-|capabilities=text|context=-|output=-|freshness=fresh",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("rows = %#v, want %#v", got, want)
	}
	for _, forbidden := range []string{
		"hidden-inactive",
		"hidden-auth",
		"hidden-setup",
		"hidden-scope",
		"hidden-unusable",
		"SENTINEL_PRIVATE_CREDENTIAL",
	} {
		if strings.Contains(strings.Join(got, "\n"), forbidden) {
			t.Fatalf("presentation leaked %q", forbidden)
		}
	}
	if fixture.catalogRepo.loads != 1 || fixture.stateRepo.loads != 1 ||
		fixture.catalogRepo.commits != 0 || fixture.stateRepo.commits != 0 ||
		fixture.catalogRepo.transport.calls != 0 ||
		fixture.catalogRepo.enqueues != 0 || fixture.catalogRepo.workers != 0 {
		t.Fatalf(
			"read-only calls = catalog-load:%d state-load:%d catalog-commit:%d state-commit:%d network:%d enqueue:%d worker:%d",
			fixture.catalogRepo.loads,
			fixture.stateRepo.loads,
			fixture.catalogRepo.commits,
			fixture.stateRepo.commits,
			fixture.catalogRepo.transport.calls,
			fixture.catalogRepo.enqueues,
			fixture.catalogRepo.workers,
		)
	}
	for index, credential := range fixture.credentials {
		if !credential.disposed {
			t.Fatalf("credential %d was not disposed", index)
		}
	}

	rows[1].Capabilities[0] = models.Capability("mutated")
	snapshots := fixture.catalogRepo.snapshot.Catalog.Snapshots()
	for _, snapshot := range snapshots {
		for _, variant := range snapshot.Variants().Values() {
			if variant.ProviderModelID().String() != "provider-b" {
				continue
			}
			for _, capability := range variant.Capabilities() {
				if capability == models.Capability("mutated") {
					t.Fatal("presentation capability storage aliases catalog facts")
				}
			}
		}
	}
}

func TestSemanticCatalogProjectionFailsClosedByDocumentClass(t *testing.T) {
	snapshot := modelReadCatalogSnapshot(t, []corecatalog.Snapshot{
		modelReadSnapshot(
			t,
			"provider-a",
			"account-a",
			"personal",
			"personal",
			1,
			models.FreshnessFresh,
			[]models.ServingVariant{modelReadSimpleVariant(t, "model-a", models.FreshnessFresh)},
		),
	})
	for _, test := range []struct {
		name   string
		status CatalogProvenanceDocumentStatus
	}{
		{name: "missing", status: CatalogProvenanceDocumentMissing},
		{name: "malformed", status: CatalogProvenanceDocumentMalformed},
		{name: "unknown document", status: CatalogProvenanceDocumentUnsupported},
		{name: "forward document", status: CatalogProvenanceDocumentUnsupported},
		{name: "unavailable", status: CatalogProvenanceDocumentUnavailable},
	} {
		t.Run(test.name, func(t *testing.T) {
			provenance, err := NewCatalogProvenance(test.status, nil)
			if err != nil {
				t.Fatal(err)
			}
			candidate := snapshot
			candidate.Provenance = provenance
			resolver := &modelReadSemanticResolver{}
			assessment, projectionErr := assessCatalogSemanticEligibility(candidate, resolver)
			eligible := assessment.eligible
			if test.status == CatalogProvenanceDocumentUnavailable {
				if !errors.Is(projectionErr, ErrCatalogUnavailable) || resolver.resolves != 0 {
					t.Fatalf("unavailable document = %#v/%v", eligible, projectionErr)
				}
				return
			}
			if projectionErr != nil || eligible == nil || eligible.Len() != 0 || resolver.resolves != 0 {
				t.Fatalf(
					"document class served owners: len=%d semantic-resolves=%d error=%v",
					eligible.Len(),
					resolver.resolves,
					projectionErr,
				)
			}
		})
	}
}

func TestSemanticCatalogProjectionIsolatesOwnerBindingAndCurrentRevisionFailures(t *testing.T) {
	first := modelReadSnapshot(
		t,
		"provider-a",
		"account-a",
		"personal",
		"personal",
		1,
		models.FreshnessFresh,
		[]models.ServingVariant{modelReadSimpleVariant(t, "model-a", models.FreshnessFresh)},
	)
	second := modelReadSnapshot(
		t,
		"provider-b",
		"account-b",
		"personal",
		"personal",
		1,
		models.FreshnessFresh,
		[]models.ServingVariant{modelReadSimpleVariant(t, "model-b", models.FreshnessFresh)},
	)
	base := modelReadCatalogSnapshot(t, []corecatalog.Snapshot{first, second})
	bindings := base.Provenance.Bindings()
	if len(bindings) != 2 {
		t.Fatal("semantic fixture bindings missing")
	}
	secondBinding, found := base.Provenance.Binding(second.Owner())
	if !found {
		t.Fatal("second owner binding missing")
	}
	firstBinding, found := base.Provenance.Binding(first.Owner())
	if !found {
		t.Fatal("first owner binding missing")
	}
	wrongGeneration, err := accounts.NewGeneration(2)
	if err != nil {
		t.Fatal(err)
	}
	structurallyMismatched, err := NewCatalogProvenanceBinding(
		first.Owner(),
		firstBinding.SemanticRevision(),
		wrongGeneration,
		first.FetchedAt(),
		firstBinding.SnapshotDigest(),
	)
	if err != nil {
		t.Fatal(err)
	}

	for _, test := range []struct {
		name       string
		bindings   []CatalogProvenanceBinding
		revisions  map[string]string
		wantOwners int
	}{
		{
			name:       "exact-valid",
			bindings:   []CatalogProvenanceBinding{firstBinding, secondBinding},
			wantOwners: 2,
		},
		{
			name:       "missing owner binding",
			bindings:   []CatalogProvenanceBinding{secondBinding},
			wantOwners: 1,
		},
		{
			name:       "structurally mismatched owner binding",
			bindings:   []CatalogProvenanceBinding{structurallyMismatched, secondBinding},
			wantOwners: 1,
		},
		{
			name:     "current provider revision mismatch",
			bindings: []CatalogProvenanceBinding{firstBinding, secondBinding},
			revisions: map[string]string{
				"provider-a": "model-catalog-v2",
				"provider-b": "model-catalog-v1",
			},
			wantOwners: 1,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			provenance, provenanceErr := NewCatalogProvenance(
				CatalogProvenanceDocumentValid,
				test.bindings,
			)
			if provenanceErr != nil {
				t.Fatal(provenanceErr)
			}
			candidate := base
			candidate.Provenance = provenance
			assessment, projectionErr := assessCatalogSemanticEligibility(
				candidate,
				&modelReadSemanticResolver{revisions: test.revisions},
			)
			if projectionErr != nil {
				t.Fatal(projectionErr)
			}
			eligible := assessment.eligible
			if eligible.Len() != test.wantOwners {
				t.Fatalf("eligible owners = %d, want %d", eligible.Len(), test.wantOwners)
			}
			if test.wantOwners == 1 {
				if _, siblingFound, getErr := eligible.Get(second.Owner()); getErr != nil || !siblingFound {
					t.Fatalf("healthy sibling was not isolated: found=%v err=%v", siblingFound, getErr)
				}
			}
		})
	}
}

func TestModelReadSemanticFailureIsNonServingAndReadOnly(t *testing.T) {
	catalogSnapshot := modelReadCatalogSnapshot(t, []corecatalog.Snapshot{
		modelReadSnapshot(
			t,
			"provider-a",
			"account-a",
			"personal",
			"personal",
			1,
			models.FreshnessFresh,
			[]models.ServingVariant{modelReadSimpleVariant(t, "model-a", models.FreshnessFresh)},
		),
	})
	catalogSnapshot.Provenance = CatalogProvenance{}
	catalogRepository := &modelReadCatalogRepository{
		snapshot:  catalogSnapshot,
		transport: &modelReadTransportProbe{},
	}
	stateSnapshot, credentials := modelReadStateSnapshotWithCredentials(
		t,
		[]modelReadAccountSpec{{
			provider: "provider-a", account: "account-a", kind: "personal",
			scope: "personal", generation: 1,
		}},
	)
	stateRepository := &modelReadStateRepository{snapshot: stateSnapshot}
	resolver := &modelReadSemanticResolver{}
	useCase, err := NewModelReadUseCase(catalogRepository, stateRepository, resolver)
	if err != nil {
		t.Fatal(err)
	}
	result, err := useCase.Execute(context.Background())
	if err != nil || result.Rows == nil || len(result.Rows) != 0 ||
		result.OmittedVariants != 0 || !result.ModelCatalogRefreshRequired ||
		result.ModelCatalogIdentityConflicts != 0 {
		t.Fatalf("semantic failure result = %#v/%v", result, err)
	}
	if catalogRepository.loads != 1 || stateRepository.loads != 1 ||
		catalogRepository.commits != 0 || stateRepository.commits != 0 ||
		catalogRepository.transport.calls != 0 || catalogRepository.enqueues != 0 ||
		catalogRepository.workers != 0 || resolver.resolves != 1 {
		t.Fatalf(
			"semantic read side effects: catalog=%#v state=%#v resolves=%d",
			catalogRepository,
			stateRepository,
			resolver.resolves,
		)
	}
	for _, credential := range credentials {
		if !credential.disposed {
			t.Fatal("semantic failure did not dispose credential")
		}
	}
}

func TestModelReadUseCaseUsesHostPresentationOrder(t *testing.T) {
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
	variants := make([]models.ServingVariant, 0, len(want))
	for index := len(want) - 1; index >= 0; index-- {
		variants = append(variants, modelReadSimpleVariant(
			t,
			want[index],
			models.FreshnessFresh,
		))
	}
	catalogRepository := &modelReadCatalogRepository{snapshot: modelReadCatalogSnapshot(
		t,
		[]corecatalog.Snapshot{modelReadSnapshot(
			t,
			"presentation-provider",
			"presentation-account",
			"personal",
			"personal",
			1,
			models.FreshnessFresh,
			variants,
		)},
	)}
	stateSnapshot, credentials := modelReadStateSnapshotWithCredentials(
		t,
		[]modelReadAccountSpec{{
			provider: "presentation-provider", account: "presentation-account",
			kind: "personal", scope: "personal", generation: 1,
		}},
	)
	stateRepository := &modelReadStateRepository{snapshot: stateSnapshot}
	useCase, err := NewModelReadUseCase(
		catalogRepository,
		stateRepository,
		&modelReadSemanticResolver{},
	)
	if err != nil {
		t.Fatal(err)
	}
	result, err := useCase.Execute(context.Background())
	if err != nil || result.OmittedVariants != 0 {
		t.Fatal(err)
	}
	rows := result.Rows
	got := make([]string, len(rows))
	for index, row := range rows {
		got[index] = row.HostModelID.String()
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("presentation order = %#v, want %#v", got, want)
	}
	for index, credential := range credentials {
		if !credential.disposed {
			t.Fatalf("credential %d was not disposed", index)
		}
	}
}

func TestModelReadUseCaseAuthoritativeEmptyAndAllIneligibleAreEmpty(t *testing.T) {
	for _, test := range []struct {
		name     string
		snapshot CatalogSnapshot
		state    StateSnapshot
	}{
		{
			name: "authoritative empty",
			snapshot: modelReadCatalogSnapshot(t, []corecatalog.Snapshot{
				modelReadSnapshot(
					t,
					"provider-a",
					"account-a",
					"personal",
					"personal",
					1,
					models.FreshnessFresh,
					nil,
				),
			}),
			state: modelReadStateSnapshot(t, []modelReadAccountSpec{{
				provider: "provider-a", account: "account-a",
				kind: "personal", scope: "personal", generation: 1,
			}}),
		},
		{
			name: "all ineligible",
			snapshot: modelReadCatalogSnapshot(t, []corecatalog.Snapshot{
				modelReadSnapshot(
					t,
					"provider-a",
					"account-a",
					"personal",
					"personal",
					1,
					models.FreshnessFresh,
					[]models.ServingVariant{modelReadVariant(
						t,
						"hidden-inactive",
						"hidden-inactive",
						"hidden-inactive",
						"hidden-inactive",
						"",
						[]models.Capability{models.CapabilityText},
						0,
						0,
						models.FreshnessFresh,
					)},
				),
			}),
			state: modelReadStateSnapshot(t, []modelReadAccountSpec{{
				provider: "provider-a", account: "account-a",
				kind: "personal", scope: "personal", generation: 1,
				manualInactive: true,
			}}),
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			catalogRepository := &modelReadCatalogRepository{snapshot: test.snapshot}
			stateRepository := &modelReadStateRepository{snapshot: test.state}
			useCase, err := NewModelReadUseCase(
				catalogRepository,
				stateRepository,
				&modelReadSemanticResolver{},
			)
			if err != nil {
				t.Fatal(err)
			}
			result, err := useCase.Execute(context.Background())
			if err != nil || result.Rows == nil || len(result.Rows) != 0 ||
				result.OmittedVariants != 0 {
				t.Fatalf("empty result = %#v/%v", result, err)
			}
		})
	}
}

func TestModelReadUseCaseCarriesOmissionsWithoutCatalogUnavailable(t *testing.T) {
	olderConflict := modelReadVariant(
		t,
		"old-host",
		"conflict-model",
		"conflict-upstream",
		"conflict-family",
		"",
		[]models.Capability{models.CapabilityText},
		0,
		0,
		models.FreshnessFresh,
	)
	newerConflict := modelReadVariant(
		t,
		"new-host",
		"conflict-model",
		"conflict-upstream",
		"conflict-family",
		"",
		[]models.Capability{models.CapabilityText},
		0,
		0,
		models.FreshnessFresh,
	)
	healthy := modelReadVariant(
		t,
		"healthy-host",
		"healthy-model",
		"healthy-upstream",
		"healthy-family",
		"",
		[]models.Capability{models.CapabilityText},
		0,
		0,
		models.FreshnessFresh,
	)
	snapshots := []corecatalog.Snapshot{
		modelReadSnapshotAt(
			t,
			"provider-a",
			"account-a",
			"personal",
			"personal",
			1,
			models.FreshnessFresh,
			[]models.ServingVariant{olderConflict, healthy},
			"2026-07-30T00:00:00Z",
		),
		modelReadSnapshotAt(
			t,
			"provider-a",
			"account-b",
			"personal",
			"personal",
			1,
			models.FreshnessFresh,
			[]models.ServingVariant{newerConflict},
			"2026-07-30T00:00:00Z",
		),
	}
	catalogRepository := &modelReadCatalogRepository{
		snapshot:  modelReadCatalogSnapshot(t, snapshots),
		transport: &modelReadTransportProbe{},
	}
	stateSnapshot, credentials := modelReadStateSnapshotWithCredentials(
		t,
		[]modelReadAccountSpec{
			{provider: "provider-a", account: "account-a", kind: "personal", scope: "personal", generation: 1},
			{provider: "provider-a", account: "account-b", kind: "personal", scope: "personal", generation: 1},
		},
	)
	stateRepository := &modelReadStateRepository{snapshot: stateSnapshot}
	useCase, err := NewModelReadUseCase(
		catalogRepository,
		stateRepository,
		&modelReadSemanticResolver{},
	)
	if err != nil {
		t.Fatal(err)
	}
	result, err := useCase.Execute(context.Background())
	if err != nil || result.OmittedVariants != 1 || len(result.Rows) != 1 ||
		result.Rows[0].HostModelID.String() != "healthy-host" ||
		result.ModelCatalogIdentityConflicts != 0 {
		t.Fatalf("omission result = %#v, %v", result, err)
	}
	safe := fmt.Sprintf("%#v", result)
	for _, forbidden := range []string{
		"old-host", "new-host", "conflict-model", "account-a", "account-b",
		"SENTINEL_PRIVATE_CREDENTIAL",
	} {
		if strings.Contains(safe, forbidden) {
			t.Fatalf("omission result leaked %q: %q", forbidden, safe)
		}
	}
	if catalogRepository.loads != 1 || catalogRepository.commits != 0 ||
		catalogRepository.transport.calls != 0 || catalogRepository.enqueues != 0 ||
		catalogRepository.workers != 0 || stateRepository.loads != 1 ||
		stateRepository.commits != 0 {
		t.Fatalf("omission read mutated or used network: %#v/%#v", catalogRepository, stateRepository)
	}
	for index, credential := range credentials {
		if !credential.disposed {
			t.Fatalf("credential %d was not disposed", index)
		}
	}
}

func TestModelPresentationRowValidationIsTypedAndDetailFree(t *testing.T) {
	valid := modelReadValidRow(t)
	if err := valid.Validate(); err != nil {
		t.Fatal(err)
	}
	empty := ""
	zero := uint64(0)
	tests := []ModelPresentationRow{
		{},
		func() ModelPresentationRow {
			row := valid
			row.DisplayName = &empty
			return row
		}(),
		func() ModelPresentationRow {
			row := valid
			row.ContextTokenLimit = &zero
			return row
		}(),
		func() ModelPresentationRow {
			row := valid
			row.Capabilities = []models.Capability{models.CapabilityThinking}
			return row
		}(),
	}
	for index, row := range tests {
		err := row.Validate()
		if !errors.Is(err, ErrModelPresentationRowInvalid) ||
			err.Error() != "model_presentation_row_invalid" ||
			strings.Contains(err.Error(), "serving_variant") ||
			strings.Contains(err.Error(), "token_limit") {
			t.Fatalf("row %d error = %v", index, err)
		}
	}
}

func TestModelReadUseCaseFailuresAreTypedAndDetailFree(t *testing.T) {
	const sentinel = "SENTINEL /private/catalog.json raw provider error"
	validCatalog := modelReadCatalogSnapshot(t, []corecatalog.Snapshot{
		modelReadSnapshot(
			t,
			"provider-a",
			"account-a",
			"personal",
			"personal",
			1,
			models.FreshnessFresh,
			[]models.ServingVariant{modelReadVariant(
				t,
				"host-a",
				"provider-a",
				"upstream-a",
				"family-a",
				"",
				[]models.Capability{models.CapabilityText},
				0,
				0,
				models.FreshnessFresh,
			)},
		),
	})
	validState := modelReadStateSnapshot(t, []modelReadAccountSpec{{
		provider: "provider-a", account: "account-a",
		kind: "personal", scope: "personal", generation: 1,
	}})
	tests := []struct {
		name        string
		catalogRepo *modelReadCatalogRepository
		stateRepo   *modelReadStateRepository
	}{
		{
			name: "catalog repository detail",
			catalogRepo: &modelReadCatalogRepository{
				loadErr: errors.New(sentinel),
			},
			stateRepo: &modelReadStateRepository{},
		},
		{
			name: "state repository detail",
			catalogRepo: &modelReadCatalogRepository{
				snapshot: validCatalog,
			},
			stateRepo: &modelReadStateRepository{
				loadErr: errors.New(sentinel),
			},
		},
		{
			name:        "invalid catalog snapshot",
			catalogRepo: &modelReadCatalogRepository{},
			stateRepo:   &modelReadStateRepository{},
		},
		{
			name: "catalog not initialized",
			catalogRepo: &modelReadCatalogRepository{
				snapshot: CatalogSnapshot{
					Revision: 1,
					Catalog:  corecatalog.NewCatalog(),
				},
			},
			stateRepo: &modelReadStateRepository{snapshot: validState},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			useCase, err := NewModelReadUseCase(
				test.catalogRepo,
				test.stateRepo,
				&modelReadSemanticResolver{},
			)
			if err != nil {
				t.Fatal(err)
			}
			result, err := useCase.Execute(context.Background())
			if result.Rows != nil || result.OmittedVariants != 0 ||
				result.ModelCatalogIdentityConflicts != 0 ||
				!errors.Is(err, ErrCatalogUnavailable) ||
				err.Error() != "catalog_unavailable" ||
				strings.Contains(err.Error(), "SENTINEL") ||
				strings.Contains(err.Error(), "catalog.json") {
				t.Fatalf("safe failure = %#v/%v", result, err)
			}
		})
	}
}

func TestModelReadUseCaseInvocationValidation(t *testing.T) {
	var typedNilCatalog *modelReadCatalogRepository
	var typedNilState *modelReadStateRepository
	var typedNilSemantic *modelReadSemanticResolver
	validSemantic := &modelReadSemanticResolver{}
	if _, err := NewModelReadUseCase(nil, &modelReadStateRepository{}, validSemantic); !errors.Is(err, ErrModelReadUseCaseInvalid) {
		t.Fatal("nil catalog repository accepted")
	}
	if _, err := NewModelReadUseCase(&modelReadCatalogRepository{}, nil, validSemantic); !errors.Is(err, ErrModelReadUseCaseInvalid) {
		t.Fatal("nil state repository accepted")
	}
	if _, err := NewModelReadUseCase(typedNilCatalog, &modelReadStateRepository{}, validSemantic); !errors.Is(err, ErrModelReadUseCaseInvalid) {
		t.Fatal("typed-nil catalog repository accepted")
	}
	if _, err := NewModelReadUseCase(&modelReadCatalogRepository{}, typedNilState, validSemantic); !errors.Is(err, ErrModelReadUseCaseInvalid) {
		t.Fatal("typed-nil state repository accepted")
	}
	if _, err := NewModelReadUseCase(&modelReadCatalogRepository{}, &modelReadStateRepository{}, nil); !errors.Is(err, ErrModelReadUseCaseInvalid) {
		t.Fatal("nil semantic resolver accepted")
	}
	if _, err := NewModelReadUseCase(&modelReadCatalogRepository{}, &modelReadStateRepository{}, typedNilSemantic); !errors.Is(err, ErrModelReadUseCaseInvalid) {
		t.Fatal("typed-nil semantic resolver accepted")
	}

	fixture := newModelReadFixture(t)
	if result, err := fixture.useCase.Execute(nil); result.Rows != nil ||
		result.OmittedVariants != 0 ||
		result.ModelCatalogIdentityConflicts != 0 ||
		!errors.Is(err, ErrModelReadUseCaseInvalid) {
		t.Fatalf("nil context result = %#v/%v", result, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if result, err := fixture.useCase.Execute(ctx); result.Rows != nil ||
		result.OmittedVariants != 0 ||
		result.ModelCatalogIdentityConflicts != 0 ||
		!errors.Is(err, ErrModelReadUseCaseInvalid) {
		t.Fatalf("canceled context result = %#v/%v", result, err)
	}
	if fixture.catalogRepo.loads != 0 || fixture.stateRepo.loads != 0 {
		t.Fatal("invalid invocation reached repositories")
	}
	var nilUseCase *ModelReadUseCase
	if result, err := nilUseCase.Execute(context.Background()); result.Rows != nil ||
		result.OmittedVariants != 0 ||
		result.ModelCatalogIdentityConflicts != 0 ||
		!errors.Is(err, ErrModelReadUseCaseInvalid) {
		t.Fatalf("nil receiver result = %#v/%v", result, err)
	}
}

func newModelReadFixture(t *testing.T) modelReadFixture {
	t.Helper()
	variantA := modelReadVariant(
		t,
		"host-a",
		"provider-a",
		"upstream-a",
		"family-a",
		"",
		[]models.Capability{models.CapabilityText},
		0,
		25,
		models.FreshnessFresh,
	)
	variantBFresh := modelReadVariant(
		t,
		"host-b",
		"provider-b",
		"upstream-b",
		"family-b",
		"Model B",
		[]models.Capability{models.CapabilityThinking, models.CapabilityText},
		100,
		0,
		models.FreshnessFresh,
	)
	variantBStale := modelReadVariant(
		t,
		"host-b",
		"provider-b",
		"upstream-b",
		"family-b",
		"",
		[]models.Capability{models.CapabilityText, models.CapabilityImageInput},
		0,
		50,
		models.FreshnessStale,
	)
	variantC := modelReadVariant(
		t,
		"host-c",
		"provider-c",
		"upstream-c",
		"family-c",
		"Model C",
		[]models.Capability{models.CapabilityText},
		200,
		0,
		models.FreshnessFresh,
	)
	alphaVariant := modelReadVariant(
		t,
		"host-z",
		"provider-alpha",
		"upstream-alpha",
		"family-alpha",
		"",
		[]models.Capability{models.CapabilityText},
		0,
		0,
		models.FreshnessFresh,
	)
	snapshots := []corecatalog.Snapshot{
		modelReadSnapshot(
			t,
			"zeta-provider",
			"account-hidden-scope",
			"personal",
			"catalog-scope",
			1,
			models.FreshnessFresh,
			[]models.ServingVariant{modelReadSimpleVariant(
				t,
				"hidden-scope",
				models.FreshnessFresh,
			)},
		),
		modelReadSnapshot(
			t,
			"zeta-provider",
			"account-hidden-unusable",
			"personal",
			"personal",
			1,
			models.FreshnessFresh,
			[]models.ServingVariant{modelReadSimpleVariant(
				t,
				"hidden-unusable",
				models.FreshnessFresh,
			)},
		),
		modelReadSnapshot(
			t,
			"zeta-provider",
			"account-hidden-setup",
			"personal",
			"personal",
			1,
			models.FreshnessFresh,
			[]models.ServingVariant{modelReadSimpleVariant(
				t,
				"hidden-setup",
				models.FreshnessFresh,
			)},
		),
		modelReadSnapshot(
			t,
			"zeta-provider",
			"account-hidden-auth",
			"personal",
			"personal",
			1,
			models.FreshnessFresh,
			[]models.ServingVariant{modelReadSimpleVariant(
				t,
				"hidden-auth",
				models.FreshnessFresh,
			)},
		),
		modelReadSnapshot(
			t,
			"zeta-provider",
			"account-hidden-inactive",
			"personal",
			"personal",
			1,
			models.FreshnessFresh,
			[]models.ServingVariant{modelReadSimpleVariant(
				t,
				"hidden-inactive",
				models.FreshnessFresh,
			)},
		),
		modelReadSnapshot(
			t,
			"zeta-provider",
			"account-empty",
			"personal",
			"personal",
			1,
			models.FreshnessFresh,
			nil,
		),
		modelReadSnapshot(
			t,
			"zeta-provider",
			"account-zeta-b",
			"other-kind",
			"project-zeta",
			1,
			models.FreshnessStale,
			[]models.ServingVariant{variantBStale},
		),
		modelReadSnapshot(
			t,
			"zeta-provider",
			"account-zeta-a",
			"personal",
			"personal",
			1,
			models.FreshnessFresh,
			[]models.ServingVariant{variantC, variantBFresh, variantA},
		),
		modelReadSnapshot(
			t,
			"alpha-provider",
			"account-alpha",
			"personal",
			"personal",
			1,
			models.FreshnessFresh,
			[]models.ServingVariant{alphaVariant},
		),
	}
	catalogSnapshot := modelReadCatalogSnapshot(t, snapshots)
	specs := []modelReadAccountSpec{
		{
			provider: "zeta-provider", account: "account-hidden-scope",
			kind: "personal", scope: "state-scope", generation: 1,
		},
		{
			provider: "zeta-provider", account: "account-hidden-unusable",
			kind: "personal", scope: "personal", generation: 1,
			unusableCredential: true,
		},
		{
			provider: "zeta-provider", account: "account-hidden-setup",
			kind: "personal", scope: "personal", generation: 1,
			setupIncomplete: true,
		},
		{
			provider: "zeta-provider", account: "account-hidden-auth",
			kind: "personal", scope: "personal", generation: 1,
			authenticationNotReady: true,
		},
		{
			provider: "zeta-provider", account: "account-hidden-inactive",
			kind: "personal", scope: "personal", generation: 1,
			manualInactive: true,
		},
		{
			provider: "zeta-provider", account: "account-empty",
			kind: "personal", scope: "personal", generation: 1,
		},
		{
			provider: "zeta-provider", account: "account-zeta-b",
			kind: "other-kind", scope: "project-zeta", generation: 1,
		},
		{
			provider: "zeta-provider", account: "account-zeta-a",
			kind: "personal", scope: "personal", generation: 2,
		},
		{
			provider: "alpha-provider", account: "account-alpha",
			kind: "personal", scope: "personal", generation: 1,
		},
	}
	stateSnapshot, credentials := modelReadStateSnapshotWithCredentials(t, specs)
	catalogRepository := &modelReadCatalogRepository{
		snapshot:  catalogSnapshot,
		transport: &modelReadTransportProbe{},
	}
	stateRepository := &modelReadStateRepository{snapshot: stateSnapshot}
	useCase, err := NewModelReadUseCase(
		catalogRepository,
		stateRepository,
		&modelReadSemanticResolver{},
	)
	if err != nil {
		t.Fatal(err)
	}
	return modelReadFixture{
		useCase: useCase, catalogRepo: catalogRepository,
		stateRepo: stateRepository, credentials: credentials,
	}
}

type modelReadAccountSpec struct {
	provider               string
	account                string
	kind                   string
	scope                  string
	generation             uint64
	manualInactive         bool
	authenticationNotReady bool
	setupIncomplete        bool
	unusableCredential     bool
	typedNilCredential     bool
}

func modelReadStateSnapshot(
	t *testing.T,
	specs []modelReadAccountSpec,
) StateSnapshot {
	t.Helper()
	snapshot, _ := modelReadStateSnapshotWithCredentials(t, specs)
	return snapshot
}

func modelReadStateSnapshotWithCredentials(
	t *testing.T,
	specs []modelReadAccountSpec,
) (StateSnapshot, []*modelReadCredential) {
	t.Helper()
	stateAccounts := make([]StateAccount, 0, len(specs))
	credentials := make([]*modelReadCredential, 0, len(specs))
	for _, spec := range specs {
		providerID, err := accounts.ParseProviderID(spec.provider)
		if err != nil {
			t.Fatal(err)
		}
		accountID, err := accounts.ParseAccountID(spec.account)
		if err != nil {
			t.Fatal(err)
		}
		kind, err := accounts.ParseAccountKind(spec.kind)
		if err != nil {
			t.Fatal(err)
		}
		scope, err := accounts.ParseScopeKey(spec.scope)
		if err != nil {
			t.Fatal(err)
		}
		label, err := accounts.ParseDisplayLabel("Model read fixture")
		if err != nil {
			t.Fatal(err)
		}
		generation, err := accounts.NewGeneration(spec.generation)
		if err != nil {
			t.Fatal(err)
		}
		authentication := accounts.AuthenticationReady
		if spec.authenticationNotReady {
			authentication = accounts.AuthenticationReauthRequired
		}
		setup := accounts.SetupReady
		reason := accounts.SetupReason("")
		if spec.setupIncomplete {
			setup = accounts.SetupIncomplete
			reason = accounts.SetupReasonScopeUnavailable
		}
		timestamp := modelReadTimestamp(t, "2026-07-30T00:00:00Z")
		credential := &modelReadCredential{
			sentinel: "SENTINEL_PRIVATE_CREDENTIAL",
			unusable: spec.unusableCredential,
		}
		var credentialValue ProviderCredential = credential
		if spec.typedNilCredential {
			var typedNil *modelReadCredential
			credentialValue = typedNil
		} else {
			credentials = append(credentials, credential)
		}
		stateAccounts = append(stateAccounts, StateAccount{
			Account: accounts.Account{
				ID: accountID, ProviderID: providerID, Kind: kind, ScopeKey: scope,
				DisplayLabel: label, ManualInactive: spec.manualInactive,
				AuthenticationState: authentication, SetupState: setup,
				SetupReason: reason, CredentialGeneration: generation,
				CreatedAt: timestamp, UpdatedAt: timestamp,
			},
			Credential: credentialValue,
		})
	}
	return StateSnapshot{
		SchemaVersion: 1,
		Revision:      1, Accounts: stateAccounts,
		PlatformCredentials: []PlatformCredential{},
	}, credentials
}

func modelReadCatalogSnapshot(
	t *testing.T,
	snapshots []corecatalog.Snapshot,
) CatalogSnapshot {
	t.Helper()
	catalog := corecatalog.NewCatalog()
	for _, snapshot := range snapshots {
		if err := catalog.Put(snapshot); err != nil {
			t.Fatal(err)
		}
	}
	revision, err := ParseModelCatalogSemanticRevision("model-catalog-v1")
	if err != nil {
		t.Fatal(err)
	}
	digest, err := ParseCatalogSnapshotDigest("sha256:" + strings.Repeat("0", 64))
	if err != nil {
		t.Fatal(err)
	}
	bindings := make([]CatalogProvenanceBinding, 0, len(snapshots))
	for _, snapshot := range snapshots {
		binding, bindingErr := NewCatalogProvenanceBinding(
			snapshot.Owner(),
			revision,
			snapshot.CredentialGeneration(),
			snapshot.FetchedAt(),
			digest,
		)
		if bindingErr != nil {
			t.Fatal(bindingErr)
		}
		bindings = append(bindings, binding)
	}
	provenance, err := NewCatalogProvenance(CatalogProvenanceDocumentValid, bindings)
	if err != nil {
		t.Fatal(err)
	}
	return CatalogSnapshot{Revision: 1, Catalog: catalog, Provenance: provenance}
}

func modelReadSnapshot(
	t *testing.T,
	providerValue string,
	accountValue string,
	kindValue string,
	scopeValue string,
	generationValue uint64,
	freshness models.Freshness,
	variantValues []models.ServingVariant,
) corecatalog.Snapshot {
	return modelReadSnapshotAt(
		t,
		providerValue,
		accountValue,
		kindValue,
		scopeValue,
		generationValue,
		freshness,
		variantValues,
		"2026-07-30T00:00:00Z",
	)
}

func modelReadSnapshotAt(
	t *testing.T,
	providerValue string,
	accountValue string,
	kindValue string,
	scopeValue string,
	generationValue uint64,
	freshness models.Freshness,
	variantValues []models.ServingVariant,
	fetchedAt string,
) corecatalog.Snapshot {
	t.Helper()
	providerID, err := accounts.ParseProviderID(providerValue)
	if err != nil {
		t.Fatal(err)
	}
	accountID, err := accounts.ParseAccountID(accountValue)
	if err != nil {
		t.Fatal(err)
	}
	kind, err := accounts.ParseAccountKind(kindValue)
	if err != nil {
		t.Fatal(err)
	}
	scope, err := accounts.ParseScopeKey(scopeValue)
	if err != nil {
		t.Fatal(err)
	}
	owner, err := corecatalog.NewOwner(providerID, accountID, kind, scope)
	if err != nil {
		t.Fatal(err)
	}
	generation, err := accounts.NewGeneration(generationValue)
	if err != nil {
		t.Fatal(err)
	}
	variants, err := models.NewServingVariants(variantValues)
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := corecatalog.NewSnapshot(
		owner,
		generation,
		modelReadTimestamp(t, fetchedAt),
		freshness,
		variants,
	)
	if err != nil {
		t.Fatal(err)
	}
	return snapshot
}

func modelReadVariant(
	t *testing.T,
	hostValue string,
	providerValue string,
	upstreamValue string,
	familyValue string,
	displayValue string,
	capabilities []models.Capability,
	contextValue uint64,
	outputValue uint64,
	freshness models.Freshness,
) models.ServingVariant {
	t.Helper()
	hostID, err := models.ParseHostModelID(hostValue)
	if err != nil {
		t.Fatal(err)
	}
	providerID, err := models.ParseProviderModelID(providerValue)
	if err != nil {
		t.Fatal(err)
	}
	upstreamID, err := models.ParseUpstreamExecutionModelID(upstreamValue)
	if err != nil {
		t.Fatal(err)
	}
	familyID, err := models.ParseFamilyID(familyValue)
	if err != nil {
		t.Fatal(err)
	}
	display := models.AbsentDisplayName()
	if displayValue != "" {
		display, err = models.ParseDisplayName(displayValue)
		if err != nil {
			t.Fatal(err)
		}
	}
	contextLimit := models.AbsentTokenLimit()
	if contextValue != 0 {
		contextLimit, err = models.NewTokenLimit(contextValue)
		if err != nil {
			t.Fatal(err)
		}
	}
	outputLimit := models.AbsentTokenLimit()
	if outputValue != 0 {
		outputLimit, err = models.NewTokenLimit(outputValue)
		if err != nil {
			t.Fatal(err)
		}
	}
	variant, err := models.NewServingVariant(models.ServingVariantInput{
		HostModelID: hostID, ProviderModelID: providerID,
		UpstreamExecutionModelID: upstreamID, FamilyID: familyID,
		DisplayName: display, Capabilities: capabilities,
		ContextTokenLimit: contextLimit, OutputTokenLimit: outputLimit,
		Freshness: freshness,
	})
	if err != nil {
		t.Fatal(err)
	}
	return variant
}

func modelReadSimpleVariant(
	t *testing.T,
	value string,
	freshness models.Freshness,
) models.ServingVariant {
	t.Helper()
	return modelReadVariant(
		t,
		value,
		value,
		value,
		"family-hidden",
		"",
		[]models.Capability{models.CapabilityText},
		0,
		0,
		freshness,
	)
}

func modelReadValidRow(t *testing.T) ModelPresentationRow {
	t.Helper()
	variant := modelReadVariant(
		t,
		"host-valid",
		"provider-valid",
		"upstream-valid",
		"family-valid",
		"Valid model",
		[]models.Capability{models.CapabilityText},
		100,
		50,
		models.FreshnessFresh,
	)
	providerID, err := accounts.ParseProviderID("provider-valid")
	if err != nil {
		t.Fatal(err)
	}
	display, _ := variant.DisplayName().Value()
	contextLimit, _ := variant.ContextTokenLimit().Value()
	outputLimit, _ := variant.OutputTokenLimit().Value()
	return ModelPresentationRow{
		ProviderID: providerID, HostModelID: variant.HostModelID(),
		ProviderModelID:          variant.ProviderModelID(),
		UpstreamExecutionModelID: variant.UpstreamExecutionModelID(),
		FamilyID:                 variant.FamilyID(), DisplayName: &display,
		Capabilities: variant.Capabilities(), ContextTokenLimit: &contextLimit,
		OutputTokenLimit: &outputLimit, Freshness: variant.Freshness(),
	}
}

func modelReadTimestamp(t *testing.T, value string) accounts.Timestamp {
	t.Helper()
	timestamp, err := accounts.ParseTimestamp(value)
	if err != nil {
		t.Fatal(err)
	}
	return timestamp
}

func modelReadRowGolden(row ModelPresentationRow) string {
	display := "-"
	if row.DisplayName != nil {
		display = *row.DisplayName
	}
	contextLimit := "-"
	if row.ContextTokenLimit != nil {
		contextLimit = strconv.FormatUint(*row.ContextTokenLimit, 10)
	}
	outputLimit := "-"
	if row.OutputTokenLimit != nil {
		outputLimit = strconv.FormatUint(*row.OutputTokenLimit, 10)
	}
	capabilities := make([]string, len(row.Capabilities))
	for index, capability := range row.Capabilities {
		capabilities[index] = string(capability)
	}
	return strings.Join([]string{
		row.ProviderID.String(),
		row.HostModelID.String(),
		row.ProviderModelID.String(),
		row.UpstreamExecutionModelID.String(),
		row.FamilyID.String(),
		"display=" + display,
		"capabilities=" + strings.Join(capabilities, ","),
		"context=" + contextLimit,
		"output=" + outputLimit,
		"freshness=" + string(row.Freshness),
	}, "|")
}

func (credential *modelReadCredential) Usable() bool {
	return credential != nil && !credential.unusable
}

func TestModelReadUseCase_TypedNilCredentialFailsClosed(t *testing.T) {
	catalogSnapshot := modelReadCatalogSnapshot(t, []corecatalog.Snapshot{
		modelReadSnapshot(
			t,
			"zeta-provider",
			"account-healthy",
			"personal",
			"personal",
			1,
			models.FreshnessFresh,
			[]models.ServingVariant{modelReadSimpleVariant(t, "host-healthy", models.FreshnessFresh)},
		),
	})
	stateSnapshot, creds := modelReadStateSnapshotWithCredentials(t, []modelReadAccountSpec{
		{
			provider: "zeta-provider", account: "account-healthy",
			kind: "personal", scope: "personal", generation: 1,
		},
		{
			provider: "zeta-provider", account: "account-typed-nil",
			kind: "personal", scope: "personal", generation: 1,
			typedNilCredential: true,
		},
	})
	catalogRepo := &modelReadCatalogRepository{snapshot: catalogSnapshot, transport: &modelReadTransportProbe{}}
	stateRepo := &modelReadStateRepository{snapshot: stateSnapshot}
	readUC, err := NewModelReadUseCase(catalogRepo, stateRepo, &modelReadSemanticResolver{})
	if err != nil {
		t.Fatal(err)
	}
	assertTypedNilIntact := func(step string) {
		t.Helper()
		cred := stateRepo.snapshot.Accounts[1].Credential
		if cred == nil || !nilProviderCredential(cred) {
			t.Fatalf("%s: expected fixture to retain typed-nil ProviderCredential interface, got %#v", step, cred)
		}
	}

	assertTypedNilIntact("before ModelReadUseCase.Execute")
	if _, err := readUC.Execute(context.Background()); !errors.Is(err, ErrCatalogUnavailable) {
		t.Fatalf("ModelReadUseCase.Execute() err = %v, want ErrCatalogUnavailable", err)
	}
	if len(creds) != 1 || !creds[0].disposed {
		t.Fatal("healthy sibling credential was not disposed on typed-nil fail-closed error")
	}

	projUC, err := NewModelServingProjectionUseCase(catalogRepo, stateRepo, &modelReadSemanticResolver{})
	if err != nil {
		t.Fatal(err)
	}
	assertTypedNilIntact("before ModelServingProjectionUseCase.Execute")
	if _, err := projUC.Execute(context.Background()); !errors.Is(err, ErrCatalogUnavailable) {
		t.Fatalf("ModelServingProjectionUseCase.Execute() err = %v, want ErrCatalogUnavailable", err)
	}
	assertTypedNilIntact("before ModelServingProjectionUseCase.ExecuteForChat")
	if _, err := projUC.ExecuteForChat(context.Background()); !errors.Is(err, ErrCatalogUnavailable) {
		t.Fatalf("ModelServingProjectionUseCase.ExecuteForChat() err = %v, want ErrCatalogUnavailable", err)
	}
}

func TestModelReadUseCaseExecuteWithStateBorrowingAndValidation(t *testing.T) {
	catalogSnap := modelReadCatalogSnapshot(t, []corecatalog.Snapshot{
		modelReadSnapshot(
			t,
			"provider-a",
			"account-a",
			"personal",
			"personal",
			1,
			models.FreshnessFresh,
			[]models.ServingVariant{modelReadVariant(
				t,
				"host-a",
				"provider-a",
				"upstream-a",
				"family-a",
				"Host A",
				[]models.Capability{models.CapabilityText},
				0,
				0,
				models.FreshnessFresh,
			)},
		),
	})

	t.Run("success borrows snapshot without reloading or disposing state", func(t *testing.T) {
		stateSnap, creds := modelReadStateSnapshotWithCredentials(t, []modelReadAccountSpec{{
			provider: "provider-a", account: "account-a",
			kind: "personal", scope: "personal", generation: 1,
		}})
		t.Cleanup(func() { stateSnap.Dispose() })

		catalogRepo := &modelReadCatalogRepository{snapshot: catalogSnap}
		stateRepo := &modelReadStateRepository{loadErr: errors.New("state repository must not be called")}
		useCase, err := NewModelReadUseCase(catalogRepo, stateRepo, &modelReadSemanticResolver{})
		if err != nil {
			t.Fatal(err)
		}

		result, err := useCase.ExecuteWithState(context.Background(), stateSnap)
		if err != nil {
			t.Fatalf("ExecuteWithState() error = %v", err)
		}
		if len(result.Rows) != 1 || result.Rows[0].HostModelID.String() != "host-a" {
			t.Fatalf("unexpected rows: %+v", result.Rows)
		}
		if catalogRepo.loads != 1 || stateRepo.loads != 0 {
			t.Fatalf("loads = catalog:%d state:%d, want 1/0", catalogRepo.loads, stateRepo.loads)
		}
		if creds[0].disposed {
			t.Fatal("ExecuteWithState disposed caller-owned credential on success")
		}
	})

	t.Run("catalog error still borrows snapshot without disposing", func(t *testing.T) {
		stateSnap, creds := modelReadStateSnapshotWithCredentials(t, []modelReadAccountSpec{{
			provider: "provider-a", account: "account-a",
			kind: "personal", scope: "personal", generation: 1,
		}})
		t.Cleanup(func() { stateSnap.Dispose() })

		catalogRepo := &modelReadCatalogRepository{loadErr: errors.New("catalog read failed")}
		stateRepo := &modelReadStateRepository{loadErr: errors.New("state repository must not be called")}
		useCase, err := NewModelReadUseCase(catalogRepo, stateRepo, &modelReadSemanticResolver{})
		if err != nil {
			t.Fatal(err)
		}

		if _, err := useCase.ExecuteWithState(context.Background(), stateSnap); !errors.Is(err, ErrCatalogUnavailable) {
			t.Fatalf("ExecuteWithState() err = %v, want ErrCatalogUnavailable", err)
		}
		if catalogRepo.loads != 1 || stateRepo.loads != 0 {
			t.Fatalf("loads = catalog:%d state:%d, want 1/0", catalogRepo.loads, stateRepo.loads)
		}
		if creds[0].disposed {
			t.Fatal("ExecuteWithState disposed caller-owned credential on catalog error")
		}
	})

	t.Run("absent and invalid snapshots fail before catalog or state access", func(t *testing.T) {
		typedNilState, creds := modelReadStateSnapshotWithCredentials(t, []modelReadAccountSpec{
			{provider: "provider-a", account: "account-a", kind: "personal", scope: "personal", generation: 1},
			{provider: "provider-a", account: "account-b", kind: "personal", scope: "personal", generation: 1},
		})
		var typedNilCred *modelReadCredential
		typedNilState.Accounts[1].Credential = typedNilCred
		t.Cleanup(func() { creds[0].Dispose() })

		cases := []struct {
			name     string
			snapshot StateSnapshot
		}{
			{"absent_revision_zero", StateSnapshot{}},
			{"invalid_schema_version", StateSnapshot{SchemaVersion: 99, Revision: 1}},
			{"typed_nil_credential", typedNilState},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				catalogRepo := &modelReadCatalogRepository{snapshot: catalogSnap}
				stateRepo := &modelReadStateRepository{}
				useCase, err := NewModelReadUseCase(catalogRepo, stateRepo, &modelReadSemanticResolver{})
				if err != nil {
					t.Fatal(err)
				}
				if _, err := useCase.ExecuteWithState(context.Background(), tc.snapshot); !errors.Is(err, ErrModelReadUseCaseInvalid) {
					t.Fatalf("ExecuteWithState() err = %v, want ErrModelReadUseCaseInvalid", err)
				}
				if catalogRepo.loads != 0 || stateRepo.loads != 0 {
					t.Fatalf("loads = catalog:%d state:%d, want 0/0", catalogRepo.loads, stateRepo.loads)
				}
			})
		}
		if creds[0].disposed {
			t.Fatal("ExecuteWithState disposed caller-owned credential on invalid snapshot")
		}
	})

	t.Run("Execute retains catalog-first error ordering", func(t *testing.T) {
		catalogRepo := &modelReadCatalogRepository{loadErr: errors.New("catalog unavailable")}
		stateRepo := &modelReadStateRepository{loadErr: errors.New("state unavailable")}
		useCase, err := NewModelReadUseCase(catalogRepo, stateRepo, &modelReadSemanticResolver{})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := useCase.Execute(context.Background()); !errors.Is(err, ErrCatalogUnavailable) {
			t.Fatalf("Execute() err = %v, want ErrCatalogUnavailable", err)
		}
		if catalogRepo.loads != 1 || stateRepo.loads != 0 {
			t.Fatalf("Execute() loads = catalog:%d state:%d, want 1/0", catalogRepo.loads, stateRepo.loads)
		}
	})
}
