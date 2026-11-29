package main

import (
	"context"
	"crypto/rand"
	"errors"
	"io"
	"net/http"
	"os"
	"sort"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	"github.com/abenzerps/w8ro/internal/lifecycle"
	"github.com/abenzerps/w8ro/internal/platforms"
	"github.com/abenzerps/w8ro/internal/providers"
	w8runtime "github.com/abenzerps/w8ro/internal/runtime"
)

var errSetupComposition = errors.New("setup_composition_unavailable")

type productionSetupComposer struct{}

func (productionSetupComposer) Compose(
	ctx context.Context,
	input io.Reader,
	presentation io.Writer,
) (setupCommandService, app.SetupInteraction, bool, setupCleanup, error) {
	if ctx == nil || ctx.Err() != nil || input == nil || presentation == nil {
		return nil, nil, false, nil, errSetupComposition
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, nil, false, nil, errSetupComposition
	}
	registry := composeProviderRegistry()
	if registry == nil {
		return nil, nil, false, nil, errSetupComposition
	}
	stateRepository, err := composeStateRepository(home, registry)
	if err != nil {
		return nil, nil, false, nil, errSetupComposition
	}
	modelResolver := composePlatformModelResolver(home, stateRepository, registry)
	platformRegistry, err := platforms.NewRegistryWithModelResolver(home, modelResolver)
	if err != nil {
		return nil, nil, false, nil, errSetupComposition
	}
	descriptors, err := setupPlatformDescriptors(platformRegistry)
	if err != nil {
		return nil, nil, false, nil, errSetupComposition
	}
	platformCoordinator := &statePlatformKeyCoordinator{
		repository: stateRepository,
	}
	platform, err := app.NewPlatformService(platformRegistry, platformCoordinator)
	if err != nil {
		return nil, nil, false, nil, errSetupComposition
	}
	service, err := (productionServiceComposer{}).Compose(ctx)
	if err != nil || service == nil {
		return nil, nil, false, nil, errSetupComposition
	}
	interactive := setupInputIsTerminal(input)
	var interaction app.SetupInteraction
	if interactive {
		interaction, err = newTerminalSetupInteraction(input, presentation)
		if err != nil {
			return nil, nil, false, nil, errSetupComposition
		}
	}
	runtime := &productionSetupRuntime{
		home:             home,
		state:            stateRepository,
		platform:         platform,
		descriptors:      descriptors,
		service:          service,
		hasBoundProfiles: buildHasBoundProfiles,
		accountAdder: &productionSetupAccountAdder{
			home:                  home,
			roundTripper:          http.DefaultTransport,
			entropy:               rand.Reader,
			clock:                 time.Now,
			clientPresentationLKG: true,
		},
	}
	return runtime, interaction, interactive, func() {}, nil
}

func setupPlatformDescriptors(
	registry *app.PlatformRegistry,
) ([]app.PlatformDescriptor, error) {
	if registry == nil {
		return nil, errSetupComposition
	}
	descriptors := registry.Descriptors()
	previousID := ""
	for _, descriptor := range descriptors {
		if descriptor.Validate() != nil ||
			previousID != "" && descriptor.ID <= previousID {
			return nil, errSetupComposition
		}
		previousID = descriptor.ID
	}
	if len(descriptors) == 0 {
		return nil, errSetupComposition
	}
	return descriptors, nil
}

type setupAccountAdder interface {
	Add(
		context.Context,
		accounts.ProviderID,
		accounts.AccountKind,
		app.SetupInteraction,
	) (app.AccountLifecycleOutcome, error)
}

type productionSetupRuntime struct {
	home             string
	state            app.StateRepository
	platform         *app.PlatformService
	descriptors      []app.PlatformDescriptor
	service          serviceCommandService
	accountAdder     setupAccountAdder
	hasBoundProfiles func() bool
}

func (runtime *productionSetupRuntime) AccountProfilesBound() bool {
	if runtime == nil {
		return false
	}
	if runtime.hasBoundProfiles != nil {
		return runtime.hasBoundProfiles()
	}
	return buildHasBoundProfiles()
}

