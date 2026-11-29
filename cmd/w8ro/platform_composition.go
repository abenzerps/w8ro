package main

import (
	"context"
	"errors"
	"math"
	"os"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/catalog"
	"github.com/abenzerps/w8ro/internal/config"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	"github.com/abenzerps/w8ro/internal/core/models"
	"github.com/abenzerps/w8ro/internal/localfs"
	"github.com/abenzerps/w8ro/internal/platforms"
	"github.com/abenzerps/w8ro/internal/state"
)

const platformCommitTimeout = 5 * time.Second

var errPlatformComposition = errors.New("platform_composition_unavailable")

func composePlatformDescriptors() []app.PlatformDescriptor {
	registry, err := platforms.NewRegistry("")
	if err != nil {
		return nil
	}
	return registry.Descriptors()
}

type productionPlatformModelResolver struct {
	models  *app.ModelServingProjectionUseCase
	catalog app.CatalogRepository
	now     func() time.Time
}

func (r *productionPlatformModelResolver) ResolveModelSnapshot(ctx context.Context) (platforms.ModelSnapshot, error) {
	if r == nil || r.models == nil {
		return platforms.ModelSnapshot{}, nil
	}

	// Read the freshness guard before projection: an uncertain failed refresh can
	// retain an old fresh marker. Its age must still forbid automatic writes.
	var guard app.CatalogSnapshot
	guardUnavailable := r.catalog == nil || r.now == nil
	if !guardUnavailable {
		var err error
		guard, err = r.catalog.Load(ctx)
		guardUnavailable = err != nil || guard.Validate() != nil || guard.Catalog == nil
	}
	projection, err := r.models.Execute(ctx)
	if err != nil {
		return platforms.ModelSnapshot{}, err
	}
	variants := projection.Variants()
	if len(variants) == 0 {
		return platforms.ModelSnapshot{Available: false}, nil
	}
	syncUnavailable := guardUnavailable || projection.ModelCatalogRefreshRequired()
	if !guardUnavailable {
		eligible := make(map[accounts.AccountID]accounts.Account)
		for _, entry := range projection.Accounts() {
			account := entry.Account()
			eligible[account.ID] = account
		}
		now := r.now()
		for _, snapshot := range guard.Catalog.Snapshots() {
			owner := snapshot.Owner()
			account, ok := eligible[owner.AccountID()]
			if ok && account.ProviderID == owner.ProviderID() && account.Kind == owner.AccountKind() && account.ScopeKey == owner.ScopeKey() && (account.CredentialGeneration != snapshot.CredentialGeneration() || app.IsSnapshotStaleForRefresh(snapshot, now)) {
				syncUnavailable = true
			}
		}
	}
	descriptors := make([]platforms.ModelDescriptor, 0, len(variants))
	for _, variant := range variants {
		v := variant.Variant()
		if v.Freshness() != models.FreshnessFresh {
			syncUnavailable = true
		}
		id := v.HostModelID().String()
		name, present := v.DisplayName().Value()
		if !present || name == "" {
			name = id
		}
		var contextLimit platforms.TokenLimit
		if limitVal, present := v.ContextTokenLimit().Value(); present {
			var err error
			contextLimit, err = platforms.NewTokenLimit(limitVal)
			if err != nil {
				return platforms.ModelSnapshot{}, err
			}
		}
		descriptors = append(descriptors, platforms.ModelDescriptor{
			ID:               id,
			Name:             name,
			ContextWindow:    contextLimit,
			OutputTokenLimit: v.OutputTokenLimit(),
			ImageInput:       variant.ImageInput(),
		})
	}
	return platforms.ModelSnapshot{
		ModelSyncUnavailable: syncUnavailable,
		Available:            true,
		Models:               descriptors,
	}, nil
}

func composePlatformModelResolver(
	home string,
	stateRepository *state.Repository,
	registry *app.ProviderRegistry,
) platforms.ModelResolver {
	if stateRepository == nil || registry == nil {
		return nil
	}
	paths, err := config.PathsForHome(home)
	if err != nil {
		return nil
	}
	lockName, err := localfs.NewEntryName(config.MutationLockFileName)
	if err != nil {
		return nil
	}
	catalogName, err := localfs.NewEntryName(config.CatalogFileName)
	if err != nil {
		return nil
	}
	catalogEntry, err := localfs.NewScopedEntry(paths.Root, catalogName, lockName)
	if err != nil {
		return nil
	}
	provenanceName, err := localfs.NewEntryName(config.CatalogProvenanceFileName)
	if err != nil {
		return nil
	}
	provenanceEntry, err := localfs.NewScopedEntry(paths.Root, provenanceName, lockName)
	if err != nil {
		return nil
	}
	catalogRepository := catalog.NewRepository(
		catalogEntry,
		provenanceEntry,
		app.NewStateRepositoryChecker(stateRepository),
	)
	models, err := app.NewModelServingProjectionUseCase(
		catalogRepository,
		stateRepository,
		registry,
	)
	if err != nil {
		return nil
	}
	return &productionPlatformModelResolver{models: models, catalog: catalogRepository, now: time.Now}
}

