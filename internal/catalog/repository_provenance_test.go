package catalog

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	corecatalog "github.com/abenzerps/w8ro/internal/core/catalog"
	"github.com/abenzerps/w8ro/internal/localfs"
)

var errInjectedFilesystem = errors.New("injected_filesystem_failure")

type codedMemoryFilesystemError struct {
	code  localfs.Code
	cause error
}

func (e codedMemoryFilesystemError) Error() string      { return string(e.code) }
func (e codedMemoryFilesystemError) Code() localfs.Code { return e.code }
func (e codedMemoryFilesystemError) Unwrap() error      { return e.cause }

type pairedMemoryLock struct {
	mu           sync.Mutex
	hookMu       sync.Mutex
	lockCalls    int
	onBeforeLock func(int)
	closeErr     error
}

type pairedMemoryFilesystem struct {
	mu              sync.RWMutex
	data            []byte
	exists          bool
	readErr         error
	replaceErr      error
	afterReplaceErr error

	hookMu         sync.Mutex
	recoveryCalls  int
	beforeRecovery func(int)
}

type pairedMemoryStore struct {
	pair       *pairedMemoryLock
	catalog    *pairedMemoryFilesystem
	provenance *pairedMemoryFilesystem
}

func newPairedMemoryStore() *pairedMemoryStore {
	return &pairedMemoryStore{
		pair:       &pairedMemoryLock{},
		catalog:    &pairedMemoryFilesystem{},
		provenance: &pairedMemoryFilesystem{},
	}
}

func (store *pairedMemoryStore) ReadCatalog(ctx context.Context, limit int64) ([]byte, bool, error) {
	return store.catalog.Read(ctx, limit)
}

func (store *pairedMemoryStore) ReadProvenance(ctx context.Context, limit int64) ([]byte, bool, error) {
	return store.provenance.Read(ctx, limit)
}

func (store *pairedMemoryStore) WithExclusiveRecoveryPair(
	ctx context.Context,
	catalogLimit int64,
	provenanceLimit int64,
	catalogCallback func([]byte, bool, bool, func([]byte) error) error,
	provenanceCallback func([]byte, bool, bool, func([]byte) error) error,
) (result error) {
	if ctx == nil || ctx.Err() != nil {
		return context.Canceled
	}
	store.pair.hookMu.Lock()
	store.pair.lockCalls++
	call := store.pair.lockCalls
	beforeLock := store.pair.onBeforeLock
	store.pair.hookMu.Unlock()
	if beforeLock != nil {
		beforeLock(call)
	}

	store.pair.mu.Lock()
	anyCommitted := false
	defer func() {
		store.pair.hookMu.Lock()
		closeErr := store.pair.closeErr
		store.pair.closeErr = nil
		store.pair.hookMu.Unlock()
		store.pair.mu.Unlock()
		if closeErr == nil {
			return
		}
		if anyCommitted {
			result = codedMemoryFilesystemError{
				code:  localfs.CodeDurability,
				cause: errors.Join(result, closeErr),
			}
			return
		}
		if result == nil {
			result = closeErr
			return
		}
		code := localfs.CodeIOUnavailable
		var coded interface{ Code() localfs.Code }
		if errors.As(result, &coded) && coded.Code() != "" {
			code = coded.Code()
		}
		result = codedMemoryFilesystemError{
			code:  code,
			cause: errors.Join(result, closeErr),
		}
	}()

	phase1Err, phase1Committed := store.catalog.runRecoveryPhaseLocked(catalogLimit, catalogCallback)
	if phase1Committed {
		anyCommitted = true
	}
	if phase1Err != nil {
		return phase1Err
	}

	store.provenance.hookMu.Lock()
	store.provenance.recoveryCalls++
	provCall := store.provenance.recoveryCalls
	provHook := store.provenance.beforeRecovery
	store.provenance.hookMu.Unlock()
	if provHook != nil {
		provHook(provCall)
	}

	phase2Err, phase2Committed := store.provenance.runRecoveryPhaseLocked(provenanceLimit, provenanceCallback)
	if phase2Committed {
		anyCommitted = true
	}
	if phase2Err != nil {
		if phase1Committed && !isDurabilityFilesystemError(phase2Err) {
			return codedMemoryFilesystemError{
				code:  localfs.CodeDurability,
				cause: phase2Err,
			}
		}
		return phase2Err
	}
	return nil
}

func (filesystem *pairedMemoryFilesystem) Read(
	ctx context.Context,
	limit int64,
) ([]byte, bool, error) {
	if ctx == nil || ctx.Err() != nil {
		return nil, false, context.Canceled
	}
	filesystem.mu.RLock()
	defer filesystem.mu.RUnlock()
	if filesystem.readErr != nil {
		return nil, filesystem.exists, filesystem.readErr
	}
	if int64(len(filesystem.data)) > limit {
		return nil, filesystem.exists, ErrCatalogProvenanceTooLarge
	}
	return bytes.Clone(filesystem.data), filesystem.exists, nil
}

