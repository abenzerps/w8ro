package app

import (
	"context"
	"errors"
	"math"
	"sort"

	"github.com/abenzerps/w8ro/internal/core/accounts"
	corecatalog "github.com/abenzerps/w8ro/internal/core/catalog"
	"github.com/abenzerps/w8ro/internal/core/models"
)

var ErrModelServingProjectionInvalid = errors.New("model_serving_projection_invalid")

type ModelHostDisposition uint8

const (
	ModelHostUnknown ModelHostDisposition = iota
	ModelHostServing
	ModelHostRefreshRequired
	ModelHostIdentityConflict
	ModelHostAccountActionRequired
	ModelHostNoAccount
	ModelHostImageInputUnsupported
)

// ModelServingAccount is the final account activation view. Serving reports
// whether the account contributes to at least one final, globally
// collision-free candidate.
type ModelServingAccount struct {
	account accounts.Account
	serving bool
}

func (fact ModelServingAccount) Account() accounts.Account { return fact.account }

func (fact ModelServingAccount) Serving() bool { return fact.serving }

// ModelServingExecution is one contributor's exact account execution view of
// a final candidate. The final host/provider/family identity is shared while
// UpstreamExecutionModelID and capabilities remain exact for the contributor account.
type ModelServingExecution struct {
	account accounts.Account
	variant models.ServingVariant
}

func (fact ModelServingExecution) Account() accounts.Account      { return fact.account }
func (fact ModelServingExecution) Variant() models.ServingVariant { return fact.variant }

// ModelServingVariant binds one final merged candidate to all of its
// account-specific execution facts.
type ModelServingVariant struct {
	merged     corecatalog.MergedVariant
	executions []ModelServingExecution
}

func (candidate ModelServingVariant) Variant() models.ServingVariant {
	return candidate.merged.Variant()
}

// ImageInput reports whether any contributing execution variant accepts images.
func (candidate ModelServingVariant) ImageInput() bool {
	return candidate.Variant().HasCapability(models.CapabilityImageInput)
}

func (candidate ModelServingVariant) Executions() []ModelServingExecution {
	return append([]ModelServingExecution(nil), candidate.executions...)
}

// ModelServingProjection is the credential-free final serving view shared by
// presentation and gateway adapters. Variants have globally unique
// HostModelID values and are ordered by the common host presentation order.
type ModelServingProjection struct {
	chatHosts                   map[models.HostModelID]ModelHostDisposition
	chatAttention               map[models.HostModelID]bool
	chatUnavailableImage        map[models.HostModelID]ModelHostDisposition
	chatEmptyAccounts           bool
	accounts                    []ModelServingAccount
	variants                    []ModelServingVariant
	omittedVariants             uint64
	modelCatalogRefreshRequired bool
	refreshRequiredHosts        map[models.HostModelID]struct{}
	identityConflictHosts       map[models.HostModelID]struct{}
}

func (projection ModelServingProjection) Accounts() []ModelServingAccount {
	return append([]ModelServingAccount(nil), projection.accounts...)
}

func (projection ModelServingProjection) Variants() []ModelServingVariant {
	return append([]ModelServingVariant(nil), projection.variants...)
}

func (projection ModelServingProjection) OmittedVariants() uint64 {
	return projection.omittedVariants
}

func (projection ModelServingProjection) ModelCatalogRefreshRequired() bool {
	return projection.modelCatalogRefreshRequired
}

func (projection ModelServingProjection) ModelCatalogIdentityConflicts() uint64 {
	return uint64(len(projection.identityConflictHosts))
}

func (projection ModelServingProjection) HostDisposition(
	host models.HostModelID,
) ModelHostDisposition {
	if host.Validate() != nil {
		return ModelHostUnknown
	}
	if _, present := projection.identityConflictHosts[host]; present {
		return ModelHostIdentityConflict
	}
	for _, candidate := range projection.variants {
		if candidate.Variant().HostModelID() == host {
			return ModelHostServing
		}
	}
	if _, present := projection.refreshRequiredHosts[host]; present {
		return ModelHostRefreshRequired
	}
	return ModelHostUnknown
}

