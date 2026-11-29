package catalog

import (
	"context"
	"errors"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	corecatalog "github.com/abenzerps/w8ro/internal/core/catalog"
	"github.com/abenzerps/w8ro/internal/core/models"
	"github.com/abenzerps/w8ro/internal/localfs"
)

var (
	ErrStaleRevision      = app.ErrCatalogStaleRevision
	ErrPreconditionFailed = app.ErrCatalogPreconditionFailed
)

type CatalogSnapshot = app.CatalogSnapshot
type OwnerPrecondition = app.CatalogOwnerPrecondition
type CommitRequest = app.CatalogCommitRequest
type CommitResult = app.CatalogCommitResult

type Repository interface {
	Load(ctx context.Context) (CatalogSnapshot, error)
	Commit(ctx context.Context, req CommitRequest) (CommitResult, error)
}

// catalogPairFilesystem is the package-private bounded transaction seam for
// catalog and provenance targets sharing one canonical mutation lock.
// Tests substitute deterministic fault/interleaving doubles.
type catalogPairFilesystem interface {
	ReadCatalog(ctx context.Context, limit int64) ([]byte, bool, error)
	ReadProvenance(ctx context.Context, limit int64) ([]byte, bool, error)
	WithExclusiveRecoveryPair(
		ctx context.Context,
		catalogLimit int64,
		provenanceLimit int64,
		catalogCallback func(current []byte, exists bool, oversize bool, replace func([]byte) error) error,
		provenanceCallback func(current []byte, exists bool, oversize bool, replace func([]byte) error) error,
	) error
}

type localfsCatalogPair struct {
	catalog    *localfs.ScopedEntry
	provenance *localfs.ScopedEntry
}

func (p localfsCatalogPair) ReadCatalog(ctx context.Context, limit int64) ([]byte, bool, error) {
	if p.catalog == nil {
		return nil, false, ErrCatalogUnavailable
	}
	return p.catalog.Read(ctx, limit)
}

func (p localfsCatalogPair) ReadProvenance(ctx context.Context, limit int64) ([]byte, bool, error) {
	if p.provenance == nil {
		return nil, false, ErrCatalogUnavailable
	}
	return p.provenance.Read(ctx, limit)
}

func (p localfsCatalogPair) WithExclusiveRecoveryPair(
	ctx context.Context,
	catalogLimit int64,
	provenanceLimit int64,
	catalogCallback func(current []byte, exists bool, oversize bool, replace func([]byte) error) error,
	provenanceCallback func(current []byte, exists bool, oversize bool, replace func([]byte) error) error,
) error {
	if p.catalog == nil || p.provenance == nil {
		return ErrCatalogUnavailable
	}
	return p.catalog.WithExclusiveRecoveryPair(
		ctx,
		p.provenance,
		catalogLimit,
		provenanceLimit,
		catalogCallback,
		provenanceCallback,
	)
}

type fileRepository struct {
	pair         catalogPairFilesystem
	stateChecker app.StatePreconditionChecker
}

func NewRepository(
	catalogEntry *localfs.ScopedEntry,
	provenanceEntry *localfs.ScopedEntry,
	stateChecker app.StatePreconditionChecker,
) Repository {
	return newRepositoryWithPair(
		localfsCatalogPair{
			catalog:    catalogEntry,
			provenance: provenanceEntry,
		},
		stateChecker,
	)
}

func newRepositoryWithPair(
	pair catalogPairFilesystem,
	stateChecker app.StatePreconditionChecker,
) *fileRepository {
	return &fileRepository{
		pair:         pair,
		stateChecker: stateChecker,
	}
}