type productionPlatformComposer struct{}

func findPlatformDescriptor(registry *app.PlatformRegistry, platformID string) (app.PlatformDescriptor, bool) {
	if registry == nil {
		return app.PlatformDescriptor{}, false
	}
	for _, descriptor := range registry.Descriptors() {
		if descriptor.ID == platformID {
			return descriptor, true
		}
	}
	return app.PlatformDescriptor{}, false
}

func (productionPlatformComposer) HasPlatform(platformID string) bool {
	registry, err := platforms.NewRegistry("")
	if err != nil {
		return false
	}
	_, ok := findPlatformDescriptor(registry, platformID)
	return ok
}

func (productionPlatformComposer) ComposeForPlatform(
	ctx context.Context,
	targetPlatformID string,
) (platformCommandService, error) {
	if ctx == nil || ctx.Err() != nil {
		return nil, errPlatformComposition
	}
	registry := composeProviderRegistry()
	if registry == nil {
		return nil, errPlatformComposition
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, errPlatformComposition
	}
	repository, err := composeStateRepository(home, registry)
	if err != nil {
		return nil, errPlatformComposition
	}
	modelResolver := composePlatformModelResolver(home, repository, registry)
	platformRegistry, err := platforms.NewRegistryWithModelResolver(home, modelResolver)
	if err != nil {
		return nil, errPlatformComposition
	}
	descriptor, ok := findPlatformDescriptor(platformRegistry, targetPlatformID)
	if !ok {
		return nil, errPlatformComposition
	}
	platformID, err := app.ParsePlatformID(descriptor.ID)
	if err != nil {
		return nil, errPlatformComposition
	}
	coordinator := &statePlatformKeyCoordinator{
		repository: repository,
	}
	service, err := app.NewPlatformService(platformRegistry, coordinator)
	if err != nil {
		return nil, errPlatformComposition
	}
	var syncAllowlist app.PlatformSyncCodeAllowlist
	if descriptor.Supports(app.PlatformCapabilityStaticModelList) {
		syncAllowlist, err = descriptor.SyncCodeAllowlist()
		if err != nil {
			return nil, errPlatformComposition
		}
	}
	return &composedPlatformService{
		service:    service,
		platformID: platformID.String(),
		readModelSyncStatus: func(ctx context.Context, id string) app.PlatformModelSyncStatus {
			return readPlatformModelSyncStatus(ctx, repository, newPlatformModelSyncHTTPClient(nil, ""), id, syncAllowlist)
		},
	}, nil
}

type composedPlatformService struct {
	service             *app.PlatformService
	platformID          string
	readModelSyncStatus func(context.Context, string) app.PlatformModelSyncStatus
}

func (service *composedPlatformService) Status(ctx context.Context) (app.PlatformInspection, app.PlatformModelSyncStatus, error) {
	inspected, err := service.Inspect(ctx)
	status := unavailablePlatformModelSyncStatus()
	if err == nil && inspected != nil && inspected.View().ModelList != "" && service.readModelSyncStatus != nil {
		status = service.readModelSyncStatus(ctx, service.platformID)
	}
	return inspected, status, err
}

func (service *composedPlatformService) Descriptor() app.PlatformDescriptor {
	if service == nil || service.service == nil || service.platformID == "" {
		return app.PlatformDescriptor{}
	}
	descriptor, err := service.service.Descriptor(service.platformID)
	if err != nil {
		return app.PlatformDescriptor{}
	}
	return descriptor
}

func (service *composedPlatformService) Inspect(
	ctx context.Context,
) (app.PlatformInspection, error) {
	if service == nil || service.service == nil || service.platformID == "" || ctx == nil {
		return nil, errPlatformComposition
	}
	return service.service.Inspect(ctx, service.platformID)
}