func (filesystem *pairedMemoryFilesystem) runRecoveryPhaseLocked(
	limit int64,
	callback func([]byte, bool, bool, func([]byte) error) error,
) (error, bool) {
	filesystem.mu.RLock()
	readErr := filesystem.readErr
	exists := filesystem.exists
	current := bytes.Clone(filesystem.data)
	filesystem.mu.RUnlock()
	if readErr != nil {
		return readErr, false
	}
	oversize := int64(len(current)) > limit
	if oversize {
		current = nil
	}

	replaced := false
	committed := false
	replace := func(content []byte) error {
		filesystem.mu.Lock()
		defer filesystem.mu.Unlock()
		if replaced {
			return errInjectedFilesystem
		}
		replaced = true
		if filesystem.replaceErr != nil {
			err := filesystem.replaceErr
			filesystem.replaceErr = nil
			return err
		}
		filesystem.data = bytes.Clone(content)
		filesystem.exists = true
		committed = true
		return nil
	}
	if err := callback(current, exists, oversize, replace); err != nil {
		if committed && !isDurabilityFilesystemError(err) {
			return codedMemoryFilesystemError{
				code:  localfs.CodeDurability,
				cause: err,
			}, true
		}
		return err, committed
	}
	filesystem.mu.Lock()
	afterReplaceErr := filesystem.afterReplaceErr
	filesystem.afterReplaceErr = nil
	filesystem.mu.Unlock()
	if committed && afterReplaceErr != nil {
		if !isDurabilityFilesystemError(afterReplaceErr) {
			return codedMemoryFilesystemError{
				code:  localfs.CodeDurability,
				cause: afterReplaceErr,
			}, true
		}
		return afterReplaceErr, true
	}
	return nil, committed
}

func (filesystem *pairedMemoryFilesystem) set(data []byte, exists bool) {
	filesystem.mu.Lock()
	filesystem.data = bytes.Clone(data)
	filesystem.exists = exists
	filesystem.mu.Unlock()
}

func (filesystem *pairedMemoryFilesystem) bytes() ([]byte, bool) {
	filesystem.mu.RLock()
	defer filesystem.mu.RUnlock()
	return bytes.Clone(filesystem.data), filesystem.exists
}

func (filesystem *pairedMemoryFilesystem) calls() int {
	filesystem.hookMu.Lock()
	defer filesystem.hookMu.Unlock()
	return filesystem.recoveryCalls
}

type ownerMapStateChecker struct {
	mu     sync.RWMutex
	owners map[string]app.StateAccountPrecondition
}

func newOwnerMapStateChecker(owners ...corecatalog.Owner) *ownerMapStateChecker {
	checker := &ownerMapStateChecker{owners: make(map[string]app.StateAccountPrecondition, len(owners))}
	for _, owner := range owners {
		checker.owners[owner.ProviderID().String()+"\x00"+owner.AccountID().String()] =
			validMockState(owner, 1)
	}
	return checker
}

func (checker *ownerMapStateChecker) CheckStatePrecondition(
	_ context.Context,
	providerID accounts.ProviderID,
	accountID accounts.AccountID,
) (app.StateAccountPrecondition, bool, error) {
	checker.mu.RLock()
	defer checker.mu.RUnlock()
	value, found := checker.owners[providerID.String()+"\x00"+accountID.String()]
	return value, found, nil
}

func pairedRepository(
	owners ...corecatalog.Owner,
) (*fileRepository, *pairedMemoryFilesystem, *pairedMemoryFilesystem) {
	store := newPairedMemoryStore()
	return newRepositoryWithPair(
		store,
		newOwnerMapStateChecker(owners...),
	), store.catalog, store.provenance
}

func pairedRepositoryWithStore(
	owners ...corecatalog.Owner,
) (*fileRepository, *pairedMemoryStore) {
	store := newPairedMemoryStore()
	return newRepositoryWithPair(
		store,
		newOwnerMapStateChecker(owners...),
	), store
}

func authoritativeRequest(
	t *testing.T,
	expectedRevision uint64,
	snapshot corecatalog.Snapshot,
	expectedPresence bool,
) CommitRequest {
	t.Helper()
	precondition := OwnerPrecondition{Owner: snapshot.Owner(), ExpectedPresence: expectedPresence}
	if expectedPresence {
		generation := snapshot.CredentialGeneration()
		precondition.ExpectedGeneration = &generation
	}
	return CommitRequest{
		ExpectedRevision:   expectedRevision,
		Snapshot:           snapshot,
		OwnerPreconditions: []OwnerPrecondition{precondition},
		Provenance:         mustAuthoritativeTransition(t),
	}
}