func (r *fileRepository) Load(ctx context.Context) (CatalogSnapshot, error) {
	if r.pair == nil {
		return CatalogSnapshot{}, ErrCatalogUnavailable
	}

	data, exists, err := r.pair.ReadCatalog(ctx, MaxCatalogDocumentBytes)
	if err != nil {
		if !isTooLargeFilesystemError(err) {
			return CatalogSnapshot{}, ErrCatalogUnavailable
		}
		data, exists = nil, false
	}
	catalogValue, revision := decodeCatalogOrEmpty(data, exists)

	provenanceData, provenanceExists, provenanceErr := r.pair.ReadProvenance(
		ctx,
		MaxCatalogProvenanceDocumentBytes,
	)
	provenance, _ := classifyProvenanceDocument(provenanceData, provenanceExists, provenanceErr)
	provenance = matchingCatalogProvenance(catalogValue, provenance)

	return CatalogSnapshot{
		Revision:   revision,
		Catalog:    catalogValue,
		Provenance: provenance,
	}, nil
}

func matchingCatalogProvenance(
	catalogValue *corecatalog.Catalog,
	provenance app.CatalogProvenance,
) app.CatalogProvenance {
	if provenance.Status() != app.CatalogProvenanceDocumentValid || catalogValue == nil {
		return provenance
	}
	bindings := make([]app.CatalogProvenanceBinding, 0, len(provenance.Bindings()))
	for _, binding := range provenance.Bindings() {
		snapshot, found, err := catalogValue.Get(binding.Owner())
		if err == nil && found && provenanceBindingMatchesSnapshot(binding, snapshot) {
			bindings = append(bindings, binding)
		}
	}
	matched, err := app.NewCatalogProvenance(app.CatalogProvenanceDocumentValid, bindings)
	if err != nil {
		return provenanceStatus(app.CatalogProvenanceDocumentMalformed)
	}
	return matched
}

type catalogCommitPhase struct {
	snapshot        CatalogSnapshot
	catalogChanged  bool
	targetBinding   app.CatalogProvenanceBinding
	preimageBinding *app.CatalogProvenanceBinding
	transitionKind  app.CatalogProvenanceTransitionKind
}

func (r *fileRepository) Commit(ctx context.Context, req CommitRequest) (CommitResult, error) {
	if err := req.Validate(); err != nil {
		return CommitResult{}, err
	}
	if r.pair == nil {
		return CommitResult{}, ErrCatalogUnavailable
	}

	var phase catalogCommitPhase
	var provenance app.CatalogProvenance
	provenanceChanged := false

	err := r.pair.WithExclusiveRecoveryPair(
		ctx,
		MaxCatalogDocumentBytes,
		MaxCatalogProvenanceDocumentBytes,
		func(existingData []byte, exists bool, oversize bool, replace func([]byte) error) error {
			nextPhase, err := r.executeCatalogPhase(ctx, req, existingData, exists, oversize, replace)
			if err != nil {
				return err
			}
			phase = nextPhase
			return nil
		},
		func(existingData []byte, exists bool, oversize bool, replace func([]byte) error) error {
			nextProvenance, changed, err := r.executeProvenancePhase(
				ctx,
				req,
				phase,
				existingData,
				exists,
				oversize,
				replace,
			)
			if err != nil {
				return err
			}
			provenance = nextProvenance
			provenanceChanged = changed
			return nil
		},
	)
	if err != nil {
		if phase.catalogChanged || provenanceChanged {
			return CommitResult{}, ErrCatalogUnavailable
		}
		return CommitResult{}, normalizeRepositoryError(err)
	}
	phase.snapshot.Provenance = provenance
	return CommitResult{
		CatalogSnapshot: phase.snapshot,
		Changed:         phase.catalogChanged || provenanceChanged,
	}, nil
}

