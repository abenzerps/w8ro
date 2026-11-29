package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"

	"github.com/abenzerps/w8ro/internal/app"
)

type platformAction string

const (
	platformActionInspect platformAction = "inspect"
	platformActionSetup   platformAction = "setup"
	platformActionStatus  platformAction = "status"
	platformActionRepair  platformAction = "repair"
	platformActionRemove  platformAction = "remove"
)

type platformCommandService interface {
	Inspect(context.Context) (app.PlatformInspection, error)
	Status(context.Context) (app.PlatformInspection, app.PlatformModelSyncStatus, error)
	Reconcile(context.Context, app.PlatformDesiredState) (app.PlatformApplyResult, error)
}

// platformDescriptorProvider is an optional capability of a composed platform
// service: it exposes the registry descriptor metadata for user surfaces.
type platformDescriptorProvider interface {
	Descriptor() app.PlatformDescriptor
}

type multiPlatformComposer interface {
	HasPlatform(platformID string) bool
	ComposeForPlatform(ctx context.Context, platformID string) (platformCommandService, error)
}

type platformComposer interface {
	PlatformID() string
	Compose(context.Context) (platformCommandService, error)
}

func runPlatformCommand(
	args []string,
	stdout io.Writer,
	stderr io.Writer,
	composer any,
) int {
	if code, handled := commandHelp("platform", args, stdout, stderr); handled {
		return code
	}
	if stdout == nil || stderr == nil || composer == nil {
		return 1
	}
	action, targetPlatformID, jsonOutput, parsedArgs, exitCode, ok := parsePlatformCommandInvocation(args, stderr, composer)
	if !ok {
		return exitCode
	}
	ctx := context.Background()
	service, err := composePlatformCommandService(ctx, composer, targetPlatformID)
	if err != nil || service == nil {
		return writePlatformError(stderr, targetPlatformID, "", action, err)
	}
	displayName := platformServiceDisplayName(service, targetPlatformID)
	switch action {
	case platformActionInspect, platformActionStatus:
		return executePlatformInspection(
			ctx,
			service,
			targetPlatformID,
			displayName,
			action,
			jsonOutput,
			stdout,
			stderr,
		)
	case platformActionSetup, platformActionRepair:
		return executePlatformReconcile(
			ctx,
			service,
			targetPlatformID,
			displayName,
			action,
			app.PlatformDesiredConnected,
			stdout,
			stderr,
		)
	case platformActionRemove:
		return executePlatformReconcile(
			ctx,
			service,
			targetPlatformID,
			displayName,
			action,
			app.PlatformDesiredDisconnected,
			stdout,
			stderr,
		)
	default:
		return writeCommandUsage(stderr, "platform", parsedArgs)
	}
}

func parsePlatformCommandInvocation(
	args []string,
	stderr io.Writer,
	composer any,
) (platformAction, string, bool, []string, int, bool) {
	usageArgs := args
	jsonOutput := len(args) == 3 && args[0] == "status" && args[2] == "--json"
	if jsonOutput {
		args = args[:2]
	}
	if multi, multiOK := composer.(multiPlatformComposer); multiOK {
		if len(args) != 2 || !multi.HasPlatform(args[1]) {
			return "", "", false, nil, writeCommandUsage(stderr, "platform", usageArgs), false
		}
		action, parsed := parsePlatformAction(args[0])
		if !parsed {
			return "", "", false, nil, writeCommandUsage(stderr, "platform", args), false
		}
		return action, args[1], jsonOutput, args, 0, true
	}
	single, singleOK := composer.(platformComposer)
	if !singleOK {
		return "", "", false, nil, 1, false
	}
	action, parsed := parsePlatformInvocation(args, single.PlatformID())
	if !parsed {
		return "", "", false, nil, writeCommandUsage(stderr, "platform", args), false
	}
	return action, single.PlatformID(), jsonOutput, args, 0, true
}

func composePlatformCommandService(
	ctx context.Context,
	composer any,
	targetPlatformID string,
) (platformCommandService, error) {
	if multi, ok := composer.(multiPlatformComposer); ok {
		return multi.ComposeForPlatform(ctx, targetPlatformID)
	}
	if single, ok := composer.(platformComposer); ok {
		return single.Compose(ctx)
	}
	return nil, nil
}

