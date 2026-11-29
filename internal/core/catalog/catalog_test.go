package catalog

import (
	"testing"

	"github.com/abenzerps/w8ro/internal/core/accounts"
	"github.com/abenzerps/w8ro/internal/core/models"
)

func mustOwner(t *testing.T, provider, account, scope string) Owner {
	t.Helper()
	pID, err := accounts.ParseProviderID(provider)
	if err != nil {
		t.Fatalf("parse provider id failed: %v", err)
	}
	aID, err := accounts.ParseAccountID(account)
	if err != nil {
		t.Fatalf("parse account id failed: %v", err)
	}
	aKind, err := accounts.ParseAccountKind("personal")
	if err != nil {
		t.Fatalf("parse account kind failed: %v", err)
	}
	sKey, err := accounts.ParseScopeKey(scope)
	if err != nil {
		t.Fatalf("parse scope key failed: %v", err)
	}
	owner, err := NewOwner(pID, aID, aKind, sKey)
	if err != nil {
		t.Fatalf("new owner failed: %v", err)
	}
	return owner
}

func mustVariants(t *testing.T, modelID string) models.ServingVariants {
	t.Helper()
	hostID, err := models.ParseHostModelID(modelID)
	if err != nil {
		t.Fatalf("parse host model id failed: %v", err)
	}
	provID, err := models.ParseProviderModelID(modelID)
	if err != nil {
		t.Fatalf("parse provider model id failed: %v", err)
	}
	upID, err := models.ParseUpstreamExecutionModelID(modelID)
	if err != nil {
		t.Fatalf("parse upstream model id failed: %v", err)
	}
	famID, err := models.ParseFamilyID("family-a")
	if err != nil {
		t.Fatalf("parse family id failed: %v", err)
	}
	variant, err := models.NewServingVariant(models.ServingVariantInput{
		HostModelID:              hostID,
		ProviderModelID:          provID,
		UpstreamExecutionModelID: upID,
		FamilyID:                 famID,
		DisplayName:              models.AbsentDisplayName(),
		Capabilities:             []models.Capability{models.CapabilityText},
		ContextTokenLimit:        models.AbsentTokenLimit(),
		OutputTokenLimit:         models.AbsentTokenLimit(),
		Freshness:                models.FreshnessFresh,
	})
	if err != nil {
		t.Fatalf("new serving variant failed: %v", err)
	}
	variants, err := models.NewServingVariants([]models.ServingVariant{variant})
	if err != nil {
		t.Fatalf("new serving variants failed: %v", err)
	}
	return variants
}

func mustSnapshot(t *testing.T, owner Owner, modelID string) Snapshot {
	t.Helper()
	variants := mustVariants(t, modelID)
	gen, _ := accounts.NewGeneration(1)
	ts, _ := accounts.ParseTimestamp("2026-07-25T18:00:00Z")
	snap, err := NewSnapshot(owner, gen, ts, models.FreshnessFresh, variants)
	if err != nil {
		t.Fatalf("new snapshot failed: %v", err)
	}
	return snap
}

func TestOwnerValidationAndGetters(t *testing.T) {
	ownerA := mustOwner(t, "provider-a", "acct-1", "scope-1")

	if ownerA.ProviderID().String() != "provider-a" ||
		ownerA.AccountID().String() != "acct-1" ||
		ownerA.AccountKind().String() != "personal" ||
		ownerA.ScopeKey().String() != "scope-1" {
		t.Errorf("getters mismatched")
	}

	invalidOwner := Owner{}
	if err := invalidOwner.Validate(); err == nil {
		t.Errorf("expected error for uninitialized Owner")
	}

	pID, _ := accounts.ParseProviderID("provider-a")
	badOwner := Owner{providerID: pID}
	if err := badOwner.Validate(); err == nil {
		t.Errorf("expected error for Owner with empty AccountID")
	}

	if _, err := NewOwner(accounts.ProviderID{}, accounts.AccountID{}, accounts.AccountKind{}, accounts.ScopeKey{}); err == nil {
		t.Errorf("expected NewOwner to reject zero values")
	}
}

func TestSnapshotValidationAndGetters(t *testing.T) {
	owner := mustOwner(t, "provider-a", "acct-1", "scope-1")
	snapA := mustSnapshot(t, owner, "model-1")

	if snapA.Owner().ProviderID() != owner.ProviderID() ||
		snapA.Owner().AccountID() != owner.AccountID() ||
		snapA.Owner().AccountKind() != owner.AccountKind() ||
		snapA.Owner().ScopeKey() != owner.ScopeKey() {
		t.Errorf("snapshot owner getter mismatched")
	}
	if snapA.Variants().Len() != 1 {
		t.Errorf("snapshot variants getter mismatched")
	}

	gen, _ := accounts.NewGeneration(1)
	ts, _ := accounts.ParseTimestamp("2026-07-25T18:00:00Z")
	if _, err := NewSnapshot(Owner{}, gen, ts, models.FreshnessFresh, snapA.Variants()); err == nil {
		t.Errorf("expected NewSnapshot to reject invalid owner")
	}

	zeroSnap := Snapshot{}
	if err := zeroSnap.Validate(); err == nil {
		t.Errorf("expected zero Snapshot to be invalid")
	}
}

func TestCatalogInvalidRejection(t *testing.T) {
	cat := NewCatalog()
	owner := mustOwner(t, "provider-a", "acct-1", "scope-1")

	if err := cat.Put(Snapshot{}); err == nil {
		t.Errorf("expected Put with invalid snapshot to fail")
	}
	if cat.Len() != 0 {
		t.Errorf("expected catalog length to remain 0 after rejected Put")
	}

	if _, _, err := cat.Get(Owner{}); err == nil {
		t.Errorf("expected Get with invalid owner to fail")
	}

	_, found, err := cat.Get(owner)
	if err != nil {
		t.Fatalf("unexpected error getting non-existent owner: %v", err)
	}
	if found {
		t.Errorf("expected found == false for empty catalog")
	}
}

