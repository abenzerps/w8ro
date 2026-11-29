package catalog

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	corecatalog "github.com/abenzerps/w8ro/internal/core/catalog"
	"github.com/abenzerps/w8ro/internal/core/models"
	"github.com/abenzerps/w8ro/internal/localfs"
	"github.com/abenzerps/w8ro/internal/state"
	"github.com/abenzerps/w8ro/internal/testhome"
)

type mockStateChecker struct {
	precondition app.StateAccountPrecondition
	found        bool
	err          error
}

func (m *mockStateChecker) CheckStatePrecondition(ctx context.Context, providerID accounts.ProviderID, accountID accounts.AccountID) (app.StateAccountPrecondition, bool, error) {
	if m.err != nil {
		return app.StateAccountPrecondition{}, false, m.err
	}
	return m.precondition, m.found, nil
}

func deadlineContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func repositoryTestRoot(t *testing.T) string {
	t.Helper()
	return filepath.Join(testhome.PrivateDir(t, ".w8ro-catalog-test-"), "state-root")
}

func setupTestRepository(t *testing.T, stateChecker app.StatePreconditionChecker) (Repository, string) {
	t.Helper()
	root := repositoryTestRoot(t)
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatalf("mkdir root failed: %v", err)
	}

	targetName, err := localfs.NewEntryName("catalog.json")
	if err != nil {
		t.Fatalf("target name failed: %v", err)
	}
	lockName, err := localfs.NewEntryName("mutation.lock")
	if err != nil {
		t.Fatalf("lock name failed: %v", err)
	}

	scoped, err := localfs.NewScopedEntry(root, targetName, lockName)
	if err != nil {
		t.Fatalf("new scoped entry failed: %v", err)
	}

	provenanceName, err := localfs.NewEntryName("catalog-provenance.json")
	if err != nil {
		t.Fatalf("provenance name failed: %v", err)
	}
	provenanceScoped, err := localfs.NewScopedEntry(root, provenanceName, lockName)
	if err != nil {
		t.Fatalf("new provenance scoped entry failed: %v", err)
	}

	repo := NewRepository(scoped, provenanceScoped, stateChecker)
	return repo, root
}

func validMockState(owner corecatalog.Owner, gen uint64) app.StateAccountPrecondition {
	g, _ := accounts.NewGeneration(gen)
	return app.StateAccountPrecondition{
		AccountID:            owner.AccountID(),
		ProviderID:           owner.ProviderID(),
		Kind:                 owner.AccountKind(),
		ScopeKey:             owner.ScopeKey(),
		ManualInactive:       false,
		AuthenticationState:  accounts.AuthenticationReady,
		SetupState:           accounts.SetupReady,
		CredentialGeneration: g,
	}
}

func authoritativeRecoveryRequest(t *testing.T, snapshot corecatalog.Snapshot) CommitRequest {
	t.Helper()
	return CommitRequest{
		ExpectedRevision: 0,
		Snapshot:         snapshot,
		Provenance:       mustAuthoritativeTransition(t),
		OwnerPreconditions: []OwnerPrecondition{
			{Owner: snapshot.Owner(), ExpectedPresence: false},
		},
	}
}

func failureRecoveryRequest(t *testing.T, snapshot corecatalog.Snapshot) CommitRequest {
	t.Helper()
	return CommitRequest{
		ExpectedRevision: 0,
		Snapshot:         snapshot,
		Provenance:       mustFailureStaleTransition(t),
		OwnerPreconditions: []OwnerPrecondition{
			{Owner: snapshot.Owner(), ExpectedPresence: false},
		},
	}
}

func TestRepository_LoadAbsentFile(t *testing.T) {
	t.Parallel()
	ctx := deadlineContext(t)
	repo, root := setupTestRepository(t, nil)

	snap, err := repo.Load(ctx)
	if err != nil {
		t.Fatalf("Load absent file failed: %v", err)
	}
	if snap.Revision != 0 {
		t.Errorf("expected revision 0 for absent file, got %d", snap.Revision)
	}
	if snap.Catalog.Len() != 0 {
		t.Errorf("expected empty catalog for absent file, got len %d", snap.Catalog.Len())
	}
	if snap.Provenance.Status() != app.CatalogProvenanceDocumentMissing {
		t.Errorf("expected missing companion status, got %v", snap.Provenance.Status())
	}
	for _, target := range []string{"catalog.json", "catalog-provenance.json"} {
		if _, err := os.Stat(filepath.Join(root, target)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("read path mutated absent %s: %v", target, err)
		}
	}
}

func TestRepository_NilStateChecker_FailClosed(t *testing.T) {
	t.Parallel()
	ctx := deadlineContext(t)
	ownerA := mustOwner(t, "google-gemini", "acct-1", "personal", "personal")
	snapA := mustSnapshot(t, ownerA, "gemini-1.5-flash")

	repo, _ := setupTestRepository(t, nil)

	req := CommitRequest{
		ExpectedRevision: 0,
		Snapshot:         snapA,
		Provenance:       mustAuthoritativeTransition(t),
		OwnerPreconditions: []OwnerPrecondition{
			{Owner: ownerA, ExpectedPresence: false},
		},
	}

	_, err := repo.Commit(ctx, req)
	if err != ErrPreconditionFailed {
		t.Errorf("expected ErrPreconditionFailed when stateChecker is nil on Commit, got %v", err)
	}
}

