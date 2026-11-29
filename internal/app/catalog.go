package app

import (
	"context"
	"errors"
	"sort"
	"strings"
	"time"

	"github.com/abenzerps/w8ro/internal/core/accounts"
	corecatalog "github.com/abenzerps/w8ro/internal/core/catalog"
	"github.com/abenzerps/w8ro/internal/core/models"
)

const (
	CatalogStaleRefreshDuration  = time.Hour
	MaxCatalogOwnerPreconditions = 256
)

var (
	ErrCatalogStaleRevision      = errors.New("stale_revision")
	ErrCatalogPreconditionFailed = errors.New("precondition_failed")
	ErrCatalogUnavailable        = errors.New("catalog_unavailable")
)

const catalogSnapshotDigestPrefix = "sha256:"

type CatalogSnapshotDigest struct{ value string }

func ParseCatalogSnapshotDigest(value string) (CatalogSnapshotDigest, error) {
	if len(value) != len(catalogSnapshotDigestPrefix)+64 || !strings.HasPrefix(value, catalogSnapshotDigestPrefix) {
		return CatalogSnapshotDigest{}, invalidContract("catalog_snapshot_digest", "must be canonical sha256")
	}
	for index := len(catalogSnapshotDigestPrefix); index < len(value); index++ {
		character := value[index]
		if !((character >= '0' && character <= '9') || (character >= 'a' && character <= 'f')) {
			return CatalogSnapshotDigest{}, invalidContract("catalog_snapshot_digest", "must be canonical sha256")
		}
	}
	return CatalogSnapshotDigest{value: value}, nil
}

func (digest CatalogSnapshotDigest) String() string { return digest.value }

func (digest CatalogSnapshotDigest) Validate() error {
	_, err := ParseCatalogSnapshotDigest(digest.value)
	return err
}

type CatalogProvenanceDocumentStatus uint8

const (
	CatalogProvenanceDocumentMissing CatalogProvenanceDocumentStatus = iota
	CatalogProvenanceDocumentValid
	CatalogProvenanceDocumentMalformed
	CatalogProvenanceDocumentUnsupported
	CatalogProvenanceDocumentUnavailable
)

func (status CatalogProvenanceDocumentStatus) Validate() error {
	switch status {
	case CatalogProvenanceDocumentMissing,
		CatalogProvenanceDocumentValid,
		CatalogProvenanceDocumentMalformed,
		CatalogProvenanceDocumentUnsupported,
		CatalogProvenanceDocumentUnavailable:
		return nil
	default:
		return invalidContract("catalog_provenance_status", "invalid status")
	}
}

type CatalogProvenanceBinding struct {
	owner                corecatalog.Owner
	semanticRevision     ModelCatalogSemanticRevision
	credentialGeneration accounts.Generation
	fetchedAt            accounts.Timestamp
	snapshotDigest       CatalogSnapshotDigest
}

func NewCatalogProvenanceBinding(
	owner corecatalog.Owner,
	semanticRevision ModelCatalogSemanticRevision,
	credentialGeneration accounts.Generation,
	fetchedAt accounts.Timestamp,
	snapshotDigest CatalogSnapshotDigest,
) (CatalogProvenanceBinding, error) {
	binding := CatalogProvenanceBinding{
		owner:                owner,
		semanticRevision:     semanticRevision,
		credentialGeneration: credentialGeneration,
		fetchedAt:            fetchedAt,
		snapshotDigest:       snapshotDigest,
	}
	if err := binding.Validate(); err != nil {
		return CatalogProvenanceBinding{}, err
	}
	return binding, nil
}

