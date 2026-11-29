package app

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"

	"github.com/abenzerps/w8ro/internal/core/accounts"
	corecatalog "github.com/abenzerps/w8ro/internal/core/catalog"
	"github.com/abenzerps/w8ro/internal/core/models"
)

func TestModelServingProjectionGlobalCollisionOmissionAndDeterminism(t *testing.T) {
	firstProviderFirstOwner := modelReadSnapshot(
		t,
		"provider-a",
		"account-a1",
		"personal",
		"personal",
		1,
		models.FreshnessFresh,
		[]models.ServingVariant{
			modelServingVariant(t, "merged-host", "merged-model"),
			modelServingVariant(t, "cross-host", "cross-a"),
			modelServingVariant(t, "same-host", "same-a"),
			modelServingVariant(t, "healthy-a", "healthy-a"),
		},
	)
	firstProviderSecondOwner := modelReadSnapshot(
		t,
		"provider-a",
		"account-a2",
		"personal",
		"personal",
		1,
		models.FreshnessFresh,
		[]models.ServingVariant{
			modelServingVariant(t, "merged-host", "merged-model"),
			modelServingVariant(t, "same-host", "same-b"),
		},
	)
	secondProviderOwner := modelReadSnapshot(
		t,
		"provider-b",
		"account-b1",
		"personal",
		"personal",
		1,
		models.FreshnessFresh,
		[]models.ServingVariant{
			modelServingVariant(t, "cross-host", "cross-b"),
			modelServingVariant(t, "healthy-b", "healthy-b"),
		},
	)
	snapshots := []corecatalog.Snapshot{
		firstProviderFirstOwner,
		firstProviderSecondOwner,
		secondProviderOwner,
	}
	accountSpecs := []modelReadAccountSpec{
		{provider: "provider-a", account: "account-a1", kind: "personal", scope: "personal", generation: 1},
		{provider: "provider-a", account: "account-a2", kind: "personal", scope: "personal", generation: 1},
		{provider: "provider-b", account: "account-b1", kind: "personal", scope: "personal", generation: 1},
	}

	forward, forwardRepos, forwardCredentials := executeModelServingFixture(
		t,
		snapshots,
		accountSpecs,
	)
	reverseSnapshots := []corecatalog.Snapshot{
		secondProviderOwner,
		firstProviderSecondOwner,
		firstProviderFirstOwner,
	}
	reverseSpecs := []modelReadAccountSpec{
		accountSpecs[2],
		accountSpecs[1],
		accountSpecs[0],
	}
	reverse, reverseRepos, reverseCredentials := executeModelServingFixture(
		t,
		reverseSnapshots,
		reverseSpecs,
	)

	want := []string{
		"healthy-a|provider-a|healthy-a|owners=1",
		"healthy-b|provider-b|healthy-b|owners=1",
		"merged-host|provider-a|merged-model|owners=2",
	}
	if got := modelServingGolden(forward); !reflect.DeepEqual(got, want) {
		t.Fatalf("final projection = %#v, want %#v", got, want)
	}
	if got := modelServingGolden(reverse); !reflect.DeepEqual(got, want) {
		t.Fatalf("reverse projection = %#v, want %#v", got, want)
	}
	if forward.OmittedVariants() != 0 || reverse.OmittedVariants() != 0 {
		t.Fatalf(
			"provider-local merge omissions = %d/%d, want 0/0",
			forward.OmittedVariants(),
			reverse.OmittedVariants(),
		)
	}
	if forward.ModelCatalogIdentityConflicts() != 2 ||
		reverse.ModelCatalogIdentityConflicts() != 2 {
		t.Fatalf(
			"identity conflicts = %d/%d, want 2/2 unique host groups",
			forward.ModelCatalogIdentityConflicts(),
			reverse.ModelCatalogIdentityConflicts(),
		)
	}
	for _, hostValue := range []string{"cross-host", "same-host"} {
		host, err := models.ParseHostModelID(hostValue)
		if err != nil {
			t.Fatal(err)
		}
		if forward.HostDisposition(host) != ModelHostIdentityConflict ||
			reverse.HostDisposition(host) != ModelHostIdentityConflict {
			t.Fatalf(
				"conflict disposition for %q = %v/%v",
				hostValue,
				forward.HostDisposition(host),
				reverse.HostDisposition(host),
			)
		}
	}
	healthyHost, _ := models.ParseHostModelID("healthy-a")
	unknownHost, _ := models.ParseHostModelID("truly-unknown")
	if forward.HostDisposition(healthyHost) != ModelHostServing ||
		forward.HostDisposition(unknownHost) != ModelHostUnknown {
		t.Fatalf(
			"non-conflict dispositions = healthy:%v unknown:%v",
			forward.HostDisposition(healthyHost),
			forward.HostDisposition(unknownHost),
		)
	}
	if len(forward.Accounts()) != 3 || len(forward.Variants()) != 3 {
		t.Fatalf(
			"projection facts = accounts:%d variants:%d",
			len(forward.Accounts()),
			len(forward.Variants()),
		)
	}
	wantExecutions := []string{
		"healthy-a|account-a1|healthy-a-upstream|healthy-a-family",
		"healthy-b|account-b1|healthy-b-upstream|healthy-b-family",
		"merged-host|account-a1|merged-model-upstream|merged-model-family",
		"merged-host|account-a2|merged-model-upstream|merged-model-family",
	}
	if got := modelServingExecutionGolden(forward); !reflect.DeepEqual(got, wantExecutions) {
		t.Fatalf("execution facts = %#v, want %#v", got, wantExecutions)
	}
	if got := modelServingExecutionGolden(reverse); !reflect.DeepEqual(got, wantExecutions) {
		t.Fatalf("reverse execution facts = %#v, want %#v", got, wantExecutions)
	}
	wantAccounts := []string{
		"account-a1|serving=true",
		"account-a2|serving=true",
		"account-b1|serving=true",
	}
	if got := modelServingAccountGolden(forward); !reflect.DeepEqual(got, wantAccounts) {
		t.Fatalf("account facts = %#v, want %#v", got, wantAccounts)
	}
	if got := modelServingAccountGolden(reverse); !reflect.DeepEqual(got, wantAccounts) {
		t.Fatalf("reverse account facts = %#v, want %#v", got, wantAccounts)
	}
	seenHosts := make(map[models.HostModelID]struct{})
	for _, candidate := range forward.Variants() {
		host := candidate.Variant().HostModelID()
		if _, duplicate := seenHosts[host]; duplicate {
			t.Fatalf("duplicate final host %q", host.String())
		}
		seenHosts[host] = struct{}{}
	}
	assertModelServingReadOnly(t, forwardRepos, forwardCredentials, 2)
	assertModelServingReadOnly(t, reverseRepos, reverseCredentials, 2)
}

