package main

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	corecatalog "github.com/abenzerps/w8ro/internal/core/catalog"
	"github.com/abenzerps/w8ro/internal/core/models"
	"github.com/abenzerps/w8ro/internal/core/router"
)

type routingCommitFixture struct {
	*servingParityCatalogRepository
	commitErr error
}

func (repo *routingCommitFixture) Commit(ctx context.Context, request app.CatalogCommitRequest) (app.CatalogCommitResult, error) {
	if repo.commitErr != nil {
		return app.CatalogCommitResult{}, repo.commitErr
	}
	return app.CatalogCommitResult{CatalogSnapshot: repo.snapshot}, nil
}

func TestGatewayCatalogOnlyFreshOwnerSuccessClearsRuntimeExclusions(t *testing.T) {
	account := servingParityStateAccount(t).Account
	initial := testCatalogSnapshotWithDisplayName(t, account, []string{"sentinel-model"}, nil)
	core, _ := router.NewRouter(func() time.Time { return gateTestClock()() })
	base := &routingCommitFixture{servingParityCatalogRepository: &servingParityCatalogRepository{snapshot: initial}}
	repo := &gatewayRoutingCatalog{CatalogRepository: base, routing: core}
	if _, err := repo.Load(t.Context()); err != nil {
		t.Fatal(err)
	}
	ownerSnapshot := initial.Catalog.Snapshots()[0]
	variant := ownerSnapshot.Variants().Values()[0]
	key, _ := router.NewOfferingKey(account.ProviderID, variant.ProviderModelID())
	values, _ := models.NewServingVariants([]models.ServingVariant{variant})
	candidates, err := core.ResolveCandidates(key, []accounts.Account{account}, modelRoutingVariants{host: variant.HostModelID(), values: values}, true)
	if err != nil || len(candidates) != 1 {
		t.Fatal("candidate fixture invalid", err)
	}
	candidate := candidates[0]
	exclude := func() {
		core.ApplyFailure(candidate, router.ExecutionFailureModelNotEntitled, nil, false, []accounts.AccountID{account.ID})
	}
	exclude()
	transition, _ := app.NewCatalogAuthoritativeDiscoveryTransition(mustSemanticRevisionForRoutingTest(t))
	request := app.CatalogCommitRequest{
		ExpectedRevision: base.snapshot.Revision,
		Snapshot:         ownerSnapshot,
		Provenance:       transition,
	}
	for _, failure := range []error{app.ErrCatalogPreconditionFailed, app.ErrCatalogStaleRevision, errors.New("SENTINEL_COMMIT_FAILURE")} {
		base.commitErr = failure
		_, _ = repo.Commit(t.Context(), request)
		if core.CandidateEntitled(candidate) {
			t.Fatal("failed commit cleared exclusion")
		}
	}
	base.commitErr = nil
	stale, _ := app.NewCatalogFailureStaleCarryTransition(mustSemanticRevisionForRoutingTest(t))
	staleRequest := request
	staleRequest.Provenance = stale
	_, _ = repo.Commit(t.Context(), staleRequest)
	if core.CandidateEntitled(candidate) {
		t.Fatal("stale carry cleared exclusion")
	}
	// A higher document revision with the identical owner cannot prove success.
	base.snapshot.Revision++
	_, _ = repo.Load(t.Context())
	if core.CandidateEntitled(candidate) {
		t.Fatal("unrelated revision cleared exclusion")
	}
	request.ExpectedRevision = base.snapshot.Revision
	if _, err := repo.Commit(t.Context(), request); err != nil || !core.CandidateEntitled(candidate) {
		t.Fatal("observed identical success did not reopen", err)
	}
	exclude()
	timestamp, _ := accounts.ParseTimestamp(ownerSnapshot.FetchedAt().Time().Add(time.Minute).Format(time.RFC3339Nano))
	next, _ := corecatalog.NewSnapshot(ownerSnapshot.Owner(), ownerSnapshot.CredentialGeneration(), timestamp, models.FreshnessFresh, ownerSnapshot.Variants())
	catalog := corecatalog.NewCatalog()
	if err := catalog.Put(next); err != nil {
		t.Fatal(err)
	}
	base.snapshot = testCatalogSnapshot(t, catalog)
	base.snapshot.Revision = initial.Revision + 2
	_, _ = repo.Load(t.Context())
	if !core.CandidateEntitled(candidate) {
		t.Fatal("external authoritative owner change did not reopen")
	}
}