func executePlatformInspection(
	ctx context.Context,
	service platformCommandService,
	targetPlatformID string,
	displayName string,
	action platformAction,
	jsonOutput bool,
	stdout io.Writer,
	stderr io.Writer,
) int {
	var (
		result   app.PlatformInspection
		lastSync app.PlatformModelSyncStatus
		err      error
	)
	if action == platformActionStatus {
		result, lastSync, err = service.Status(ctx)
	} else {
		result, err = service.Inspect(ctx)
	}
	if err != nil {
		return writePlatformError(stderr, targetPlatformID, displayName, action, err)
	}
	presence, visibility, fallback, ok := inspectProjection(result)
	if !ok {
		return writePlatformError(stderr, targetPlatformID, displayName, action, nil)
	}
	view := result.View()
	syncAllowlist := platformServiceSyncCodeAllowlist(service, targetPlatformID)
	if lastSync.ValidateForPlatform(targetPlatformID, syncAllowlist) != nil {
		lastSync = unavailablePlatformModelSyncStatus()
	}
	nextCommand := resolvePlatformNextCommand(action, view, targetPlatformID)
	if jsonOutput {
		return writePlatformStatusJSON(stdout, targetPlatformID, view, fallback, lastSync, nextCommand)
	}
	line := formatPlatformInspectionLine(
		targetPlatformID,
		action,
		presence,
		visibility,
		fallback,
		view,
		lastSync,
		nextCommand,
	)
	return writePlatformText(stdout, line, 0)
}

func resolvePlatformNextCommand(
	action platformAction,
	view app.PlatformInspectionView,
	targetPlatformID string,
) string {
	if view.ConnectionIssue == app.PlatformIssueConfigUnsafe {
		return ""
	}
	if view.ModelList != app.PlatformModelListActionRequired &&
		view.ConnectionIssue == "" &&
		(action != platformActionStatus || view.ModelList != app.PlatformModelListPending) {
		return ""
	}
	nextAction := "repair"
	if view.ConnectedActionReason != "" {
		nextAction = "status"
	}
	return "w8ro platform " + nextAction + " " + targetPlatformID
}

func formatPlatformInspectionLine(
	targetPlatformID string,
	action platformAction,
	presence app.PlatformPresence,
	visibility app.PlatformEndpointVisibility,
	fallback app.PlatformHostFallbackStatus,
	view app.PlatformInspectionView,
	lastSync app.PlatformModelSyncStatus,
	nextCommand string,
) string {
	line := "platform " + targetPlatformID + " " + string(action) + " " +
		string(presence) + " " + string(visibility) + " " + string(fallback)
	if view.ModelList != "" {
		line += " models=" + string(view.ModelList)
	}
	nextAttr := ""
	if nextCommand != "" {
		nextAttr = " next=\"" + nextCommand + "\""
	}
	if view.ModelList == app.PlatformModelListActionRequired {
		line += " reason=" + string(view.ModelListReason) + nextAttr
	}
	if view.ConnectionIssue != "" {
		line += " issue=" + string(view.ConnectionIssue)
		if view.ModelList != app.PlatformModelListActionRequired {
			line += nextAttr
		}
	}
	if view.ConnectedActionReason != "" {
		line += " connected_action_reason=" + string(view.ConnectedActionReason)
	}
	if view.DisconnectedActionReason != "" {
		line += " disconnected_action_reason=" + string(view.DisconnectedActionReason)
	}
	if action == platformActionStatus && view.ModelList != "" {
		line = appendPlatformLastSyncFields(line, lastSync)
		if view.ModelList == app.PlatformModelListPending && view.ConnectionIssue == "" {
			line += nextAttr
		}
	}
	return line + "\n"
}

