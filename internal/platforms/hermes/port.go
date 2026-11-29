package hermes

import (
	"context"
	"errors"
	"reflect"

	"github.com/abenzerps/w8ro/internal/app"
)

type platformPort struct {
	adapter       *Adapter
	resolveModels func(context.Context) (ModelSnapshot, error)
}

func PlatformRegistration() app.PlatformRegistration {
	return PlatformRegistrationWithResolver("", nil)
}

func PlatformRegistrationWithResolver(home string, resolveModels func(context.Context) (ModelSnapshot, error)) app.PlatformRegistration {
	return app.PlatformRegistration{
		Descriptor: applicationDescriptor(),
		Factory: func() (app.PlatformPort, error) {
			var adapter *Adapter
			var err error
			if home == "" {
				adapter, err = New()
			} else {
				adapter, err = newAdapter(home)
			}
			if err != nil {
				return nil, translatePlatformError(err)
			}
			return &platformPort{adapter: adapter, resolveModels: resolveModels}, nil
		},
	}
}

func (port *platformPort) Descriptor() app.PlatformDescriptor {
	if port == nil || port.adapter == nil {
		return app.PlatformDescriptor{}
	}
	return applicationDescriptor()
}

func (port *platformPort) Inspect(
	ctx context.Context,
) (app.PlatformInspection, error) {
	if port == nil || port.adapter == nil {
		return nil, translatePlatformError(inspectError(CodeUnavailable))
	}
	result, err := port.adapter.Inspect(ctx)
	if err != nil {
		return nil, translatePlatformError(err)
	}
	return result, nil
}

func (port *platformPort) Plan(
	inspection app.PlatformInspection,
	desired app.PlatformDesiredState,
) (app.PlatformPlan, error) {
	if port == nil || port.adapter == nil || nilPortInterface(inspection) {
		return nil, translatePlatformError(inspectError(CodePlanInvalid))
	}
	concrete, ok := inspection.(InspectResult)
	if !ok {
		return nil, translatePlatformError(inspectError(CodePlanInvalid))
	}
	plan, err := port.adapter.Plan(concrete, DesiredState(desired))
	if err != nil {
		return nil, translatePlatformError(err)
	}
	return plan, nil
}

func (port *platformPort) Apply(
	ctx context.Context,
	plan app.PlatformPlan,
	coordinator app.PlatformCredentialCoordinator,
) (app.PlatformApplyResult, error) {
	if port == nil || port.adapter == nil || nilPortInterface(plan) ||
		nilPortInterface(coordinator) {
		return app.PlatformApplyResult{}, translatePlatformError(inspectError(CodeApplyInvalid))
	}
	concrete, ok := plan.(Plan)
	if !ok {
		return app.PlatformApplyResult{}, translatePlatformError(inspectError(CodeApplyInvalid))
	}
	result, err := port.adapter.Apply(ctx, concrete, platformCoordinatorBridge{
		coordinator: coordinator,
	})
	if err != nil {
		return app.PlatformApplyResult{}, translatePlatformError(err)
	}
	return applicationApplyResult(result), nil
}

func applicationDescriptor() app.PlatformDescriptor {
	descriptor := PlatformDescriptor()
	capabilities := make([]app.PlatformCapability, len(descriptor.Capabilities))
	for index, capability := range descriptor.Capabilities {
		capabilities[index] = app.PlatformCapability(capability)
	}
	return app.PlatformDescriptor{
		ID:                  descriptor.ID,
		DisplayName:         descriptor.DisplayName,
		CustomEndpointName:  descriptor.CustomEndpointName,
		Protocol:            descriptor.Protocol,
		Capabilities:        capabilities,
		ModelSyncErrorCodes: modelSyncErrorCodes(),
	}
}

func (result InspectResult) View() app.PlatformInspectionView {
	view := app.PlatformInspectionView{
		ConnectionIssue:          result.issue,
		ModelList:                result.modelList,
		ConnectedActionReason:    result.actionBlockReason(),
		DisconnectedActionReason: result.actionBlockReason(),
		PlatformID:               PlatformID,
		Presence:                 app.PlatformPresence(result.Presence()),
	}
	switch result.Presence() {
	case PresenceAbsent:
		view.EndpointVisibility = app.PlatformEndpointAbsent
		view.HostFallback = applicationHostFallback(app.PlatformHostFallbackUnknown)
	case PresencePresent:
		snapshot, present := result.Snapshot()
		if !present {
			return view
		}
		view.EndpointVisibility = app.PlatformEndpointVisibility(snapshot.EndpointVisibility)
		view.HostFallback = applicationHostFallback(
			app.PlatformHostFallbackStatus(snapshot.HostFallback),
		)
	}
	if result.issue != "" {
		view.EndpointVisibility = app.PlatformEndpointMisconfigured
	}
	return view
}