func TestGatewayCatalogRecoveryAfterCorruptionRebuildAndDeletion(t *testing.T) {
	account := servingParityStateAccount(t).Account
	initial := testCatalogSnapshotWithDisplayName(t, account, []string{"sentinel-model"}, nil)
	highRebuildRev := uint64(3_500_000_000_000_000)
	lowerRebuildRev := uint64(2_800_000_000_000_000)
	initial.Revision = highRebuildRev

	core, _ := router.NewRouter(func() time.Time { return gateTestClock()() })
	base := &routingCommitFixture{servingParityCatalogRepository: &servingParityCatalogRepository{snapshot: initial}}
	repo := &gatewayRoutingCatalog{CatalogRepository: base, routing: core}
	if _, err := repo.Load(t.Context()); err != nil {
		t.Fatal(err)
	}

	ownerSnapshot := initial.Catalog.Snapshots()[0]
	variant := ownerSnapshot.Variants().Values()[0]
	key, _ := router.NewOfferingKey(account.ProviderID, variant.ProviderModelID())
	values, _ := models.NewServingVariants([]models.ServingVariant{variant})
	candidates, err := core.ResolveCandidates(key, []accounts.Account{account}, modelRoutingVariants{host: variant.HostModelID(), values: values}, true)
	if err != nil || len(candidates) != 1 {
		t.Fatal("candidate fixture invalid", err)
	}
	candidate := candidates[0]
	exclude := func() {
		core.ApplyFailure(candidate, router.ExecutionFailureModelNotEntitled, nil, false, []accounts.AccountID{account.ID})
	}
	snapshotAt := func(offset time.Duration, revision uint64) (app.CatalogSnapshot, corecatalog.Snapshot) {
		ts, parseErr := accounts.ParseTimestamp(ownerSnapshot.FetchedAt().Time().Add(offset).Format(time.RFC3339Nano))
		if parseErr != nil {
			t.Fatal(parseErr)
		}
		ownerSnap, snapErr := corecatalog.NewSnapshot(ownerSnapshot.Owner(), ownerSnapshot.CredentialGeneration(), ts, models.FreshnessFresh, ownerSnapshot.Variants())
		if snapErr != nil {
			t.Fatal(snapErr)
		}
		cat := corecatalog.NewCatalog()
		if putErr := cat.Put(ownerSnap); putErr != nil {
			t.Fatal(putErr)
		}
		snap := testCatalogSnapshot(t, cat)
		snap.Revision = revision
		return snap, ownerSnap
	}

	transition, _ := app.NewCatalogAuthoritativeDiscoveryTransition(mustSemanticRevisionForRoutingTest(t))

	// 1. Consecutive corruption rebuild with lower NextCacheRebuildRevision (R2 < R1).
	exclude()
	emptyProvenance, _ := app.NewCatalogProvenance(app.CatalogProvenanceDocumentUnavailable, nil)
	base.snapshot = app.CatalogSnapshot{Revision: 0, Catalog: corecatalog.NewCatalog(), Provenance: emptyProvenance}
	if _, err := repo.Load(t.Context()); err != nil {
		t.Fatal(err)
	}
	if core.CandidateEntitled(candidate) {
		t.Fatal("empty revision-0 load cleared exclusion prematurely")
	}
	rebuiltSnap, rebuiltOwner := snapshotAt(time.Minute, lowerRebuildRev)
	base.snapshot = rebuiltSnap
	if _, err := repo.Commit(t.Context(), app.CatalogCommitRequest{
		ExpectedRevision: 0,
		Snapshot:         rebuiltOwner,
		Provenance:       transition,
	}); err != nil || !core.CandidateEntitled(candidate) {
		t.Fatalf("lower rebuild revision commit did not reopen exclusion: err=%v entitled=%v", err, core.CandidateEntitled(candidate))
	}

	// 2. File deletion and recreation (0 -> 1, lower than lowerRebuildRev).
	exclude()
	base.snapshot = app.CatalogSnapshot{Revision: 0, Catalog: corecatalog.NewCatalog(), Provenance: emptyProvenance}
	if _, err := repo.Load(t.Context()); err != nil {
		t.Fatal(err)
	}
	deletedSnap, deletedOwner := snapshotAt(2*time.Minute, 1)
	base.snapshot = deletedSnap
	if _, err := repo.Commit(t.Context(), app.CatalogCommitRequest{
		ExpectedRevision: 0,
		Snapshot:         deletedOwner,
		Provenance:       transition,
	}); err != nil || !core.CandidateEntitled(candidate) {
		t.Fatalf("0->1 deletion recovery commit did not reopen exclusion: err=%v entitled=%v", err, core.CandidateEntitled(candidate))
	}

	// 3. External rebuild to lower revision without observed rev-0 load, then local commit.
	base.snapshot, _ = snapshotAt(3*time.Minute, highRebuildRev)
	if _, err := repo.Load(t.Context()); err != nil {
		t.Fatal(err)
	}
	exclude()
	postExternalSnap, postExternalOwner := snapshotAt(4*time.Minute, lowerRebuildRev+1)
	base.snapshot = postExternalSnap
	if _, err := repo.Commit(t.Context(), app.CatalogCommitRequest{
		ExpectedRevision: lowerRebuildRev,
		Snapshot:         postExternalOwner,
		Provenance:       transition,
	}); err != nil || !core.CandidateEntitled(candidate) {
		t.Fatalf("local commit after external lower-revision rebuild did not reopen: err=%v entitled=%v", err, core.CandidateEntitled(candidate))
	}

	// 4. Delayed rev-0 load must not disturb rev-2 exclusion or let an older rev-1 commit clear it.
	rev2Snap, _ := snapshotAt(5*time.Minute, 2)
	base.snapshot = rev2Snap
	if _, err := repo.Load(t.Context()); err != nil {
		t.Fatal(err)
	}
	exclude()
	base.snapshot = app.CatalogSnapshot{Revision: 0, Catalog: corecatalog.NewCatalog(), Provenance: emptyProvenance}
	if _, err := repo.Load(t.Context()); err != nil {
		t.Fatal(err)
	}
	if core.CandidateEntitled(candidate) {
		t.Fatal("delayed rev-0 load cleared rev-2 exclusion")
	}
	olderRev1Snap, olderRev1Owner := snapshotAt(2*time.Minute, 1)
	base.snapshot = olderRev1Snap
	if _, err := repo.Commit(t.Context(), app.CatalogCommitRequest{
		ExpectedRevision: 0,
		Snapshot:         olderRev1Owner,
		Provenance:       transition,
	}); err != nil {
		t.Fatal(err)
	}
	if core.CandidateEntitled(candidate) {
		t.Fatal("delayed older rev-1 commit cleared rev-2 exclusion after delayed rev-0 load")
	}

	// 5. Equal-revision external rebuild (rev 2 -> rev 2, newer timestamp) reopens exclusion.
	equalRevFreshSnap, _ := snapshotAt(6*time.Minute, 2)
	base.snapshot = equalRevFreshSnap
	if _, err := repo.Load(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !core.CandidateEntitled(candidate) {
		t.Fatal("equal-revision external rebuild with newer timestamp did not reopen exclusion")
	}

	// 6. Clock rollback (older timestamp) with higher revision (rev 3 > rev 2) reopens exclusion.
	exclude()
	rolledBackSnap, _ := snapshotAt(-time.Minute, 3)
	base.snapshot = rolledBackSnap
	if _, err := repo.Load(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !core.CandidateEntitled(candidate) {
		t.Fatal("higher-revision load under clock rollback did not reopen exclusion")
	}

	// 7. Delayed older snapshot with lower revision remains rejected.
	exclude()
	delayedLowerSnap, _ := snapshotAt(-2*time.Minute, 2)
	base.snapshot = delayedLowerSnap
	if _, err := repo.Load(t.Context()); err != nil {
		t.Fatal(err)
	}
	if core.CandidateEntitled(candidate) {
		t.Fatal("delayed older snapshot reopened newer exclusion")
	}
}

func mustSemanticRevisionForRoutingTest(t *testing.T) app.ModelCatalogSemanticRevision {
	t.Helper()
	value, err := app.ParseModelCatalogSemanticRevision("model-catalog-v1")
	if err != nil {
		t.Fatal(err)
	}
	return value
}