func TestRepository_FirstWrite_CSPRNGRevision(t *testing.T) {
	t.Parallel()
	ctx := deadlineContext(t)
	ownerA := mustOwner(t, "google-gemini", "acct-1", "personal", "personal")
	snapA := mustSnapshot(t, ownerA, "gemini-1.5-flash")

	stateChecker := &mockStateChecker{
		precondition: validMockState(ownerA, 1),
		found:        true,
	}
	repo, _ := setupTestRepository(t, stateChecker)

	req := CommitRequest{
		ExpectedRevision: 0,
		Snapshot:         snapA,
		Provenance:       mustAuthoritativeTransition(t),
		OwnerPreconditions: []OwnerPrecondition{
			{Owner: ownerA, ExpectedPresence: false},
		},
	}

	res, err := repo.Commit(ctx, req)
	if err != nil {
		t.Fatalf("first write Commit failed: %v", err)
	}

	if !res.Changed {
		t.Errorf("expected Changed == true on first write")
	}
	initialRev := res.CatalogSnapshot.Revision
	if initialRev < app.CacheRebuildRevisionMin || initialRev >= app.CacheRebuildRevisionMin<<1 {
		t.Errorf("expected initial revision in [2^51, 2^52), got %d", initialRev)
	}

	// Verify Load reads the exact CSPRNG initial revision
	loaded, err := repo.Load(ctx)
	if err != nil {
		t.Fatalf("Load failed after first write: %v", err)
	}
	if loaded.Revision != initialRev {
		t.Errorf("expected loaded revision %d, got %d", initialRev, loaded.Revision)
	}
	if loaded.Catalog.Len() != 1 {
		t.Errorf("expected catalog length 1, got %d", loaded.Catalog.Len())
	}
}

func TestRepository_SemanticNoChange_ChangedFalse(t *testing.T) {
	t.Parallel()
	ctx := deadlineContext(t)
	ownerA := mustOwner(t, "google-gemini", "acct-1", "personal", "personal")
	snapA := mustSnapshot(t, ownerA, "gemini-1.5-flash")

	stateChecker := &mockStateChecker{
		precondition: validMockState(ownerA, 1),
		found:        true,
	}
	repo, _ := setupTestRepository(t, stateChecker)

	req := CommitRequest{
		ExpectedRevision: 0,
		Snapshot:         snapA,
		Provenance:       mustAuthoritativeTransition(t),
		OwnerPreconditions: []OwnerPrecondition{
			{Owner: ownerA, ExpectedPresence: false},
		},
	}

	// First commit: CSPRNG revision in [2^51, 2^52), Changed: true
	res1, err := repo.Commit(ctx, req)
	if err != nil || !res1.Changed {
		t.Fatalf("first commit failed: %v, changed=%v", err, res1.Changed)
	}
	initialRev := res1.CatalogSnapshot.Revision
	if initialRev < app.CacheRebuildRevisionMin || initialRev >= app.CacheRebuildRevisionMin<<1 {
		t.Fatalf("first commit revision = %d, want in [2^51, 2^52)", initialRev)
	}

	// Second commit with same snapshot and ExpectedRevision initialRev
	gen1, _ := accounts.NewGeneration(1)
	req2 := CommitRequest{
		ExpectedRevision: initialRev,
		Snapshot:         snapA,
		Provenance:       mustAuthoritativeTransition(t),
		OwnerPreconditions: []OwnerPrecondition{
			{Owner: ownerA, ExpectedPresence: true, ExpectedGeneration: &gen1},
		},
	}

	res2, err := repo.Commit(ctx, req2)
	if err != nil {
		t.Fatalf("second commit failed: %v", err)
	}

	if res2.Changed {
		t.Errorf("expected Changed == false for semantically identical commit")
	}
	if res2.CatalogSnapshot.Revision != initialRev {
		t.Errorf("expected revision to remain %d on no-change commit, got %d", initialRev, res2.CatalogSnapshot.Revision)
	}
}

func TestRepository_StaleRevision_Rejected(t *testing.T) {
	t.Parallel()
	ctx := deadlineContext(t)
	ownerA := mustOwner(t, "google-gemini", "acct-1", "personal", "personal")
	snapA := mustSnapshot(t, ownerA, "gemini-1.5-flash")

	stateChecker := &mockStateChecker{
		precondition: validMockState(ownerA, 1),
		found:        true,
	}
	repo, _ := setupTestRepository(t, stateChecker)

	req := CommitRequest{
		ExpectedRevision: 99, // Mismatched expected revision
		Snapshot:         snapA,
		Provenance:       mustAuthoritativeTransition(t),
		OwnerPreconditions: []OwnerPrecondition{
			{Owner: ownerA, ExpectedPresence: false},
		},
	}

	_, err := repo.Commit(ctx, req)
	if err != ErrStaleRevision {
		t.Errorf("expected ErrStaleRevision, got %v", err)
	}
}

func TestRepository_StatePreconditionFailed_Rejected(t *testing.T) {
	t.Parallel()
	owner := mustOwner(t, "google-gemini", "acct-1", "personal", "personal")
	snapshot := mustSnapshot(t, owner, "gemini-1.5-flash")
	for _, test := range []struct {
		name   string
		change func(*app.StateAccountPrecondition)
	}{
		{"inactive account", func(state *app.StateAccountPrecondition) { state.ManualInactive = true }},
		{"reauth required", func(state *app.StateAccountPrecondition) {
			state.AuthenticationState = accounts.AuthenticationReauthRequired
		}},
		{"unrecognized setup pending", func(state *app.StateAccountPrecondition) {
			state.SetupState = accounts.SetupState("setup_pending")
		}},
		{"setup incomplete", func(state *app.StateAccountPrecondition) { state.SetupState = accounts.SetupIncomplete }},
		{"provider id mismatch", func(state *app.StateAccountPrecondition) {
			state.ProviderID, _ = accounts.ParseProviderID("anthropic")
		}},
		{"account id mismatch", func(state *app.StateAccountPrecondition) {
			state.AccountID, _ = accounts.ParseAccountID("acct-other")
		}},
		{"credential generation mismatch", func(state *app.StateAccountPrecondition) {
			state.CredentialGeneration, _ = accounts.NewGeneration(999)
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			precondition := validMockState(owner, 1)
			test.change(&precondition)
			repo, root := setupTestRepository(t, &mockStateChecker{precondition: precondition, found: true})
			if _, err := repo.Commit(deadlineContext(t), authoritativeRecoveryRequest(t, snapshot)); err != ErrPreconditionFailed {
				t.Fatalf("Commit error = %v, want ErrPreconditionFailed", err)
			}
			for _, name := range []string{"catalog.json", "catalog-provenance.json"} {
				if _, err := os.Lstat(filepath.Join(root, name)); !os.IsNotExist(err) {
					t.Fatalf("rejected commit altered %s: stat error = %v", name, err)
				}
			}
		})
	}
}