func (binding CatalogProvenanceBinding) Owner() corecatalog.Owner { return binding.owner }
func (binding CatalogProvenanceBinding) SemanticRevision() ModelCatalogSemanticRevision {
	return binding.semanticRevision
}
func (binding CatalogProvenanceBinding) CredentialGeneration() accounts.Generation {
	return binding.credentialGeneration
}
func (binding CatalogProvenanceBinding) FetchedAt() accounts.Timestamp { return binding.fetchedAt }
func (binding CatalogProvenanceBinding) SnapshotDigest() CatalogSnapshotDigest {
	return binding.snapshotDigest
}

func (binding CatalogProvenanceBinding) Validate() error {
	if binding.owner.Validate() != nil || binding.semanticRevision.Validate() != nil ||
		binding.credentialGeneration.Validate() != nil || binding.fetchedAt.Validate() != nil ||
		binding.snapshotDigest.Validate() != nil {
		return invalidContract("catalog_provenance_binding", "invalid binding")
	}
	return nil
}

func (binding CatalogProvenanceBinding) Equal(other CatalogProvenanceBinding) bool {
	return binding.owner.Equal(other.owner) && binding.semanticRevision == other.semanticRevision &&
		binding.credentialGeneration == other.credentialGeneration && binding.fetchedAt == other.fetchedAt &&
		binding.snapshotDigest == other.snapshotDigest
}

type CatalogProvenance struct {
	status   CatalogProvenanceDocumentStatus
	bindings []CatalogProvenanceBinding
}

func NewCatalogProvenance(
	status CatalogProvenanceDocumentStatus,
	bindings []CatalogProvenanceBinding,
) (CatalogProvenance, error) {
	if status.Validate() != nil {
		return CatalogProvenance{}, invalidContract("catalog_provenance", "invalid status")
	}
	if status != CatalogProvenanceDocumentValid {
		if len(bindings) != 0 {
			return CatalogProvenance{}, invalidContract("catalog_provenance", "failed document must not expose bindings")
		}
		return CatalogProvenance{status: status}, nil
	}

	cloned := append([]CatalogProvenanceBinding(nil), bindings...)
	for _, binding := range cloned {
		if binding.Validate() != nil {
			return CatalogProvenance{}, invalidContract("catalog_provenance", "invalid binding")
		}
	}
	sort.Slice(cloned, func(left, right int) bool {
		return cloned[left].Owner().Key() < cloned[right].Owner().Key()
	})
	for index := 1; index < len(cloned); index++ {
		if cloned[index-1].Owner().Key() == cloned[index].Owner().Key() {
			return CatalogProvenance{}, invalidContract("catalog_provenance", "duplicate owner binding")
		}
	}
	if cloned == nil {
		cloned = []CatalogProvenanceBinding{}
	}
	return CatalogProvenance{status: status, bindings: cloned}, nil
}

func (provenance CatalogProvenance) Status() CatalogProvenanceDocumentStatus {
	return provenance.status
}

func (provenance CatalogProvenance) Bindings() []CatalogProvenanceBinding {
	return append([]CatalogProvenanceBinding(nil), provenance.bindings...)
}

func (provenance CatalogProvenance) Binding(
	owner corecatalog.Owner,
) (CatalogProvenanceBinding, bool) {
	if provenance.status != CatalogProvenanceDocumentValid || owner.Validate() != nil {
		return CatalogProvenanceBinding{}, false
	}
	key := owner.Key()
	index := sort.Search(len(provenance.bindings), func(index int) bool {
		return provenance.bindings[index].Owner().Key() >= key
	})
	if index >= len(provenance.bindings) || provenance.bindings[index].Owner().Key() != key {
		return CatalogProvenanceBinding{}, false
	}
	return provenance.bindings[index], true
}

func (provenance CatalogProvenance) Validate() error {
	_, err := NewCatalogProvenance(provenance.status, provenance.bindings)
	return err
}

type CatalogProvenanceTransitionKind uint8

const (
	CatalogProvenanceAuthoritativeDiscovery CatalogProvenanceTransitionKind = iota + 1
	CatalogProvenanceFailureStaleCarry
)

