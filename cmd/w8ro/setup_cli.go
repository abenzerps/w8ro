package main

import (
	"bytes"
	"context"
	"io"
	"os"
	"strconv"
	"strings"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	"github.com/abenzerps/w8ro/internal/fsperm"
	"github.com/abenzerps/w8ro/internal/lifecycle"
	w8runtime "github.com/abenzerps/w8ro/internal/runtime"
)

const (
	codeSetupActionRequired = "setup_action_required"
	codeSetupUnavailable    = "setup_unavailable"
)

type setupCommandService interface {
	ReadSetupState(context.Context) ([]app.AccountReadinessFact, int, error)
	AddAccount(
		context.Context,
		accounts.ProviderID,
		accounts.AccountKind,
		app.SetupInteraction,
	) (app.AccountLifecycleOutcome, error)
	PlatformDescriptors() []app.PlatformDescriptor
	InspectPlatform(context.Context, string) (app.PlatformInspection, error)
	PlanPlatform(string, app.PlatformInspection) (app.PlatformPlan, error)
	ApplyPlatform(context.Context, string, app.PlatformPlan) (app.PlatformApplyResult, error)
	AcquireService(context.Context) (func() error, error)
	ServiceStatus(context.Context) (w8runtime.LifecycleStatus, error)
	InstallService(context.Context) (w8runtime.Result, error)
	StartService(context.Context) (w8runtime.Result, error)
}

type setupAccountAvailabilityChecker interface {
	AccountProfilesBound() bool
}

type setupPlatformSelectionOption struct {
	ID          string
	DisplayName string
	Blocked     bool
}

type setupPlatformSelection struct {
	SelectedIDs []string
	Cancelled   bool
}

type setupPlatformSelector interface {
	SelectSetupPlatforms(
		context.Context,
		[]setupPlatformSelectionOption,
	) (setupPlatformSelection, error)
}

type setupPlatformCandidate struct {
	descriptor app.PlatformDescriptor
	inspection app.PlatformInspection
	state      string
	nextAction platformAction
	ready      bool
	blocked    bool
}

type setupCleanup func()

type setupComposer interface {
	Compose(
		context.Context,
		io.Reader,
		io.Writer,
	) (setupCommandService, app.SetupInteraction, bool, setupCleanup, error)
}

func runSetupCommand(
	args []string,
	stdin io.Reader,
	stdout io.Writer,
	stderr io.Writer,
	composer setupComposer,
) int {
	if code, handled := commandHelp("setup", args, stdout, stderr); handled {
		return code
	}

	if len(args) != 0 {
		return writeCommandUsage(stderr, "setup", args)
	}
	if stdin == nil || stdout == nil || stderr == nil || composer == nil {
		return 1
	}
	ctx := context.Background()
	service, interaction, interactive, cleanup, err := composer.Compose(
		ctx,
		stdin,
		stdout,
	)
	if err != nil || service == nil || (interactive && interaction == nil) {
		if cleanup != nil {
			cleanup()
		}
		return writeSetupError(stderr, codeSetupUnavailable, 1)
	}
	if cleanup != nil {
		defer cleanup()
	}
	return executeSetup(ctx, service, interaction, interactive, stdout, stderr)
}

func executeSetup(
	ctx context.Context,
	service setupCommandService,
	interaction app.SetupInteraction,
	interactive bool,
	stdout io.Writer,
	stderr io.Writer,
) int {
	accountFacts, genericAPIKeys, accountActionRequired, exitCode, ok := ensureSetupAccountReady(
		ctx,
		service,
		interaction,
		interactive,
		stdout,
		stderr,
	)
	if !ok {
		return exitCode
	}
	candidates, err := detectSetupPlatformCandidates(ctx, service)
	if err != nil {
		return writeSetupError(stderr, codeSetupUnavailable, 1)
	}
	if !interactive {
		return executeNonTTYSetupPlatforms(
			ctx,
			service,
			candidates,
			accountFacts,
			genericAPIKeys,
			accountActionRequired,
			interaction,
			stdout,
			stderr,
		)
	}
	return executeInteractiveSetupPlatforms(
		ctx,
		service,
		candidates,
		interaction,
		stdout,
		stderr,
	)
}