func TestCatalogOwnerIsolationAndReplacement(t *testing.T) {
	cat := NewCatalog()

	ownerA := mustOwner(t, "google-gemini", "acct-1", "scope-personal")
	ownerB := mustOwner(t, "google-gemini", "acct-2", "scope-otherKind")

	snapA1 := mustSnapshot(t, ownerA, "gemini-1.5-flash")
	snapB1 := mustSnapshot(t, ownerB, "gemini-1.5-pro")

	if err := cat.Put(snapA1); err != nil {
		t.Fatalf("Put snapA1 failed: %v", err)
	}
	if err := cat.Put(snapB1); err != nil {
		t.Fatalf("Put snapB1 failed: %v", err)
	}

	if cat.Len() != 2 {
		t.Fatalf("expected Len() == 2, got %d", cat.Len())
	}

	// Verify isolation on Get
	gotA, ok, err := cat.Get(ownerA)
	if err != nil || !ok {
		t.Fatalf("Get ownerA failed: ok=%v, err=%v", ok, err)
	}
	if gotA.Variants().Values()[0].HostModelID().String() != "gemini-1.5-flash" {
		t.Errorf("gotA does not match snapA1 variant")
	}

	gotB, ok, err := cat.Get(ownerB)
	if err != nil || !ok {
		t.Fatalf("Get ownerB failed: ok=%v, err=%v", ok, err)
	}
	if gotB.Variants().Values()[0].HostModelID().String() != "gemini-1.5-pro" {
		t.Errorf("gotB does not match snapB1 variant")
	}

	// Replace ownerA snapshot with snapA2
	snapA2 := mustSnapshot(t, ownerA, "gemini-2.0-flash")
	if err := cat.Put(snapA2); err != nil {
		t.Fatalf("Replace snapA2 failed: %v", err)
	}

	if cat.Len() != 2 {
		t.Fatalf("expected Len() == 2 after replacement, got %d", cat.Len())
	}

	// Verify ownerA was replaced and ownerB is completely unchanged
	gotA2, ok, err := cat.Get(ownerA)
	if err != nil || !ok {
		t.Fatalf("Get ownerA after replace failed: ok=%v, err=%v", ok, err)
	}
	if gotA2.Variants().Values()[0].HostModelID().String() != "gemini-2.0-flash" {
		t.Errorf("expected ownerA to be updated to snapA2")
	}

	gotB2, ok, err := cat.Get(ownerB)
	if err != nil || !ok {
		t.Fatalf("Get ownerB after ownerA replace failed: ok=%v, err=%v", ok, err)
	}
	if gotB2.Variants().Values()[0].HostModelID().String() != "gemini-1.5-pro" {
		t.Errorf("ownerB snapshot was modified by ownerA replacement!")
	}
}

func TestCatalogStableOrdering(t *testing.T) {
	cat := NewCatalog()

	// Insert owners out of order
	owner1 := mustOwner(t, "google-gemini", "acct-2", "scope-1")
	owner2 := mustOwner(t, "google-gemini", "acct-1", "scope-2")
	owner3 := mustOwner(t, "google-gemini", "acct-1", "scope-1")
	owner4 := mustOwner(t, "anthropic", "acct-1", "scope-1")

	snap1 := mustSnapshot(t, owner1, "m1")
	snap2 := mustSnapshot(t, owner2, "m2")
	snap3 := mustSnapshot(t, owner3, "m3")
	snap4 := mustSnapshot(t, owner4, "m4")

	_ = cat.Put(snap1)
	_ = cat.Put(snap2)
	_ = cat.Put(snap3)
	_ = cat.Put(snap4)

	snaps := cat.Snapshots()
	if len(snaps) != 4 {
		t.Fatalf("expected 4 snapshots, got %d", len(snaps))
	}

	expectedOrder := []Owner{owner4, owner3, owner2, owner1}
	for i, expected := range expectedOrder {
		if snaps[i].Owner().ProviderID() != expected.ProviderID() ||
			snaps[i].Owner().AccountID() != expected.AccountID() ||
			snaps[i].Owner().ScopeKey() != expected.ScopeKey() {
			t.Errorf("index %d: expected owner %s/%s/%s, got %s/%s/%s",
				i,
				expected.ProviderID().String(), expected.AccountID().String(), expected.ScopeKey().String(),
				snaps[i].Owner().ProviderID().String(), snaps[i].Owner().AccountID().String(), snaps[i].Owner().ScopeKey().String(),
			)
		}
	}
}

func TestCatalogCallerOwnedResult(t *testing.T) {
	cat := NewCatalog()
	owner := mustOwner(t, "provider-a", "acct-1", "scope-1")
	snap := mustSnapshot(t, owner, "model-1")

	if err := cat.Put(snap); err != nil {
		t.Fatalf("Put failed: %v", err)
	}

	// 1. Mutate slice returned from Snapshots()
	snaps := cat.Snapshots()
	if len(snaps) != 1 {
		t.Fatalf("expected 1 snapshot")
	}
	snaps[0] = Snapshot{} // zero out returned element

	// Catalog internal state must be unchanged
	snaps2 := cat.Snapshots()
	if len(snaps2) != 1 || snaps2[0].Owner().ProviderID() != owner.ProviderID() {
		t.Errorf("Catalog state mutated by modifying returned Snapshots slice!")
	}

	// 2. Mutate slice returned from Variants().Values()
	gotSnap, _, _ := cat.Get(owner)
	variantValues := gotSnap.Variants().Values()
	if len(variantValues) != 1 {
		t.Fatalf("expected 1 variant")
	}

	caps := variantValues[0].Capabilities()
	caps[0] = models.CapabilityThinking // try mutating capability slice

	// Verify catalog get still returns original
	gotSnap2, _, _ := cat.Get(owner)
	if gotSnap2.Variants().Values()[0].Capabilities()[0] != models.CapabilityText {
		t.Errorf("Catalog state mutated by modifying ServingVariant capabilities!")
	}
}

func mustVariantWithInput(t *testing.T, input models.ServingVariantInput) models.ServingVariant {
	t.Helper()
	variant, err := models.NewServingVariant(input)
	if err != nil {
		t.Fatalf("new serving variant failed: %v", err)
	}
	return variant
}

func mustSnapshotWithVariants(t *testing.T, owner Owner, variantList []models.ServingVariant) Snapshot {
	return mustSnapshotWithVariantsAt(
		t,
		owner,
		variantList,
		"2026-07-25T18:00:00Z",
	)
}