func TestRepository_RevisionOverflowRejectsChangedCatalog(t *testing.T) {
	t.Parallel()
	owner := mustOwner(t, "google-gemini", "acct-1", "personal", "personal")
	snapshot := mustSnapshot(t, owner, "gemini-1.5-flash")
	repo, root := setupTestRepository(t, &mockStateChecker{precondition: validMockState(owner, 1), found: true})
	before, err := CanonicalEncodeCatalog(corecatalog.NewCatalog(), math.MaxUint64)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "catalog.json")
	if err := os.WriteFile(path, before, 0o600); err != nil {
		t.Fatal(err)
	}
	req := authoritativeRecoveryRequest(t, snapshot)
	req.ExpectedRevision = math.MaxUint64
	if _, err := repo.Commit(deadlineContext(t), req); err != ErrCatalogUnavailable {
		t.Fatalf("Commit at max revision = %v, want ErrCatalogUnavailable", err)
	}
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("revision overflow changed catalog bytes: read error = %v", err)
	}
	if _, err := os.Lstat(filepath.Join(root, "catalog-provenance.json")); !os.IsNotExist(err) {
		t.Fatalf("revision overflow altered provenance: stat error = %v", err)
	}
}

func TestRepository_OwnerPreconditionValidation_Rejections(t *testing.T) {
	t.Parallel()
	ownerA := mustOwner(t, "google-gemini", "acct-1", "personal", "personal")
	ownerB := mustOwner(t, "google-gemini", "acct-2", "personal", "personal")
	snapA := mustSnapshot(t, ownerA, "gemini-1.5-flash")

	t.Run("empty preconditions", func(t *testing.T) {
		req := CommitRequest{
			ExpectedRevision:   0,
			Snapshot:           snapA,
			Provenance:         mustAuthoritativeTransition(t),
			OwnerPreconditions: []OwnerPrecondition{},
		}
		if err := req.Validate(); err == nil {
			t.Errorf("expected error for empty owner preconditions")
		}
	})

	t.Run("missing target owner precondition", func(t *testing.T) {
		req := CommitRequest{
			ExpectedRevision: 0,
			Snapshot:         snapA,
			Provenance:       mustAuthoritativeTransition(t),
			OwnerPreconditions: []OwnerPrecondition{
				{Owner: ownerB, ExpectedPresence: false},
			},
		}
		if err := req.Validate(); err == nil {
			t.Errorf("expected error when target owner precondition is missing")
		}
	})

	t.Run("duplicate owner precondition", func(t *testing.T) {
		req := CommitRequest{
			ExpectedRevision: 0,
			Snapshot:         snapA,
			Provenance:       mustAuthoritativeTransition(t),
			OwnerPreconditions: []OwnerPrecondition{
				{Owner: ownerA, ExpectedPresence: false},
				{Owner: ownerA, ExpectedPresence: false},
			},
		}
		if err := req.Validate(); err == nil {
			t.Errorf("expected error for duplicate owner precondition")
		}
	})
}