func TestModelServingProjectionAppliesSemanticEligibilityBeforeGlobalCollision(t *testing.T) {
	ineligible := modelReadSnapshot(
		t,
		"provider-a",
		"account-a",
		"personal",
		"personal",
		1,
		models.FreshnessFresh,
		[]models.ServingVariant{modelServingVariant(t, "shared-host", "model-a")},
	)
	eligible := modelReadSnapshot(
		t,
		"provider-b",
		"account-b",
		"personal",
		"personal",
		1,
		models.FreshnessFresh,
		[]models.ServingVariant{modelServingVariant(t, "shared-host", "model-b")},
	)
	catalogSnapshot := modelReadCatalogSnapshot(
		t,
		[]corecatalog.Snapshot{ineligible, eligible},
	)
	eligibleBinding, found := catalogSnapshot.Provenance.Binding(eligible.Owner())
	if !found {
		t.Fatal("eligible binding missing")
	}
	provenance, err := NewCatalogProvenance(
		CatalogProvenanceDocumentValid,
		[]CatalogProvenanceBinding{eligibleBinding},
	)
	if err != nil {
		t.Fatal(err)
	}
	catalogSnapshot.Provenance = provenance
	catalogRepository := &modelReadCatalogRepository{
		snapshot:  catalogSnapshot,
		transport: &modelReadTransportProbe{},
	}
	stateSnapshot, credentials := modelReadStateSnapshotWithCredentials(
		t,
		[]modelReadAccountSpec{
			{provider: "provider-a", account: "account-a", kind: "personal", scope: "personal", generation: 1},
			{provider: "provider-b", account: "account-b", kind: "personal", scope: "personal", generation: 1},
		},
	)
	stateRepository := &modelReadStateRepository{snapshot: stateSnapshot}
	semantic := &modelReadSemanticResolver{}
	useCase, err := NewModelServingProjectionUseCase(
		catalogRepository,
		stateRepository,
		semantic,
	)
	if err != nil {
		t.Fatal(err)
	}
	projection, err := useCase.Execute(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"shared-host|provider-b|model-b|owners=1"}
	if got := modelServingGolden(projection); !reflect.DeepEqual(got, want) {
		t.Fatalf("semantic-first projection = %#v, want %#v", got, want)
	}
	sharedHost, _ := models.ParseHostModelID("shared-host")
	if projection.ModelCatalogIdentityConflicts() != 0 ||
		projection.ModelCatalogRefreshRequired() ||
		projection.HostDisposition(sharedHost) != ModelHostServing {
		t.Fatalf(
			"collision relevance = conflicts:%d refresh:%v disposition:%v",
			projection.ModelCatalogIdentityConflicts(),
			projection.ModelCatalogRefreshRequired(),
			projection.HostDisposition(sharedHost),
		)
	}
	assertModelServingReadOnly(
		t,
		modelServingFixtureRepositories{
			catalog:  catalogRepository,
			state:    stateRepository,
			semantic: semantic,
		},
		credentials,
		2,
	)
}