func failureStaleRequest(
	t *testing.T,
	expectedRevision uint64,
	snapshot corecatalog.Snapshot,
	revision app.ModelCatalogSemanticRevision,
) CommitRequest {
	t.Helper()
	generation := snapshot.CredentialGeneration()
	transition, err := app.NewCatalogFailureStaleCarryTransition(revision)
	if err != nil {
		t.Fatal(err)
	}
	return CommitRequest{
		ExpectedRevision: expectedRevision,
		Snapshot:         snapshot,
		OwnerPreconditions: []OwnerPrecondition{{
			Owner:              snapshot.Owner(),
			ExpectedPresence:   true,
			ExpectedGeneration: &generation,
		}},
		Provenance: transition,
	}
}

func staleSnapshot(t *testing.T, snapshot corecatalog.Snapshot) corecatalog.Snapshot {
	t.Helper()
	catalogValue := corecatalog.NewCatalog()
	if err := catalogValue.Put(snapshot); err != nil {
		t.Fatal(err)
	}
	if err := catalogValue.MarkStale(snapshot.Owner()); err != nil {
		t.Fatal(err)
	}
	stale, found, err := catalogValue.Get(snapshot.Owner())
	if err != nil || !found {
		t.Fatal("stale snapshot missing")
	}
	return stale
}

func TestRepositoryAuthoritativeDiscoveryCreatesAndSupersedesExactBinding(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	owner := mustOwner(t, "google-gemini", "acct-1", "personal", "personal")
	oldSnapshot := mustSnapshot(t, owner, "gemini-old")
	repository, _, _ := pairedRepository(owner)

	first, err := repository.Commit(ctx, authoritativeRequest(t, 0, oldSnapshot, false))
	firstRev := first.CatalogSnapshot.Revision
	if err != nil || !first.Changed || firstRev < app.CacheRebuildRevisionMin || firstRev >= app.CacheRebuildRevisionMin<<1 {
		t.Fatalf("first authoritative commit = %#v, %v", first, err)
	}
	firstBinding, found := first.CatalogSnapshot.Provenance.Binding(owner)
	if !found || !provenanceBindingMatchesSnapshot(firstBinding, oldSnapshot) ||
		firstBinding.SemanticRevision() != mustSemanticRevision(t) {
		t.Fatal("first authoritative binding is not exact")
	}

	newSnapshot := mustSnapshot(t, owner, "gemini-new")
	second, err := repository.Commit(ctx, authoritativeRequest(t, firstRev, newSnapshot, true))
	if err != nil || !second.Changed || second.CatalogSnapshot.Revision != firstRev+1 {
		t.Fatalf("second authoritative commit = %#v, %v", second, err)
	}
	stored, found, err := second.CatalogSnapshot.Catalog.Get(owner)
	if err != nil || !found || !snapshotEqual(stored, newSnapshot) {
		t.Fatal("authoritative owner snapshot did not replace its complete old variant set")
	}
	if stored.Variants().Values()[0].HostModelID().String() == "gemini-old" {
		t.Fatal("superseded variant survived owner replacement")
	}
	binding, found := second.CatalogSnapshot.Provenance.Binding(owner)
	if !found || !provenanceBindingMatchesSnapshot(binding, newSnapshot) || binding.Equal(firstBinding) {
		t.Fatal("authoritative binding did not supersede its preimage")
	}
}