func ensureSetupAccountReady(
	ctx context.Context,
	service setupCommandService,
	interaction app.SetupInteraction,
	interactive bool,
	stdout io.Writer,
	stderr io.Writer,
) ([]app.AccountReadinessFact, int, bool, int, bool) {
	targets, targetErr := resolveSetupAccountTargets()
	if targetErr != nil {
		return nil, 0, false, writeSetupError(stderr, codeSetupUnavailable, 1), false
	}
	return ensureSetupAccountReadyWithTargets(
		ctx,
		service,
		interaction,
		interactive,
		targets,
		stdout,
		stderr,
	)
}

func ensureSetupAccountReadyWithTargets(
	ctx context.Context,
	service setupCommandService,
	interaction app.SetupInteraction,
	interactive bool,
	targets []setupAccountTarget,
	stdout io.Writer,
	stderr io.Writer,
) ([]app.AccountReadinessFact, int, bool, int, bool) {
	accountFacts, genericAPIKeys, err := service.ReadSetupState(ctx)
	if err != nil {
		return nil, 0, false, writeSetupError(stderr, codeSetupUnavailable, 1), false
	}
	accountReady := app.EvaluateSetupCompletion(app.SetupCompletionInput{
		Accounts: accountFacts,
	}).AccountReady
	if len(targets) == 0 {
		return nil, 0, false, writeSetupError(stderr, codeSetupUnavailable, 1), false
	}
	accountActionRequired := false
	if !accountReady {
		if !interactive {
			accountActionRequired = true
			if writeSetupText(stdout, formatSetupAccountNextLine(targets)) != 0 {
				return nil, 0, false, 1, false
			}
		} else {
			var exitCode int
			var readyOK bool
			accountFacts, genericAPIKeys, accountReady, exitCode, readyOK = runInteractiveAccountSetup(
				ctx,
				service,
				interaction,
				targets,
				stdout,
				stderr,
			)
			if !readyOK {
				return nil, 0, false, exitCode, false
			}
		}
	}
	if accountReady && writeSetupText(stdout, "setup account ready\n") != 0 {
		return nil, 0, false, 1, false
	}
	return accountFacts, genericAPIKeys, accountActionRequired, 0, true
}

func formatSetupAccountNextLine(targets []setupAccountTarget) string {
	if len(targets) == 1 {
		target := targets[0]
		return `setup account action_required next="w8ro account add ` +
			target.ProviderID.String() + ` --kind ` + target.Kind.String() + `"` + "\n"
	}
	return `setup account action_required next="w8ro account --help"` + "\n"
}