func mustSnapshotWithVariantsAt(
	t *testing.T,
	owner Owner,
	variantList []models.ServingVariant,
	fetchedAt string,
) Snapshot {
	t.Helper()
	variants, err := models.NewServingVariants(variantList)
	if err != nil {
		t.Fatalf("new serving variants failed: %v", err)
	}
	gen, _ := accounts.NewGeneration(1)
	ts, err := accounts.ParseTimestamp(fetchedAt)
	if err != nil {
		t.Fatalf("parse fetched_at failed: %v", err)
	}
	freshness := models.FreshnessFresh
	if len(variantList) > 0 {
		freshness = variantList[0].Freshness()
	}
	snap, err := NewSnapshot(owner, gen, ts, freshness, variants)
	if err != nil {
		t.Fatalf("new snapshot failed: %v", err)
	}
	return snap
}

func TestMergeSnapshots_SingleSnapshotNoConflict(t *testing.T) {
	owner := mustOwner(t, "provider-a", "account-a", "scope-a")
	result, err := MergeSnapshots([]Snapshot{mustSnapshot(t, owner, "model-a")})
	if err != nil || result.OmittedVariants() != 0 || len(result.Variants()) != 1 {
		t.Fatalf("single snapshot result = %#v, %v", result, err)
	}
}

func TestMergeSnapshots_SameProviderSameOffering_Success(t *testing.T) {
	ownerPersonal := mustOwner(t, "google-gemini", "acct-1", "scope-personal")
	ownerOtherKind := mustOwner(t, "google-gemini", "acct-2", "scope-otherKind")

	hostID, _ := models.ParseHostModelID("gemini-1.5-pro")
	provID, _ := models.ParseProviderModelID("gemini-1.5-pro")
	upID, _ := models.ParseUpstreamExecutionModelID("gemini-1.5-pro")
	famID, _ := models.ParseFamilyID("gemini-1-5")
	dispName, _ := models.ParseDisplayName("Gemini 1.5 Pro")
	tokenLimit, _ := models.NewTokenLimit(1000000)

	vPersonal := mustVariantWithInput(t, models.ServingVariantInput{
		HostModelID:              hostID,
		ProviderModelID:          provID,
		UpstreamExecutionModelID: upID,
		FamilyID:                 famID,
		DisplayName:              dispName,
		Capabilities:             []models.Capability{models.CapabilityText, models.CapabilityThinking},
		ContextTokenLimit:        tokenLimit,
		OutputTokenLimit:         models.AbsentTokenLimit(),
		Freshness:                models.FreshnessFresh,
	})

	vOtherKind := mustVariantWithInput(t, models.ServingVariantInput{
		HostModelID:              hostID,
		ProviderModelID:          provID,
		UpstreamExecutionModelID: upID,
		FamilyID:                 famID,
		DisplayName:              models.AbsentDisplayName(),
		Capabilities:             []models.Capability{models.CapabilityText, models.CapabilityImageInput},
		ContextTokenLimit:        models.AbsentTokenLimit(),
		OutputTokenLimit:         models.AbsentTokenLimit(),
		Freshness:                models.FreshnessStale,
	})

	snapPersonal := mustSnapshotWithVariants(t, ownerPersonal, []models.ServingVariant{vPersonal})
	snapOtherKind := mustSnapshotWithVariants(t, ownerOtherKind, []models.ServingVariant{vOtherKind})

	merged, err := MergeSnapshots([]Snapshot{snapPersonal, snapOtherKind})
	if err != nil {
		t.Fatalf("MergeSnapshots failed: %v", err)
	}
	values := merged.Variants()
	if merged.OmittedVariants() != 0 || len(values) != 1 {
		t.Fatalf("expected 1 merged variant and no omission, got %#v", merged)
	}

	mv := values[0]
	if mv.Variant().ProviderModelID().String() != "gemini-1.5-pro" {
		t.Errorf("unexpected provider model id: %s", mv.Variant().ProviderModelID().String())
	}

	// Verify capability union: image_input, text, thinking
	caps := mv.Variant().Capabilities()
	if len(caps) != 3 || caps[0] != models.CapabilityImageInput || caps[1] != models.CapabilityText || caps[2] != models.CapabilityThinking {
		t.Errorf("capability union mismatch, got: %v", caps)
	}

	// Verify freshness propagation: FreshnessStale
	if mv.Variant().Freshness() != models.FreshnessStale {
		t.Errorf("expected freshness stale, got: %v", mv.Variant().Freshness())
	}

	// Verify display name & token limit propagation
	dVal, dOk := mv.Variant().DisplayName().Value()
	if !dOk || dVal != "Gemini 1.5 Pro" {
		t.Errorf("expected display name Gemini 1.5 Pro, got %s (ok=%v)", dVal, dOk)
	}
	tVal, tOk := mv.Variant().ContextTokenLimit().Value()
	if !tOk || tVal != 1000000 {
		t.Errorf("expected context token limit 1000000, got %d (ok=%v)", tVal, tOk)
	}

	// Verify owner provenance: 2 owners
	owners := mv.Owners()
	if len(owners) != 2 {
		t.Fatalf("expected 2 owners in provenance, got %d", len(owners))
	}
	if compareOwners(owners[0], owners[1]) >= 0 {
		t.Errorf("owners provenance not properly sorted")
	}
}

func TestMergeSnapshots_DuplicateOwner_Rejected(t *testing.T) {
	owner := mustOwner(t, "google-gemini", "acct-1", "scope-personal")
	snap1 := mustSnapshot(t, owner, "model-1")
	snap2 := mustSnapshot(t, owner, "model-2")

	_, err := MergeSnapshots([]Snapshot{snap1, snap2})
	if err == nil {
		t.Fatalf("expected MergeSnapshots to reject duplicate owner across input snapshots")
	}
}

func TestMergeSnapshots_CrossProvider_Rejected(t *testing.T) {
	ownerGemini := mustOwner(t, "google-gemini", "acct-1", "scope-personal")
	ownerAnthropic := mustOwner(t, "anthropic", "acct-1", "scope-personal")

	snapGemini := mustSnapshot(t, ownerGemini, "model-1")
	snapAnthropic := mustSnapshot(t, ownerAnthropic, "model-1")

	_, err := MergeSnapshots([]Snapshot{snapGemini, snapAnthropic})
	if err == nil {
		t.Fatalf("expected MergeSnapshots to reject mixed provider_id")
	}
}