func TestRepositoryFailureStaleCarryRequiresExactValidPreimageBinding(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	owner := mustOwner(t, "google-gemini", "acct-1", "personal", "personal")
	fresh := mustSnapshot(t, owner, "gemini-1.5-flash")
	stale := staleSnapshot(t, fresh)

	t.Run("exact carry", func(t *testing.T) {
		repository, _, _ := pairedRepository(owner)
		first, err := repository.Commit(ctx, authoritativeRequest(t, 0, fresh, false))
		if err != nil {
			t.Fatal(err)
		}
		firstRev := first.CatalogSnapshot.Revision
		if firstRev < app.CacheRebuildRevisionMin || firstRev >= app.CacheRebuildRevisionMin<<1 {
			t.Fatalf("first authoritative revision = %d, want in [2^51, 2^52)", firstRev)
		}
		result, err := repository.Commit(
			ctx,
			failureStaleRequest(t, firstRev, stale, mustSemanticRevision(t)),
		)
		if err != nil || !result.Changed || result.CatalogSnapshot.Revision != firstRev+1 {
			t.Fatalf("failure-stale carry = %#v, %v", result, err)
		}
		binding, found := result.CatalogSnapshot.Provenance.Binding(owner)
		if !found || binding.SemanticRevision() != mustSemanticRevision(t) ||
			!provenanceBindingMatchesSnapshot(binding, stale) {
			t.Fatal("failure-stale did not carry the exact preimage revision")
		}
	})

	for _, test := range []struct {
		name          string
		companionData []byte
		exists        bool
		revision      string
	}{
		{name: "unstamped legacy", exists: false, revision: "model-catalog-v1"},
		{name: "malformed companion", exists: true, companionData: []byte("{"), revision: "model-catalog-v1"},
		{name: "registration mismatch", exists: true, revision: "model-catalog-v2"},
	} {
		t.Run(test.name, func(t *testing.T) {
			repository, catalogFS, provenanceFS := pairedRepository(owner)
			catalogValue := corecatalog.NewCatalog()
			if err := catalogValue.Put(fresh); err != nil {
				t.Fatal(err)
			}
			catalogData, err := CanonicalEncodeCatalog(catalogValue, 1)
			if err != nil {
				t.Fatal(err)
			}
			catalogFS.set(catalogData, true)
			if test.exists && len(test.companionData) == 0 {
				binding := mustProvenanceBinding(t, fresh, mustSemanticRevision(t))
				provenance, _ := app.NewCatalogProvenance(
					app.CatalogProvenanceDocumentValid,
					[]app.CatalogProvenanceBinding{binding},
				)
				test.companionData, err = CanonicalEncodeCatalogProvenance(provenance)
				if err != nil {
					t.Fatal(err)
				}
			}
			provenanceFS.set(test.companionData, test.exists)
			revision, err := app.ParseModelCatalogSemanticRevision(test.revision)
			if err != nil {
				t.Fatal(err)
			}
			result, err := repository.Commit(ctx, failureStaleRequest(t, 1, stale, revision))
			if !errors.Is(err, ErrPreconditionFailed) || result.Changed || result.CatalogSnapshot.Catalog != nil {
				t.Fatalf("invalid carry result = %#v, %v", result, err)
			}
			currentData, _ := catalogFS.bytes()
			if !bytes.Equal(currentData, catalogData) {
				t.Fatal("invalid carry mutated catalog")
			}
		})
	}
}

func TestRepositoryAuthoritativeCompanionRecoveryClassesAndOrphanCleanup(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	owner := mustOwner(t, "google-gemini", "acct-1", "personal", "personal")
	orphanOwner := mustOwner(t, "google-gemini", "acct-orphan", "personal", "personal")
	snapshot := mustSnapshot(t, owner, "gemini-1.5-flash")
	orphanSnapshot := mustSnapshot(t, orphanOwner, "gemini-orphan")

	for _, test := range []struct {
		name   string
		data   []byte
		exists bool
	}{
		{name: "missing", exists: false},
		{name: "malformed", data: []byte("{"), exists: true},
		{name: "unknown", data: []byte(`{"schema_version":0,"bindings":[]}`), exists: true},
		{name: "forward", data: []byte(`{"schema_version":2,"bindings":[]}`), exists: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			repository, catalogFS, provenanceFS := pairedRepository(owner)
			catalogValue := corecatalog.NewCatalog()
			_ = catalogValue.Put(snapshot)
			catalogData, _ := CanonicalEncodeCatalog(catalogValue, 1)
			catalogFS.set(catalogData, true)
			provenanceFS.set(test.data, test.exists)

			result, err := repository.Commit(ctx, authoritativeRequest(t, 1, snapshot, true))
			if err != nil || !result.Changed || result.CatalogSnapshot.Revision != 1 ||
				result.CatalogSnapshot.Provenance.Status() != app.CatalogProvenanceDocumentValid {
				t.Fatalf("authoritative companion recovery = %#v, %v", result, err)
			}
			binding, found := result.CatalogSnapshot.Provenance.Binding(owner)
			if !found || !provenanceBindingMatchesSnapshot(binding, snapshot) {
				t.Fatal("recovered companion binding is not exact")
			}
		})
	}

	t.Run("orphan cleanup", func(t *testing.T) {
		repository, catalogFS, provenanceFS := pairedRepository(owner)
		catalogValue := corecatalog.NewCatalog()
		_ = catalogValue.Put(snapshot)
		catalogData, _ := CanonicalEncodeCatalog(catalogValue, 1)
		catalogFS.set(catalogData, true)
		provenance, _ := app.NewCatalogProvenance(
			app.CatalogProvenanceDocumentValid,
			[]app.CatalogProvenanceBinding{
				mustProvenanceBinding(t, snapshot, mustSemanticRevision(t)),
				mustProvenanceBinding(t, orphanSnapshot, mustSemanticRevision(t)),
			},
		)
		provenanceData, _ := CanonicalEncodeCatalogProvenance(provenance)
		provenanceFS.set(provenanceData, true)

		result, err := repository.Commit(ctx, authoritativeRequest(t, 1, snapshot, true))
		if err != nil || !result.Changed || len(result.CatalogSnapshot.Provenance.Bindings()) != 1 {
			t.Fatalf("orphan cleanup = %#v, %v", result, err)
		}
		if _, found := result.CatalogSnapshot.Provenance.Binding(orphanOwner); found {
			t.Fatal("orphan provenance survived successful authoritative refresh")
		}
	})
}