func (service *composedPlatformService) Reconcile(
	ctx context.Context,
	desired app.PlatformDesiredState,
) (app.PlatformApplyResult, error) {
	if service == nil || service.service == nil || service.platformID == "" || ctx == nil {
		return app.PlatformApplyResult{}, errPlatformComposition
	}
	result, err := service.service.Reconcile(ctx, service.platformID, desired)
	if err != nil {
		return result, err
	}
	return service.synchronizeConnectedModels(ctx, desired, result)
}

func (service *composedPlatformService) synchronizeConnectedModels(
	ctx context.Context,
	desired app.PlatformDesiredState,
	result app.PlatformApplyResult,
) (app.PlatformApplyResult, error) {
	if desired != app.PlatformDesiredConnected || result.EndpointVisibility != app.PlatformEndpointVisible ||
		!service.Descriptor().Supports(app.PlatformCapabilityStaticModelList) {
		return result, nil
	}
	inspected, err := service.Inspect(ctx)
	if err != nil {
		return result, err
	}
	if inspected.View().ModelList != app.PlatformModelListPending {
		return result, nil
	}
	status, err := service.service.SynchronizeModelList(ctx, service.platformID)
	if err != nil {
		return result, err
	}
	if status == app.PlatformModelListCurrent {
		result.Status = app.PlatformApplyChanged
	}
	return result, nil
}

func (service *composedPlatformService) Plan(
	inspected app.PlatformInspection,
	desired app.PlatformDesiredState,
) (app.PlatformPlan, error) {
	if service == nil || service.service == nil || service.platformID == "" {
		return nil, errPlatformComposition
	}
	return service.service.Plan(service.platformID, inspected, desired)
}

func (service *composedPlatformService) Apply(
	ctx context.Context,
	plan app.PlatformPlan,
) (app.PlatformApplyResult, error) {
	if service == nil || service.service == nil || service.platformID == "" || ctx == nil {
		return app.PlatformApplyResult{}, errPlatformComposition
	}
	result, err := service.service.Apply(ctx, service.platformID, plan)
	if err != nil {
		return result, err
	}
	return service.synchronizeConnectedModels(ctx, plan.View().DesiredState, result)
}

type statePlatformKeyCoordinator struct {
	repository app.StateRepository
}

func (coordinator *statePlatformKeyCoordinator) WithGatewayKey(
	ctx context.Context,
	platformID string,
	validate func(*app.PlatformGatewayKey) error,
	generate func() (*app.PlatformGatewayKey, error),
	apply func(*app.PlatformGatewayKey, app.PlatformCredentialAction) error,
) (app.PlatformCredentialAction, error) {
	var snapshot app.StateSnapshot
	var result app.CommitResult
	var generated *app.PlatformGatewayKey
	defer func() {
		if generated != nil {
			generated.Dispose()
		}
	}()
	defer disposeGatewayStateSnapshot(&result.Snapshot)
	defer disposeGatewayStateSnapshot(&snapshot)
	targetPlatformID, validTarget := coordinator.targetPlatformID(ctx, platformID)
	if !validTarget || validate == nil ||
		generate == nil || apply == nil {
		return "", errPlatformComposition
	}
	var err error
	snapshot, err = coordinator.repository.Load(ctx)
	if err != nil || snapshot.Validate() != nil {
		return "", errPlatformComposition
	}
	index, existing, ok := findPlatformCredential(snapshot, targetPlatformID)
	if !ok {
		return "", errPlatformComposition
	}
	if existing != nil && validate(existing.GatewayKey) == nil {
		if err := apply(existing.GatewayKey, app.PlatformCredentialReused); err != nil {
			return "", err
		}
		return app.PlatformCredentialReused, nil
	}

	generated, err = generate()
	if err != nil || generated == nil || validate(generated) != nil {
		return "", errPlatformComposition
	}
	generation, precondition, err := nextPlatformGeneration(
		targetPlatformID,
		existing,
	)
	if err != nil {
		return "", errPlatformComposition
	}
	next := append([]app.PlatformCredential(nil), snapshot.PlatformCredentials...)
	replacement := app.PlatformCredential{
		PlatformID: targetPlatformID,
		GatewayKey: generated,
		Generation: generation,
	}
	if index < 0 {
		next = append(next, replacement)
	} else {
		next[index] = replacement
	}
	commitCtx, cancel := context.WithTimeout(ctx, platformCommitTimeout)
	defer cancel()
	result, err = coordinator.repository.Commit(commitCtx, app.CommitRequest{
		ExpectedRevision:                snapshot.Revision,
		Accounts:                        append([]app.StateAccount(nil), snapshot.Accounts...),
		PlatformCredentials:             next,
		PlatformGenerationPreconditions: []app.PlatformGenerationPrecondition{precondition},
	})
	if err != nil || !result.Changed {
		return "", errPlatformComposition
	}
	if err := apply(generated, app.PlatformCredentialGenerated); err != nil {
		return "", err
	}
	return app.PlatformCredentialGenerated, nil
}