func TestRepository_CorruptEmptyAndOversizeCatalog_LoadEmptyAndCommitRebuilds(t *testing.T) {
	t.Parallel()
	oversizeData := make([]byte, MaxCatalogDocumentBytes+1024)
	for i := range oversizeData {
		oversizeData[i] = ' '
	}
	cases := []struct {
		name string
		data []byte
	}{
		{name: "corrupt JSON", data: []byte("corrupt_garbage_json")},
		{name: "empty file", data: []byte{}},
		{name: "oversize file", data: oversizeData},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := deadlineContext(t)
			ownerA := mustOwner(t, "google-gemini", "acct-1", "personal", "personal")
			snapA := mustSnapshot(t, ownerA, "gemini-1.5-flash")

			stateChecker := &mockStateChecker{
				precondition: validMockState(ownerA, 1),
				found:        true,
			}
			repo, root := setupTestRepository(t, stateChecker)

			targetPath := filepath.Join(root, "catalog.json")
			if err := os.WriteFile(targetPath, tc.data, 0600); err != nil {
				t.Fatalf("write target failed: %v", err)
			}

			// Load treats content corruption as an empty catalog without mutating disk.
			loaded, err := repo.Load(ctx)
			if err != nil {
				t.Fatalf("Load failed on %s: %v", tc.name, err)
			}
			if loaded.Revision != 0 || loaded.Catalog == nil || loaded.Catalog.Len() != 0 {
				t.Fatalf("expected empty rev 0 catalog on %s, got rev=%d len=%d", tc.name, loaded.Revision, loaded.Catalog.Len())
			}

			// Non-zero expected revision on corrupt file fails closed with ErrStaleRevision.
			staleReq := authoritativeRecoveryRequest(t, snapA)
			staleReq.ExpectedRevision = 2
			if _, err := repo.Commit(ctx, staleReq); err != ErrStaleRevision {
				t.Fatalf("expected ErrStaleRevision on stale expected revision, got %v", err)
			}

			// Authoritative discovery Commit at revision 0 atomically rebuilds catalog at a CSPRNG non-colliding revision.
			res, err := repo.Commit(ctx, authoritativeRecoveryRequest(t, snapA))
			if err != nil {
				t.Fatalf("Commit rebuild failed on %s: %v", tc.name, err)
			}
			rebuiltRev := res.CatalogSnapshot.Revision
			if !res.Changed || rebuiltRev < app.CacheRebuildRevisionMin || rebuiltRev >= app.CacheRebuildRevisionMin<<1 {
				t.Fatalf("expected Changed=true and rebuild revision in [2^51, 2^52), got changed=%v rev=%d", res.Changed, rebuiltRev)
			}

			// A concurrent second rebuild using ExpectedRevision 0 fails closed with ErrStaleRevision.
			if _, err := repo.Commit(ctx, authoritativeRecoveryRequest(t, snapA)); err != ErrStaleRevision {
				t.Fatalf("expected ErrStaleRevision on second rebuild at rev 0, got %v", err)
			}

			reloaded, err := repo.Load(ctx)
			if err != nil {
				t.Fatalf("Load failed after rebuild: %v", err)
			}
			if reloaded.Revision != rebuiltRev || reloaded.Catalog.Len() != 1 {
				t.Fatalf("expected valid catalog rev=%d len=1, got rev=%d len=%d", rebuiltRev, reloaded.Revision, reloaded.Catalog.Len())
			}
			if reloaded.Provenance.Status() != app.CatalogProvenanceDocumentValid {
				t.Fatalf("expected valid provenance after rebuild, got %v", reloaded.Provenance.Status())
			}

			// Subsequent normal commit increments monotonically from rebuiltRev.
			snapUpdated := mustSnapshot(t, ownerA, "gemini-2.5-pro")
			gen1, _ := accounts.NewGeneration(1)
			nextReq := authoritativeRecoveryRequest(t, snapUpdated)
			nextReq.ExpectedRevision = rebuiltRev
			nextReq.OwnerPreconditions = []OwnerPrecondition{{
				Owner:              ownerA,
				ExpectedPresence:   true,
				ExpectedGeneration: &gen1,
			}}
			nextRes, err := repo.Commit(ctx, nextReq)
			if err != nil {
				t.Fatalf("normal Commit after rebuild failed: %v", err)
			}
			if !nextRes.Changed || nextRes.CatalogSnapshot.Revision != rebuiltRev+1 {
				t.Fatalf("expected rev=%d after normal commit, got changed=%v rev=%d", rebuiltRev+1, nextRes.Changed, nextRes.CatalogSnapshot.Revision)
			}
		})
	}
}

func TestRepository_CorruptCatalogRebuildPreventsABAOldCommitOverwrite(t *testing.T) {
	t.Parallel()
	ctx := deadlineContext(t)
	ownerA := mustOwner(t, "google-gemini", "acct-1", "personal", "personal")
	gen1, _ := accounts.NewGeneration(1)

	stateChecker := &mockStateChecker{
		precondition: validMockState(ownerA, 1),
		found:        true,
	}
	repo, root := setupTestRepository(t, stateChecker)

	// 1. Seed valid catalog from absent state with a CSPRNG revision in [2^51, 2^52).
	initialSnap := mustSnapshot(t, ownerA, "gemini-old")
	seedRes, err := repo.Commit(ctx, authoritativeRecoveryRequest(t, initialSnap))
	initialRev := seedRes.CatalogSnapshot.Revision
	if err != nil || initialRev < app.CacheRebuildRevisionMin || initialRev >= app.CacheRebuildRevisionMin<<1 {
		t.Fatalf("seed absent catalog = (%d, %v), want rev in [2^51, 2^52)", initialRev, err)
	}

	// Job 1 observes initialRev before corruption.
	observedByOldJob, err := repo.Load(ctx)
	if err != nil || observedByOldJob.Revision != initialRev {
		t.Fatalf("old job Load = (%d, %v), want rev %d", observedByOldJob.Revision, err, initialRev)
	}

	// 2. Corrupt catalog.json on disk.
	targetPath := filepath.Join(root, "catalog.json")
	if err := os.WriteFile(targetPath, []byte("corrupt_aba_catalog{{{"), 0600); err != nil {
		t.Fatal(err)
	}

	// 3. Another process loads corrupt catalog (rev 0) and rebuilds with fresh models.
	corruptLoad, err := repo.Load(ctx)
	if err != nil || corruptLoad.Revision != 0 {
		t.Fatalf("corrupt Load = (%d, %v), want rev 0", corruptLoad.Revision, err)
	}
	freshSnap := mustSnapshot(t, ownerA, "gemini-fresh")
	rebuildRes, err := repo.Commit(ctx, authoritativeRecoveryRequest(t, freshSnap))
	if err != nil {
		t.Fatalf("rebuild Commit failed: %v", err)
	}
	rebuiltRev := rebuildRes.CatalogSnapshot.Revision
	if rebuiltRev == initialRev || rebuiltRev < app.CacheRebuildRevisionMin || rebuiltRev >= app.CacheRebuildRevisionMin<<1 {
		t.Fatalf("rebuiltRev = %d, want disjoint CSPRNG revision != %d in [2^51, 2^52)", rebuiltRev, initialRev)
	}

	// 4. Old job attempts both an older prepared discovery and a stale carry using initialRev.
	oldPrepared := mustSnapshot(t, ownerA, "gemini-old-prepared")
	oldDiscoveryReq := authoritativeRecoveryRequest(t, oldPrepared)
	oldDiscoveryReq.ExpectedRevision = observedByOldJob.Revision
	oldDiscoveryReq.OwnerPreconditions = []OwnerPrecondition{{
		Owner:              ownerA,
		ExpectedPresence:   true,
		ExpectedGeneration: &gen1,
	}}
	if _, err := repo.Commit(ctx, oldDiscoveryReq); err != ErrStaleRevision {
		t.Fatalf("old job discovery Commit = %v, want ErrStaleRevision", err)
	}

	ts, _ := accounts.ParseTimestamp("2026-07-25T10:00:00Z")
	staleSnap, err := corecatalog.NewSnapshot(ownerA, gen1, ts, models.FreshnessStale, models.ServingVariants{})
	if err != nil {
		t.Fatal(err)
	}
	oldStaleReq := failureRecoveryRequest(t, staleSnap)
	oldStaleReq.ExpectedRevision = observedByOldJob.Revision
	oldStaleReq.OwnerPreconditions = []OwnerPrecondition{{
		Owner:              ownerA,
		ExpectedPresence:   true,
		ExpectedGeneration: &gen1,
	}}
	if _, err := repo.Commit(ctx, oldStaleReq); err != ErrStaleRevision {
		t.Fatalf("old job stale carry Commit = %v, want ErrStaleRevision", err)
	}

	// 5. Verify fresh rebuilt catalog is untouched.
	after, err := repo.Load(ctx)
	if err != nil || after.Revision != rebuiltRev {
		t.Fatalf("Load after rejected ABA = (rev=%d, err=%v), want rev=%d", after.Revision, err, rebuiltRev)
	}
	stored, found, err := after.Catalog.Get(ownerA)
	if err != nil || !found || stored.Freshness() != models.FreshnessFresh || stored.Variants().Len() != 1 || stored.Variants().Values()[0].ProviderModelID().String() != "gemini-fresh" {
		t.Fatalf("fresh rebuilt catalog was altered: found=%v err=%v freshness=%v", found, err, stored.Freshness())
	}

	// 6. Repeated corruption chooses a distinct revision so a reader of rebuiltRev cannot ABA-overwrite.
	if err := os.WriteFile(targetPath, []byte("corrupt_aba_catalog_second{{{"), 0600); err != nil {
		t.Fatal(err)
	}
	secondFresh := mustSnapshot(t, ownerA, "gemini-fresh-v2")
	secondRebuild, err := repo.Commit(ctx, authoritativeRecoveryRequest(t, secondFresh))
	if err != nil {
		t.Fatalf("second rebuild failed: %v", err)
	}
	secondRev := secondRebuild.CatalogSnapshot.Revision
	if secondRev == rebuiltRev || secondRev == initialRev || secondRev < app.CacheRebuildRevisionMin || secondRev >= app.CacheRebuildRevisionMin<<1 {
		t.Fatalf("second rebuild rev = %d collided with prior (%d, %d) or out of range", secondRev, initialRev, rebuiltRev)
	}
	oldDiscoveryReq.ExpectedRevision = rebuiltRev
	if _, err := repo.Commit(ctx, oldDiscoveryReq); err != ErrStaleRevision {
		t.Fatalf("old job against repeated rebuild = %v, want ErrStaleRevision", err)
	}
}