func TestModelServingProjectionIdentityConflictPrecedesDiagnosticRefresh(t *testing.T) {
	first := modelReadSnapshot(
		t,
		"provider-a",
		"account-a",
		"personal",
		"personal",
		1,
		models.FreshnessFresh,
		[]models.ServingVariant{modelServingVariant(t, "shared-host", "model-a")},
	)
	second := modelReadSnapshot(
		t,
		"provider-b",
		"account-b",
		"personal",
		"personal",
		1,
		models.FreshnessFresh,
		[]models.ServingVariant{modelServingVariant(t, "shared-host", "model-b")},
	)
	repairable := modelReadSnapshot(
		t,
		"provider-c",
		"account-c",
		"personal",
		"personal",
		1,
		models.FreshnessFresh,
		[]models.ServingVariant{modelServingVariant(t, "shared-host", "model-c")},
	)
	candidate := modelReadCatalogSnapshot(
		t,
		[]corecatalog.Snapshot{repairable, second, first},
	)
	firstBinding, firstFound := candidate.Provenance.Binding(first.Owner())
	secondBinding, secondFound := candidate.Provenance.Binding(second.Owner())
	if !firstFound || !secondFound {
		t.Fatal("authoritative provenance bindings are missing")
	}
	var err error
	candidate.Provenance, err = NewCatalogProvenance(
		CatalogProvenanceDocumentValid,
		[]CatalogProvenanceBinding{firstBinding, secondBinding},
	)
	if err != nil {
		t.Fatal(err)
	}

	projection, repositories, credentials := executeModelServingCatalogFixture(
		t,
		candidate,
		[]modelReadAccountSpec{
			{provider: "provider-c", account: "account-c", kind: "personal", scope: "personal", generation: 1},
			{provider: "provider-b", account: "account-b", kind: "personal", scope: "personal", generation: 1},
			{provider: "provider-a", account: "account-a", kind: "personal", scope: "personal", generation: 1},
		},
	)
	sharedHost, _ := models.ParseHostModelID("shared-host")
	unknownHost, _ := models.ParseHostModelID("truly-unknown")
	if len(projection.Variants()) != 0 ||
		projection.ModelCatalogIdentityConflicts() != 1 ||
		projection.ModelCatalogRefreshRequired() ||
		projection.HostDisposition(sharedHost) != ModelHostIdentityConflict ||
		projection.HostDisposition(unknownHost) != ModelHostUnknown {
		t.Fatalf(
			"conflict priority = variants:%d conflicts:%d refresh:%v shared:%v unknown:%v",
			len(projection.Variants()),
			projection.ModelCatalogIdentityConflicts(),
			projection.ModelCatalogRefreshRequired(),
			projection.HostDisposition(sharedHost),
			projection.HostDisposition(unknownHost),
		)
	}
	assertModelServingReadOnly(t, repositories, credentials, 3)
}

func TestModelServingProjectionRefreshGuidanceDocumentTruthTable(t *testing.T) {
	ownerSnapshot := modelReadSnapshot(
		t,
		"sentinel-provider",
		"sentinel-account",
		"personal",
		"personal",
		1,
		models.FreshnessFresh,
		[]models.ServingVariant{modelServingVariant(t, "sentinel-host", "sentinel-model")},
	)
	base := modelReadCatalogSnapshot(t, []corecatalog.Snapshot{ownerSnapshot})
	host, _ := models.ParseHostModelID("sentinel-host")
	for _, test := range []struct {
		name      string
		status    CatalogProvenanceDocumentStatus
		wantError bool
	}{
		{name: "missing", status: CatalogProvenanceDocumentMissing},
		{name: "malformed", status: CatalogProvenanceDocumentMalformed},
		{name: "unknown wire version", status: CatalogProvenanceDocumentUnsupported},
		{name: "forward wire version", status: CatalogProvenanceDocumentUnsupported},
		{name: "unavailable", status: CatalogProvenanceDocumentUnavailable, wantError: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			provenance, err := NewCatalogProvenance(test.status, nil)
			if err != nil {
				t.Fatal(err)
			}
			candidate := base
			candidate.Provenance = provenance
			catalogRepository := &modelReadCatalogRepository{
				snapshot: candidate, transport: &modelReadTransportProbe{},
			}
			stateSnapshot, credentials := modelReadStateSnapshotWithCredentials(
				t,
				[]modelReadAccountSpec{{
					provider: "sentinel-provider", account: "sentinel-account",
					kind: "personal", scope: "personal", generation: 1,
				}},
			)
			stateRepository := &modelReadStateRepository{snapshot: stateSnapshot}
			semantic := &modelReadSemanticResolver{}
			useCase, err := NewModelServingProjectionUseCase(
				catalogRepository,
				stateRepository,
				semantic,
			)
			if err != nil {
				t.Fatal(err)
			}
			projection, err := useCase.Execute(context.Background())
			if test.wantError {
				if !errors.Is(err, ErrCatalogUnavailable) {
					t.Fatalf("error = %v, want catalog unavailable", err)
				}
			} else if err != nil || len(projection.Variants()) != 0 ||
				!projection.ModelCatalogRefreshRequired() ||
				projection.HostDisposition(host) != ModelHostRefreshRequired {
				t.Fatalf("projection = %#v, disposition=%v, error=%v", projection, projection.HostDisposition(host), err)
			}
			wantResolves := 1
			if test.wantError {
				wantResolves = 0
			}
			assertModelServingReadOnly(
				t,
				modelServingFixtureRepositories{
					catalog: catalogRepository, state: stateRepository, semantic: semantic,
				},
				credentials,
				wantResolves,
			)
		})
	}
}