func TestMergeSnapshots_NewestAuthorityForEveryDerivedField(t *testing.T) {
	ownerPersonal := mustOwner(t, "google-gemini", "acct-1", "scope-personal")
	ownerOtherKind := mustOwner(t, "google-gemini", "acct-2", "scope-otherKind")

	hostID1, _ := models.ParseHostModelID("gemini-1.5-pro")
	hostID2, _ := models.ParseHostModelID("gemini-1.5-pro-alt")
	provID, _ := models.ParseProviderModelID("gemini-1.5-pro")
	upID1, _ := models.ParseUpstreamExecutionModelID("gemini-1.5-pro")
	upID2, _ := models.ParseUpstreamExecutionModelID("gemini-1.5-pro-002")
	famID1, _ := models.ParseFamilyID("gemini-1-5")
	famID2, _ := models.ParseFamilyID("gemini-2-0")
	disp1, _ := models.ParseDisplayName("Name 1")
	disp2, _ := models.ParseDisplayName("Name 2")
	tokenLimit1, _ := models.NewTokenLimit(1000)
	tokenLimit2, _ := models.NewTokenLimit(2000)

	baseInput := models.ServingVariantInput{
		HostModelID:              hostID1,
		ProviderModelID:          provID,
		UpstreamExecutionModelID: upID1,
		FamilyID:                 famID1,
		DisplayName:              disp1,
		Capabilities:             []models.Capability{models.CapabilityText},
		ContextTokenLimit:        tokenLimit1,
		OutputTokenLimit:         tokenLimit1,
		Freshness:                models.FreshnessFresh,
	}
	tests := []struct {
		name   string
		mutate func(*models.ServingVariantInput)
	}{
		{"host_model_id", func(input *models.ServingVariantInput) { input.HostModelID = hostID2 }},
		{"upstream_execution_model_id", func(input *models.ServingVariantInput) {
			input.UpstreamExecutionModelID = upID2
		}},
		{"family_id", func(input *models.ServingVariantInput) { input.FamilyID = famID2 }},
		{"display_name", func(input *models.ServingVariantInput) { input.DisplayName = disp2 }},
		{"context_token_limit", func(input *models.ServingVariantInput) {
			input.ContextTokenLimit = tokenLimit2
		}},
		{"output_token_limit", func(input *models.ServingVariantInput) {
			input.OutputTokenLimit = tokenLimit2
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			newerInput := baseInput
			test.mutate(&newerInput)
			older := mustSnapshotWithVariantsAt(
				t,
				ownerPersonal,
				[]models.ServingVariant{mustVariantWithInput(t, baseInput)},
				"2026-07-25T18:00:00Z",
			)
			newer := mustSnapshotWithVariantsAt(
				t,
				ownerOtherKind,
				[]models.ServingVariant{mustVariantWithInput(t, newerInput)},
				"2026-07-25T19:00:00Z",
			)
			result, err := MergeSnapshots([]Snapshot{older, newer})
			values := result.Variants()
			if err != nil || result.OmittedVariants() != 0 || len(values) != 1 ||
				!values[0].Variant().Equal(mustVariantWithInput(t, newerInput)) {
				t.Fatalf("newest authority result = %#v, %v", result, err)
			}
		})
	}
}

func TestMergeSnapshots_EqualOrUnavailableFetchedAtOmitsOnlyConflictingVariant(t *testing.T) {
	ownerA := mustOwner(t, "provider-a", "account-a", "scope-a")
	ownerB := mustOwner(t, "provider-a", "account-b", "scope-b")
	base := mustVariants(t, "conflict-model").Values()[0]
	conflictingInput := models.ServingVariantInput{
		HostModelID:              mustVariants(t, "alternate-host").Values()[0].HostModelID(),
		ProviderModelID:          base.ProviderModelID(),
		UpstreamExecutionModelID: base.UpstreamExecutionModelID(),
		FamilyID:                 base.FamilyID(),
		DisplayName:              base.DisplayName(),
		Capabilities:             base.Capabilities(),
		ContextTokenLimit:        base.ContextTokenLimit(),
		OutputTokenLimit:         base.OutputTokenLimit(),
		Freshness:                base.Freshness(),
	}
	conflicting := mustVariantWithInput(t, conflictingInput)
	healthy := mustVariants(t, "healthy-model").Values()[0]
	first := mustSnapshotWithVariantsAt(
		t,
		ownerA,
		[]models.ServingVariant{base, healthy},
		"2026-07-25T18:00:00Z",
	)
	second := mustSnapshotWithVariantsAt(
		t,
		ownerB,
		[]models.ServingVariant{conflicting},
		"2026-07-25T18:00:00Z",
	)

	for _, input := range [][]Snapshot{{first, second}, {second, first}} {
		result, err := MergeSnapshots(input)
		values := result.Variants()
		if err != nil || result.OmittedVariants() != 1 || len(values) != 1 ||
			values[0].Variant().ProviderModelID().String() != "healthy-model" {
			t.Fatalf("equal timestamp result = %#v, %v", result, err)
		}
	}

	unavailable := second
	unavailable.fetchedAt = accounts.Timestamp{}
	result, err := MergeSnapshots([]Snapshot{first, unavailable})
	if err != nil || result.OmittedVariants() != 1 || len(result.Variants()) != 1 {
		t.Fatalf("unavailable timestamp result = %#v, %v", result, err)
	}
}

func TestMergeSnapshots_InputOrderIndependent(t *testing.T) {
	ownerA := mustOwner(t, "provider-a", "account-a", "scope-a")
	ownerB := mustOwner(t, "provider-a", "account-b", "scope-b")
	olderVariant := mustVariants(t, "shared-model").Values()[0]
	newerInput := models.ServingVariantInput{
		HostModelID:              mustVariants(t, "new-host").Values()[0].HostModelID(),
		ProviderModelID:          olderVariant.ProviderModelID(),
		UpstreamExecutionModelID: olderVariant.UpstreamExecutionModelID(),
		FamilyID:                 olderVariant.FamilyID(),
		DisplayName:              olderVariant.DisplayName(),
		Capabilities:             olderVariant.Capabilities(),
		ContextTokenLimit:        olderVariant.ContextTokenLimit(),
		OutputTokenLimit:         olderVariant.OutputTokenLimit(),
		Freshness:                olderVariant.Freshness(),
	}
	newerVariant := mustVariantWithInput(t, newerInput)
	older := mustSnapshotWithVariantsAt(t, ownerA, []models.ServingVariant{olderVariant}, "2026-07-25T18:00:00Z")
	newer := mustSnapshotWithVariantsAt(t, ownerB, []models.ServingVariant{newerVariant}, "2026-07-25T19:00:00Z")
	forward, forwardErr := MergeSnapshots([]Snapshot{older, newer})
	reverse, reverseErr := MergeSnapshots([]Snapshot{newer, older})
	forwardValues, reverseValues := forward.Variants(), reverse.Variants()
	if forwardErr != nil || reverseErr != nil ||
		forward.OmittedVariants() != reverse.OmittedVariants() ||
		len(forwardValues) != 1 || len(reverseValues) != 1 ||
		!forwardValues[0].Variant().Equal(reverseValues[0].Variant()) {
		t.Fatalf("permutation mismatch = %#v/%v %#v/%v", forward, forwardErr, reverse, reverseErr)
	}
	forwardOwners, reverseOwners := forwardValues[0].Owners(), reverseValues[0].Owners()
	if len(forwardOwners) != len(reverseOwners) {
		t.Fatalf("owner count mismatch = %d/%d", len(forwardOwners), len(reverseOwners))
	}
	for index := range forwardOwners {
		if !forwardOwners[index].Equal(reverseOwners[index]) {
			t.Fatalf("owner order mismatch = %#v/%#v", forwardOwners, reverseOwners)
		}
	}
}