func runInteractiveAccountSetup(
	ctx context.Context,
	service setupCommandService,
	interaction app.SetupInteraction,
	targets []setupAccountTarget,
	stdout io.Writer,
	stderr io.Writer,
) ([]app.AccountReadinessFact, int, bool, int, bool) {
	if len(targets) == 0 {
		return nil, 0, false, writeSetupError(stderr, codeSetupUnavailable, 1), false
	}
	if checker, ok := service.(setupAccountAvailabilityChecker); ok && !checker.AccountProfilesBound() {
		return nil, 0, false, writeBuildProfilesUnboundError(stderr, codeSetupUnavailable, 1), false
	}
	if writeSetupText(stdout, "setup account action_required\n") != 0 {
		return nil, 0, false, writeSetupError(stderr, codeSetupUnavailable, 1), false
	}
	var selected setupAccountTarget
	var confirmPrompt string
	if len(targets) == 1 {
		selected = targets[0]
		subject := setupSingleTargetSubject(selected.DisplayName)
		if presentSetup(ctx, interaction, subject+" account setup is required.") != nil {
			return nil, 0, false, writeSetupError(stderr, codeSetupUnavailable, 1), false
		}
		confirmPrompt = "Continue with " + subject + " account setup? Type yes to continue."
	} else {
		if presentSetup(ctx, interaction, "Account setup is required.") != nil {
			return nil, 0, false, writeSetupError(stderr, codeSetupUnavailable, 1), false
		}
		chosen, ok, declined := selectInteractiveSetupAccountTarget(ctx, interaction, targets)
		if !ok {
			if declined {
				return nil, 0, false, writeSetupDeclined(stdout, stderr), false
			}
			return nil, 0, false, writeSetupError(stderr, codeSetupUnavailable, 1), false
		}
		selected = chosen
		confirmPrompt = "Continue with " + selected.DisplayName + " account setup? Type yes to continue."
	}
	if selected.ConnectionInfo.Validate() != nil {
		return nil, 0, false, writeSetupError(stderr, codeSetupUnavailable, 1), false
	}
	if !selected.ConnectionInfo.IsZero() &&
		presentSetup(ctx, interaction, selected.ConnectionInfo.Text()) != nil {
		return nil, 0, false, writeSetupError(stderr, codeSetupUnavailable, 1), false
	}
	if !confirmSetup(ctx, interaction, confirmPrompt) {
		return nil, 0, false, writeSetupDeclined(stdout, stderr), false
	}
	readiness, addErr := service.AddAccount(ctx, selected.ProviderID, selected.Kind, interaction)
	if writeAccountReadiness(stdout, readiness) != 0 {
		return nil, 0, false, 1, false
	}
	if addErr != nil {
		if isBuildProfilesUnbound(addErr) {
			return nil, 0, false, writeBuildProfilesUnboundError(stderr, codeSetupUnavailable, 1), false
		}
		return nil, 0, false, writeSetupError(stderr, codeSetupUnavailable, 1), false
	}
	accountFacts, genericAPIKeys, err := service.ReadSetupState(ctx)
	if err != nil {
		return nil, 0, false, writeSetupError(stderr, codeSetupUnavailable, 1), false
	}
	accountReady := app.EvaluateSetupCompletion(app.SetupCompletionInput{
		Accounts: accountFacts,
	}).AccountReady
	if !accountReady {
		return nil, 0, false, writeSetupError(stderr, codeSetupUnavailable, 1), false
	}
	return accountFacts, genericAPIKeys, accountReady, 0, true
}

func setupSingleTargetSubject(displayName string) string {
	if displayName == "Google" || strings.HasPrefix(displayName, "Google ") {
		return "Google"
	}
	return displayName
}

func selectInteractiveSetupAccountTarget(
	ctx context.Context,
	interaction app.SetupInteraction,
	targets []setupAccountTarget,
) (setupAccountTarget, bool, bool) {
	for index, target := range targets {
		option := strconv.Itoa(index+1) + ". " + target.DisplayName +
			" (" + target.ProviderID.String() + ", " + target.Kind.String() + ")"
		if presentSetup(ctx, interaction, option) != nil {
			return setupAccountTarget{}, false, false
		}
	}
	prompt := "Select account provider (1-" + strconv.Itoa(len(targets)) + "):"
	value, err := readSetupValue(ctx, interaction, prompt, 16)
	defer clear(value)
	if err != nil {
		return setupAccountTarget{}, false, true
	}
	choice, parseErr := strconv.Atoi(strings.TrimSpace(string(value)))
	if parseErr != nil || choice < 1 || choice > len(targets) {
		return setupAccountTarget{}, false, true
	}
	return targets[choice-1], true, false
}

func countReadySetupPlatforms(candidates []setupPlatformCandidate) int {
	connected := 0
	for _, candidate := range candidates {
		if candidate.ready && !candidate.blocked {
			connected++
		}
	}
	return connected
}