func (runtime *productionSetupRuntime) ReadSetupState(
	ctx context.Context,
) ([]app.AccountReadinessFact, int, error) {
	var snapshot app.StateSnapshot
	defer func() {
		disposeGatewayStateSnapshot(&snapshot)
	}()
	if runtime == nil || runtime.state == nil || ctx == nil ||
		ctx.Err() != nil {
		return nil, 0, errSetupComposition
	}
	snapshot, err := runtime.state.Load(ctx)
	if err != nil || snapshot.Validate() != nil {
		return nil, 0, errSetupComposition
	}
	return app.ProjectAccountReadiness(snapshot), len(snapshot.GenericAPIKeys), nil
}

func (runtime *productionSetupRuntime) AddAccount(
	ctx context.Context,
	providerID accounts.ProviderID,
	kind accounts.AccountKind,
	interaction app.SetupInteraction,
) (app.AccountLifecycleOutcome, error) {
	if runtime == nil || runtime.accountAdder == nil {
		return app.AccountLifecycleOutcome{}, errSetupComposition
	}
	return runtime.accountAdder.Add(ctx, providerID, kind, interaction)
}

func (runtime *productionSetupRuntime) PlatformDescriptors() []app.PlatformDescriptor {
	if runtime == nil {
		return nil
	}
	descriptors := make([]app.PlatformDescriptor, len(runtime.descriptors))
	for index, descriptor := range runtime.descriptors {
		descriptors[index] = descriptor
		descriptors[index].Capabilities = append(
			[]app.PlatformCapability(nil),
			descriptor.Capabilities...,
		)
		descriptors[index].ModelSyncErrorCodes = append(
			[]app.PlatformErrorCode(nil),
			descriptor.ModelSyncErrorCodes...,
		)
	}
	return descriptors
}

func (runtime *productionSetupRuntime) InspectPlatform(
	ctx context.Context,
	platformID string,
) (app.PlatformInspection, error) {
	if runtime == nil || runtime.platform == nil || ctx == nil {
		return nil, errSetupComposition
	}
	return runtime.platform.Inspect(ctx, platformID)
}

func (runtime *productionSetupRuntime) PlanPlatform(
	platformID string,
	inspected app.PlatformInspection,
) (app.PlatformPlan, error) {
	if runtime == nil || runtime.platform == nil {
		return nil, errSetupComposition
	}
	return runtime.platform.Plan(platformID, inspected, app.PlatformDesiredConnected)
}

func (runtime *productionSetupRuntime) ApplyPlatform(
	ctx context.Context,
	platformID string,
	plan app.PlatformPlan,
) (app.PlatformApplyResult, error) {
	if runtime == nil || runtime.platform == nil || ctx == nil {
		return app.PlatformApplyResult{}, errSetupComposition
	}
	platform := composedPlatformService{service: runtime.platform, platformID: platformID}
	return platform.Apply(ctx, plan)
}

func (runtime *productionSetupRuntime) ServiceStatus(
	ctx context.Context,
) (w8runtime.LifecycleStatus, error) {
	if runtime == nil || runtime.service == nil || ctx == nil {
		return "", errSetupComposition
	}
	report, err := runtime.service.Status(ctx)
	if err != nil {
		return "", err
	}
	return report.Lifecycle, nil
}

func (runtime *productionSetupRuntime) InstallService(
	ctx context.Context,
) (w8runtime.Result, error) {
	if runtime == nil || runtime.service == nil || ctx == nil {
		return w8runtime.Result{}, errSetupComposition
	}
	return runtime.service.Install(ctx)
}

func (runtime *productionSetupRuntime) StartService(
	ctx context.Context,
) (w8runtime.Result, error) {
	if runtime == nil || runtime.service == nil || ctx == nil {
		return w8runtime.Result{}, errSetupComposition
	}
	return runtime.service.Start(ctx)
}

type productionSetupAccountAdder struct {
	home         string
	roundTripper http.RoundTripper
	entropy      io.Reader
	clock        func() time.Time

	clientPresentationLKG bool
}