func (r *fileRepository) executeCatalogPhase(
	ctx context.Context,
	req CommitRequest,
	existingData []byte,
	exists bool,
	oversize bool,
	replace func([]byte) error,
) (catalogCommitPhase, error) {
	var currentCatalog *corecatalog.Catalog
	var currentRevision uint64
	corruptContent := false
	if !exists {
		currentCatalog = corecatalog.NewCatalog()
		currentRevision = 0
	} else if oversize || len(existingData) == 0 {
		corruptContent = true
	} else {
		decoded, rev, decodeErr := StrictDecodeCatalog(existingData)
		if decodeErr != nil {
			corruptContent = true
		} else {
			currentCatalog = decoded
			currentRevision = rev
		}
	}
	if corruptContent {
		if req.Provenance.Kind() != app.CatalogProvenanceAuthoritativeDiscovery {
			return catalogCommitPhase{}, ErrPreconditionFailed
		}
		currentCatalog = corecatalog.NewCatalog()
		currentRevision = 0
	}
	if req.ExpectedRevision != currentRevision {
		return catalogCommitPhase{}, ErrStaleRevision
	}
	if err := r.validateStateSnapshot(ctx, req.Snapshot); err != nil {
		return catalogCommitPhase{}, err
	}
	if err := validateOwnerPreconditions(currentCatalog, req.OwnerPreconditions); err != nil {
		return catalogCommitPhase{}, err
	}

	provenance, recoverable := r.readProvenanceUnderLock(ctx)
	if !recoverable {
		return catalogCommitPhase{}, ErrCatalogUnavailable
	}
	targetBinding, preimageBinding, err := transitionBinding(
		currentCatalog,
		provenance,
		req,
	)
	if err != nil {
		return catalogCommitPhase{}, err
	}

	nextCatalog := cloneCatalog(currentCatalog)
	if err := nextCatalog.Put(req.Snapshot); err != nil {
		return catalogCommitPhase{}, err
	}
	catalogChanged := !catalogEqual(currentCatalog, nextCatalog)
	nextRevision := currentRevision
	if catalogChanged {
		if currentRevision == 0 {
			rev, err := app.NextCacheRebuildRevision()
			if err != nil {
				return catalogCommitPhase{}, ErrCatalogUnavailable
			}
			nextRevision = rev
		} else {
			if currentRevision == ^uint64(0) {
				return catalogCommitPhase{}, ErrCatalogUnavailable
			}
			nextRevision = currentRevision + 1
		}
		encodedData, err := CanonicalEncodeCatalog(nextCatalog, nextRevision)
		if err != nil {
			return catalogCommitPhase{}, err
		}
		if err := replace(encodedData); err != nil {
			return catalogCommitPhase{}, err
		}
	}

	return catalogCommitPhase{
		snapshot: CatalogSnapshot{
			Revision: nextRevision,
			Catalog:  nextCatalog,
		},
		catalogChanged:  catalogChanged,
		targetBinding:   targetBinding,
		preimageBinding: preimageBinding,
		transitionKind:  req.Provenance.Kind(),
	}, nil
}

func (r *fileRepository) executeProvenancePhase(
	ctx context.Context,
	req CommitRequest,
	phase catalogCommitPhase,
	existingData []byte,
	exists bool,
	oversize bool,
	replace func([]byte) error,
) (app.CatalogProvenance, bool, error) {
	catalogValue, err := r.loadExpectedCatalogUnderLock(ctx, phase)
	if err != nil {
		return app.CatalogProvenance{}, false, err
	}
	targetSnapshot, found, err := catalogValue.Get(req.Snapshot.Owner())
	if err != nil || !found ||
		!provenanceBindingMatchesSnapshot(phase.targetBinding, targetSnapshot) {
		return app.CatalogProvenance{}, false, ErrStaleRevision
	}
	if err := r.validateStateSnapshot(ctx, targetSnapshot); err != nil {
		return app.CatalogProvenance{}, false, err
	}

	currentProvenance := provenanceStatus(app.CatalogProvenanceDocumentMalformed)
	if !oversize {
		currentProvenance, _ = classifyProvenanceDocument(existingData, exists, nil)
	}
	if phase.transitionKind == app.CatalogProvenanceFailureStaleCarry {
		if phase.preimageBinding == nil ||
			currentProvenance.Status() != app.CatalogProvenanceDocumentValid {
			return app.CatalogProvenance{}, false, ErrPreconditionFailed
		}
		currentBinding, found := currentProvenance.Binding(req.Snapshot.Owner())
		if !found || !currentBinding.Equal(*phase.preimageBinding) {
			return app.CatalogProvenance{}, false, ErrPreconditionFailed
		}
	}

	bindings := make([]app.CatalogProvenanceBinding, 0, catalogValue.Len())
	for _, snapshot := range catalogValue.Snapshots() {
		if snapshot.Owner().Equal(req.Snapshot.Owner()) {
			bindings = append(bindings, phase.targetBinding)
			continue
		}
		if binding, found := currentProvenance.Binding(snapshot.Owner()); found &&
			provenanceBindingMatchesSnapshot(binding, snapshot) {
			bindings = append(bindings, binding)
		}
	}

	nextProvenance, err := app.NewCatalogProvenance(
		app.CatalogProvenanceDocumentValid,
		bindings,
	)
	if err != nil {
		return app.CatalogProvenance{}, false, ErrCatalogUnavailable
	}
	encoded, err := CanonicalEncodeCatalogProvenance(nextProvenance)
	if err != nil {
		return app.CatalogProvenance{}, false, ErrCatalogUnavailable
	}
	if currentProvenance.Status() == app.CatalogProvenanceDocumentValid &&
		provenanceEqual(currentProvenance, nextProvenance) {
		return nextProvenance, false, nil
	}
	if err := replace(encoded); err != nil {
		return app.CatalogProvenance{}, false, err
	}
	return nextProvenance, true, nil
}