func TestRepositoryLoadSeparatesDocumentAndOwnerBindingFailure(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	owner := mustOwner(t, "google-gemini", "acct-1", "personal", "personal")
	snapshot := mustSnapshot(t, owner, "gemini-current")
	mismatched := mustSnapshot(t, owner, "gemini-old")
	repository, catalogFS, provenanceFS := pairedRepository(owner)
	catalogValue := corecatalog.NewCatalog()
	_ = catalogValue.Put(snapshot)
	catalogData, _ := CanonicalEncodeCatalog(catalogValue, 1)
	catalogFS.set(catalogData, true)
	provenance, _ := app.NewCatalogProvenance(
		app.CatalogProvenanceDocumentValid,
		[]app.CatalogProvenanceBinding{
			mustProvenanceBinding(t, mismatched, mustSemanticRevision(t)),
		},
	)
	provenanceData, _ := CanonicalEncodeCatalogProvenance(provenance)
	provenanceFS.set(provenanceData, true)

	loaded, err := repository.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Provenance.Status() != app.CatalogProvenanceDocumentValid {
		t.Fatal("strict-valid document was incorrectly promoted to document failure")
	}
	if _, found := loaded.Provenance.Binding(owner); found {
		t.Fatal("mismatched single-owner binding remained eligible")
	}

	provenanceFS.set([]byte("{"), true)
	loaded, err = repository.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Provenance.Status() != app.CatalogProvenanceDocumentMalformed ||
		len(loaded.Provenance.Bindings()) != 0 {
		t.Fatal("malformed document was not classified at document scope")
	}
}

func TestRepositoryCompanionUnavailablePrecommitDoesNotMutateCatalog(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	owner := mustOwner(t, "google-gemini", "acct-1", "personal", "personal")
	snapshot := mustSnapshot(t, owner, "gemini-1.5-flash")
	repository, catalogFS, provenanceFS := pairedRepository(owner)
	provenanceFS.mu.Lock()
	provenanceFS.readErr = errInjectedFilesystem
	provenanceFS.mu.Unlock()

	result, err := repository.Commit(ctx, authoritativeRequest(t, 0, snapshot, false))
	if !errors.Is(err, ErrCatalogUnavailable) || result.Changed || result.CatalogSnapshot.Catalog != nil {
		t.Fatalf("unavailable precommit = %#v, %v", result, err)
	}
	if _, exists := catalogFS.bytes(); exists {
		t.Fatal("catalog mutated while companion target was inaccessible")
	}
}