// ChatHostDisposition adds non-executable account diagnostics without changing
// the model listing or the serving projection's executable contributors.
func (projection ModelServingProjection) ChatHostDisposition(host models.HostModelID) ModelHostDisposition {
	if projection.chatEmptyAccounts {
		return ModelHostNoAccount
	}
	if disposition := projection.HostDisposition(host); disposition != ModelHostUnknown {
		return disposition
	}
	return projection.chatHosts[host]
}

func (projection ModelServingProjection) ChatAccountActionRequired(host models.HostModelID) bool {
	return projection.chatAttention[host]
}

// ChatUnavailableImageDisposition describes a known non-executable image
// offering, or the absence of image support in the diagnostic projection.
func (projection ModelServingProjection) ChatUnavailableImageDisposition(host models.HostModelID) ModelHostDisposition {
	return projection.chatUnavailableImage[host]
}

// ModelServingProjectionUseCase owns the exact serving sequence:
// semantic provenance eligibility, provider-local merge, then global
// HostModelID collision omission. Execute is read-only and never schedules or
// performs refresh, network, enqueue, or durable mutation work.
type ModelServingProjectionUseCase struct {
	catalogRepo CatalogRepository
	stateRepo   StateRepository
	semantic    ModelCatalogSemanticRevisionResolver
}

func NewModelServingProjectionUseCase(
	catalogRepo CatalogRepository,
	stateRepo StateRepository,
	semantic ModelCatalogSemanticRevisionResolver,
) (*ModelServingProjectionUseCase, error) {
	if isNil(catalogRepo) || nilStateRepository(stateRepo) || isNil(semantic) {
		return nil, ErrModelServingProjectionInvalid
	}
	return &ModelServingProjectionUseCase{
		catalogRepo: catalogRepo,
		stateRepo:   stateRepo,
		semantic:    semantic,
	}, nil
}

func (useCase *ModelServingProjectionUseCase) Execute(
	ctx context.Context,
) (ModelServingProjection, error) {
	return useCase.execute(ctx, false)
}

// ExecuteForChat includes account diagnostics solely for chat resolution.
func (useCase *ModelServingProjectionUseCase) ExecuteForChat(ctx context.Context) (ModelServingProjection, error) {
	return useCase.execute(ctx, true)
}

func (useCase *ModelServingProjectionUseCase) executeWithState(
	ctx context.Context,
	stateSnapshot StateSnapshot,
) (ModelServingProjection, error) {
	if useCase == nil || isNil(useCase.catalogRepo) ||
		nilStateRepository(useCase.stateRepo) || isNil(useCase.semantic) ||
		ctx == nil || ctx.Err() != nil {
		return ModelServingProjection{}, ErrModelServingProjectionInvalid
	}
	if stateSnapshot.Revision == 0 || stateSnapshot.Validate() != nil {
		return ModelServingProjection{}, ErrModelServingProjectionInvalid
	}
	catalogSnapshot, err := useCase.catalogRepo.Load(ctx)
	if err != nil || catalogSnapshot.Validate() != nil || catalogSnapshot.Catalog == nil || catalogSnapshot.Catalog.Len() == 0 {
		return ModelServingProjection{}, ErrCatalogUnavailable
	}
	return buildModelServingProjection(catalogSnapshot, stateSnapshot, useCase.semantic, false)
}

func (useCase *ModelServingProjectionUseCase) execute(ctx context.Context, chat bool) (ModelServingProjection, error) {
	if useCase == nil || isNil(useCase.catalogRepo) ||
		nilStateRepository(useCase.stateRepo) || isNil(useCase.semantic) ||
		ctx == nil || ctx.Err() != nil {
		return ModelServingProjection{}, ErrModelServingProjectionInvalid
	}
	var stateSnapshot StateSnapshot
	defer disposeStateCredentials(&stateSnapshot)
	if chat {
		var err error
		stateSnapshot, err = useCase.stateRepo.Load(ctx)
		if err != nil || stateSnapshot.Validate() != nil {
			return ModelServingProjection{}, ErrCatalogUnavailable
		}
		if len(stateSnapshot.Accounts) == 0 {
			return ModelServingProjection{chatEmptyAccounts: true}, nil
		}
	}
	catalogSnapshot, err := useCase.catalogRepo.Load(ctx)
	if err != nil || catalogSnapshot.Validate() != nil || catalogSnapshot.Catalog == nil || catalogSnapshot.Catalog.Len() == 0 {
		return ModelServingProjection{}, ErrCatalogUnavailable
	}
	if !chat {
		stateSnapshot, err = useCase.stateRepo.Load(ctx)
		if err != nil || stateSnapshot.Validate() != nil {
			return ModelServingProjection{}, ErrCatalogUnavailable
		}
	}
	return buildModelServingProjection(catalogSnapshot, stateSnapshot, useCase.semantic, chat)
}