func executeNonTTYSetupPlatforms(
	ctx context.Context,
	service setupCommandService,
	candidates []setupPlatformCandidate,
	accountFacts []app.AccountReadinessFact,
	genericAPIKeys int,
	accountActionRequired bool,
	interaction app.SetupInteraction,
	stdout io.Writer,
	stderr io.Writer,
) int {
	if err := writeNonTTYSetupPlatforms(stdout, candidates); err != nil {
		return 1
	}
	connectedTools := countReadySetupPlatforms(candidates)
	preService := app.EvaluateSetupCompletion(app.SetupCompletionInput{
		Accounts:       accountFacts,
		ConnectedTools: connectedTools,
		GenericAPIKeys: genericAPIKeys,
	})
	if accountActionRequired || !preService.AccountReady || !preService.ClientReady {
		return writeSetupIncomplete(stdout, stderr, "")
	}
	platformLine := "setup platform skipped\n"
	if connectedTools > 0 {
		platformLine = "setup platform ready\n"
	}
	if writeSetupText(stdout, platformLine) != 0 {
		return 1
	}
	return executeSetupService(
		ctx,
		service,
		false,
		interaction,
		accountFacts,
		connectedTools,
		genericAPIKeys,
		stdout,
		stderr,
	)
}

func executeInteractiveSetupPlatforms(
	ctx context.Context,
	service setupCommandService,
	candidates []setupPlatformCandidate,
	interaction app.SetupInteraction,
	stdout io.Writer,
	stderr io.Writer,
) int {
	selector, ok := interaction.(setupPlatformSelector)
	if !ok || selector == nil {
		return writeSetupError(stderr, codeSetupUnavailable, 1)
	}
	selection, err := selector.SelectSetupPlatforms(
		ctx,
		setupPlatformSelectionOptions(candidates),
	)
	if err != nil || selection.Cancelled {
		return writeSetupDeclined(stdout, stderr)
	}
	selected, valid := selectedSetupPlatforms(selection.SelectedIDs, candidates)
	if !valid {
		return writeSetupError(stderr, codeSetupUnavailable, 1)
	}
	if len(selected) == 0 {
		if writeSetupText(stdout, "setup platform skipped\n") != 0 {
			return 1
		}
		return executeSetupService(
			ctx,
			service,
			true,
			interaction,
			nil,
			countReadySetupPlatforms(candidates),
			0,
			stdout,
			stderr,
		)
	}
	if code := applySelectedSetupPlatforms(
		ctx,
		service,
		candidates,
		selected,
		interaction,
		stdout,
		stderr,
	); code != 0 {
		return code
	}
	if writeSetupText(stdout, "setup platform ready\n") != 0 {
		return 1
	}
	return executeSetupService(
		ctx,
		service,
		true,
		interaction,
		nil,
		countReadySetupPlatforms(candidates),
		0,
		stdout,
		stderr,
	)
}

func applySelectedSetupPlatforms(
	ctx context.Context,
	service setupCommandService,
	candidates []setupPlatformCandidate,
	selected map[string]struct{},
	interaction app.SetupInteraction,
	stdout io.Writer,
	stderr io.Writer,
) int {
	blockedSelected := false
	for index := range candidates {
		candidate := candidates[index]
		if _, present := selected[candidate.descriptor.ID]; !present {
			continue
		}
		if candidate.blocked {
			blockedSelected = true
			if code := reportBlockedSetupPlatform(
				ctx,
				interaction,
				candidate.descriptor,
				stdout,
				stderr,
			); code != 0 {
				return code
			}
			continue
		}
		if code := executeSetupPlatformCandidate(
			ctx,
			service,
			interaction,
			candidate,
			stdout,
			stderr,
		); code != 0 {
			return code
		}
		candidates[index].ready = true
		candidates[index].blocked = false
	}
	if blockedSelected {
		return writeSetupDeclined(stdout, stderr)
	}
	return 0
}