func TestMergeSnapshots_StaleContributorRemainsStale(t *testing.T) {
	ownerA := mustOwner(t, "provider-a", "account-a", "scope-a")
	ownerB := mustOwner(t, "provider-a", "account-b", "scope-b")
	fresh := mustVariants(t, "shared-model").Values()[0]
	stale, err := withFreshness(fresh, models.FreshnessStale)
	if err != nil {
		t.Fatal(err)
	}
	newerInput := models.ServingVariantInput{
		HostModelID:              mustVariants(t, "new-host").Values()[0].HostModelID(),
		ProviderModelID:          fresh.ProviderModelID(),
		UpstreamExecutionModelID: fresh.UpstreamExecutionModelID(),
		FamilyID:                 fresh.FamilyID(),
		DisplayName:              fresh.DisplayName(),
		Capabilities:             fresh.Capabilities(),
		ContextTokenLimit:        fresh.ContextTokenLimit(),
		OutputTokenLimit:         fresh.OutputTokenLimit(),
		Freshness:                models.FreshnessFresh,
	}
	newer := mustVariantWithInput(t, newerInput)
	olderSnapshot := mustSnapshotWithVariantsAt(
		t,
		ownerA,
		[]models.ServingVariant{stale},
		"2026-07-25T18:00:00Z",
	)
	newerSnapshot := mustSnapshotWithVariantsAt(
		t,
		ownerB,
		[]models.ServingVariant{newer},
		"2026-07-25T19:00:00Z",
	)
	result, err := MergeSnapshots([]Snapshot{olderSnapshot, newerSnapshot})
	values := result.Variants()
	if err != nil || result.OmittedVariants() != 0 || len(values) != 1 ||
		values[0].Variant().HostModelID().String() != "new-host" ||
		values[0].Variant().Freshness() != models.FreshnessStale {
		t.Fatalf("stale propagation result = %#v, %v", result, err)
	}
}

func TestMergeSnapshotsMeasuredHostMappingRegression(t *testing.T) {
	ownerOld := mustOwner(t, "google-gemini", "account-old", "personal")
	ownerNew := mustOwner(t, "google-gemini", "account-new", "personal")
	mappings := []struct {
		providerModelID string
		oldHostModelID  string
		newHostModelID  string
	}{
		{"gemini-pro-agent", "gemini-pro-agent", "gemini-3.1-pro-high"},
		{
			"gemini-3.5-flash-extra-low",
			"gemini-3.5-flash-extra-low",
			"gemini-3.5-flash-low",
		},
		{"gemini-3.5-flash-low", "gemini-3.5-flash-low", "gemini-3.5-flash-medium"},
	}
	oldVariants := make([]models.ServingVariant, 0, len(mappings))
	newVariants := make([]models.ServingVariant, 0, len(mappings))
	for _, mapping := range mappings {
		base := mustVariants(t, mapping.providerModelID).Values()[0]
		oldHost, _ := models.ParseHostModelID(mapping.oldHostModelID)
		newHost, _ := models.ParseHostModelID(mapping.newHostModelID)
		input := models.ServingVariantInput{
			HostModelID:              oldHost,
			ProviderModelID:          base.ProviderModelID(),
			UpstreamExecutionModelID: base.UpstreamExecutionModelID(),
			FamilyID:                 base.FamilyID(),
			DisplayName:              base.DisplayName(),
			Capabilities:             base.Capabilities(),
			ContextTokenLimit:        base.ContextTokenLimit(),
			OutputTokenLimit:         base.OutputTokenLimit(),
			Freshness:                base.Freshness(),
		}
		oldVariants = append(oldVariants, mustVariantWithInput(t, input))
		input.HostModelID = newHost
		newVariants = append(newVariants, mustVariantWithInput(t, input))
	}
	oldSnapshot := mustSnapshotWithVariantsAt(
		t,
		ownerOld,
		oldVariants,
		"2026-07-25T18:00:00Z",
	)
	newSnapshot := mustSnapshotWithVariantsAt(
		t,
		ownerNew,
		newVariants,
		"2026-07-25T19:00:00Z",
	)
	result, err := MergeSnapshots([]Snapshot{oldSnapshot, newSnapshot})
	values := result.Variants()
	if err != nil || result.OmittedVariants() != 0 || len(values) != len(mappings) {
		t.Fatalf("measured regression result = %#v, %v", result, err)
	}
	want := make(map[string]string, len(mappings))
	for _, mapping := range mappings {
		want[mapping.providerModelID] = mapping.newHostModelID
	}
	for _, merged := range values {
		providerModelID := merged.Variant().ProviderModelID().String()
		if merged.Variant().HostModelID().String() != want[providerModelID] {
			t.Fatalf(
				"measured mapping %q = %q, want %q",
				providerModelID,
				merged.Variant().HostModelID().String(),
				want[providerModelID],
			)
		}
	}
}