func TestModelServingProjectionExcludedDiagnosticOwnerRequiresSemanticRevision(t *testing.T) {
	ownerSnapshot := modelReadSnapshot(
		t,
		"unregistered-provider",
		"eligible-account",
		"personal",
		"personal",
		1,
		models.FreshnessFresh,
		[]models.ServingVariant{modelServingVariant(t, "excluded-host", "excluded-model")},
	)
	base := modelReadCatalogSnapshot(t, []corecatalog.Snapshot{ownerSnapshot})
	for _, test := range []struct {
		name      string
		status    CatalogProvenanceDocumentStatus
		validDoc  bool
		revisions map[string]string
	}{
		{name: "missing document", status: CatalogProvenanceDocumentMissing, revisions: map[string]string{}},
		{name: "malformed document", status: CatalogProvenanceDocumentMalformed, revisions: map[string]string{}},
		{name: "unsupported document", status: CatalogProvenanceDocumentUnsupported, revisions: map[string]string{}},
		{name: "missing owner binding", validDoc: true, revisions: map[string]string{}},
		{
			name: "invalid current semantic fact", status: CatalogProvenanceDocumentMissing,
			revisions: map[string]string{"unregistered-provider": ""},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			candidate := base
			var err error
			if test.validDoc {
				candidate.Provenance, err = NewCatalogProvenance(
					CatalogProvenanceDocumentValid,
					nil,
				)
			} else {
				candidate.Provenance, err = NewCatalogProvenance(test.status, nil)
			}
			if err != nil {
				t.Fatal(err)
			}
			catalogRepository := &modelReadCatalogRepository{
				snapshot: candidate, transport: &modelReadTransportProbe{},
			}
			stateSnapshot, credentials := modelReadStateSnapshotWithCredentials(
				t,
				[]modelReadAccountSpec{{
					provider: "unregistered-provider", account: "eligible-account",
					kind: "personal", scope: "personal", generation: 1,
				}},
			)
			stateRepository := &modelReadStateRepository{snapshot: stateSnapshot}
			semantic := &modelReadSemanticResolver{revisions: test.revisions}
			useCase, err := NewModelServingProjectionUseCase(
				catalogRepository,
				stateRepository,
				semantic,
			)
			if err != nil {
				t.Fatal(err)
			}
			projection, err := useCase.Execute(context.Background())
			if !errors.Is(err, ErrCatalogUnavailable) ||
				projection.ModelCatalogRefreshRequired() {
				t.Fatalf("unregistered diagnostic owner = %#v/%v", projection, err)
			}
			assertModelServingReadOnly(
				t,
				modelServingFixtureRepositories{
					catalog: catalogRepository, state: stateRepository, semantic: semantic,
				},
				credentials,
				1,
			)
		})
	}
}

func TestModelServingProjectionDoesNotResolveIneligibleExcludedOwner(t *testing.T) {
	ownerSnapshot := modelReadSnapshot(
		t,
		"ineligible-provider",
		"inactive-account",
		"personal",
		"personal",
		1,
		models.FreshnessFresh,
		[]models.ServingVariant{modelServingVariant(t, "inactive-host", "inactive-model")},
	)
	candidate := modelReadCatalogSnapshot(t, []corecatalog.Snapshot{ownerSnapshot})
	var err error
	candidate.Provenance, err = NewCatalogProvenance(CatalogProvenanceDocumentMissing, nil)
	if err != nil {
		t.Fatal(err)
	}
	catalogRepository := &modelReadCatalogRepository{
		snapshot: candidate, transport: &modelReadTransportProbe{},
	}
	stateSnapshot, credentials := modelReadStateSnapshotWithCredentials(
		t,
		[]modelReadAccountSpec{{
			provider: "ineligible-provider", account: "inactive-account",
			kind: "personal", scope: "personal", generation: 1, manualInactive: true,
		}},
	)
	stateRepository := &modelReadStateRepository{snapshot: stateSnapshot}
	semantic := &modelReadSemanticResolver{revisions: map[string]string{}}
	useCase, err := NewModelServingProjectionUseCase(
		catalogRepository,
		stateRepository,
		semantic,
	)
	if err != nil {
		t.Fatal(err)
	}
	projection, err := useCase.Execute(context.Background())
	if err != nil || projection.ModelCatalogRefreshRequired() {
		t.Fatalf("ineligible diagnostic owner = %#v/%v", projection, err)
	}
	assertModelServingReadOnly(
		t,
		modelServingFixtureRepositories{
			catalog: catalogRepository, state: stateRepository, semantic: semantic,
		},
		credentials,
		0,
	)
}