func reportBlockedSetupPlatform(
	ctx context.Context,
	interaction app.SetupInteraction,
	descriptor app.PlatformDescriptor,
	stdout io.Writer,
	stderr io.Writer,
) int {
	if writeSetupText(
		stdout,
		"setup platform action_required id="+descriptor.ID+"\n",
	) != 0 || presentSetup(
		ctx,
		interaction,
		descriptor.DisplayName+" setup is unavailable; run 'w8ro platform status "+descriptor.ID+"'.",
	) != nil {
		return writeSetupError(stderr, codeSetupUnavailable, 1)
	}
	return 0
}

func executeSetupService(
	ctx context.Context,
	service setupCommandService,
	interactive bool,
	interaction app.SetupInteraction,
	accountFacts []app.AccountReadinessFact,
	connectedTools int,
	genericAPIKeys int,
	stdout io.Writer,
	stderr io.Writer,
) (exit int) {
	ctx, _ = fsperm.ForOperation(ctx, uint32(os.Geteuid())) //nolint:gosec // The supported OS effective UID is nonnegative and fits the native uint32 UID.
	release, err := service.AcquireService(ctx)
	if err != nil {
		if lifecycle.ErrorCode(err) == "busy" {
			return writeSetupError(stderr, "busy", 1)
		}
		return writeSetupServiceError(stderr, err)
	}
	defer func() {
		if err := release(); err != nil {
			exit = writeSetupServiceError(stderr, err)
		}
	}()
	status, err := service.ServiceStatus(ctx)
	if err != nil || !validRuntimeStatus(status) {
		return writeSetupServiceError(stderr, err)
	}
	if status != w8runtime.StatusInstalledLoadedRunning {
		if code := prepareSetupService(ctx, service, status, interactive, interaction, stdout, stderr); code != 0 {
			return code
		}
	}
	if writeSetupText(stdout, "setup service ready\n") != 0 {
		return 1
	}
	if interactive {
		accountFacts, genericAPIKeys, err = service.ReadSetupState(ctx)
		if err != nil {
			return writeSetupError(stderr, codeSetupUnavailable, 1)
		}
	}
	completion := app.EvaluateSetupCompletion(app.SetupCompletionInput{
		Accounts:       accountFacts,
		ServiceRunning: true,
		ConnectedTools: connectedTools,
		GenericAPIKeys: genericAPIKeys,
	})
	if !completion.Complete {
		return writeSetupIncomplete(stdout, stderr, "")
	}
	return writeSetupText(stdout, "setup complete\n")
}

func prepareSetupService(
	ctx context.Context,
	service setupCommandService,
	status w8runtime.LifecycleStatus,
	interactive bool,
	interaction app.SetupInteraction,
	stdout io.Writer,
	stderr io.Writer,
) int {
	if !interactive {
		guide := `setup service action_required next="w8ro service start"` + "\n"
		if status == w8runtime.StatusNotInstalled {
			guide = `setup service action_required next="w8ro service install && w8ro service start"` + "\n"
		}
		return writeSetupIncomplete(stdout, stderr, guide)
	}
	if writeSetupText(stdout, "setup service action_required\n") != 0 {
		return 1
	}
	if status == w8runtime.StatusNotInstalled {
		if presentSetup(
			ctx,
			interaction,
			"The background service is not installed.",
		) != nil {
			return writeSetupServiceError(stderr, nil)
		}
		if !confirmSetup(
			ctx,
			interaction,
			"Install and start the background service? Type yes to continue.",
		) {
			return writeSetupDeclined(stdout, stderr)
		}
		result, err := service.InstallService(ctx)
		if err != nil || !validRuntimeOutcome(result.Outcome) {
			return writeSetupServiceError(stderr, err)
		}
	} else {
		if presentSetup(
			ctx,
			interaction,
			"The background service is not running.",
		) != nil {
			return writeSetupServiceError(stderr, nil)
		}
		if !confirmSetup(
			ctx,
			interaction,
			"Start the background service? Type yes to continue.",
		) {
			return writeSetupDeclined(stdout, stderr)
		}
	}
	result, err := service.StartService(ctx)
	if err != nil || !validRuntimeOutcome(result.Outcome) {
		return writeSetupServiceError(stderr, err)
	}
	status, err = service.ServiceStatus(ctx)
	if err != nil || status != w8runtime.StatusInstalledLoadedRunning {
		return writeSetupServiceError(stderr, err)
	}
	return 0
}