func appendPlatformLastSyncFields(line string, lastSync app.PlatformModelSyncStatus) string {
	line += " last_sync=" + lastSync.Result
	if lastSync.Models != "" {
		line += " last_sync_models=" + string(lastSync.Models)
	}
	if lastSync.Code != "" {
		line += " last_sync_code=" + string(lastSync.Code)
	}
	if lastSync.CompletedAt != "" {
		line += " last_sync_at=" + lastSync.CompletedAt
	}
	return line
}

func writePlatformStatusJSON(out io.Writer, id string, view app.PlatformInspectionView, fallback app.PlatformHostFallbackStatus, lastSync app.PlatformModelSyncStatus, next string) int {
	value := struct {
		SchemaVersion            int                            `json:"schema_version"`
		PlatformID               string                         `json:"platform_id"`
		Presence                 app.PlatformPresence           `json:"presence"`
		EndpointVisibility       app.PlatformEndpointVisibility `json:"endpoint_visibility"`
		HostFallback             app.PlatformHostFallbackStatus `json:"host_fallback"`
		Models                   app.PlatformModelListStatus    `json:"models,omitempty"`
		Reason                   app.PlatformErrorCode          `json:"reason,omitempty"`
		Issue                    app.PlatformConnectionIssue    `json:"issue,omitempty"`
		ConnectedActionReason    app.PlatformActionBlockReason  `json:"connected_action_reason,omitempty"`
		DisconnectedActionReason app.PlatformActionBlockReason  `json:"disconnected_action_reason,omitempty"`
		LastSync                 *app.PlatformModelSyncStatus   `json:"last_sync,omitempty"`
		NextCommand              string                         `json:"next_command,omitempty"`
	}{SchemaVersion: 1, PlatformID: id, Presence: view.Presence, EndpointVisibility: view.EndpointVisibility,
		HostFallback: fallback, Models: view.ModelList, Reason: view.ModelListReason,
		Issue: view.ConnectionIssue, ConnectedActionReason: view.ConnectedActionReason,
		DisconnectedActionReason: view.DisconnectedActionReason, NextCommand: next}
	if view.ModelList != "" {
		value.LastSync = &lastSync
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return 1
	}
	return writePlatformText(out, string(raw)+"\n", 0)
}

func executePlatformReconcile(
	ctx context.Context,
	service platformCommandService,
	platformID string,
	displayName string,
	action platformAction,
	desired app.PlatformDesiredState,
	stdout io.Writer,
	stderr io.Writer,
) int {
	result, err := service.Reconcile(ctx, desired)
	if err != nil {
		if code := platformFollowUpErrorCode(result, err); code != "" && !validPlatformCode(code) {
			return writePlatformText(stderr, "w8ro: "+string(code)+"\n", 1)
		}
		return writePlatformError(stderr, platformID, displayName, action, err)
	}
	if result.Validate() != nil {
		return writePlatformError(stderr, platformID, displayName, action, nil)
	}
	// The result must match the requested action: connected actions only
	// accept a visible connected result, remove only an absent result.
	wantVisible := action == platformActionSetup || action == platformActionRepair
	if wantVisible && result.EndpointVisibility != app.PlatformEndpointVisible {
		return writePlatformError(stderr, platformID, displayName, action, nil)
	}
	if !wantVisible && result.EndpointVisibility != app.PlatformEndpointAbsent {
		return writePlatformError(stderr, platformID, displayName, action, nil)
	}
	line := "platform " + platformID + " " + string(action) + " " +
		string(result.Status) + " " + string(result.EndpointVisibility) + " " +
		string(result.CredentialAction) + "\n"
	return writePlatformText(stdout, line, 0)
}

func parsePlatformAction(actionArg string) (platformAction, bool) {
	action := platformAction(actionArg)
	switch action {
	case platformActionInspect,
		platformActionSetup,
		platformActionStatus,
		platformActionRepair,
		platformActionRemove:
		return action, true
	default:
		return "", false
	}
}

func parsePlatformInvocation(args []string, platformID string) (platformAction, bool) {
	if len(args) != 2 || platformID == "" || args[1] != platformID {
		return "", false
	}
	return parsePlatformAction(args[0])
}