type CatalogProvenanceTransition struct {
	kind             CatalogProvenanceTransitionKind
	semanticRevision ModelCatalogSemanticRevision
}

func NewCatalogAuthoritativeDiscoveryTransition(
	semanticRevision ModelCatalogSemanticRevision,
) (CatalogProvenanceTransition, error) {
	if semanticRevision.Validate() != nil {
		return CatalogProvenanceTransition{}, invalidContract("catalog_provenance_transition", "invalid semantic revision")
	}
	return CatalogProvenanceTransition{
		kind:             CatalogProvenanceAuthoritativeDiscovery,
		semanticRevision: semanticRevision,
	}, nil
}

func NewCatalogFailureStaleCarryTransition(
	currentSemanticRevision ModelCatalogSemanticRevision,
) (CatalogProvenanceTransition, error) {
	if currentSemanticRevision.Validate() != nil {
		return CatalogProvenanceTransition{}, invalidContract("catalog_provenance_transition", "invalid semantic revision")
	}
	return CatalogProvenanceTransition{
		kind:             CatalogProvenanceFailureStaleCarry,
		semanticRevision: currentSemanticRevision,
	}, nil
}

func (transition CatalogProvenanceTransition) Kind() CatalogProvenanceTransitionKind {
	return transition.kind
}

func (transition CatalogProvenanceTransition) SemanticRevision() ModelCatalogSemanticRevision {
	return transition.semanticRevision
}

func (transition CatalogProvenanceTransition) Validate(snapshot corecatalog.Snapshot) error {
	if transition.semanticRevision.Validate() != nil || snapshot.Validate() != nil {
		return invalidContract("catalog_provenance_transition", "invalid transition")
	}
	switch transition.kind {
	case CatalogProvenanceAuthoritativeDiscovery:
		if snapshot.Freshness() != models.FreshnessFresh {
			return invalidContract("catalog_provenance_transition", "authoritative discovery must be fresh")
		}
	case CatalogProvenanceFailureStaleCarry:
		if snapshot.Freshness() != models.FreshnessStale {
			return invalidContract("catalog_provenance_transition", "failure carry must be stale")
		}
	default:
		return invalidContract("catalog_provenance_transition", "invalid transition kind")
	}
	return nil
}

// CatalogSnapshotSemanticRevisionOutdated reports whether the snapshot's
// matching provenance binding exists and carries a semantic revision other than
// current. A missing or snapshot-mismatched binding is not outdated: only an
// existing matching binding can trigger the revision-upgrade refresh.
func CatalogSnapshotSemanticRevisionOutdated(
	provenance CatalogProvenance,
	snapshot corecatalog.Snapshot,
	current ModelCatalogSemanticRevision,
) bool {
	if current.Validate() != nil || snapshot.Validate() != nil {
		return false
	}
	owner := snapshot.Owner()
	binding, found := provenance.Binding(owner)
	if !found || binding.Validate() != nil || !binding.Owner().Equal(owner) ||
		binding.CredentialGeneration() != snapshot.CredentialGeneration() ||
		binding.FetchedAt() != snapshot.FetchedAt() {
		return false
	}
	return binding.SemanticRevision() != current
}

func IsSnapshotStaleForRefresh(snapshot corecatalog.Snapshot, now time.Time) bool {
	if snapshot.Freshness() == models.FreshnessStale {
		return true
	}
	fetchedAt := snapshot.FetchedAt().Time()
	if fetchedAt.IsZero() {
		return true
	}
	return now.Sub(fetchedAt) > CatalogStaleRefreshDuration
}

type CatalogSnapshot struct {
	Revision uint64
	Catalog  *corecatalog.Catalog
	// Provenance bindings returned by a repository are restricted to bindings
	// that exactly match the corresponding canonical Catalog owner snapshot.
	// Document status remains document-scoped; a missing/mismatched owner
	// binding is represented by Binding returning false for that owner.
	Provenance CatalogProvenance
}