func TestRepository_DeleteRecreatePreventsABAOldCommitOverwrite(t *testing.T) {
	t.Parallel()
	ctx := deadlineContext(t)
	ownerA := mustOwner(t, "google-gemini", "acct-1", "personal", "personal")
	gen1, _ := accounts.NewGeneration(1)

	stateChecker := &mockStateChecker{
		precondition: validMockState(ownerA, 1),
		found:        true,
	}
	repo, root := setupTestRepository(t, stateChecker)

	// 1. Seed absent catalog (rev1) and advance normally (rev1+1).
	seedSnap := mustSnapshot(t, ownerA, "gemini-seed")
	seedRes, err := repo.Commit(ctx, authoritativeRecoveryRequest(t, seedSnap))
	if err != nil || !seedRes.Changed {
		t.Fatalf("seed Commit failed: %v", err)
	}
	rev1 := seedRes.CatalogSnapshot.Revision
	if rev1 < app.CacheRebuildRevisionMin || rev1 >= app.CacheRebuildRevisionMin<<1 {
		t.Fatalf("rev1 = %d, want in [2^51, 2^52)", rev1)
	}

	stepSnap := mustSnapshot(t, ownerA, "gemini-step-1")
	stepReq := authoritativeRecoveryRequest(t, stepSnap)
	stepReq.ExpectedRevision = rev1
	stepReq.OwnerPreconditions = []OwnerPrecondition{{
		Owner:              ownerA,
		ExpectedPresence:   true,
		ExpectedGeneration: &gen1,
	}}
	stepRes, err := repo.Commit(ctx, stepReq)
	if err != nil || !stepRes.Changed || stepRes.CatalogSnapshot.Revision != rev1+1 {
		t.Fatalf("step Commit = (changed=%v rev=%d err=%v), want rev=%d", stepRes.Changed, stepRes.CatalogSnapshot.Revision, err, rev1+1)
	}

	// 2. Delete catalog.json and catalog-provenance.json, then recreate fresh data (rev2) and advance (rev2+1).
	if err := os.Remove(filepath.Join(root, "catalog.json")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(root, "catalog-provenance.json")); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	deletedLoad, err := repo.Load(ctx)
	if err != nil || deletedLoad.Revision != 0 {
		t.Fatalf("Load after delete = (rev=%d err=%v), want rev 0", deletedLoad.Revision, err)
	}

	recreateSnap := mustSnapshot(t, ownerA, "gemini-recreated")
	recreateRes, err := repo.Commit(ctx, authoritativeRecoveryRequest(t, recreateSnap))
	if err != nil || !recreateRes.Changed {
		t.Fatalf("recreate Commit failed: %v", err)
	}
	rev2 := recreateRes.CatalogSnapshot.Revision
	if rev2 == rev1 || rev2 == rev1+1 || rev2 < app.CacheRebuildRevisionMin || rev2 >= app.CacheRebuildRevisionMin<<1 {
		t.Fatalf("rev2 = %d, want disjoint CSPRNG revision != (%d, %d) in [2^51, 2^52)", rev2, rev1, rev1+1)
	}

	latestSnap := mustSnapshot(t, ownerA, "gemini-latest")
	latestReq := authoritativeRecoveryRequest(t, latestSnap)
	latestReq.ExpectedRevision = rev2
	latestReq.OwnerPreconditions = []OwnerPrecondition{{
		Owner:              ownerA,
		ExpectedPresence:   true,
		ExpectedGeneration: &gen1,
	}}
	latestRes, err := repo.Commit(ctx, latestReq)
	if err != nil || !latestRes.Changed || latestRes.CatalogSnapshot.Revision != rev2+1 {
		t.Fatalf("latest Commit = (changed=%v rev=%d err=%v), want rev=%d", latestRes.Changed, latestRes.CatalogSnapshot.Revision, err, rev2+1)
	}

	// 3. Stale retries carrying pre-delete revisions (rev1 and rev1+1) are rejected with ErrStaleRevision.
	stalePrepared := mustSnapshot(t, ownerA, "gemini-stale-retry")
	for _, oldRev := range []uint64{rev1, rev1 + 1} {
		retryReq := authoritativeRecoveryRequest(t, stalePrepared)
		retryReq.ExpectedRevision = oldRev
		retryReq.OwnerPreconditions = []OwnerPrecondition{{
			Owner:              ownerA,
			ExpectedPresence:   true,
			ExpectedGeneration: &gen1,
		}}
		if _, err := repo.Commit(ctx, retryReq); err != ErrStaleRevision {
			t.Fatalf("old retry at rev %d = %v, want ErrStaleRevision", oldRev, err)
		}
	}

	after, err := repo.Load(ctx)
	if err != nil || after.Revision != rev2+1 {
		t.Fatalf("Load after rejected delete-recreate ABA = (rev=%d err=%v), want rev=%d", after.Revision, err, rev2+1)
	}
	stored, found, err := after.Catalog.Get(ownerA)
	if err != nil || !found || stored.Variants().Len() != 1 || stored.Variants().Values()[0].ProviderModelID().String() != "gemini-latest" {
		t.Fatalf("latest recreated catalog was altered: found=%v err=%v", found, err)
	}
}

