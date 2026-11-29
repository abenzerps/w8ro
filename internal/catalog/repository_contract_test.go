package catalog

import (
	"testing"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
)

func TestOwnerPrecondition_Validation(t *testing.T) {
	owner := mustOwner(t, "google-gemini", "acct-1", "personal", "personal")
	gen, _ := accounts.NewGeneration(1)

	validPres := OwnerPrecondition{
		Owner:              owner,
		ExpectedPresence:   true,
		ExpectedGeneration: &gen,
	}
	if err := validPres.Validate(); err != nil {
		t.Errorf("expected valid presence precondition, got %v", err)
	}

	validAbs := OwnerPrecondition{
		Owner:              owner,
		ExpectedPresence:   false,
		ExpectedGeneration: nil,
	}
	if err := validAbs.Validate(); err != nil {
		t.Errorf("expected valid absence precondition, got %v", err)
	}

	invalidPres := OwnerPrecondition{
		Owner:              owner,
		ExpectedPresence:   true,
		ExpectedGeneration: nil,
	}
	if err := invalidPres.Validate(); err == nil {
		t.Errorf("expected error for presence precondition with nil generation")
	}

	invalidAbs := OwnerPrecondition{
		Owner:              owner,
		ExpectedPresence:   false,
		ExpectedGeneration: &gen,
	}
	if err := invalidAbs.Validate(); err == nil {
		t.Errorf("expected error for absence precondition with non-nil generation")
	}
}

func TestRepository_OwnerPreconditions_Enforcement(t *testing.T) {
	ctx := deadlineContext(t)
	ownerA := mustOwner(t, "google-gemini", "acct-1", "personal", "personal")
	ownerB := mustOwner(t, "google-gemini", "acct-2", "personal", "personal")

	snapA := mustSnapshot(t, ownerA, "gemini-1.5-flash")
	snapB := mustSnapshot(t, ownerB, "gemini-1.5-pro")

	stateChecker := &mockStateChecker{
		precondition: validMockState(ownerA, 1),
		found:        true,
	}
	repo, _ := setupTestRepository(t, stateChecker)

	// Precondition: expect target ownerA to be absent and ownerB to be absent
	gen1, _ := accounts.NewGeneration(1)
	req1 := CommitRequest{
		ExpectedRevision: 0,
		Snapshot:         snapA,
		Provenance:       mustAuthoritativeTransition(t),
		OwnerPreconditions: []OwnerPrecondition{
			{
				Owner:            ownerA,
				ExpectedPresence: false,
			},
			{
				Owner:            ownerB,
				ExpectedPresence: false,
			},
		},
	}

	res1, err := repo.Commit(ctx, req1)
	if err != nil || !res1.Changed {
		t.Fatalf("commit with valid absence precondition failed: %v", err)
	}
	rev1 := res1.CatalogSnapshot.Revision
	if rev1 < app.CacheRebuildRevisionMin || rev1 >= app.CacheRebuildRevisionMin<<1 {
		t.Fatalf("initial commit revision = %d, want in [2^51, 2^52)", rev1)
	}

	// Precondition: expect ownerA to be present at generation 1 and target ownerB to be absent when committing snapB
	stateChecker.precondition = validMockState(ownerB, 1)
	req2 := CommitRequest{
		ExpectedRevision: rev1,
		Snapshot:         snapB,
		Provenance:       mustAuthoritativeTransition(t),
		OwnerPreconditions: []OwnerPrecondition{
			{
				Owner:            ownerB,
				ExpectedPresence: false,
			},
			{
				Owner:              ownerA,
				ExpectedPresence:   true,
				ExpectedGeneration: &gen1,
			},
		},
	}

	res2, err := repo.Commit(ctx, req2)
	if err != nil || !res2.Changed || res2.CatalogSnapshot.Revision != rev1+1 {
		t.Fatalf("commit with valid presence precondition = (changed=%v rev=%d err=%v), want rev=%d", res2.Changed, res2.CatalogSnapshot.Revision, err, rev1+1)
	}

	// Precondition: expect ownerA to be at generation 999 -> MUST FAIL
	genWrong, _ := accounts.NewGeneration(999)
	genB1, _ := accounts.NewGeneration(1)
	reqWrong := CommitRequest{
		ExpectedRevision: res2.CatalogSnapshot.Revision,
		Snapshot:         snapB,
		Provenance:       mustAuthoritativeTransition(t),
		OwnerPreconditions: []OwnerPrecondition{
			{
				Owner:              ownerB,
				ExpectedPresence:   true,
				ExpectedGeneration: &genB1,
			},
			{
				Owner:              ownerA,
				ExpectedPresence:   true,
				ExpectedGeneration: &genWrong,
			},
		},
	}

	_, err = repo.Commit(ctx, reqWrong)
	if err != ErrPreconditionFailed {
		t.Errorf("expected ErrPreconditionFailed for generation mismatch precondition, got %v", err)
	}
}