func (cs CatalogSnapshot) Validate() error {
	if cs.Catalog == nil {
		return invalidContract("catalog_snapshot", "catalog must not be nil")
	}
	return cs.Provenance.Validate()
}

// ModelCatalogSemanticRevisionResolver exposes the credential-free current
// provider-scoped semantic fact used by serving projections. Resolution must
// not invoke provider discovery or any other provider operation.
type ModelCatalogSemanticRevisionResolver interface {
	ResolveModelCatalogSemanticRevision(
		accounts.ProviderID,
	) (ModelCatalogSemanticRevision, error)
}

type catalogSemanticAssessment struct {
	eligible       *corecatalog.Catalog
	excludedOwners map[string]struct{}
	resolved       map[accounts.ProviderID]ModelCatalogSemanticRevision
}

func assessCatalogSemanticEligibility(
	snapshot CatalogSnapshot,
	resolver ModelCatalogSemanticRevisionResolver,
) (catalogSemanticAssessment, error) {
	eligible := corecatalog.NewCatalog()
	assessment := catalogSemanticAssessment{
		eligible:       eligible,
		excludedOwners: make(map[string]struct{}),
		resolved:       make(map[accounts.ProviderID]ModelCatalogSemanticRevision),
	}
	if snapshot.Validate() != nil || snapshot.Catalog == nil || isNil(resolver) {
		return catalogSemanticAssessment{}, ErrCatalogUnavailable
	}
	switch snapshot.Provenance.Status() {
	case CatalogProvenanceDocumentMissing,
		CatalogProvenanceDocumentMalformed,
		CatalogProvenanceDocumentUnsupported:
		for _, ownerSnapshot := range snapshot.Catalog.Snapshots() {
			assessment.excludedOwners[ownerSnapshot.Owner().Key()] = struct{}{}
		}
		return assessment, nil
	case CatalogProvenanceDocumentUnavailable:
		return catalogSemanticAssessment{}, ErrCatalogUnavailable
	case CatalogProvenanceDocumentValid:
	default:
		return catalogSemanticAssessment{}, ErrCatalogUnavailable
	}

	type resolvedSemanticRevision struct {
		revision ModelCatalogSemanticRevision
		valid    bool
	}
	resolved := make(map[accounts.ProviderID]resolvedSemanticRevision)
	for _, ownerSnapshot := range snapshot.Catalog.Snapshots() {
		owner := ownerSnapshot.Owner()
		binding, found := snapshot.Provenance.Binding(owner)
		if !found || binding.Validate() != nil ||
			!binding.Owner().Equal(owner) ||
			binding.CredentialGeneration() != ownerSnapshot.CredentialGeneration() ||
			binding.FetchedAt() != ownerSnapshot.FetchedAt() {
			assessment.excludedOwners[owner.Key()] = struct{}{}
			continue
		}

		fact, known := resolved[owner.ProviderID()]
		if !known {
			current, err := resolver.ResolveModelCatalogSemanticRevision(owner.ProviderID())
			if err != nil || current.Validate() != nil {
				return catalogSemanticAssessment{}, ErrCatalogUnavailable
			}
			fact = resolvedSemanticRevision{revision: current, valid: true}
			resolved[owner.ProviderID()] = fact
			assessment.resolved[owner.ProviderID()] = current
		}
		if !fact.valid {
			return catalogSemanticAssessment{}, ErrCatalogUnavailable
		}
		if binding.SemanticRevision() != fact.revision {
			assessment.excludedOwners[owner.Key()] = struct{}{}
			continue
		}
		if err := eligible.Put(ownerSnapshot); err != nil {
			return catalogSemanticAssessment{}, ErrCatalogUnavailable
		}
	}
	return assessment, nil
}

type CatalogOwnerPrecondition struct {
	Owner              corecatalog.Owner
	ExpectedPresence   bool
	ExpectedGeneration *accounts.Generation
}