func (r *fileRepository) loadExpectedCatalogUnderLock(
	ctx context.Context,
	phase catalogCommitPhase,
) (*corecatalog.Catalog, error) {
	data, exists, err := r.pair.ReadCatalog(ctx, MaxCatalogDocumentBytes)
	if err != nil {
		return nil, ErrCatalogUnavailable
	}
	catalogValue, revision, err := decodeCatalog(data, exists)
	if err != nil {
		return nil, ErrCatalogUnavailable
	}
	if revision != phase.snapshot.Revision {
		return nil, ErrStaleRevision
	}
	if !catalogEqual(catalogValue, phase.snapshot.Catalog) {
		return nil, ErrStaleRevision
	}
	return catalogValue, nil
}

func (r *fileRepository) readProvenanceUnderLock(
	ctx context.Context,
) (app.CatalogProvenance, bool) {
	data, exists, err := r.pair.ReadProvenance(ctx, MaxCatalogProvenanceDocumentBytes)
	return classifyProvenanceDocument(data, exists, err)
}

func (r *fileRepository) validateStateSnapshot(
	ctx context.Context,
	snapshot corecatalog.Snapshot,
) error {
	if r.stateChecker == nil {
		return ErrPreconditionFailed
	}
	owner := snapshot.Owner()
	stateAccount, found, err := r.stateChecker.CheckStatePrecondition(
		ctx,
		owner.ProviderID(),
		owner.AccountID(),
	)
	if err != nil || !found {
		return ErrPreconditionFailed
	}
	generationValid := snapshot.CredentialGeneration() == stateAccount.CredentialGeneration
	if snapshot.Freshness() == models.FreshnessStale {
		generationValid = snapshot.CredentialGeneration().Uint64() <= stateAccount.CredentialGeneration.Uint64()
	}
	if stateAccount.ProviderID != owner.ProviderID() ||
		stateAccount.AccountID != owner.AccountID() ||
		stateAccount.Kind != owner.AccountKind() ||
		stateAccount.ScopeKey != owner.ScopeKey() ||
		!generationValid || stateAccount.ManualInactive ||
		stateAccount.AuthenticationState != accounts.AuthenticationReady ||
		stateAccount.SetupState != accounts.SetupReady {
		return ErrPreconditionFailed
	}
	return nil
}