func buildModelServingProjection(
	catalogSnapshot CatalogSnapshot,
	stateSnapshot StateSnapshot,
	semantic ModelCatalogSemanticRevisionResolver,
	chat bool,
) (ModelServingProjection, error) {
	assessment, err := assessCatalogSemanticEligibility(catalogSnapshot, semantic)
	if err != nil {
		return ModelServingProjection{}, ErrCatalogUnavailable
	}
	eligibleAccounts := make(map[string]accounts.Account, len(stateSnapshot.Accounts))
	accountValues := make([]accounts.Account, 0, len(stateSnapshot.Accounts))
	for _, stateAccount := range stateSnapshot.Accounts {
		if !ModelStateAccountServingEligible(stateAccount) {
			continue
		}
		account := stateAccount.Account
		key := modelAccountKey(account.ProviderID, account.ID)
		if _, duplicate := eligibleAccounts[key]; duplicate {
			return ModelServingProjection{}, ErrCatalogUnavailable
		}
		eligibleAccounts[key] = account
		accountValues = append(accountValues, account)
	}
	sort.Slice(accountValues, func(left, right int) bool {
		leftKey := modelAccountKey(accountValues[left].ProviderID, accountValues[left].ID)
		rightKey := modelAccountKey(accountValues[right].ProviderID, accountValues[right].ID)
		return leftKey < rightKey
	})
	if err := validateDiagnosticSemanticRevisions(
		catalogSnapshot.Catalog,
		assessment.excludedOwners,
		eligibleAccounts,
		semantic,
		assessment.resolved,
	); err != nil {
		return ModelServingProjection{}, ErrCatalogUnavailable
	}
	authoritative, err := buildModelServingProjectionFromCatalog(
		assessment.eligible,
		eligibleAccounts,
		accountValues,
	)
	if err != nil {
		return ModelServingProjection{}, ErrCatalogUnavailable
	}
	if len(assessment.excludedOwners) > 0 {
		diagnostic, err := buildModelServingProjectionFromCatalog(
			catalogSnapshot.Catalog,
			eligibleAccounts,
			accountValues,
		)
		if err != nil {
			return ModelServingProjection{}, ErrCatalogUnavailable
		}
		applyModelCatalogGuidance(
			&authoritative,
			diagnostic,
			catalogSnapshot.Catalog,
			assessment.excludedOwners,
			eligibleAccounts,
		)
	}
	if chat {
		if err := addChatAccountDiagnostics(&authoritative, catalogSnapshot, stateSnapshot, semantic, assessment.eligible, assessment.excludedOwners, assessment.resolved); err != nil {
			return ModelServingProjection{}, err
		}
	}
	return authoritative, nil
}