func TestRepositoryTwoPhaseFaultOutcomesAndRecovery(t *testing.T) {
	owner := mustOwner(t, "google-gemini", "acct-1", "personal", "personal")
	snapshot := mustSnapshot(t, owner, "gemini-1.5-flash")

	for _, test := range []struct {
		name              string
		configure         func(*pairedMemoryFilesystem, *pairedMemoryFilesystem)
		wantCatalog       bool
		wantProvenance    bool
		wantValidPairWhen bool
	}{
		{
			name: "phase one precommit",
			configure: func(catalogFS, _ *pairedMemoryFilesystem) {
				catalogFS.replaceErr = errInjectedFilesystem
			},
		},
		{
			name: "phase one durability uncertain",
			configure: func(catalogFS, _ *pairedMemoryFilesystem) {
				catalogFS.afterReplaceErr = errInjectedFilesystem
			},
			wantCatalog: true,
		},
		{
			name: "phase two precommit",
			configure: func(_, provenanceFS *pairedMemoryFilesystem) {
				provenanceFS.replaceErr = errInjectedFilesystem
			},
			wantCatalog: true,
		},
		{
			name: "phase two durability uncertain",
			configure: func(_, provenanceFS *pairedMemoryFilesystem) {
				provenanceFS.afterReplaceErr = errInjectedFilesystem
			},
			wantCatalog:       true,
			wantProvenance:    true,
			wantValidPairWhen: true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			repository, catalogFS, provenanceFS := pairedRepository(owner)
			test.configure(catalogFS, provenanceFS)

			result, err := repository.Commit(ctx, authoritativeRequest(t, 0, snapshot, false))
			if !errors.Is(err, ErrCatalogUnavailable) || result.Changed ||
				result.CatalogSnapshot.Catalog != nil || result.CatalogSnapshot.Revision != 0 {
				t.Fatalf("fault outcome reported success: %#v, %v", result, err)
			}
			_, catalogExists := catalogFS.bytes()
			_, provenanceExists := provenanceFS.bytes()
			if catalogExists != test.wantCatalog || provenanceExists != test.wantProvenance {
				t.Fatalf("fault bytes catalog=%v provenance=%v", catalogExists, provenanceExists)
			}
			if !test.wantProvenance && test.name != "phase two precommit" && provenanceFS.calls() != 0 {
				t.Fatalf("phase two ran despite phase one failure: calls=%d", provenanceFS.calls())
			}
			loaded, loadErr := repository.Load(ctx)
			if loadErr != nil && test.wantCatalog {
				t.Fatalf("load after fault: %v", loadErr)
			}
			if test.wantCatalog && !test.wantValidPairWhen &&
				loaded.Provenance.Status() == app.CatalogProvenanceDocumentValid {
				t.Fatal("mid-commit fault produced a trusted companion")
			}
		})
	}

	t.Run("precommit failure preserves an existing canonical pair byte-exact", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		repository, catalogFS, provenanceFS := pairedRepository(owner)
		seeded, err := repository.Commit(ctx, authoritativeRequest(t, 0, snapshot, false))
		if err != nil {
			t.Fatal(err)
		}
		seededRev := seeded.CatalogSnapshot.Revision
		catalogBefore, _ := catalogFS.bytes()
		provenanceBefore, _ := provenanceFS.bytes()
		catalogFS.replaceErr = errInjectedFilesystem
		replacement := mustSnapshot(t, owner, "gemini-replacement")

		result, err := repository.Commit(ctx, authoritativeRequest(t, seededRev, replacement, true))
		if !errors.Is(err, ErrCatalogUnavailable) || result.Changed ||
			result.CatalogSnapshot.Catalog != nil {
			t.Fatalf("precommit result = %#v, %v", result, err)
		}
		catalogAfter, _ := catalogFS.bytes()
		provenanceAfter, _ := provenanceFS.bytes()
		if !bytes.Equal(catalogBefore, catalogAfter) ||
			!bytes.Equal(provenanceBefore, provenanceAfter) {
			t.Fatal("precommit failure changed the canonical pair")
		}
	})

	t.Run("next authoritative refresh recovers mid-commit false-negative", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		repository, catalogFS, provenanceFS := pairedRepository(owner)
		provenanceFS.replaceErr = errInjectedFilesystem
		if result, err := repository.Commit(ctx, authoritativeRequest(t, 0, snapshot, false)); !errors.Is(err, ErrCatalogUnavailable) || result.Changed {
			t.Fatalf("phase-two failure = %#v, %v", result, err)
		}
		phaseOneData, exists := catalogFS.bytes()
		if !exists {
			t.Fatal("phase-one catalog bytes missing")
		}
		_, phaseOneRev, err := StrictDecodeCatalog(phaseOneData)
		if err != nil || phaseOneRev < app.CacheRebuildRevisionMin || phaseOneRev >= app.CacheRebuildRevisionMin<<1 {
			t.Fatalf("phase-one decode = (rev=%d, err=%v), want rev in [2^51, 2^52)", phaseOneRev, err)
		}

		recovered, err := repository.Commit(ctx, authoritativeRequest(t, phaseOneRev, snapshot, true))
		if err != nil || !recovered.Changed || recovered.CatalogSnapshot.Revision != phaseOneRev {
			t.Fatalf("recovery refresh = %#v, %v", recovered, err)
		}
		binding, found := recovered.CatalogSnapshot.Provenance.Binding(owner)
		if !found || !provenanceBindingMatchesSnapshot(binding, snapshot) {
			t.Fatal("recovery did not rebuild the canonical pair")
		}
	})
}