func transitionBinding(
	currentCatalog *corecatalog.Catalog,
	provenance app.CatalogProvenance,
	req CommitRequest,
) (
	app.CatalogProvenanceBinding,
	*app.CatalogProvenanceBinding,
	error,
) {
	switch req.Provenance.Kind() {
	case app.CatalogProvenanceAuthoritativeDiscovery:
		binding, err := provenanceBindingForSnapshot(
			req.Snapshot,
			req.Provenance.SemanticRevision(),
		)
		return binding, nil, err
	case app.CatalogProvenanceFailureStaleCarry:
		if provenance.Status() != app.CatalogProvenanceDocumentValid {
			return app.CatalogProvenanceBinding{}, nil, ErrPreconditionFailed
		}
		preimage, found, err := currentCatalog.Get(req.Snapshot.Owner())
		if err != nil || !found || !isExactFailureStaleTransition(preimage, req.Snapshot) {
			return app.CatalogProvenanceBinding{}, nil, ErrPreconditionFailed
		}
		binding, found := provenance.Binding(req.Snapshot.Owner())
		if !found || binding.SemanticRevision() != req.Provenance.SemanticRevision() ||
			!provenanceBindingMatchesSnapshot(binding, preimage) {
			return app.CatalogProvenanceBinding{}, nil, ErrPreconditionFailed
		}
		nextBinding, err := provenanceBindingForSnapshot(req.Snapshot, binding.SemanticRevision())
		if err != nil {
			return app.CatalogProvenanceBinding{}, nil, err
		}
		return nextBinding, &binding, nil
	default:
		return app.CatalogProvenanceBinding{}, nil, ErrPreconditionFailed
	}
}

func isExactFailureStaleTransition(
	preimage corecatalog.Snapshot,
	candidate corecatalog.Snapshot,
) bool {
	container := corecatalog.NewCatalog()
	if container.Put(preimage) != nil || container.MarkStale(preimage.Owner()) != nil {
		return false
	}
	expected, found, err := container.Get(preimage.Owner())
	return err == nil && found && snapshotEqual(expected, candidate)
}

func validateOwnerPreconditions(
	catalogValue *corecatalog.Catalog,
	preconditions []OwnerPrecondition,
) error {
	for _, precondition := range preconditions {
		existingSnapshot, found, err := catalogValue.Get(precondition.Owner)
		if err != nil {
			return ErrPreconditionFailed
		}
		if !precondition.ExpectedPresence {
			if found {
				return ErrPreconditionFailed
			}
			continue
		}
		if !found || existingSnapshot.CredentialGeneration() != *precondition.ExpectedGeneration {
			return ErrPreconditionFailed
		}
	}
	return nil
}

func classifyProvenanceDocument(
	data []byte,
	exists bool,
	readErr error,
) (app.CatalogProvenance, bool) {
	if readErr != nil {
		if isTooLargeFilesystemError(readErr) {
			return provenanceStatus(app.CatalogProvenanceDocumentMalformed), true
		}
		return provenanceStatus(app.CatalogProvenanceDocumentUnavailable), false
	}
	if !exists {
		return provenanceStatus(app.CatalogProvenanceDocumentMissing), true
	}
	if len(data) == 0 {
		return provenanceStatus(app.CatalogProvenanceDocumentMalformed), true
	}
	provenance, err := StrictDecodeCatalogProvenance(data)
	if err == nil {
		return provenance, true
	}
	if errors.Is(err, ErrCatalogProvenanceUnsupported) {
		return provenanceStatus(app.CatalogProvenanceDocumentUnsupported), true
	}
	return provenanceStatus(app.CatalogProvenanceDocumentMalformed), true
}

func isTooLargeFilesystemError(err error) bool {
	if errors.Is(err, ErrCatalogProvenanceTooLarge) || errors.Is(err, ErrCatalogTooLarge) {
		return true
	}
	var localError *localfs.Error
	return errors.As(err, &localError) && localError.Code() == localfs.CodeTooLarge
}

func provenanceStatus(status app.CatalogProvenanceDocumentStatus) app.CatalogProvenance {
	provenance, _ := app.NewCatalogProvenance(status, nil)
	return provenance
}

func decodeCatalogOrEmpty(data []byte, exists bool) (*corecatalog.Catalog, uint64) {
	catalogValue, revision, err := decodeCatalog(data, exists)
	if err != nil {
		return corecatalog.NewCatalog(), 0
	}
	return catalogValue, revision
}