func inspectProjection(
	result app.PlatformInspection,
) (app.PlatformPresence, app.PlatformEndpointVisibility, app.PlatformHostFallbackStatus, bool) {
	if result == nil {
		return "", "", "", false
	}
	view := result.View()
	if view.Validate() != nil {
		return "", "", "", false
	}
	fallback := app.PlatformHostFallbackUnknown
	if view.HostFallback != nil {
		fallback = *view.HostFallback
	}
	return view.Presence,
		view.EndpointVisibility,
		fallback,
		true
}

func writePlatformError(
	writer io.Writer,
	platformID string,
	displayName string,
	action platformAction,
	err error,
) int {
	if action == platformActionSetup || action == platformActionRepair {
		if text, ok := currentUnsafePermissionText(err); ok {
			return writePlatformText(writer, text+"\n", 1)
		}
	}
	code := defaultPlatformErrorCode(platformID, action)
	class := platformErrorClassUnknown
	var platformError *app.PlatformError
	if errors.As(err, &platformError) && validPlatformCode(platformError.Code()) {
		code = string(platformError.Code())
		class = classifyPlatformErrorCode(code)
	}
	message := "w8ro: " + code + "\n"
	var reason app.PlatformActionBlockReason
	if class == platformErrorClassPlanInvalid &&
		(action == platformActionSetup || action == platformActionRepair) &&
		errors.As(err, &reason) && reason.Validate() == nil && reason == app.PlatformActionModelsUnavailable {
		message += "No usable model list is available.\n" +
			"Run 'w8ro' in an interactive terminal to check accounts and refresh models, then retry.\n" +
			"For CLI usage, see 'w8ro account --help' and 'w8ro models --help'.\n"
	}
	if strings.HasSuffix(code, "_cli_unavailable") {
		message += "Check that the platform command is available in this terminal, then retry the requested action.\n"
	}
	if guidance := platformHomeGuidance(class, displayName); guidance != "" {
		message += guidance
	}
	return writePlatformText(writer, message, 1)
}

// platformServiceDisplayName reads the registry descriptor display name for
// the composed platform; the guidance surfaces own no platform literal.
func platformServiceDisplayName(
	service platformCommandService,
	platformID string,
) string {
	provider, ok := service.(platformDescriptorProvider)
	if !ok {
		return ""
	}
	descriptor := provider.Descriptor()
	if descriptor.Validate() != nil || descriptor.ID != platformID {
		return ""
	}
	return descriptor.DisplayName
}

func platformServiceSyncCodeAllowlist(
	service platformCommandService,
	platformID string,
) app.PlatformSyncCodeAllowlist {
	provider, ok := service.(platformDescriptorProvider)
	if !ok {
		return app.PlatformSyncCodeAllowlist{}
	}
	descriptor := provider.Descriptor()
	if descriptor.ID != platformID || !descriptor.Supports(app.PlatformCapabilityStaticModelList) {
		return app.PlatformSyncCodeAllowlist{}
	}
	allowlist, err := descriptor.SyncCodeAllowlist()
	if err != nil {
		return app.PlatformSyncCodeAllowlist{}
	}
	return allowlist
}

// platformHomeGuidance returns guidance for target-home and parent-directory
// safety codes. It is empty for every other class.
func platformHomeGuidance(class platformErrorClass, displayName string) string {
	if displayName == "" {
		return ""
	}
	switch class {
	case platformErrorClassDirectoryUnsafe:
		return "The " + displayName + " configuration path must have parent directories owned by the current user or root; other-write requires the sticky bit. w8ro does not change directory permissions.\n"
	case platformErrorClassHomeMissing:
		return "Initialize " + displayName +
			" with its supported setup flow, then retry.\n"
	case platformErrorClassHomeUnsafe:
		return "The " + displayName + " configuration directory must be a real " +
			"directory owned by the current user with mode 0700; w8ro does not " +
			"create, modify permissions on, or delete it.\n"
	default:
		return ""
	}
}

func defaultPlatformErrorCode(platformID string, action platformAction) string {
	if platformID == "" {
		platformID = "platform"
	}
	if action == platformActionInspect || action == platformActionStatus {
		return platformID + "_inspect_unavailable"
	}
	return platformID + "_apply_unavailable"
}