func TestMergeSnapshots_StableCallerOwnedOutput(t *testing.T) {
	ownerPersonal := mustOwner(t, "google-gemini", "acct-1", "scope-personal")
	ownerOtherKind := mustOwner(t, "google-gemini", "acct-2", "scope-otherKind")

	snap1 := mustSnapshot(t, ownerPersonal, "model-b")
	snap2 := mustSnapshot(t, ownerOtherKind, "model-a")

	merged, err := MergeSnapshots([]Snapshot{snap1, snap2})
	if err != nil {
		t.Fatalf("MergeSnapshots failed: %v", err)
	}
	values := merged.Variants()
	if merged.OmittedVariants() != 0 || len(values) != 2 {
		t.Fatalf("expected 2 merged variants, got %#v", merged)
	}

	// Verify stable ordering (model-a before model-b)
	if values[0].Variant().ProviderModelID().String() != "model-a" ||
		values[1].Variant().ProviderModelID().String() != "model-b" {
		t.Errorf("merged variants not ordered deterministically: %s, %s",
			values[0].Variant().ProviderModelID().String(),
			values[1].Variant().ProviderModelID().String())
	}

	// Verify caller cannot mutate returned Owners slice
	owners := values[0].Owners()
	owners[0] = Owner{} // zero out returned slice element

	owners2 := merged.Variants()[0].Owners()
	if owners2[0].AccountID().String() != ownerOtherKind.AccountID().String() &&
		owners2[0].AccountID().String() != ownerPersonal.AccountID().String() {
		t.Errorf("MergedVariant owners internal state was mutated!")
	}
}

func TestCatalogAuthoritativeEmptyReplacementAndIsolation(t *testing.T) {
	cat := NewCatalog()

	ownerA := mustOwner(t, "google-gemini", "acct-1", "scope-personal")
	ownerB := mustOwner(t, "google-gemini", "acct-2", "scope-otherKind")

	snapA1 := mustSnapshot(t, ownerA, "gemini-1.5-flash")
	snapB1 := mustSnapshot(t, ownerB, "gemini-1.5-pro")

	if err := cat.Put(snapA1); err != nil {
		t.Fatalf("Put snapA1 failed: %v", err)
	}
	if err := cat.Put(snapB1); err != nil {
		t.Fatalf("Put snapB1 failed: %v", err)
	}

	if cat.Len() != 2 {
		t.Fatalf("expected initial Len() == 2, got %d", cat.Len())
	}

	// Authoritative empty discovery for ownerA: len(variants) == 0
	emptyVariants, err := models.NewServingVariants(nil)
	if err != nil {
		t.Fatalf("NewServingVariants(nil) failed: %v", err)
	}
	gen, _ := accounts.NewGeneration(1)
	ts, _ := accounts.ParseTimestamp("2026-07-25T18:00:00Z")
	snapAEmpty, err := NewSnapshot(ownerA, gen, ts, models.FreshnessFresh, emptyVariants)
	if err != nil {
		t.Fatalf("NewSnapshot empty failed: %v", err)
	}

	// Put empty snapshot MUST preserve target owner key in catalog with variants: []
	if err := cat.Put(snapAEmpty); err != nil {
		t.Fatalf("Put snapAEmpty failed: %v", err)
	}

	// Verify catalog Len() remains 2
	if cat.Len() != 2 {
		t.Fatalf("expected catalog Len() == 2 after authoritative empty discovery preservation, got %d", cat.Len())
	}

	// Verify Get(ownerA) returns ok == true with 0 variants
	gotA, ok, err := cat.Get(ownerA)
	if err != nil {
		t.Fatalf("Get ownerA error: %v", err)
	}
	if !ok {
		t.Errorf("expected Get(ownerA) to be hit (found == true) for empty snapshot preservation")
	} else if gotA.Variants().Len() != 0 {
		t.Errorf("expected 0 variants for ownerA empty snapshot, got %d", gotA.Variants().Len())
	}

	// Verify ownerB remains completely untouched
	gotB, ok, err := cat.Get(ownerB)
	if err != nil || !ok {
		t.Fatalf("Get ownerB failed: ok=%v, err=%v", ok, err)
	}
	if gotB.Variants().Len() != 1 || gotB.Variants().Values()[0].HostModelID().String() != "gemini-1.5-pro" {
		t.Errorf("ownerB snapshot was altered by ownerA empty removal!")
	}

	// Verify MergeSnapshots includes only ownerB
	merged, err := MergeSnapshots(cat.Snapshots())
	if err != nil {
		t.Fatalf("MergeSnapshots failed: %v", err)
	}
	mergedValues := merged.Variants()
	if merged.OmittedVariants() != 0 || len(mergedValues) != 1 ||
		mergedValues[0].Variant().ProviderModelID().String() != "gemini-1.5-pro" {
		t.Errorf("unexpected merged result: %v", merged)
	}

	// Verify putting a new non-empty snapshot for ownerA re-inserts ownerA
	snapA2 := mustSnapshot(t, ownerA, "gemini-2.0-flash")
	if err := cat.Put(snapA2); err != nil {
		t.Fatalf("Put snapA2 failed: %v", err)
	}
	if cat.Len() != 2 {
		t.Fatalf("expected catalog Len() == 2 after putting snapA2, got %d", cat.Len())
	}
}

func TestCatalogAuthoritativeRemoval(t *testing.T) {
	cat := NewCatalog()

	// ownerA and ownerB have SAME provider and SAME account, but DIFFERENT scope!
	ownerA := mustOwner(t, "google-gemini", "acct-1", "scope-personal")
	ownerB := mustOwner(t, "google-gemini", "acct-1", "scope-otherKind")
	ownerC := mustOwner(t, "google-gemini", "acct-2", "scope-otherKind")

	snapA := mustSnapshot(t, ownerA, "gemini-1.5-flash")
	snapB := mustSnapshot(t, ownerB, "gemini-1.5-pro")
	snapC := mustSnapshot(t, ownerC, "gemini-2.0-flash")

	_ = cat.Put(snapA)
	_ = cat.Put(snapB)
	_ = cat.Put(snapC)

	if cat.Len() != 3 {
		t.Fatalf("expected initial Len() == 3, got %d", cat.Len())
	}

	// 1. Invalid owner removal rejection
	if err := cat.Remove(Owner{}); err == nil {
		t.Errorf("expected Remove with invalid Owner to fail")
	}
	if cat.Len() != 3 {
		t.Errorf("expected Len() == 3 after rejected Remove")
	}

	// 2. Successful removal of ownerA
	if err := cat.Remove(ownerA); err != nil {
		t.Fatalf("Remove ownerA failed: %v", err)
	}
	if cat.Len() != 2 {
		t.Fatalf("expected Len() == 2 after removing ownerA, got %d", cat.Len())
	}

	_, ok, err := cat.Get(ownerA)
	if err != nil {
		t.Fatalf("Get ownerA error: %v", err)
	}
	if ok {
		t.Errorf("expected ownerA to be removed from catalog")
	}

	// 3. Second Remove(ownerA) is idempotent (returns nil)
	if err := cat.Remove(ownerA); err != nil {
		t.Errorf("second Remove(ownerA) expected nil, got %v", err)
	}
	if cat.Len() != 2 {
		t.Errorf("expected Len() == 2 after second Remove(ownerA)")
	}

	// 4. Verify ownerB (same provider & account, different scope) is completely untouched
	gotB, ok, err := cat.Get(ownerB)
	if err != nil || !ok {
		t.Fatalf("Get ownerB failed: ok=%v, err=%v", ok, err)
	}
	if gotB.Variants().Values()[0].HostModelID().String() != "gemini-1.5-pro" {
		t.Errorf("ownerB snapshot was affected by ownerA removal!")
	}

	// 5. Verify ownerC (different account) is completely untouched
	gotC, ok, err := cat.Get(ownerC)
	if err != nil || !ok {
		t.Fatalf("Get ownerC failed: ok=%v, err=%v", ok, err)
	}
	if gotC.Variants().Values()[0].HostModelID().String() != "gemini-2.0-flash" {
		t.Errorf("ownerC snapshot was affected by ownerA removal!")
	}
}