// All account/catalog joins retain exact ownership and semantic checks. These
// temporary projections never escape as listed models or executable accounts.
func addChatAccountDiagnostics(projection *ModelServingProjection, catalog CatalogSnapshot, state StateSnapshot, semantic ModelCatalogSemanticRevisionResolver, eligibleCatalog *corecatalog.Catalog, excludedOwners map[string]struct{}, resolved map[accounts.ProviderID]ModelCatalogSemanticRevision) error {
	if len(projection.accounts) == len(state.Accounts) {
		return nil
	}
	all := make(map[string]accounts.Account, len(state.Accounts))
	unusableCredentials := make(map[string]bool, len(state.Accounts))
	values := make([]accounts.Account, 0, len(state.Accounts))
	for _, entry := range state.Accounts {
		account := entry.Account
		if account.Validate() != nil || nilProviderCredential(entry.Credential) {
			continue
		}
		key := modelAccountKey(account.ProviderID, account.ID)
		all[key] = account
		unusableCredentials[key] = !ProviderCredentialUsable(entry.Credential)
		values = append(values, account)
	}
	if len(values) == len(projection.accounts) {
		return nil
	}
	if err := validateDiagnosticSemanticRevisions(catalog.Catalog, excludedOwners, all, semantic, resolved); err != nil {
		return err
	}
	eligible, err := buildModelServingProjectionFromCatalog(eligibleCatalog, all, values)
	if err != nil {
		return err
	}
	if len(excludedOwners) > 0 {
		raw, err := buildModelServingProjectionFromCatalog(catalog.Catalog, all, values)
		if err != nil {
			return err
		}
		applyModelCatalogGuidance(&eligible, raw, catalog.Catalog, excludedOwners, all)
	}
	projection.chatHosts = make(map[models.HostModelID]ModelHostDisposition)
	projection.chatAttention = make(map[models.HostModelID]bool)
	projection.chatUnavailableImage = make(map[models.HostModelID]ModelHostDisposition)
	for host := range eligible.identityConflictHosts {
		projection.chatHosts[host] = ModelHostIdentityConflict
	}
	for host := range eligible.refreshRequiredHosts {
		projection.chatHosts[host] = ModelHostRefreshRequired
	}
	for _, candidate := range eligible.variants {
		host := candidate.Variant().HostModelID()
		disposition := ModelHostNoAccount
		imageDisposition := ModelHostImageInputUnsupported
		for _, execution := range candidate.executions {
			account := execution.account
			attention := !account.ManualInactive && (unusableCredentials[modelAccountKey(account.ProviderID, account.ID)] ||
				account.AuthenticationState != accounts.AuthenticationReady || account.SetupState != accounts.SetupReady || account.SetupReason != "")
			if attention {
				projection.chatAttention[host] = true
				disposition = ModelHostAccountActionRequired
			}
			if execution.variant.HasCapability(models.CapabilityImageInput) {
				if attention {
					imageDisposition = ModelHostAccountActionRequired
				} else if account.ManualInactive && imageDisposition != ModelHostAccountActionRequired {
					imageDisposition = ModelHostNoAccount
				}
			}
		}
		projection.chatHosts[host] = disposition
		projection.chatUnavailableImage[host] = imageDisposition
	}
	return nil
}

func validateDiagnosticSemanticRevisions(
	catalog *corecatalog.Catalog,
	excludedOwners map[string]struct{},
	eligibleAccounts map[string]accounts.Account,
	semantic ModelCatalogSemanticRevisionResolver,
	resolved map[accounts.ProviderID]ModelCatalogSemanticRevision,
) error {
	if catalog == nil || isNil(semantic) || resolved == nil {
		return ErrCatalogUnavailable
	}
	for _, snapshot := range catalog.Snapshots() {
		owner := snapshot.Owner()
		if _, excluded := excludedOwners[owner.Key()]; !excluded {
			continue
		}
		account, eligible := eligibleAccounts[modelAccountKey(
			owner.ProviderID(),
			owner.AccountID(),
		)]
		if !eligible || account.Kind != owner.AccountKind() ||
			account.ScopeKey != owner.ScopeKey() {
			continue
		}
		if current, known := resolved[owner.ProviderID()]; known {
			if current.Validate() != nil {
				return ErrCatalogUnavailable
			}
			continue
		}
		current, err := semantic.ResolveModelCatalogSemanticRevision(owner.ProviderID())
		if err != nil || current.Validate() != nil {
			return ErrCatalogUnavailable
		}
		resolved[owner.ProviderID()] = current
	}
	return nil
}