func (coordinator *statePlatformKeyCoordinator) RemoveGatewayKeyAfter(
	ctx context.Context,
	platformID string,
	remove func() error,
) (app.PlatformCredentialAction, error) {
	var snapshot app.StateSnapshot
	var result app.CommitResult
	defer disposeGatewayStateSnapshot(&result.Snapshot)
	defer disposeGatewayStateSnapshot(&snapshot)
	targetPlatformID, validTarget := coordinator.targetPlatformID(ctx, platformID)
	if !validTarget || remove == nil {
		return "", errPlatformComposition
	}
	var err error
	snapshot, err = coordinator.repository.Load(ctx)
	if err != nil || snapshot.Validate() != nil {
		return "", errPlatformComposition
	}
	index, existing, ok := findPlatformCredential(snapshot, targetPlatformID)
	if !ok {
		return "", errPlatformComposition
	}
	if err := remove(); err != nil {
		return "", err
	}
	if existing == nil {
		return app.PlatformCredentialUnchanged, nil
	}
	expected := existing.Generation
	next := make([]app.PlatformCredential, 0, len(snapshot.PlatformCredentials)-1)
	next = append(next, snapshot.PlatformCredentials[:index]...)
	next = append(next, snapshot.PlatformCredentials[index+1:]...)
	commitCtx, cancel := context.WithTimeout(ctx, platformCommitTimeout)
	defer cancel()
	result, err = coordinator.repository.Commit(commitCtx, app.CommitRequest{
		ExpectedRevision:    snapshot.Revision,
		Accounts:            append([]app.StateAccount(nil), snapshot.Accounts...),
		PlatformCredentials: next,
		PlatformGenerationPreconditions: []app.PlatformGenerationPrecondition{{
			PlatformID:         targetPlatformID,
			ExpectedPresence:   true,
			ExpectedGeneration: &expected,
		}},
	})
	if err != nil || !result.Changed {
		return "", errPlatformComposition
	}
	return app.PlatformCredentialRemoved, nil
}

func (coordinator *statePlatformKeyCoordinator) targetPlatformID(
	ctx context.Context,
	platformID string,
) (app.PlatformID, bool) {
	if coordinator == nil || coordinator.repository == nil || ctx == nil ||
		ctx.Err() != nil {
		return app.PlatformID{}, false
	}
	target, err := app.ParsePlatformID(platformID)
	return target, err == nil
}

func findPlatformCredential(
	snapshot app.StateSnapshot,
	platformID app.PlatformID,
) (int, *app.PlatformCredential, bool) {
	index := -1
	for candidate := range snapshot.PlatformCredentials {
		if snapshot.PlatformCredentials[candidate].PlatformID != platformID {
			continue
		}
		if index >= 0 {
			return -1, nil, false
		}
		index = candidate
	}
	if index < 0 {
		return -1, nil, true
	}
	return index, &snapshot.PlatformCredentials[index], true
}

func nextPlatformGeneration(
	platformID app.PlatformID,
	existing *app.PlatformCredential,
) (accounts.Generation, app.PlatformGenerationPrecondition, error) {
	if existing == nil {
		generation, err := accounts.NewGeneration(1)
		return generation, app.PlatformGenerationPrecondition{
			PlatformID:       platformID,
			ExpectedPresence: false,
		}, err
	}
	if existing.Generation.Validate() != nil ||
		existing.Generation.Uint64() == math.MaxUint64 {
		return 0, app.PlatformGenerationPrecondition{}, errPlatformComposition
	}
	expected := existing.Generation
	generation, err := accounts.NewGeneration(expected.Uint64() + 1)
	return generation, app.PlatformGenerationPrecondition{
		PlatformID:         platformID,
		ExpectedPresence:   true,
		ExpectedGeneration: &expected,
	}, err
}

var _ app.PlatformCredentialCoordinator = (*statePlatformKeyCoordinator)(nil)