type platformErrorClass uint8

const (
	platformErrorClassUnknown platformErrorClass = iota
	platformErrorClassInspectInvalid
	platformErrorClassInspectTooLarge
	platformErrorClassInspectUnavailable
	platformErrorClassInspectUnsupported
	platformErrorClassPlanInvalid
	platformErrorClassApplyInvalid
	platformErrorClassApplyStale
	platformErrorClassApplyUnavailable
	platformErrorClassApplyUnsupported
	platformErrorClassApplyVerificationFailed
	platformErrorClassApplyUncertain
	platformErrorClassApplyPartialMutation
	platformErrorClassValidationUnavailable
	platformErrorClassHomeMissing
	platformErrorClassHomeUnsafe
	platformErrorClassDirectoryUnsafe
)

func classifyPlatformError(err error) (platformErrorClass, *app.PlatformError, bool) {
	var platformError *app.PlatformError
	if !errors.As(err, &platformError) || platformError == nil {
		return platformErrorClassUnknown, nil, false
	}
	class := classifyPlatformErrorCode(string(platformError.Code()))
	return class, platformError, class != platformErrorClassUnknown
}

func classifyPlatformErrorCode(code string) platformErrorClass {
	if app.PlatformErrorCode(code).Validate() != nil {
		return platformErrorClassUnknown
	}
	switch {
	case strings.HasSuffix(code, "_inspect_invalid"):
		return platformErrorClassInspectInvalid
	case strings.HasSuffix(code, "_inspect_too_large"):
		return platformErrorClassInspectTooLarge
	case strings.HasSuffix(code, "_inspect_unavailable"):
		return platformErrorClassInspectUnavailable
	case strings.HasSuffix(code, "_inspect_unsupported"):
		return platformErrorClassInspectUnsupported
	case strings.HasSuffix(code, "_plan_invalid"):
		return platformErrorClassPlanInvalid
	case strings.HasSuffix(code, "_apply_invalid"):
		return platformErrorClassApplyInvalid
	case strings.HasSuffix(code, "_apply_stale"):
		return platformErrorClassApplyStale
	case strings.HasSuffix(code, "_apply_unavailable"):
		return platformErrorClassApplyUnavailable
	case strings.HasSuffix(code, "_apply_unsupported"):
		return platformErrorClassApplyUnsupported
	case strings.HasSuffix(code, "_apply_verification_failed"):
		return platformErrorClassApplyVerificationFailed
	case strings.HasSuffix(code, "_apply_uncertain"):
		return platformErrorClassApplyUncertain
	case strings.HasSuffix(code, "_apply_partial_mutation"):
		return platformErrorClassApplyPartialMutation
	case strings.HasSuffix(code, "_validation_unavailable"):
		return platformErrorClassValidationUnavailable
	case strings.HasSuffix(code, "_cli_unavailable"):
		return platformErrorClassValidationUnavailable
	case strings.HasSuffix(code, "_home_missing"):
		return platformErrorClassHomeMissing
	case strings.HasSuffix(code, "_directory_unsafe"):
		return platformErrorClassDirectoryUnsafe
	case strings.HasSuffix(code, "_home_unsafe"):
		return platformErrorClassHomeUnsafe
	default:
		return platformErrorClassUnknown
	}
}

func validPlatformCode(code app.PlatformErrorCode) bool {
	return classifyPlatformErrorCode(string(code)) != platformErrorClassUnknown
}

// A valid connected result accompanying an error means the connection was
// applied and the subsequent model-list step returned the error.
func platformFollowUpErrorCode(result app.PlatformApplyResult, err error) app.PlatformErrorCode {
	var failure *app.PlatformError
	if result.EndpointVisibility == app.PlatformEndpointVisible && result.Validate() == nil &&
		errors.As(err, &failure) && failure != nil && failure.Code().Validate() == nil {
		return failure.Code()
	}
	return ""
}

func writePlatformText(writer io.Writer, value string, exitCode int) int {
	if writer == nil {
		return 1
	}
	written, err := io.WriteString(writer, value)
	if err != nil || written != len(value) {
		return 1
	}
	return exitCode
}