func buildModelServingProjectionFromCatalog(
	catalog *corecatalog.Catalog,
	eligibleAccounts map[string]accounts.Account,
	accountValues []accounts.Account,
) (ModelServingProjection, error) {
	if catalog == nil {
		return ModelServingProjection{}, ErrCatalogUnavailable
	}

	byProvider := make(map[accounts.ProviderID][]corecatalog.Snapshot)
	snapshotsByOwner := make(map[string]corecatalog.Snapshot, catalog.Len())
	for _, snapshot := range catalog.Snapshots() {
		owner := snapshot.Owner()
		ownerKey := modelAccountKey(
			owner.ProviderID(),
			owner.AccountID(),
		)
		account, present := eligibleAccounts[ownerKey]
		if !present || account.Kind != owner.AccountKind() ||
			account.ScopeKey != owner.ScopeKey() {
			continue
		}
		if _, duplicate := snapshotsByOwner[ownerKey]; duplicate {
			return ModelServingProjection{}, ErrCatalogUnavailable
		}
		byProvider[owner.ProviderID()] = append(byProvider[owner.ProviderID()], snapshot)
		snapshotsByOwner[ownerKey] = snapshot
	}

	providerIDs := make([]accounts.ProviderID, 0, len(byProvider))
	for providerID := range byProvider {
		providerIDs = append(providerIDs, providerID)
	}
	sort.Slice(providerIDs, func(left, right int) bool {
		return providerIDs[left].String() < providerIDs[right].String()
	})

	candidates := make([]ModelServingVariant, 0)
	var omittedVariants uint64
	for _, providerID := range providerIDs {
		merged, err := corecatalog.MergeSnapshots(byProvider[providerID])
		if err != nil || omittedVariants > math.MaxUint64-merged.OmittedVariants() {
			return ModelServingProjection{}, ErrCatalogUnavailable
		}
		omittedVariants += merged.OmittedVariants()
		for _, candidate := range merged.Variants() {
			projected, projectionErr := projectModelServingVariant(
				candidate,
				snapshotsByOwner,
				eligibleAccounts,
			)
			if projectionErr != nil {
				return ModelServingProjection{}, ErrCatalogUnavailable
			}
			candidates = append(candidates, projected)
		}
	}

	byHost := make(map[models.HostModelID][]ModelServingVariant, len(candidates))
	for _, candidate := range candidates {
		host := candidate.Variant().HostModelID()
		byHost[host] = append(byHost[host], candidate)
	}
	final := make([]ModelServingVariant, 0, len(candidates))
	identityConflictHosts := make(map[models.HostModelID]struct{})
	for host, group := range byHost {
		if globalHostModelCollision(group) {
			identityConflictHosts[host] = struct{}{}
			continue
		}
		if len(group) != 1 {
			return ModelServingProjection{}, ErrCatalogUnavailable
		}
		final = append(final, group[0])
	}
	sort.Slice(final, func(left, right int) bool {
		return models.CompareHostModelPresentation(
			final[left].Variant().HostModelID(),
			final[right].Variant().HostModelID(),
		) < 0
	})

	servingAccounts := make(map[string]struct{}, len(accountValues))
	for _, candidate := range final {
		for _, execution := range candidate.executions {
			servingAccounts[modelAccountKey(execution.account.ProviderID, execution.account.ID)] = struct{}{}
		}
	}
	accountFacts := make([]ModelServingAccount, 0, len(accountValues))
	for _, account := range accountValues {
		key := modelAccountKey(account.ProviderID, account.ID)
		_, serving := servingAccounts[key]
		accountFacts = append(accountFacts, ModelServingAccount{
			account: account, serving: serving,
		})
	}
	if final == nil {
		final = []ModelServingVariant{}
	}
	return ModelServingProjection{
		accounts:              accountFacts,
		variants:              final,
		omittedVariants:       omittedVariants,
		refreshRequiredHosts:  make(map[models.HostModelID]struct{}),
		identityConflictHosts: identityConflictHosts,
	}, nil
}