func TestCatalogDiscoveryFailureFailClosedContract(t *testing.T) {
	cat := NewCatalog()

	ownerA := mustOwner(t, "google-gemini", "acct-1", "scope-personal")
	ownerB := mustOwner(t, "google-gemini", "acct-2", "scope-otherKind")

	snapA1 := mustSnapshot(t, ownerA, "gemini-1.5-flash")
	snapB1 := mustSnapshot(t, ownerB, "gemini-1.5-pro")

	_ = cat.Put(snapA1)
	_ = cat.Put(snapB1)

	// 1. Direct Catalog Behavior: Calling Put with an invalid Snapshot on populated catalog MUST fail and NOT mutate state
	if err := cat.Put(Snapshot{}); err == nil {
		t.Fatalf("expected Put with invalid snapshot to fail")
	}

	gotA, ok, err := cat.Get(ownerA)
	if err != nil || !ok || gotA.Variants().Values()[0].HostModelID().String() != "gemini-1.5-flash" {
		t.Errorf("ownerA LKG was mutated by rejected Put!")
	}

	gotB, ok, err := cat.Get(ownerB)
	if err != nil || !ok || gotB.Variants().Values()[0].HostModelID().String() != "gemini-1.5-pro" {
		t.Errorf("ownerB LKG was mutated by rejected Put!")
	}

	if cat.Len() != 2 {
		t.Errorf("catalog Len() changed after rejected Put, got %d", cat.Len())
	}

	// 2. Caller Transport Failure Contract: On discovery transport failure, caller refrains from calling Put or Remove
	simulateDiscoveryCycle := func(owner Owner, shouldFail bool) error {
		if shouldFail {
			// Discovery transport failure: caller contract specifies NO catalog mutation call
			return invalid("discovery", "simulated transport error")
		}
		snapNew := mustSnapshot(t, owner, "gemini-2.0-flash")
		return cat.Put(snapNew)
	}

	err = simulateDiscoveryCycle(ownerA, true)
	if err == nil {
		t.Fatalf("expected discovery cycle to return error")
	}

	// Verify catalog state is completely preserved
	gotA2, ok, err := cat.Get(ownerA)
	if err != nil || !ok || gotA2.Variants().Values()[0].HostModelID().String() != "gemini-1.5-flash" {
		t.Errorf("ownerA LKG was modified during transport failure!")
	}

	gotB2, ok, err := cat.Get(ownerB)
	if err != nil || !ok || gotB2.Variants().Values()[0].HostModelID().String() != "gemini-1.5-pro" {
		t.Errorf("ownerB LKG was modified during transport failure!")
	}

	if cat.Len() != 2 {
		t.Errorf("expected Len() == 2 after failed discovery cycle")
	}
}

