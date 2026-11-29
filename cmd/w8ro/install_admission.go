package main

import (
	"context"
	"errors"
	"os"

	"github.com/abenzerps/w8ro/internal/gateway"
	"github.com/abenzerps/w8ro/internal/providers"
	w8runtime "github.com/abenzerps/w8ro/internal/runtime"
)

const (
	codeProfileUnavailable = "profile_unavailable"
	codeUnsupportedState   = "unsupported_state"
	codeInterrupted        = "interrupted"
	codeRuntimeUncertain   = "runtime_uncertain"
)

// These seams only replace read-only admission inputs in tests.
type runtimePreparationSeams struct {
	resolveProfiles    func() (*providers.BoundProfiles, bool)
	credentialProvider gateway.GatewayCredentialProvider
}

type runtimePreparation struct{ seams runtimePreparationSeams }

func productionRuntimePreparation() runtimePreparation { return runtimePreparation{} }

// admit validates profiles, startup and composition without starting a runtime.
func (prep runtimePreparation) admit(ctx context.Context) (string, bool) {
	profiles, present := prep.profiles()
	if !present || profiles == nil || profiles.Validate() != nil {
		if profiles != nil {
			profiles.Dispose()
		}
		return codeProfileUnavailable, false
	}
	defer profiles.Dispose()

	home, err := os.UserHomeDir()
	if err != nil {
		return codeRuntimeUnavailable, false
	}

	classify, err := productionStartupValidation(home)
	if err != nil {
		return operationFailure(ctx, err), false
	}
	if err := classify(ctx); err != nil {
		if ctxErr := ctx.Err(); ctxErr == nil && errors.Is(err, errUnsupportedState) {
			return codeUnsupportedState, false
		}
		return operationFailure(ctx, err), false
	}

	registry := composeProviderRegistry()
	if registry == nil {
		return codeRuntimeUnavailable, false
	}
	stateRepository, err := composeStateRepository(home, registry)
	if err != nil {
		return operationFailure(ctx, err), false
	}
	catalogRepository, quotaRepository, err := composeGatewayRepositories(home, stateRepository)
	if err != nil {
		return operationFailure(ctx, err), false
	}
	credentialProvider := prep.seams.credentialProvider
	if credentialProvider == nil {
		platformIDs, err := registeredGatewayPlatformIDs()
		if err != nil {
			return operationFailure(ctx, err), false
		}
		credentialProvider = &gatewayStateCatalogAdapter{
			state:       stateRepository,
			platformIDs: platformIDs,
		}
	}
	if err := validateGatewayComposition(
		ctx,
		stateRepository,
		catalogRepository,
		quotaRepository,
		credentialProvider,
	); err != nil {
		return operationFailure(ctx, err), false
	}

	return "", true
}

func (prep runtimePreparation) profiles() (*providers.BoundProfiles, bool) {
	if prep.seams.resolveProfiles == nil {
		return resolveBoundProfiles()
	}
	return prep.seams.resolveProfiles()
}

// runtimeFailureCode maps a step failure to the admission error surface. A
// deadline keeps its timeout class and a signal cancellation keeps its
// interrupted class; typed runtime codes pass through unchanged and every
// other failure is a composition-level unavailability.
func runtimeFailureCode(err error) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return codeRuntimeUncertain
	}
	if errors.Is(err, context.Canceled) {
		return codeInterrupted
	}
	var runtimeErr *w8runtime.Error
	if errors.As(err, &runtimeErr) && validRuntimeCode(runtimeErr.Code()) {
		return string(runtimeErr.Code())
	}
	return codeRuntimeUnavailable
}

// operationFailure resolves a step failure at the admission boundary: when the
// operation context is done, its timeout or interruption class wins even if a
// reused validator collapsed the context error into a generic composition
// failure. Internal step timeouts that do not finish the operation context
// keep their own typed class.
func operationFailure(ctx context.Context, err error) string {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return runtimeFailureCode(ctxErr)
	}
	return runtimeFailureCode(err)
}