// Detection indicates an inspectable registered platform, NOT that its binary is
// installed on this host; this boundary follows directly from Inspect facts.
func detectSetupPlatformCandidates(
	ctx context.Context,
	service setupCommandService,
) ([]setupPlatformCandidate, error) {
	if ctx == nil || service == nil {
		return nil, commandError(codeSetupUnavailable)
	}
	descriptors := service.PlatformDescriptors()
	if len(descriptors) == 0 {
		return nil, commandError(codeSetupUnavailable)
	}
	candidates := make([]setupPlatformCandidate, 0, len(descriptors))
	previousID := ""
	for _, descriptor := range descriptors {
		if descriptor.Validate() != nil ||
			previousID != "" && descriptor.ID <= previousID {
			return nil, commandError(codeSetupUnavailable)
		}
		previousID = descriptor.ID
		candidate := setupPlatformCandidate{
			descriptor: descriptor,
			state:      "blocked",
			nextAction: platformActionStatus,
			blocked:    true,
		}
		inspection, inspectErr := service.InspectPlatform(ctx, descriptor.ID)
		if inspectErr != nil {
			candidates = append(candidates, candidate)
			continue
		}
		ready, blocked, readinessErr := setupPlatformReadiness(inspection)
		if readinessErr != nil {
			candidates = append(candidates, candidate)
			continue
		}
		candidate.inspection = inspection
		candidate.ready = ready
		candidate.blocked = blocked
		switch {
		case blocked:
			candidate.state = "blocked"
			candidate.nextAction = platformActionStatus
		case ready:
			candidate.state = "ready"
			candidate.nextAction = platformActionStatus
		default:
			candidate.state = "action_required"
			candidate.nextAction = platformActionRepair
			if inspection.View().Presence == app.PlatformPresenceAbsent {
				candidate.nextAction = platformActionSetup
			}
		}
		candidates = append(candidates, candidate)
	}
	return candidates, nil
}

func writeNonTTYSetupPlatforms(
	stdout io.Writer,
	candidates []setupPlatformCandidate,
) error {
	for _, candidate := range candidates {
		line := "setup platform detected id=" + candidate.descriptor.ID +
			" state=" + candidate.state +
			` next="w8ro platform ` + string(candidate.nextAction) + " " +
			candidate.descriptor.ID + `"` + "\n"
		if writeSetupText(stdout, line) != 0 {
			return io.ErrShortWrite
		}
	}
	return nil
}

func setupPlatformSelectionOptions(
	candidates []setupPlatformCandidate,
) []setupPlatformSelectionOption {
	options := make([]setupPlatformSelectionOption, len(candidates))
	for index, candidate := range candidates {
		options[index] = setupPlatformSelectionOption{
			ID:          candidate.descriptor.ID,
			DisplayName: candidate.descriptor.DisplayName,
			Blocked:     candidate.blocked,
		}
	}
	return options
}

func selectedSetupPlatforms(
	selectedIDs []string,
	candidates []setupPlatformCandidate,
) (map[string]struct{}, bool) {
	known := make(map[string]struct{}, len(candidates))
	for _, candidate := range candidates {
		known[candidate.descriptor.ID] = struct{}{}
	}
	selected := make(map[string]struct{}, len(selectedIDs))
	for _, platformID := range selectedIDs {
		if _, present := known[platformID]; !present {
			return nil, false
		}
		if _, duplicate := selected[platformID]; duplicate {
			return nil, false
		}
		selected[platformID] = struct{}{}
	}
	return selected, true
}