func decodeCatalog(data []byte, exists bool) (*corecatalog.Catalog, uint64, error) {
	if !exists {
		return corecatalog.NewCatalog(), 0, nil
	}
	if len(data) == 0 {
		return nil, 0, ErrCatalogUnavailable
	}
	catalogValue, revision, err := StrictDecodeCatalog(data)
	if err != nil {
		return nil, 0, ErrCatalogUnavailable
	}
	return catalogValue, revision, nil
}

func isDurabilityFilesystemError(err error) bool {
	if err == nil {
		return false
	}
	if coded, ok := err.(interface{ Code() localfs.Code }); ok && coded.Code() == localfs.CodeDurability {
		return true
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		for _, child := range joined.Unwrap() {
			if isDurabilityFilesystemError(child) {
				return true
			}
		}
		return false
	}
	return isDurabilityFilesystemError(errors.Unwrap(err))
}

func normalizeRepositoryError(err error) error {
	if isDurabilityFilesystemError(err) {
		return ErrCatalogUnavailable
	}
	if errors.Is(err, ErrStaleRevision) || errors.Is(err, ErrPreconditionFailed) {
		return err
	}
	return ErrCatalogUnavailable
}

func cloneCatalog(catalogValue *corecatalog.Catalog) *corecatalog.Catalog {
	clone := corecatalog.NewCatalog()
	if catalogValue == nil {
		return clone
	}
	for _, snapshot := range catalogValue.Snapshots() {
		_ = clone.Put(snapshot)
	}
	return clone
}

func provenanceEqual(left, right app.CatalogProvenance) bool {
	if left.Status() != right.Status() {
		return false
	}
	leftBindings := left.Bindings()
	rightBindings := right.Bindings()
	if len(leftBindings) != len(rightBindings) {
		return false
	}
	for index := range leftBindings {
		if !leftBindings[index].Equal(rightBindings[index]) {
			return false
		}
	}
	return true
}

func catalogEqual(left, right *corecatalog.Catalog) bool {
	if left == nil || right == nil {
		return left == right
	}
	leftSnapshots := left.Snapshots()
	rightSnapshots := right.Snapshots()
	if len(leftSnapshots) != len(rightSnapshots) {
		return false
	}
	for index := range leftSnapshots {
		if !snapshotEqual(leftSnapshots[index], rightSnapshots[index]) {
			return false
		}
	}
	return true
}

func snapshotEqual(left, right corecatalog.Snapshot) bool {
	if left.Owner().ProviderID().Validate() != nil || !left.Owner().Equal(right.Owner()) {
		return false
	}
	if left.CredentialGeneration() != right.CredentialGeneration() ||
		left.FetchedAt() != right.FetchedAt() || left.Freshness() != right.Freshness() {
		return false
	}
	leftVariants := left.Variants().Values()
	rightVariants := right.Variants().Values()
	if len(leftVariants) != len(rightVariants) {
		return false
	}
	for index := range leftVariants {
		if !servingVariantEqual(leftVariants[index], rightVariants[index]) {
			return false
		}
	}
	return true
}

func servingVariantEqual(left, right models.ServingVariant) bool {
	if left.HostModelID() != right.HostModelID() ||
		left.ProviderModelID() != right.ProviderModelID() ||
		left.UpstreamExecutionModelID() != right.UpstreamExecutionModelID() ||
		left.FamilyID() != right.FamilyID() ||
		left.DisplayName() != right.DisplayName() ||
		left.ContextTokenLimit() != right.ContextTokenLimit() ||
		left.OutputTokenLimit() != right.OutputTokenLimit() ||
		left.Freshness() != right.Freshness() {
		return false
	}
	leftCapabilities := left.Capabilities()
	rightCapabilities := right.Capabilities()
	if len(leftCapabilities) != len(rightCapabilities) {
		return false
	}
	for index := range leftCapabilities {
		if leftCapabilities[index] != rightCapabilities[index] {
			return false
		}
	}
	return true
}