func TestRepository_CorruptCatalog_StaleCarryRejectedWithoutMutation(t *testing.T) {
	t.Parallel()
	ctx := deadlineContext(t)
	ownerA := mustOwner(t, "google-gemini", "acct-1", "personal", "personal")
	gen1, _ := accounts.NewGeneration(1)
	ts, _ := accounts.ParseTimestamp("2026-07-25T10:00:00Z")
	sv := models.ServingVariants{}
	staleSnap, err := corecatalog.NewSnapshot(ownerA, gen1, ts, models.FreshnessStale, sv)
	if err != nil {
		t.Fatalf("NewSnapshot failed: %v", err)
	}

	stateChecker := &mockStateChecker{
		precondition: validMockState(ownerA, 1),
		found:        true,
	}
	repo, root := setupTestRepository(t, stateChecker)

	targetPath := filepath.Join(root, "catalog.json")
	original := []byte("corrupt_garbage_json")
	if err := os.WriteFile(targetPath, original, 0600); err != nil {
		t.Fatalf("write corrupt target failed: %v", err)
	}

	if _, err := repo.Commit(ctx, failureRecoveryRequest(t, staleSnap)); err != ErrPreconditionFailed {
		t.Fatalf("expected ErrPreconditionFailed for stale carry on corrupt file, got %v", err)
	}
	after, err := os.ReadFile(targetPath)
	if err != nil || string(after) != string(original) {
		t.Fatalf("stale carry mutated corrupt catalog: after=%q err=%v", after, err)
	}
}