func executeSetupPlatformCandidate(
	ctx context.Context,
	service setupCommandService,
	interaction app.SetupInteraction,
	candidate setupPlatformCandidate,
	stdout io.Writer,
	stderr io.Writer,
) int {
	platformID := candidate.descriptor.ID
	if candidate.ready {
		view := candidate.inspection.View()
		needsModelListRepair := view.ModelList == app.PlatformModelListPending ||
			view.ModelList == app.PlatformModelListActionRequired
		if !candidate.descriptor.Supports(app.PlatformCapabilityStaticModelList) ||
			!needsModelListRepair || view.ConnectedActionReason != "" {
			return writeSetupText(stdout, "setup platform ready id="+platformID+"\n")
		}
	}
	if writeSetupText(stdout, "setup platform action_required id="+platformID+"\n") != 0 ||
		presentSetup(
			ctx,
			interaction,
			candidate.descriptor.DisplayName+" setup is required.",
		) != nil {
		return writeSetupError(stderr, codeSetupUnavailable, 1)
	}
	plan, err := service.PlanPlatform(platformID, candidate.inspection)
	planView, ok := setupPlatformPlanView(
		plan,
		platformID,
		candidate.descriptor.CustomEndpointName,
	)
	if err != nil || !ok {
		return writeSetupError(stderr, codeSetupUnavailable, 1)
	}
	line := "setup platform plan id=" + platformID +
		" desired=connected endpoint=" + planView.OwnedEndpoint +
		" operation=ensure key=ensure_present"
	if writeSetupText(stdout, line+"\n") != 0 {
		return 1
	}
	if !confirmSetup(
		ctx,
		interaction,
		"Apply "+candidate.descriptor.DisplayName+" setup? Type yes to continue.",
	) {
		return writeSetupDeclined(stdout, stderr)
	}
	result, err := service.ApplyPlatform(ctx, platformID, plan)
	if err != nil {
		if code := platformFollowUpErrorCode(result, err); code != "" {
			return writeSetupError(stderr, string(code), 1)
		}
		return writeSetupPlatformApplyError(stderr, err)
	}
	if !validSetupApplyResult(result, platformID) {
		return writeSetupError(stderr, codeSetupUnavailable, 1)
	}
	reinspected, err := service.InspectPlatform(ctx, platformID)
	if err != nil {
		return writeSetupError(stderr, codeSetupUnavailable, 1)
	}
	_, visibility, _, ok := inspectProjection(reinspected)
	if !ok || visibility != app.PlatformEndpointVisible {
		return writeSetupError(stderr, codeSetupUnavailable, 1)
	}
	reinspectedView := reinspected.View()
	if reinspectedView.ConnectionIssue == app.PlatformIssueConfigUnsafe ||
		reinspectedView.ModelList == app.PlatformModelListActionRequired ||
		reinspectedView.ModelList == app.PlatformModelListBlocked {
		return writeSetupError(stderr, codeSetupUnavailable, 1)
	}
	return writeSetupText(stdout, "setup platform ready id="+platformID+"\n")
}

func validSetupApplyResult(result app.PlatformApplyResult, platformID string) bool {
	return result.Validate() == nil &&
		result.PlatformID == platformID &&
		result.EndpointVisibility == app.PlatformEndpointVisible
}

// setupPlatformReadiness reports whether the platform step of w8ro setup is
// ready. Any visible endpoint counts as ready, matching the Platforms screen.
func setupPlatformReadiness(
	result app.PlatformInspection,
) (ready bool, blocked bool, err error) {
	_, visibility, _, ok := inspectProjection(result)
	if !ok {
		return false, false, commandError(codeSetupUnavailable)
	}
	view := result.View()
	connectedBlocked := view.ConnectedActionReason != "" || view.ConnectionIssue == app.PlatformIssueConfigUnsafe
	ready = visibility == app.PlatformEndpointVisible
	return ready, !ready && connectedBlocked, nil
}