func TestRepositorySingleLockSerializesConcurrentCommitAndPreservesBothBindings(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	ownerA := mustOwner(t, "google-gemini", "acct-a", "personal", "personal")
	ownerB := mustOwner(t, "google-gemini", "acct-b", "personal", "personal")
	snapshotA := mustSnapshot(t, ownerA, "gemini-a")
	snapshotB := mustSnapshot(t, ownerB, "gemini-b")
	repository, store := pairedRepositoryWithStore(ownerA, ownerB)

	firstPhaseWaiting := make(chan struct{})
	releaseFirstPhase := make(chan struct{})
	store.provenance.beforeRecovery = func(call int) {
		if call != 1 {
			return
		}
		close(firstPhaseWaiting)
		<-releaseFirstPhase
	}

	commitBWaitingForLock := make(chan struct{})
	store.pair.onBeforeLock = func(call int) {
		if call == 2 {
			close(commitBWaitingForLock)
		}
	}

	resultA := make(chan CommitResult, 1)
	errA := make(chan error, 1)
	go func() {
		res, err := repository.Commit(ctx, authoritativeRequest(t, 0, snapshotA, false))
		resultA <- res
		errA <- err
	}()
	select {
	case <-firstPhaseWaiting:
	case <-ctx.Done():
		t.Fatal("first commit did not pause before companion phase")
	}

	phaseOneData, exists := store.catalog.bytes()
	if !exists {
		close(releaseFirstPhase)
		t.Fatal("first commit did not persist phase-one catalog")
	}
	_, phaseOneRev, err := StrictDecodeCatalog(phaseOneData)
	if err != nil || phaseOneRev < app.CacheRebuildRevisionMin || phaseOneRev >= app.CacheRebuildRevisionMin<<1 {
		close(releaseFirstPhase)
		t.Fatalf("phase-one decode = (rev=%d, err=%v), want rev in [2^51, 2^52)", phaseOneRev, err)
	}

	resultB := make(chan CommitResult, 1)
	errB := make(chan error, 1)
	go func() {
		res, commitErr := repository.Commit(ctx, authoritativeRequest(t, phaseOneRev, snapshotB, false))
		resultB <- res
		errB <- commitErr
	}()

	select {
	case <-commitBWaitingForLock:
	case <-ctx.Done():
		close(releaseFirstPhase)
		t.Fatal("concurrent commit B did not reach lock acquisition")
	}

	// Commit B must remain blocked on the shared lock until Commit A finishes phase two.
	select {
	case unexpectedErr := <-errB:
		close(releaseFirstPhase)
		t.Fatalf("concurrent commit B bypassed single lock between phases: err=%v", unexpectedErr)
	default:
	}

	close(releaseFirstPhase)

	select {
	case commitErr := <-errA:
		resA := <-resultA
		if commitErr != nil || !resA.Changed || resA.CatalogSnapshot.Revision != phaseOneRev {
			t.Fatalf("commit A = %#v, %v", resA, commitErr)
		}
	case <-ctx.Done():
		t.Fatal("commit A did not return")
	}

	select {
	case commitErr := <-errB:
		resB := <-resultB
		if commitErr != nil || !resB.Changed || resB.CatalogSnapshot.Revision != phaseOneRev+1 {
			t.Fatalf("commit B = %#v, %v", resB, commitErr)
		}
	case <-ctx.Done():
		t.Fatal("commit B did not return")
	}

	loaded, err := repository.Load(ctx)
	if err != nil || loaded.Revision != phaseOneRev+1 || loaded.Catalog.Len() != 2 {
		t.Fatalf("loaded catalog = %#v, %v", loaded, err)
	}
	bindingA, found := loaded.Provenance.Binding(ownerA)
	if !found || !provenanceBindingMatchesSnapshot(bindingA, snapshotA) {
		t.Fatal("owner A provenance binding was dropped during concurrent commit")
	}
	bindingB, found := loaded.Provenance.Binding(ownerB)
	if !found || !provenanceBindingMatchesSnapshot(bindingB, snapshotB) {
		t.Fatal("owner B provenance binding was not preserved")
	}
}