func TestModelServingProjectionRefreshGuidanceOwnerIsolationAndEmpty(t *testing.T) {
	first := modelReadSnapshot(
		t, "provider-a", "account-a", "personal", "personal", 1,
		models.FreshnessFresh,
		[]models.ServingVariant{modelServingVariant(t, "refresh-host", "refresh-model")},
	)
	second := modelReadSnapshot(
		t, "provider-b", "account-b", "personal", "personal", 1,
		models.FreshnessFresh,
		[]models.ServingVariant{modelServingVariant(t, "serving-host", "serving-model")},
	)
	base := modelReadCatalogSnapshot(t, []corecatalog.Snapshot{first, second})
	secondBinding, found := base.Provenance.Binding(second.Owner())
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
	base.Provenance = provenance
	projection, repositories, credentials := executeModelServingCatalogFixture(
		t,
		base,
		[]modelReadAccountSpec{
			{provider: "provider-a", account: "account-a", kind: "personal", scope: "personal", generation: 1},
			{provider: "provider-b", account: "account-b", kind: "personal", scope: "personal", generation: 1},
		},
	)
	refreshHost, _ := models.ParseHostModelID("refresh-host")
	servingHost, _ := models.ParseHostModelID("serving-host")
	unknownHost, _ := models.ParseHostModelID("unknown-host")
	if got := modelServingGolden(projection); !reflect.DeepEqual(got, []string{
		"serving-host|provider-b|serving-model|owners=1",
	}) || !projection.ModelCatalogRefreshRequired() ||
		projection.HostDisposition(refreshHost) != ModelHostRefreshRequired ||
		projection.HostDisposition(servingHost) != ModelHostServing ||
		projection.HostDisposition(unknownHost) != ModelHostUnknown {
		t.Fatalf(
			"mixed projection = %#v refresh=%v dispositions=%v/%v/%v",
			got,
			projection.ModelCatalogRefreshRequired(),
			projection.HostDisposition(refreshHost),
			projection.HostDisposition(servingHost),
			projection.HostDisposition(unknownHost),
		)
	}
	assertModelServingReadOnly(t, repositories, credentials, 2)
	reverseBase := modelReadCatalogSnapshot(t, []corecatalog.Snapshot{second, first})
	reverseBinding, reverseFound := reverseBase.Provenance.Binding(second.Owner())
	if !reverseFound {
		t.Fatal("reverse healthy binding missing")
	}
	reverseBase.Provenance, err = NewCatalogProvenance(
		CatalogProvenanceDocumentValid,
		[]CatalogProvenanceBinding{reverseBinding},
	)
	if err != nil {
		t.Fatal(err)
	}
	reverseProjection, reverseRepositories, reverseCredentials := executeModelServingCatalogFixture(
		t,
		reverseBase,
		[]modelReadAccountSpec{
			{provider: "provider-b", account: "account-b", kind: "personal", scope: "personal", generation: 1},
			{provider: "provider-a", account: "account-a", kind: "personal", scope: "personal", generation: 1},
		},
	)
	if !reflect.DeepEqual(modelServingGolden(reverseProjection), modelServingGolden(projection)) ||
		!reverseProjection.ModelCatalogRefreshRequired() ||
		reverseProjection.HostDisposition(refreshHost) != ModelHostRefreshRequired ||
		reverseProjection.HostDisposition(servingHost) != ModelHostServing {
		t.Fatalf("reverse guidance = %#v", reverseProjection)
	}
	assertModelServingReadOnly(t, reverseRepositories, reverseCredentials, 2)

	empty := modelReadSnapshot(
		t, "provider-empty", "account-empty", "personal", "personal", 1,
		models.FreshnessFresh, nil,
	)
	for _, status := range []CatalogProvenanceDocumentStatus{
		CatalogProvenanceDocumentValid,
		CatalogProvenanceDocumentMissing,
	} {
		candidate := modelReadCatalogSnapshot(t, []corecatalog.Snapshot{empty})
		if status != CatalogProvenanceDocumentValid {
			candidate.Provenance, err = NewCatalogProvenance(status, nil)
			if err != nil {
				t.Fatal(err)
			}
		}
		emptyProjection, _, _ := executeModelServingCatalogFixture(
			t,
			candidate,
			[]modelReadAccountSpec{{
				provider: "provider-empty", account: "account-empty",
				kind: "personal", scope: "personal", generation: 1,
			}},
		)
		wantRefresh := status != CatalogProvenanceDocumentValid
		if len(emptyProjection.Variants()) != 0 ||
			emptyProjection.ModelCatalogRefreshRequired() != wantRefresh {
			t.Fatalf("empty status %v = %#v", status, emptyProjection)
		}
	}
}