func (adder *productionSetupAccountAdder) Add(
	ctx context.Context,
	providerID accounts.ProviderID,
	kind accounts.AccountKind,
	interaction app.SetupInteraction,
) (app.AccountLifecycleOutcome, error) {
	if adder == nil || adder.home == "" || adder.roundTripper == nil ||
		adder.entropy == nil || adder.clock == nil || ctx == nil ||
		ctx.Err() != nil || providerID.Validate() != nil ||
		kind.Validate() != nil || interaction == nil {
		return app.AccountLifecycleOutcome{}, errSetupComposition
	}
	targets, targetErr := resolveSetupAccountTargets()
	if targetErr != nil || !containsSetupAccountTarget(targets, providerID, kind) {
		return app.AccountLifecycleOutcome{}, errSetupComposition
	}
	request, err := app.NewAddAccountRequest(kind)
	if err != nil {
		return app.AccountLifecycleOutcome{}, errSetupComposition
	}
	profiles, present := resolveBoundProfiles()
	if !present || profiles == nil || profiles.Validate() != nil {
		profiles.Dispose()
		return app.AccountLifecycleOutcome{}, unboundCompositionError{sentinel: errSetupComposition}
	}
	defer profiles.Dispose()
	service, cleanup, err := composeOAuthAccountServiceWithClockAndClientPresentation(
		ctx,
		adder.home,
		profiles,
		adder.roundTripper,
		adder.entropy,
		interaction,
		adder.clock,
		adder.clientPresentationLKG,
	)
	if err != nil || service == nil || cleanup == nil {
		if cleanup != nil {
			cleanup()
		}
		return app.AccountLifecycleOutcome{}, errSetupComposition
	}
	defer cleanup()
	outcome, err := service.Add(ctx, providerID, request)
	if err != nil {
		return outcome, errSetupComposition
	}
	return outcome, nil
}

func setupInputIsTerminal(input io.Reader) bool {
	file, ok := input.(*os.File)
	if !ok || file == nil {
		return false
	}
	info, err := file.Stat()
	if err != nil || info.Mode()&os.ModeCharDevice == 0 {
		return false
	}
	nullInfo, err := os.Stat(os.DevNull)
	if err == nil && os.SameFile(info, nullInfo) {
		return false
	}
	return true
}

var _ setupCommandService = (*productionSetupRuntime)(nil)
var _ setupAccountAvailabilityChecker = (*productionSetupRuntime)(nil)
var _ setupAccountAdder = (*productionSetupAccountAdder)(nil)

type setupAccountTarget struct {
	ProviderID     accounts.ProviderID
	Kind           accounts.AccountKind
	DisplayName    string
	ConnectionInfo app.ConnectionInfo
}

// resolveSetupAccountTargets reads static add-capable targets for presentation
// and target selection. Runtime authorization stays in the assembled lifecycle.
func resolveSetupAccountTargets() ([]setupAccountTarget, error) {
	descriptors, err := providers.LifecycleDescriptors()
	if err != nil {
		return nil, errSetupComposition
	}
	return setupAccountTargets(descriptors)
}

func setupAccountTargets(descriptors []app.ProviderDescriptor) ([]setupAccountTarget, error) {
	var targets []setupAccountTarget
	seenProviders := make(map[accounts.ProviderID]struct{}, len(descriptors))
	for _, descriptor := range descriptors {
		if descriptor.Validate() != nil {
			return nil, errSetupComposition
		}
		if _, duplicate := seenProviders[descriptor.ProviderID]; duplicate {
			return nil, errSetupComposition
		}
		seenProviders[descriptor.ProviderID] = struct{}{}
		for _, candidate := range descriptor.AccountKinds {
			hasAdd := false
			for _, capability := range candidate.Capabilities {
				if capability == app.ProviderCapabilityAdd {
					hasAdd = true
					break
				}
			}
			if hasAdd {
				targets = append(targets, setupAccountTarget{
					ProviderID:     descriptor.ProviderID,
					Kind:           candidate.Kind,
					DisplayName:    descriptor.DisplayName,
					ConnectionInfo: candidate.ConnectionInfo,
				})
			}
		}
	}
	if len(targets) == 0 {
		return nil, errSetupComposition
	}
	sort.Slice(targets, func(left, right int) bool {
		if targets[left].ProviderID != targets[right].ProviderID {
			return targets[left].ProviderID.String() < targets[right].ProviderID.String()
		}
		return targets[left].Kind.String() < targets[right].Kind.String()
	})
	return targets, nil
}

func containsSetupAccountTarget(
	targets []setupAccountTarget,
	providerID accounts.ProviderID,
	kind accounts.AccountKind,
) bool {
	for _, target := range targets {
		if target.ProviderID == providerID && target.Kind == kind {
			return true
		}
	}
	return false
}

func (runtime *productionSetupRuntime) AcquireService(ctx context.Context) (func() error, error) {
	home := runtime.home
	if home == "" {
		home = os.Getenv("HOME")
	}
	lease, err := lifecycle.Acquire(ctx, home)
	if err != nil {
		return nil, err
	}
	return lease.Close, nil
}