func (op CatalogOwnerPrecondition) Validate() error {
	if err := op.Owner.Validate(); err != nil {
		return err
	}
	if !op.ExpectedPresence {
		if op.ExpectedGeneration != nil {
			return invalidContract("catalog_owner_precondition", "absence must not specify a generation")
		}
		return nil
	}
	if op.ExpectedGeneration == nil {
		return invalidContract("catalog_owner_precondition", "presence must specify a generation")
	}
	return op.ExpectedGeneration.Validate()
}

type CatalogCommitRequest struct {
	ExpectedRevision   uint64
	Snapshot           corecatalog.Snapshot
	OwnerPreconditions []CatalogOwnerPrecondition
	Provenance         CatalogProvenanceTransition
}

func (cr CatalogCommitRequest) Validate() error {
	if err := cr.Snapshot.Validate(); err != nil {
		return err
	}
	if err := cr.Provenance.Validate(cr.Snapshot); err != nil {
		return err
	}
	if len(cr.OwnerPreconditions) == 0 {
		return invalidContract("catalog_commit_request", "target owner precondition is required")
	}
	if len(cr.OwnerPreconditions) > MaxCatalogOwnerPreconditions {
		return invalidContract("catalog_commit_request", "owner preconditions count exceeds maximum allowed limit")
	}
	seenOwners := make(map[string]struct{}, len(cr.OwnerPreconditions))
	hasTargetPrecondition := false
	targetKey := cr.Snapshot.Owner().Key()

	for _, pc := range cr.OwnerPreconditions {
		if err := pc.Validate(); err != nil {
			return err
		}
		k := pc.Owner.Key()
		if _, duplicate := seenOwners[k]; duplicate {
			return invalidContract("catalog_commit_request", "duplicate owner precondition")
		}
		seenOwners[k] = struct{}{}
		if k == targetKey {
			hasTargetPrecondition = true
		}
	}
	if !hasTargetPrecondition {
		return invalidContract("catalog_commit_request", "missing precondition for target owner")
	}
	return nil
}

type CatalogCommitResult struct {
	CatalogSnapshot CatalogSnapshot
	Changed         bool
}

func (result CatalogCommitResult) Validate() error {
	return result.CatalogSnapshot.Validate()
}

type CatalogRepository interface {
	Load(ctx context.Context) (CatalogSnapshot, error)
	Commit(ctx context.Context, req CatalogCommitRequest) (CatalogCommitResult, error)
}

type StateRepositoryChecker struct {
	repo StateRepository
}

func NewStateRepositoryChecker(repo StateRepository) *StateRepositoryChecker {
	return &StateRepositoryChecker{repo: repo}
}

func (c *StateRepositoryChecker) CheckStatePrecondition(
	ctx context.Context,
	providerID accounts.ProviderID,
	accountID accounts.AccountID,
) (StateAccountPrecondition, bool, error) {
	if c == nil || nilStateRepository(c.repo) {
		return StateAccountPrecondition{}, false, errors.New("invalid state repository checker")
	}
	snapshot, err := c.repo.Load(ctx)
	if err != nil {
		return StateAccountPrecondition{}, false, err
	}
	defer disposeStateCredentials(&snapshot)

	for _, acc := range snapshot.Accounts {
		if acc.Account.ID == accountID && acc.Account.ProviderID == providerID {
			return StateAccountPrecondition{
				AccountID:            acc.Account.ID,
				ProviderID:           acc.Account.ProviderID,
				Kind:                 acc.Account.Kind,
				ScopeKey:             acc.Account.ScopeKey,
				ManualInactive:       acc.Account.ManualInactive,
				AuthenticationState:  acc.Account.AuthenticationState,
				SetupState:           acc.Account.SetupState,
				CredentialGeneration: acc.Account.CredentialGeneration,
			}, true, nil
		}
	}
	return StateAccountPrecondition{}, false, nil
}