func TestCatalogMarkStale(t *testing.T) {
	cat := NewCatalog()

	ownerA := mustOwner(t, "google-gemini", "acct-1", "scope-personal")
	ownerB := mustOwner(t, "google-gemini", "acct-2", "scope-otherKind")
	missingOwner := mustOwner(t, "google-gemini", "acct-3", "scope-otherKind")

	hostID1, _ := models.ParseHostModelID("gemini-1.5-flash")
	provID1, _ := models.ParseProviderModelID("gemini-1.5-flash")
	upID1, _ := models.ParseUpstreamExecutionModelID("gemini-1.5-flash")
	famID1, _ := models.ParseFamilyID("gemini-1-5")
	disp1, _ := models.ParseDisplayName("Gemini 1.5 Flash")
	tokenLimit1, _ := models.NewTokenLimit(1000000)

	varInput1 := models.ServingVariantInput{
		HostModelID:              hostID1,
		ProviderModelID:          provID1,
		UpstreamExecutionModelID: upID1,
		FamilyID:                 famID1,
		DisplayName:              disp1,
		Capabilities:             []models.Capability{models.CapabilityText, models.CapabilityThinking},
		ContextTokenLimit:        tokenLimit1,
		OutputTokenLimit:         models.AbsentTokenLimit(),
		Freshness:                models.FreshnessFresh,
	}

	hostID2, _ := models.ParseHostModelID("gemini-1.5-pro")
	provID2, _ := models.ParseProviderModelID("gemini-1.5-pro")
	upID2, _ := models.ParseUpstreamExecutionModelID("gemini-1.5-pro")
	famID2, _ := models.ParseFamilyID("gemini-1-5")

	varInput2 := models.ServingVariantInput{
		HostModelID:              hostID2,
		ProviderModelID:          provID2,
		UpstreamExecutionModelID: upID2,
		FamilyID:                 famID2,
		DisplayName:              models.AbsentDisplayName(),
		Capabilities:             []models.Capability{models.CapabilityText},
		ContextTokenLimit:        models.AbsentTokenLimit(),
		OutputTokenLimit:         models.AbsentTokenLimit(),
		Freshness:                models.FreshnessFresh,
	}

	variant1 := mustVariantWithInput(t, varInput1)
	variant2 := mustVariantWithInput(t, varInput2)

	snapA := mustSnapshotWithVariants(t, ownerA, []models.ServingVariant{variant1, variant2})
	snapB := mustSnapshot(t, ownerB, "gemini-2.0-flash")

	if err := cat.Put(snapA); err != nil {
		t.Fatalf("Put snapA failed: %v", err)
	}
	if err := cat.Put(snapB); err != nil {
		t.Fatalf("Put snapB failed: %v", err)
	}

	// 1. Invalid Owner: returns validation error and no state mutation
	if err := cat.MarkStale(Owner{}); err == nil {
		t.Fatalf("expected MarkStale with invalid Owner to fail")
	}
	if cat.Len() != 2 {
		t.Errorf("expected catalog Len() == 2 after rejected MarkStale, got %d", cat.Len())
	}

	// 2. Valid Missing Owner: returns nil without creating snapshot or mutating catalog (Idempotent No-Op)
	if err := cat.MarkStale(missingOwner); err != nil {
		t.Fatalf("expected MarkStale(missingOwner) to return nil, got %v", err)
	}
	if cat.Len() != 2 {
		t.Errorf("expected catalog Len() == 2 after missingOwner MarkStale, got %d", cat.Len())
	}
	_, ok, err := cat.Get(missingOwner)
	if err != nil {
		t.Fatalf("Get(missingOwner) error: %v", err)
	}
	if ok {
		t.Errorf("expected Get(missingOwner) to be miss (found == false)")
	}

	// 3. Existing Fresh LKG: MarkStale(ownerA) updates variants to stale while preserving immutable facts
	if err := cat.MarkStale(ownerA); err != nil {
		t.Fatalf("MarkStale(ownerA) failed: %v", err)
	}

	gotA, ok, err := cat.Get(ownerA)
	if err != nil || !ok {
		t.Fatalf("Get(ownerA) failed: ok=%v, err=%v", ok, err)
	}

	varsA := gotA.Variants().Values()
	if len(varsA) != 2 {
		t.Fatalf("expected 2 variants for ownerA, got %d", len(varsA))
	}

	for _, v := range varsA {
		if v.Freshness() != models.FreshnessStale {
			t.Errorf("expected variant %s freshness to be stale, got %v", v.ProviderModelID().String(), v.Freshness())
		}
	}

	// Verify immutable facts for variant 1
	v1 := varsA[0]
	if v1.HostModelID().String() != "gemini-1.5-flash" ||
		v1.ProviderModelID().String() != "gemini-1.5-flash" ||
		v1.UpstreamExecutionModelID().String() != "gemini-1.5-flash" ||
		v1.FamilyID().String() != "gemini-1-5" {
		t.Errorf("immutable IDs altered for variant 1")
	}
	if dn, ok := v1.DisplayName().Value(); !ok || dn != "Gemini 1.5 Flash" {
		t.Errorf("DisplayName altered for variant 1")
	}
	if tl, ok := v1.ContextTokenLimit().Value(); !ok || tl != 1000000 {
		t.Errorf("ContextTokenLimit altered for variant 1")
	}
	caps1 := v1.Capabilities()
	if len(caps1) != 2 || caps1[0] != models.CapabilityText || caps1[1] != models.CapabilityThinking {
		t.Errorf("Capabilities altered for variant 1: %v", caps1)
	}

	// 4. Repeat MarkStale(ownerA): Idempotent second call returns nil and preserves state
	if err := cat.MarkStale(ownerA); err != nil {
		t.Fatalf("second MarkStale(ownerA) failed: %v", err)
	}

	gotA2, ok, err := cat.Get(ownerA)
	if err != nil || !ok {
		t.Fatalf("Get(ownerA) after repeat MarkStale failed: ok=%v, err=%v", ok, err)
	}
	varsA2 := gotA2.Variants().Values()
	if len(varsA2) != 2 || varsA2[0].Freshness() != models.FreshnessStale || varsA2[1].Freshness() != models.FreshnessStale {
		t.Errorf("repeat MarkStale altered variant freshness state")
	}

	// 5. Exact Owner Isolation: ownerB snapshot must remain FreshnessFresh and unchanged
	gotB, ok, err := cat.Get(ownerB)
	if err != nil || !ok {
		t.Fatalf("Get(ownerB) failed: ok=%v, err=%v", ok, err)
	}
	varsB := gotB.Variants().Values()
	if len(varsB) != 1 {
		t.Fatalf("expected 1 variant for ownerB, got %d", len(varsB))
	}
	if varsB[0].Freshness() != models.FreshnessFresh {
		t.Errorf("ownerB variant freshness was altered by ownerA MarkStale: got %v", varsB[0].Freshness())
	}
}

func TestSnapshot_VariantFreshnessMismatch_Rejected(t *testing.T) {
	owner := mustOwner(t, "google-gemini", "acct-1", "scope-personal")
	hostID, _ := models.ParseHostModelID("gemini-1.5-flash")
	provID, _ := models.ParseProviderModelID("gemini-1.5-flash")
	upID, _ := models.ParseUpstreamExecutionModelID("gemini-1.5-flash")
	famID, _ := models.ParseFamilyID("family-a")

	staleVariant, err := models.NewServingVariant(models.ServingVariantInput{
		HostModelID:              hostID,
		ProviderModelID:          provID,
		UpstreamExecutionModelID: upID,
		FamilyID:                 famID,
		DisplayName:              models.AbsentDisplayName(),
		Capabilities:             []models.Capability{models.CapabilityText},
		ContextTokenLimit:        models.AbsentTokenLimit(),
		OutputTokenLimit:         models.AbsentTokenLimit(),
		Freshness:                models.FreshnessStale,
	})
	if err != nil {
		t.Fatalf("new serving variant failed: %v", err)
	}

	staleVariants, err := models.NewServingVariants([]models.ServingVariant{staleVariant})
	if err != nil {
		t.Fatalf("new serving variants failed: %v", err)
	}

	gen, _ := accounts.NewGeneration(1)
	ts, _ := accounts.ParseTimestamp("2026-07-25T18:00:00Z")

	// Attempt to create Snapshot with FreshnessFresh but variant with FreshnessStale
	_, err = NewSnapshot(owner, gen, ts, models.FreshnessFresh, staleVariants)
	if err == nil {
		t.Fatalf("expected NewSnapshot to fail when variant freshness does not match snapshot freshness")
	}
}