func TestModelServingProjectionRefreshGuidanceOmitsCollisionOnlyAndResolverFailure(t *testing.T) {
	first := modelReadSnapshot(
		t, "provider-a", "account-a", "personal", "personal", 1,
		models.FreshnessFresh,
		[]models.ServingVariant{modelServingVariant(t, "collision-host", "model-a")},
	)
	second := modelReadSnapshot(
		t, "provider-b", "account-b", "personal", "personal", 1,
		models.FreshnessFresh,
		[]models.ServingVariant{modelServingVariant(t, "collision-host", "model-b")},
	)
	candidate := modelReadCatalogSnapshot(t, []corecatalog.Snapshot{first, second})
	var err error
	candidate.Provenance, err = NewCatalogProvenance(CatalogProvenanceDocumentMissing, nil)
	if err != nil {
		t.Fatal(err)
	}
	projection, repositories, credentials := executeModelServingCatalogFixture(
		t,
		candidate,
		[]modelReadAccountSpec{
			{provider: "provider-a", account: "account-a", kind: "personal", scope: "personal", generation: 1},
			{provider: "provider-b", account: "account-b", kind: "personal", scope: "personal", generation: 1},
		},
	)
	collisionHost, _ := models.ParseHostModelID("collision-host")
	if len(projection.Variants()) != 0 ||
		projection.ModelCatalogIdentityConflicts() != 0 ||
		projection.ModelCatalogRefreshRequired() ||
		projection.HostDisposition(collisionHost) != ModelHostUnknown {
		t.Fatalf("collision-only guidance = %#v disposition=%v", projection, projection.HostDisposition(collisionHost))
	}
	assertModelServingReadOnly(t, repositories, credentials, 2)

	tiedFirst := modelReadSnapshot(
		t, "provider-tied", "account-tied-a", "personal", "personal", 1,
		models.FreshnessFresh,
		[]models.ServingVariant{modelServingVariant(t, "tied-host-a", "tied-model")},
	)
	tiedSecond := modelReadSnapshot(
		t, "provider-tied", "account-tied-b", "personal", "personal", 1,
		models.FreshnessFresh,
		[]models.ServingVariant{modelServingVariant(t, "tied-host-b", "tied-model")},
	)
	tiedCatalog := modelReadCatalogSnapshot(
		t,
		[]corecatalog.Snapshot{tiedSecond, tiedFirst},
	)
	tiedCatalog.Provenance, err = NewCatalogProvenance(
		CatalogProvenanceDocumentMissing,
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	tiedProjection, tiedRepositories, tiedCredentials := executeModelServingCatalogFixture(
		t,
		tiedCatalog,
		[]modelReadAccountSpec{
			{provider: "provider-tied", account: "account-tied-b", kind: "personal", scope: "personal", generation: 1},
			{provider: "provider-tied", account: "account-tied-a", kind: "personal", scope: "personal", generation: 1},
		},
	)
	tiedHostA, _ := models.ParseHostModelID("tied-host-a")
	tiedHostB, _ := models.ParseHostModelID("tied-host-b")
	if len(tiedProjection.Variants()) != 0 ||
		tiedProjection.ModelCatalogRefreshRequired() ||
		tiedProjection.HostDisposition(tiedHostA) != ModelHostUnknown ||
		tiedProjection.HostDisposition(tiedHostB) != ModelHostUnknown {
		t.Fatalf("provider-local merge guidance = %#v", tiedProjection)
	}
	assertModelServingReadOnly(t, tiedRepositories, tiedCredentials, 1)

	valid := modelReadCatalogSnapshot(t, []corecatalog.Snapshot{first})
	catalogRepository := &modelReadCatalogRepository{
		snapshot: valid, transport: &modelReadTransportProbe{},
	}
	stateSnapshot, resolverCredentials := modelReadStateSnapshotWithCredentials(
		t,
		[]modelReadAccountSpec{{
			provider: "provider-a", account: "account-a",
			kind: "personal", scope: "personal", generation: 1,
		}},
	)
	stateRepository := &modelReadStateRepository{snapshot: stateSnapshot}
	semantic := &modelReadSemanticResolver{revisions: map[string]string{}}
	useCase, err := NewModelServingProjectionUseCase(catalogRepository, stateRepository, semantic)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = useCase.Execute(context.Background()); !errors.Is(err, ErrCatalogUnavailable) {
		t.Fatalf("resolver failure = %v, want catalog unavailable", err)
	}
	assertModelServingReadOnly(
		t,
		modelServingFixtureRepositories{
			catalog: catalogRepository, state: stateRepository, semantic: semantic,
		},
		resolverCredentials,
		1,
	)
}

func TestModelServingProjectionInvocationValidation(t *testing.T) {
	var nilCatalog *modelReadCatalogRepository
	var nilState *modelReadStateRepository
	var nilSemantic *modelReadSemanticResolver
	validCatalog := &modelReadCatalogRepository{}
	validState := &modelReadStateRepository{}
	validSemantic := &modelReadSemanticResolver{}
	for _, test := range []struct {
		catalog  CatalogRepository
		state    StateRepository
		semantic ModelCatalogSemanticRevisionResolver
	}{
		{catalog: nil, state: validState, semantic: validSemantic},
		{catalog: nilCatalog, state: validState, semantic: validSemantic},
		{catalog: validCatalog, state: nil, semantic: validSemantic},
		{catalog: validCatalog, state: nilState, semantic: validSemantic},
		{catalog: validCatalog, state: validState, semantic: nil},
		{catalog: validCatalog, state: validState, semantic: nilSemantic},
	} {
		projection, err := NewModelServingProjectionUseCase(
			test.catalog,
			test.state,
			test.semantic,
		)
		if projection != nil || !errors.Is(err, ErrModelServingProjectionInvalid) {
			t.Fatalf("invalid constructor = %#v/%v", projection, err)
		}
	}

	useCase, err := NewModelServingProjectionUseCase(validCatalog, validState, validSemantic)
	if err != nil {
		t.Fatal(err)
	}
	if result, err := useCase.Execute(nil); len(result.Variants()) != 0 ||
		!errors.Is(err, ErrModelServingProjectionInvalid) {
		t.Fatalf("nil context = %#v/%v", result, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if result, err := useCase.Execute(ctx); len(result.Variants()) != 0 ||
		!errors.Is(err, ErrModelServingProjectionInvalid) {
		t.Fatalf("canceled context = %#v/%v", result, err)
	}
	if validCatalog.loads != 0 || validState.loads != 0 || validSemantic.resolves != 0 {
		t.Fatal("invalid invocation reached a dependency")
	}
	var nilUseCase *ModelServingProjectionUseCase
	if result, err := nilUseCase.Execute(context.Background()); len(result.Variants()) != 0 ||
		!errors.Is(err, ErrModelServingProjectionInvalid) {
		t.Fatalf("nil receiver = %#v/%v", result, err)
	}
}

type modelServingFixtureRepositories struct {
	catalog  *modelReadCatalogRepository
	state    *modelReadStateRepository
	semantic *modelReadSemanticResolver
}

func executeModelServingFixture(
	t *testing.T,
	snapshots []corecatalog.Snapshot,
	accountSpecs []modelReadAccountSpec,
) (
	ModelServingProjection,
	modelServingFixtureRepositories,
	[]*modelReadCredential,
) {
	t.Helper()
	catalogRepository := &modelReadCatalogRepository{
		snapshot:  modelReadCatalogSnapshot(t, snapshots),
		transport: &modelReadTransportProbe{},
	}
	stateSnapshot, credentials := modelReadStateSnapshotWithCredentials(t, accountSpecs)
	stateRepository := &modelReadStateRepository{snapshot: stateSnapshot}
	semantic := &modelReadSemanticResolver{}
	useCase, err := NewModelServingProjectionUseCase(
		catalogRepository,
		stateRepository,
		semantic,
	)
	if err != nil {
		t.Fatal(err)
	}
	projection, err := useCase.Execute(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return projection, modelServingFixtureRepositories{
		catalog: catalogRepository, state: stateRepository, semantic: semantic,
	}, credentials
}

func executeModelServingCatalogFixture(
	t *testing.T,
	catalogSnapshot CatalogSnapshot,
	accountSpecs []modelReadAccountSpec,
) (
	ModelServingProjection,
	modelServingFixtureRepositories,
	[]*modelReadCredential,
) {
	t.Helper()
	catalogRepository := &modelReadCatalogRepository{
		snapshot: catalogSnapshot, transport: &modelReadTransportProbe{},
	}
	stateSnapshot, credentials := modelReadStateSnapshotWithCredentials(t, accountSpecs)
	stateRepository := &modelReadStateRepository{snapshot: stateSnapshot}
	semantic := &modelReadSemanticResolver{}
	useCase, err := NewModelServingProjectionUseCase(
		catalogRepository,
		stateRepository,
		semantic,
	)
	if err != nil {
		t.Fatal(err)
	}
	projection, err := useCase.Execute(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return projection, modelServingFixtureRepositories{
		catalog: catalogRepository, state: stateRepository, semantic: semantic,
	}, credentials
}

func modelServingVariant(
	t *testing.T,
	hostValue string,
	providerModelValue string,
) models.ServingVariant {
	t.Helper()
	return modelReadVariant(
		t,
		hostValue,
		providerModelValue,
		providerModelValue+"-upstream",
		providerModelValue+"-family",
		"",
		[]models.Capability{models.CapabilityText},
		0,
		0,
		models.FreshnessFresh,
	)
}

func modelServingGolden(projection ModelServingProjection) []string {
	variants := projection.Variants()
	result := make([]string, 0, len(variants))
	for _, candidate := range variants {
		owners := candidate.merged.Owners()
		variant := candidate.Variant()
		result = append(result, fmt.Sprintf(
			"%s|%s|%s|owners=%d",
			variant.HostModelID().String(),
			owners[0].ProviderID().String(),
			variant.ProviderModelID().String(),
			len(owners),
		))
	}
	return result
}

func modelServingExecutionGolden(projection ModelServingProjection) []string {
	result := make([]string, 0)
	for _, candidate := range projection.Variants() {
		for _, execution := range candidate.Executions() {
			variant := execution.Variant()
			result = append(result, fmt.Sprintf(
				"%s|%s|%s|%s",
				variant.HostModelID().String(),
				execution.Account().ID.String(),
				variant.UpstreamExecutionModelID().String(),
				variant.FamilyID().String(),
			))
		}
	}
	return result
}

func modelServingAccountGolden(projection ModelServingProjection) []string {
	result := make([]string, 0, len(projection.Accounts()))
	for _, fact := range projection.Accounts() {
		result = append(result, fmt.Sprintf(
			"%s|serving=%t",
			fact.Account().ID.String(),
			fact.Serving(),
		))
	}
	return result
}

func assertModelServingReadOnly(
	t *testing.T,
	repositories modelServingFixtureRepositories,
	credentials []*modelReadCredential,
	wantSemanticResolves int,
) {
	t.Helper()
	if repositories.catalog.loads != 1 || repositories.state.loads != 1 ||
		repositories.catalog.commits != 0 || repositories.state.commits != 0 ||
		repositories.catalog.transport.calls != 0 || repositories.catalog.enqueues != 0 ||
		repositories.catalog.workers != 0 ||
		repositories.semantic.resolves != wantSemanticResolves {
		t.Fatalf(
			"projection side effects: catalog=%#v state=%#v semantic=%#v",
			repositories.catalog,
			repositories.state,
			repositories.semantic,
		)
	}
	for _, credential := range credentials {
		if !credential.disposed {
			t.Fatal("projection did not dispose credential")
		}
	}
}

func TestChatDiagnosticsExcludeStructurallyInvalidAccountRecords(t *testing.T) {
	for _, test := range []struct {
		name   string
		mutate func(*StateAccount)
	}{
		{"invalid account", func(entry *StateAccount) { entry.Account.DisplayLabel = accounts.DisplayLabel{} }},
		{"nil credential", func(entry *StateAccount) { entry.Credential = nil }},
		{"typed nil credential", func(entry *StateAccount) { var credential *modelReadCredential; entry.Credential = credential }},
	} {
		t.Run(test.name, func(t *testing.T) {
			snapshot := modelReadSnapshot(t, "provider-a", "account-a", "personal", "personal", 1, models.FreshnessFresh, []models.ServingVariant{modelServingVariant(t, "known-host", "known-model")})
			catalog := modelReadCatalogSnapshot(t, []corecatalog.Snapshot{snapshot})
			state, credentials := modelReadStateSnapshotWithCredentials(t, []modelReadAccountSpec{{provider: "provider-a", account: "account-a", kind: "personal", scope: "personal", generation: 1}})
			t.Cleanup(func() {
				for _, credential := range credentials {
					credential.Dispose()
				}
			})
			test.mutate(&state.Accounts[0])
			projection, err := buildModelServingProjection(catalog, state, &modelReadSemanticResolver{}, true)
			if err != nil {
				t.Fatal(err)
			}
			host, _ := models.ParseHostModelID("known-host")
			if projection.ChatHostDisposition(host) != ModelHostUnknown || projection.ChatAccountActionRequired(host) || len(projection.Variants()) != 0 || len(projection.chatHosts) != 0 {
				t.Fatal("invalid state record entered chat diagnostics")
			}
		})
	}
}

func TestModelServingProjectionExcludedOwnersGuardParity(t *testing.T) {
	snapA := modelReadSnapshot(t, "provider-a", "account-a", "personal", "personal", 1, models.FreshnessFresh, []models.ServingVariant{modelServingVariant(t, "host-a", "model-a")})
	snapB := modelReadSnapshot(t, "provider-a", "account-b", "personal", "personal", 1, models.FreshnessFresh, []models.ServingVariant{modelServingVariant(t, "host-b", "model-b")})
	catalog := modelReadCatalogSnapshot(t, []corecatalog.Snapshot{snapA, snapB})

	t.Run("no excluded owners serves without refresh required", func(t *testing.T) {
		state, creds := modelReadStateSnapshotWithCredentials(t, []modelReadAccountSpec{
			{provider: "provider-a", account: "account-a", kind: "personal", scope: "personal", generation: 1},
			{provider: "provider-a", account: "account-b", kind: "personal", scope: "personal", generation: 1, manualInactive: true},
		})
		t.Cleanup(func() {
			for _, cred := range creds {
				cred.Dispose()
			}
		})
		projection, err := buildModelServingProjection(catalog, state, &modelReadSemanticResolver{}, true)
		if err != nil {
			t.Fatal(err)
		}
		hostA, _ := models.ParseHostModelID("host-a")
		hostB, _ := models.ParseHostModelID("host-b")
		if projection.ModelCatalogRefreshRequired() {
			t.Fatal("unexpected refresh required when no owners are excluded")
		}
		if projection.HostDisposition(hostA) != ModelHostServing || projection.ChatHostDisposition(hostB) != ModelHostNoAccount {
			t.Fatalf("unexpected dispositions: hostA=%v hostB=%v", projection.HostDisposition(hostA), projection.ChatHostDisposition(hostB))
		}
	})

	t.Run("excluded owners retain refresh required guidance for serving and chat diagnostics", func(t *testing.T) {
		state, creds := modelReadStateSnapshotWithCredentials(t, []modelReadAccountSpec{
			{provider: "provider-a", account: "account-a", kind: "personal", scope: "personal", generation: 1},
			{provider: "provider-a", account: "account-b", kind: "personal", scope: "personal", generation: 1, manualInactive: true},
		})
		t.Cleanup(func() {
			for _, cred := range creds {
				cred.Dispose()
			}
		})
		semantic := &modelReadSemanticResolver{revisions: map[string]string{"provider-a": "model-catalog-v2"}}
		projection, err := buildModelServingProjection(catalog, state, semantic, true)
		if err != nil {
			t.Fatal(err)
		}
		hostA, _ := models.ParseHostModelID("host-a")
		hostB, _ := models.ParseHostModelID("host-b")
		if !projection.ModelCatalogRefreshRequired() {
			t.Fatal("expected refresh required when owners are excluded")
		}
		if projection.HostDisposition(hostA) != ModelHostRefreshRequired || projection.ChatHostDisposition(hostB) != ModelHostRefreshRequired {
			t.Fatalf("unexpected excluded dispositions: hostA=%v hostB=%v", projection.HostDisposition(hostA), projection.ChatHostDisposition(hostB))
		}
	})
}