// writeSetupPlatformApplyError preserves the apply-partial-mutation failure,
// the validation-unavailable boundary and the narrow pre-apply home codes
// across all platforms. Other setup failures collapse to setup_unavailable.
func writeSetupPlatformApplyError(writer io.Writer, err error) int {
	class, platformError, ok := classifyPlatformError(err)
	if ok {
		switch class {
		case platformErrorClassApplyPartialMutation,
			platformErrorClassValidationUnavailable,
			platformErrorClassHomeMissing,
			platformErrorClassHomeUnsafe,
			platformErrorClassDirectoryUnsafe:
			return writeSetupError(writer, string(platformError.Code()), 1)
		}
	}
	return writeSetupError(writer, codeSetupUnavailable, 1)
}

func setupPlatformPlanView(
	plan app.PlatformPlan,
	platformID string,
	ownedEndpoint string,
) (app.PlatformPlanView, bool) {
	if plan == nil {
		return app.PlatformPlanView{}, false
	}
	view := plan.View()
	if view.Validate() != nil ||
		view.PlatformID != platformID ||
		view.DesiredState != app.PlatformDesiredConnected ||
		view.Disposition != app.PlatformPlanReconcileRequired ||
		view.EndpointOperation != app.PlatformEndpointEnsure ||
		view.OwnedEndpoint != ownedEndpoint ||
		view.CredentialIntent != app.PlatformCredentialEnsurePresent {
		return app.PlatformPlanView{}, false
	}
	return view, true
}

func presentSetup(
	ctx context.Context,
	interaction app.SetupInteraction,
	text string,
) error {
	if interaction == nil {
		return commandError(codeSetupUnavailable)
	}
	presentation, err := app.NewSetupPresentation(text)
	if err != nil {
		return commandError(codeSetupUnavailable)
	}
	return interaction.Present(ctx, presentation)
}

func confirmSetup(
	ctx context.Context,
	interaction app.SetupInteraction,
	prompt string,
) bool {
	value, err := readSetupValue(ctx, interaction, prompt, 3)
	defer clear(value)
	return err == nil && bytes.Equal(value, []byte("yes"))
}

func readSetupValue(
	ctx context.Context,
	interaction app.SetupInteraction,
	prompt string,
	maximum uint16,
) ([]byte, error) {
	if interaction == nil {
		return nil, commandError(codeSetupUnavailable)
	}
	presentation, err := app.NewSetupPresentation(prompt)
	if err != nil {
		return nil, commandError(codeSetupUnavailable)
	}
	request, err := app.NewSetupInputRequest(
		presentation,
		maximum,
		app.SetupInputNormal,
	)
	if err != nil {
		return nil, commandError(codeSetupUnavailable)
	}
	return interaction.ReadInput(ctx, request)
}

func writeSetupIncomplete(
	stdout io.Writer,
	stderr io.Writer,
	guide string,
) int {
	if writeSetupText(stdout, guide) != 0 ||
		writeSetupText(stdout, "setup incomplete\n") != 0 {
		return 1
	}
	return writeSetupError(stderr, codeSetupActionRequired, 1)
}

func writeSetupDeclined(stdout io.Writer, stderr io.Writer) int {
	if writeSetupText(stdout, "setup incomplete\n") != 0 {
		return 1
	}
	return writeSetupError(stderr, codeSetupUnavailable, 1)
}

func writeSetupError(writer io.Writer, code string, exitCode int) int {
	if writeSetupText(writer, "w8ro: "+code+"\n") != 0 {
		return 1
	}
	return exitCode
}

func writeSetupText(writer io.Writer, value string) int {
	if writer == nil {
		return 1
	}
	written, err := io.WriteString(writer, value)
	if err != nil || written != len(value) {
		return 1
	}
	return 0
}

func writeSetupServiceError(writer io.Writer, err error) int {
	if text, ok := currentUnsafePermissionText(err); ok {
		_ = writeSetupText(writer, "w8ro: "+text+"\n")
		return 1
	}
	return writeSetupError(writer, codeSetupUnavailable, 1)
}