func TestRepository_UnsafeCatalogTargets_FailClosed(t *testing.T) {
	t.Parallel()
	ownerA := mustOwner(t, "google-gemini", "acct-1", "personal", "personal")
	snapA := mustSnapshot(t, ownerA, "gemini-1.5-flash")

	cases := []struct {
		name  string
		setup func(t *testing.T, root, target string)
	}{
		{
			name: "unreadable 0200",
			setup: func(t *testing.T, _, target string) {
				if err := os.WriteFile(target, []byte("corrupt"), 0600); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(target, 0200); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(target, 0600) })
			},
		},
		{
			name: "unsafe mode 0644",
			setup: func(t *testing.T, _, target string) {
				if err := os.WriteFile(target, []byte("corrupt"), 0600); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(target, 0644); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "symlink target",
			setup: func(t *testing.T, root, target string) {
				other := filepath.Join(root, "other.json")
				if err := os.WriteFile(other, []byte("corrupt"), 0600); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(other, target); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "directory target",
			setup: func(t *testing.T, _, target string) {
				if err := os.Mkdir(target, 0700); err != nil {
					t.Fatal(err)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := deadlineContext(t)
			stateChecker := &mockStateChecker{
				precondition: validMockState(ownerA, 1),
				found:        true,
			}
			repo, root := setupTestRepository(t, stateChecker)
			targetPath := filepath.Join(root, "catalog.json")
			tc.setup(t, root, targetPath)

			before, err := os.Lstat(targetPath)
			if err != nil {
				t.Fatal(err)
			}

			if _, err := repo.Load(ctx); err != ErrCatalogUnavailable {
				t.Fatalf("Load on %s = %v, want ErrCatalogUnavailable", tc.name, err)
			}
			if _, err := repo.Commit(ctx, authoritativeRecoveryRequest(t, snapA)); err != ErrCatalogUnavailable {
				t.Fatalf("Commit on %s = %v, want ErrCatalogUnavailable", tc.name, err)
			}

			after, err := os.Lstat(targetPath)
			if err != nil {
				t.Fatal(err)
			}
			if before.Mode() != after.Mode() || !os.SameFile(before, after) {
				t.Fatalf("unsafe target %s was mutated", tc.name)
			}
		})
	}
}

func TestRepository_AuthoritativeEmptyVariants_PreservedInCommit(t *testing.T) {
	t.Parallel()
	ctx := deadlineContext(t)
	ownerA := mustOwner(t, "google-gemini", "acct-1", "personal", "personal")

	emptyVariants, err := models.NewServingVariants(nil)
	if err != nil {
		t.Fatalf("new serving variants failed: %v", err)
	}
	gen, _ := accounts.NewGeneration(1)
	ts, _ := accounts.ParseTimestamp("2026-07-25T18:00:00Z")

	snapEmpty, err := corecatalog.NewSnapshot(ownerA, gen, ts, models.FreshnessFresh, emptyVariants)
	if err != nil {
		t.Fatalf("new snapshot failed: %v", err)
	}

	stateChecker := &mockStateChecker{
		precondition: validMockState(ownerA, 1),
		found:        true,
	}
	repo, _ := setupTestRepository(t, stateChecker)

	req := CommitRequest{
		ExpectedRevision: 0,
		Snapshot:         snapEmpty,
		Provenance:       mustAuthoritativeTransition(t),
		OwnerPreconditions: []OwnerPrecondition{
			{Owner: ownerA, ExpectedPresence: false},
		},
	}

	res, err := repo.Commit(ctx, req)
	if err != nil {
		t.Fatalf("commit empty snapshot failed: %v", err)
	}

	if res.CatalogSnapshot.Catalog.Len() != 1 {
		t.Errorf("expected authoritative empty snapshot to be preserved in catalog, got len %d", res.CatalogSnapshot.Catalog.Len())
	}

	got, found, err := res.CatalogSnapshot.Catalog.Get(ownerA)
	if err != nil || !found {
		t.Fatalf("Get ownerA failed: found=%v, err=%v", found, err)
	}
	if got.Variants().Len() != 0 {
		t.Errorf("expected 0 variants in preserved empty snapshot, got %d", got.Variants().Len())
	}
}

type barrierStateChecker struct {
	checkStarted chan struct{}
	releaseCheck chan struct{}
	target       app.StatePreconditionChecker
}

func (b *barrierStateChecker) CheckStatePrecondition(ctx context.Context, providerID accounts.ProviderID, accountID accounts.AccountID) (app.StateAccountPrecondition, bool, error) {
	if b.checkStarted != nil {
		select {
		case b.checkStarted <- struct{}{}:
		default:
		}
	}
	if b.releaseCheck != nil {
		select {
		case <-b.releaseCheck:
		case <-ctx.Done():
			return app.StateAccountPrecondition{}, false, ctx.Err()
		}
	}
	if b.target != nil {
		return b.target.CheckStatePrecondition(ctx, providerID, accountID)
	}
	return app.StateAccountPrecondition{}, false, nil
}

type raceCredential struct{}

func (*raceCredential) String() string               { return "[REDACTED]" }
func (*raceCredential) GoString() string             { return "[REDACTED]" }
func (*raceCredential) Format(fmt.State, rune)       {}
func (*raceCredential) MarshalJSON() ([]byte, error) { return nil, errors.New("not_serializable") }
func (*raceCredential) Dispose()                     {}

type raceCodec struct{}

func (*raceCodec) Encode(acc accounts.Account, _ app.ProviderCredential) (*app.EncodedCredential, error) {
	return app.NewEncodedCredential(1, []byte(fmt.Sprintf(`{"token":"token-gen-%d"}`, acc.CredentialGeneration.Uint64())))
}
func (*raceCodec) Decode(accounts.Account, *app.EncodedCredential) (app.ProviderCredential, error) {
	return &raceCredential{}, nil
}
func (*raceCodec) Validate(accounts.Account, app.ProviderCredential) error { return nil }

type raceResolver struct{}

func (*raceResolver) ResolveCredentialCodec(accounts.ProviderID) (app.CredentialCodec, error) {
	return &raceCodec{}, nil
}

func TestRepository_StateMutationInterleavingDeterministicRace(t *testing.T) {
	t.Parallel()
	ctx := deadlineContext(t)
	root := repositoryTestRoot(t)
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatalf("mkdir root failed: %v", err)
	}

	stateTarget, _ := localfs.NewEntryName("state.json")
	lockName, _ := localfs.NewEntryName("mutation.lock")
	catalogTarget, _ := localfs.NewEntryName("catalog.json")
	provenanceTarget, _ := localfs.NewEntryName("catalog-provenance.json")

	stateScoped, err := localfs.NewScopedEntry(root, stateTarget, lockName)
	if err != nil {
		t.Fatalf("stateScoped creation failed: %v", err)
	}
	stateRepo, err := state.NewRepository(stateScoped, &raceResolver{})
	if err != nil {
		t.Fatalf("state.NewRepository failed: %v", err)
	}
	realStateChecker := app.NewStateRepositoryChecker(stateRepo)

	accountID, _ := accounts.ParseAccountID("acct-race")
	providerID, _ := accounts.ParseProviderID("google-gemini")
	kind, _ := accounts.ParseAccountKind("personal")
	scope, _ := accounts.ParseScopeKey("personal")
	label, _ := accounts.ParseDisplayLabel("Race Account")
	gen1, _ := accounts.NewGeneration(1)
	ts1, _ := accounts.ParseTimestamp("2026-07-25T10:00:00Z")

	accInitial := accounts.Account{
		ID:                   accountID,
		ProviderID:           providerID,
		Kind:                 kind,
		ScopeKey:             scope,
		DisplayLabel:         label,
		AuthenticationState:  accounts.AuthenticationReady,
		SetupState:           accounts.SetupReady,
		CredentialGeneration: gen1,
		CreatedAt:            ts1,
		UpdatedAt:            ts1,
	}

	// Initialize state.json at revision 1
	initStateCtx, cancelInit := context.WithTimeout(ctx, 2*time.Second)
	defer cancelInit()
	_, errInit := stateRepo.Commit(initStateCtx, app.CommitRequest{
		ExpectedRevision: 0,
		Accounts: []app.StateAccount{{
			Account:    accInitial,
			Credential: &raceCredential{},
		}},
		AccountGenerationPreconditions: []app.AccountGenerationPrecondition{{
			AccountID:        accountID,
			ExpectedPresence: false,
		}},
	})
	if errInit != nil {
		t.Fatalf("stateRepo initial commit failed: %v", errInit)
	}

	ownerA, _ := corecatalog.NewOwner(providerID, accountID, kind, scope)
	snapA := mustSnapshot(t, ownerA, "gemini-1.5-flash")

	checkStarted := make(chan struct{}, 1)
	releaseCheck := make(chan struct{})
	barrier := &barrierStateChecker{
		checkStarted: checkStarted,
		releaseCheck: releaseCheck,
		target:       realStateChecker,
	}

	catalogScoped, err := localfs.NewScopedEntry(root, catalogTarget, lockName)
	if err != nil {
		t.Fatalf("catalogScoped creation failed: %v", err)
	}
	provenanceScoped, err := localfs.NewScopedEntry(root, provenanceTarget, lockName)
	if err != nil {
		t.Fatalf("provenanceScoped creation failed: %v", err)
	}
	repo := NewRepository(catalogScoped, provenanceScoped, barrier)

	// 1. Prove real stateRepo.Commit is BLOCKED by mutation.lock during catalog check/replacement window
	var commitErr error
	var commitRes CommitResult
	commitDone := make(chan struct{})

	req := CommitRequest{
		ExpectedRevision: 0,
		Snapshot:         snapA,
		Provenance:       mustAuthoritativeTransition(t),
		OwnerPreconditions: []OwnerPrecondition{
			{Owner: ownerA, ExpectedPresence: false},
		},
	}

	go func() {
		defer close(commitDone)
		commitRes, commitErr = repo.Commit(ctx, req)
	}()

	// Wait until catalog commit enters CheckStatePrecondition (holding mutation.lock)
	<-checkStarted

	// Attempt concurrent real stateRepo.Commit mutating credential generation to 2
	gen2, _ := accounts.NewGeneration(2)
	ts2, _ := accounts.ParseTimestamp("2026-07-25T10:01:00Z")
	accGen2 := accInitial
	accGen2.CredentialGeneration = gen2
	accGen2.UpdatedAt = ts2

	expGen1 := gen1
	stateMutateReq := app.CommitRequest{
		ExpectedRevision: 1,
		Accounts: []app.StateAccount{{
			Account:    accGen2,
			Credential: &raceCredential{},
		}},
		AccountGenerationPreconditions: []app.AccountGenerationPrecondition{{
			AccountID:          accountID,
			ExpectedPresence:   true,
			ExpectedGeneration: &expGen1,
		}},
	}

	shortCtx, shortCancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer shortCancel()

	_, errStateCommit := stateRepo.Commit(shortCtx, stateMutateReq)
	if errStateCommit == nil {
		t.Errorf("expected concurrent real stateRepo.Commit to be BLOCKED by mutation.lock during catalog commit, but succeeded")
	}

	// Release catalog commit lock
	close(releaseCheck)
	<-commitDone

	if commitErr != nil {
		t.Fatalf("catalog commit failed post-release: %v", commitErr)
	}
	initialCatRev := commitRes.CatalogSnapshot.Revision
	if !commitRes.Changed || initialCatRev < app.CacheRebuildRevisionMin || initialCatRev >= app.CacheRebuildRevisionMin<<1 {
		t.Errorf("expected catalog commit success in [2^51, 2^52), got changed=%v rev=%d", commitRes.Changed, initialCatRev)
	}

	// 2. Perform state mutation with full context now that catalog lock is released
	mutateCtx, cancelMutate := context.WithTimeout(ctx, 2*time.Second)
	defer cancelMutate()
	resMutate, errMutate := stateRepo.Commit(mutateCtx, stateMutateReq)
	if errMutate != nil || !resMutate.Changed {
		t.Fatalf("real stateRepo mutation failed: err=%v changed=%v", errMutate, resMutate.Changed)
	}

	// 3. Prove state mutation completed BEFORE catalog commit causes stale discovery to be rejected (no-mutation) using the SAME real checker
	staleReq := CommitRequest{
		ExpectedRevision: initialCatRev,
		Snapshot:         snapA, // Snapshot has gen 1
		Provenance:       mustAuthoritativeTransition(t),
		OwnerPreconditions: []OwnerPrecondition{
			{Owner: ownerA, ExpectedPresence: true, ExpectedGeneration: &gen1},
		},
	}

	_, errStaleCommit := repo.Commit(ctx, staleReq)
	if errStaleCommit != ErrPreconditionFailed {
		t.Errorf("expected ErrPreconditionFailed when state mutation completed before commit, got %v", errStaleCommit)
	}

	// Verify catalog file remained unchanged (no-mutation)
	loaded, errLoad := repo.Load(ctx)
	if errLoad != nil {
		t.Fatalf("Load after rejected commit failed: %v", errLoad)
	}
	if loaded.Revision != initialCatRev {
		t.Errorf("expected catalog revision to remain %d after no-mutation rejection, got %d", initialCatRev, loaded.Revision)
	}
}

func (*raceCredential) Usable() bool { return true }