// actionBlockReason uses only facts captured by the existing source parse.
func (result InspectResult) actionBlockReason() app.PlatformActionBlockReason {
	if result.unsafeCode == "" && result.unsupportedConfig {
		return app.PlatformActionUnsupportedConfigFormat
	}
	return ""
}

func applicationHostFallback(
	status app.PlatformHostFallbackStatus,
) *app.PlatformHostFallbackStatus {
	return &status
}

func (plan Plan) View() app.PlatformPlanView {
	return app.PlatformPlanView{
		MakeConfigPrivate: plan.makeConfigPrivate(),
		PlatformID:        PlatformID,
		DesiredState:      app.PlatformDesiredState(plan.DesiredState),
		Disposition:       app.PlatformPlanDisposition(plan.Disposition),
		EndpointOperation: app.PlatformEndpointOperation(plan.Endpoint.Operation),
		OwnedEndpoint:     plan.Endpoint.Provider.ID,
		CredentialIntent:  app.PlatformCredentialIntent(plan.Endpoint.PlatformKey),
	}
}

func applicationApplyResult(result ApplyResult) app.PlatformApplyResult {
	return app.PlatformApplyResult{
		PlatformID:         PlatformID,
		Status:             app.PlatformApplyStatus(result.Status),
		EndpointVisibility: app.PlatformEndpointVisibility(result.EndpointVisibility),
		CredentialAction:   app.PlatformCredentialAction(result.PlatformKeyAction),
	}
}

type platformCoordinatorBridge struct {
	coordinator app.PlatformCredentialCoordinator
}

func (bridge platformCoordinatorBridge) WithGatewayKey(
	ctx context.Context,
	platformID string,
	validate func(*app.PlatformGatewayKey) error,
	generate func() (*app.PlatformGatewayKey, error),
	apply func(*app.PlatformGatewayKey, PlatformKeyAction) error,
) (PlatformKeyAction, error) {
	if nilPortInterface(bridge.coordinator) || validate == nil || generate == nil || apply == nil {
		return "", inspectError(CodeApplyInvalid)
	}
	action, err := bridge.coordinator.WithGatewayKey(
		ctx,
		platformID,
		validate,
		generate,
		func(key *app.PlatformGatewayKey, action app.PlatformCredentialAction) error {
			translated, ok := hermesCredentialAction(action)
			if !ok {
				return inspectError(CodeApplyInvalid)
			}
			return apply(key, translated)
		},
	)
	if err != nil {
		return "", err
	}
	translated, ok := hermesCredentialAction(action)
	if !ok {
		return "", inspectError(CodeApplyInvalid)
	}
	return translated, nil
}

func (bridge platformCoordinatorBridge) RemoveGatewayKeyAfter(
	ctx context.Context,
	platformID string,
	remove func() error,
) (PlatformKeyAction, error) {
	if nilPortInterface(bridge.coordinator) || remove == nil {
		return "", inspectError(CodeApplyInvalid)
	}
	action, err := bridge.coordinator.RemoveGatewayKeyAfter(ctx, platformID, remove)
	if err != nil {
		return "", err
	}
	translated, ok := hermesCredentialAction(action)
	if !ok {
		return "", inspectError(CodeApplyInvalid)
	}
	return translated, nil
}

func hermesCredentialAction(action app.PlatformCredentialAction) (PlatformKeyAction, bool) {
	switch action {
	case app.PlatformCredentialReused:
		return PlatformKeyReused, true
	case app.PlatformCredentialGenerated:
		return PlatformKeyGenerated, true
	case app.PlatformCredentialRemoved:
		return PlatformKeyRemoved, true
	case app.PlatformCredentialUnchanged:
		return PlatformKeyUnchanged, true
	default:
		return "", false
	}
}

func translatePlatformError(err error) error {
	if err == nil {
		return nil
	}
	var platformError *Error
	if !errors.As(err, &platformError) {
		return err
	}
	code, parseErr := app.ParsePlatformErrorCode(string(platformError.Code()))
	if parseErr != nil {
		return err
	}
	translated, constructionErr := app.NewPlatformError(code, err)
	if constructionErr != nil {
		return err
	}
	return translated
}

func nilPortInterface(value any) bool {
	if value == nil {
		return true
	}
	reflected := reflect.ValueOf(value)
	switch reflected.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map,
		reflect.Pointer, reflect.Slice:
		return reflected.IsNil()
	default:
		return false
	}
}

var _ app.PlatformInspection = InspectResult{}
var _ app.PlatformPlan = Plan{}
var _ app.PlatformPort = (*platformPort)(nil)
var _ PlatformKeyCoordinator = platformCoordinatorBridge{}