func applyModelCatalogGuidance(
	authoritative *ModelServingProjection,
	diagnostic ModelServingProjection,
	catalog *corecatalog.Catalog,
	excludedOwners map[string]struct{},
	eligibleAccounts map[string]accounts.Account,
) {
	if authoritative == nil || catalog == nil || len(excludedOwners) == 0 {
		return
	}
	if authoritative.refreshRequiredHosts == nil {
		authoritative.refreshRequiredHosts = make(map[models.HostModelID]struct{})
	}
	for _, candidate := range diagnostic.variants {
		relevant := false
		for _, owner := range candidate.merged.Owners() {
			if _, excluded := excludedOwners[owner.Key()]; excluded {
				relevant = true
				break
			}
		}
		if !relevant {
			continue
		}
		host := candidate.Variant().HostModelID()
		if _, conflict := authoritative.identityConflictHosts[host]; conflict {
			continue
		}
		authoritative.modelCatalogRefreshRequired = true
		authoritative.refreshRequiredHosts[host] = struct{}{}
	}
	for _, snapshot := range catalog.Snapshots() {
		if snapshot.Variants().Len() != 0 {
			continue
		}
		owner := snapshot.Owner()
		if _, excluded := excludedOwners[owner.Key()]; !excluded {
			continue
		}
		account, eligible := eligibleAccounts[modelAccountKey(
			owner.ProviderID(),
			owner.AccountID(),
		)]
		if eligible && account.Kind == owner.AccountKind() &&
			account.ScopeKey == owner.ScopeKey() {
			authoritative.modelCatalogRefreshRequired = true
		}
	}
}

func projectModelServingVariant(
	merged corecatalog.MergedVariant,
	snapshotsByOwner map[string]corecatalog.Snapshot,
	eligibleAccounts map[string]accounts.Account,
) (ModelServingVariant, error) {
	if merged.Validate() != nil {
		return ModelServingVariant{}, ErrCatalogUnavailable
	}
	final := merged.Variant()
	owners := merged.Owners()
	executions := make([]ModelServingExecution, 0, len(owners))
	for _, owner := range owners {
		key := modelAccountKey(owner.ProviderID(), owner.AccountID())
		snapshot, snapshotPresent := snapshotsByOwner[key]
		account, accountPresent := eligibleAccounts[key]
		if !snapshotPresent || !snapshot.Owner().Equal(owner) || !accountPresent ||
			account.ProviderID != owner.ProviderID() || account.Kind != owner.AccountKind() ||
			account.ScopeKey != owner.ScopeKey() {
			return ModelServingVariant{}, ErrCatalogUnavailable
		}
		var raw models.ServingVariant
		found := false
		for _, candidate := range snapshot.Variants().Values() {
			if candidate.ProviderModelID() != final.ProviderModelID() {
				continue
			}
			if found {
				return ModelServingVariant{}, ErrCatalogUnavailable
			}
			raw = candidate
			found = true
		}
		if !found {
			return ModelServingVariant{}, ErrCatalogUnavailable
		}
		executionVariant, err := models.NewServingVariant(models.ServingVariantInput{
			HostModelID:              final.HostModelID(),
			ProviderModelID:          final.ProviderModelID(),
			UpstreamExecutionModelID: raw.UpstreamExecutionModelID(),
			FamilyID:                 final.FamilyID(),
			DisplayName:              final.DisplayName(),
			Capabilities:             raw.Capabilities(),
			ContextTokenLimit:        final.ContextTokenLimit(),
			OutputTokenLimit:         final.OutputTokenLimit(),
			Freshness:                final.Freshness(),
		})
		if err != nil {
			return ModelServingVariant{}, ErrCatalogUnavailable
		}
		executions = append(executions, ModelServingExecution{
			account: account,
			variant: executionVariant,
		})
	}
	if len(executions) == 0 {
		return ModelServingVariant{}, ErrCatalogUnavailable
	}
	return ModelServingVariant{merged: merged, executions: executions}, nil
}

func globalHostModelCollision(group []ModelServingVariant) bool {
	if len(group) < 2 {
		return false
	}
	first := group[0]
	firstProviderID := first.merged.Owners()[0].ProviderID()
	firstProviderModelID := first.Variant().ProviderModelID()
	for _, candidate := range group[1:] {
		if candidate.merged.Owners()[0].ProviderID() != firstProviderID ||
			candidate.Variant().ProviderModelID() != firstProviderModelID {
			return true
		}
	}
	return false
}