func TestRepositoryPhaseTwoRevalidatesCatalogRevisionAndContent(t *testing.T) {
	ownerA := mustOwner(t, "google-gemini", "acct-1", "personal", "personal")
	ownerB := mustOwner(t, "google-gemini", "acct-2", "personal", "personal")
	snapshotA := mustSnapshot(t, ownerA, "gemini-a")
	snapshotB := mustSnapshot(t, ownerB, "gemini-b")

	cases := []struct {
		name           string
		seedPhaseOne   bool
		wantErr        error
		tamperRevision func(phaseOneRev uint64) uint64
	}{
		{
			name:    "external newer catalog revision after phase1 commit returns unavailable",
			wantErr: ErrCatalogUnavailable,
			tamperRevision: func(phaseOneRev uint64) uint64 {
				return phaseOneRev + 1
			},
		},
		{
			name:    "external same-revision altered content after phase1 commit returns unavailable",
			wantErr: ErrCatalogUnavailable,
			tamperRevision: func(phaseOneRev uint64) uint64 {
				return phaseOneRev
			},
		},
		{
			name:         "external newer catalog revision after phase1 noop returns stale",
			seedPhaseOne: true,
			wantErr:      ErrStaleRevision,
			tamperRevision: func(phaseOneRev uint64) uint64 {
				return phaseOneRev + 1
			},
		},
		{
			name:         "external same-revision altered content after phase1 noop returns stale",
			seedPhaseOne: true,
			wantErr:      ErrStaleRevision,
			tamperRevision: func(phaseOneRev uint64) uint64 {
				return phaseOneRev
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			repository, catalogFS, provenanceFS := pairedRepository(ownerA, ownerB)

			expectedRev := uint64(0)
			if tc.seedPhaseOne {
				seededCatalog := corecatalog.NewCatalog()
				_ = seededCatalog.Put(snapshotA)
				expectedRev = 11
				seededBytes, err := CanonicalEncodeCatalog(seededCatalog, expectedRev)
				if err != nil {
					t.Fatalf("CanonicalEncodeCatalog(seededCatalog) failed: %v", err)
				}
				catalogFS.set(seededBytes, true)
			}

			phaseWaiting := make(chan struct{})
			releasePhase := make(chan struct{})
			provenanceFS.beforeRecovery = func(call int) {
				if call == 1 {
					close(phaseWaiting)
					<-releasePhase
				}
			}
			request := authoritativeRequest(t, expectedRev, snapshotA, tc.seedPhaseOne)
			result := make(chan error, 1)
			go func() {
				_, err := repository.Commit(ctx, request)
				result <- err
			}()
			select {
			case <-phaseWaiting:
			case <-ctx.Done():
				t.Fatal("commit did not reach phase two")
			}

			phaseOneData, exists := catalogFS.bytes()
			if !exists {
				close(releasePhase)
				t.Fatal("phase-one catalog bytes missing")
			}
			_, phaseOneRev, err := StrictDecodeCatalog(phaseOneData)
			if err != nil {
				close(releasePhase)
				t.Fatalf("phase-one decode failed: %v", err)
			}
			if !tc.seedPhaseOne && (phaseOneRev < app.CacheRebuildRevisionMin || phaseOneRev >= app.CacheRebuildRevisionMin<<1) {
				close(releasePhase)
				t.Fatalf("phase-one rev = %d, want rev in [2^51, 2^52)", phaseOneRev)
			}

			alteredCatalog := corecatalog.NewCatalog()
			_ = alteredCatalog.Put(snapshotA)
			_ = alteredCatalog.Put(snapshotB)
			alteredRev := tc.tamperRevision(phaseOneRev)
			alteredBytes, err := CanonicalEncodeCatalog(alteredCatalog, alteredRev)
			if err != nil {
				close(releasePhase)
				t.Fatalf("CanonicalEncodeCatalog(alteredCatalog, %d) failed: %v", alteredRev, err)
			}
			catalogFS.set(alteredBytes, true)
			close(releasePhase)

			select {
			case err := <-result:
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("%s got %v, want %v", tc.name, err, tc.wantErr)
				}
			case <-ctx.Done():
				t.Fatal("phase two did not return")
			}
			if _, exists := provenanceFS.bytes(); exists {
				t.Fatalf("phase two wrote provenance after %s", tc.name)
			}
		})
	}
}

func TestRepositoryConcurrentRefreshesRemainRaceSafe(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	owner := mustOwner(t, "google-gemini", "acct-1", "personal", "personal")
	snapshot := mustSnapshot(t, owner, "gemini-a")
	repository, _, _ := pairedRepository(owner)
	request := authoritativeRequest(t, 0, snapshot, false)

	start := make(chan struct{})
	results := make(chan error, 2)
	for range 2 {
		go func() {
			<-start
			_, err := repository.Commit(ctx, request)
			results <- err
		}()
	}
	close(start)
	var successes, stale int
	for range 2 {
		err := <-results
		switch {
		case err == nil:
			successes++
		case errors.Is(err, ErrStaleRevision):
			stale++
		default:
			t.Fatalf("unexpected concurrent result: %v", err)
		}
	}
	if successes != 1 || stale != 1 {
		t.Fatalf("concurrent results successes=%d stale=%d", successes, stale)
	}
	loaded, err := repository.Load(ctx)
	if err != nil || loaded.Revision < app.CacheRebuildRevisionMin || loaded.Revision >= app.CacheRebuildRevisionMin<<1 ||
		loaded.Provenance.Status() != app.CatalogProvenanceDocumentValid {
		t.Fatalf("concurrent final snapshot = %#v, %v", loaded, err)
	}
}

func TestCatalogProvenanceTransitionRejectsNonDiscoveryShapes(t *testing.T) {
	owner := mustOwner(t, "google-gemini", "acct-1", "personal", "personal")
	fresh := mustSnapshot(t, owner, "gemini-a")
	stale := staleSnapshot(t, fresh)
	if err := (CommitRequest{
		ExpectedRevision: 0,
		Snapshot:         stale,
		OwnerPreconditions: []OwnerPrecondition{{
			Owner:            owner,
			ExpectedPresence: false,
		}},
		Provenance: mustAuthoritativeTransition(t),
	}).Validate(); err == nil {
		t.Fatal("authoritative transition accepted a stale snapshot")
	}
	if err := (CommitRequest{
		ExpectedRevision: 0,
		Snapshot:         fresh,
		OwnerPreconditions: []OwnerPrecondition{{
			Owner:            owner,
			ExpectedPresence: false,
		}},
		Provenance: mustFailureStaleTransition(t),
	}).Validate(); err == nil {
		t.Fatal("failure-stale transition accepted a fresh snapshot")
	}
}
