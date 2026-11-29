package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	"github.com/abenzerps/w8ro/internal/platforms"
	"github.com/abenzerps/w8ro/internal/platforms/hermes"
	"github.com/abenzerps/w8ro/internal/platforms/openclaw"
	w8runtime "github.com/abenzerps/w8ro/internal/runtime"
)

type setupCLIFakeComposer struct {
	service     setupCommandService
	interaction app.SetupInteraction
	interactive bool
	err         error
	calls       int
	cleanup     int
}

func (composer *setupCLIFakeComposer) Compose(
	context.Context,
	io.Reader,
	io.Writer,
) (setupCommandService, app.SetupInteraction, bool, setupCleanup, error) {
	composer.calls++
	return composer.service, composer.interaction, composer.interactive, func() {
		composer.cleanup++
	}, composer.err
}

type setupCLIFakeService struct {
	accountReadiness []bool
	accountFacts     [][]app.AccountReadinessFact
	genericAPIKeys   int
	inspections      []hermes.InspectResult
	descriptors      []app.PlatformDescriptor
	inspectionsByID  map[string][]app.PlatformInspection
	inspectErrors    map[string]error
	statuses         []w8runtime.LifecycleStatus
	plan             hermes.Plan
	plansByID        map[string]app.PlatformPlan
	applyResult      hermes.ApplyResult
	applyResultsByID map[string]app.PlatformApplyResult
	installResult    w8runtime.Result
	startResult      w8runtime.Result
	errAt            string
	addErr           error
	applyErr         error
	applyErrorsByID  map[string]error
	calls            []string
	platformCalls    []string
	addProvider      accounts.ProviderID
	addKind          accounts.AccountKind
	addCalls         int
	planCalls        int
	applyCalls       int
	installCalls     int
	startCalls       int
}

func (service *setupCLIFakeService) fail(name string) error {
	if service.errAt == name {
		return errors.New("SENTINEL_PRIVATE_SETUP_DETAIL /private/setup credential")
	}
	return nil
}

func (service *setupCLIFakeService) ReadSetupState(
	context.Context,
) ([]app.AccountReadinessFact, int, error) {
	service.calls = append(service.calls, "account_ready")
	if err := service.fail("account_ready"); err != nil {
		return nil, 0, err
	}
	if len(service.accountFacts) > 0 {
		facts := service.accountFacts[0]
		service.accountFacts = service.accountFacts[1:]
		return append([]app.AccountReadinessFact(nil), facts...), service.genericAPIKeys, nil
	}
	if len(service.accountReadiness) == 0 {
		return nil, 0, errors.New("missing account readiness fixture")
	}
	result := service.accountReadiness[0]
	service.accountReadiness = service.accountReadiness[1:]
	if !result {
		return nil, service.genericAPIKeys, nil
	}
	id, _ := accounts.ParseAccountID("account-setup-ready")
	return []app.AccountReadinessFact{{
		AccountID:      id,
		DisplayLabel:   "Setup Account",
		Enabled:        true,
		Authentication: app.AccountAuthenticationReady,
		Setup:          app.AccountSetupReady,
	}}, service.genericAPIKeys, nil
}

func (service *setupCLIFakeService) AddAccount(
	ctx context.Context,
	providerID accounts.ProviderID,
	kind accounts.AccountKind,
	interaction app.SetupInteraction,
) (app.AccountLifecycleOutcome, error) {
	service.calls = append(service.calls, "account_add")
	service.addCalls++
	service.addProvider = providerID
	service.addKind = kind
	if service.addErr != nil {
		return app.AccountLifecycleOutcome{}, service.addErr
	}
	if err := service.fail("account_add"); err != nil {
		return app.AccountLifecycleOutcome{}, err
	}
	presentation, _ := app.NewSetupPresentation(
		"Open the provider authorization link.",
	)
	if err := interaction.Present(ctx, presentation); err != nil {
		return app.AccountLifecycleOutcome{}, err
	}
	prompt, _ := app.NewSetupPresentation(
		"Enter authorization code or callback URL.",
	)
	request, _ := app.NewSetupInputRequest(
		prompt,
		256,
		app.SetupInputNoEcho,
	)
	value, err := interaction.ReadInput(ctx, request)
	clear(value)
	if err != nil {
		return app.AccountLifecycleOutcome{}, err
	}
	return setupCLIFakeAccountOutcome(kind)
}

func setupCLIFakeAccountOutcome(
	kind accounts.AccountKind,
) (app.AccountLifecycleOutcome, error) {
	accountID, _ := accounts.ParseAccountID("account-setup-ready")
	providerID, _ := accounts.ParseProviderID("google-gemini")
	accountScope, _ := accounts.ParseScopeKey("personal")
	display, _ := accounts.ParseDisplayLabel("Setup Account")
	timestamp, _ := accounts.ParseTimestamp("2026-08-04T00:00:00Z")
	generation, _ := accounts.NewGeneration(1)
	account := accounts.Account{
		ID: accountID, ProviderID: providerID, Kind: kind,
		ScopeKey: accountScope, DisplayLabel: display,
		AuthenticationState:  accounts.AuthenticationReady,
		SetupState:           accounts.SetupReady,
		CredentialGeneration: generation,
		CreatedAt:            timestamp, UpdatedAt: timestamp,
	}
	return app.NewCompletedAccountLifecycleOutcome(
		account,
		app.AccountCatalogReady,
	)
}

func (service *setupCLIFakeService) InspectPlatform(
	_ context.Context,
	platformID string,
) (app.PlatformInspection, error) {
	service.calls = append(service.calls, "platform_inspect")
	service.platformCalls = append(service.platformCalls, "inspect:"+platformID)
	if err := service.fail("platform_inspect"); err != nil {
		return nil, err
	}
	if err := service.inspectErrors[platformID]; err != nil {
		return nil, err
	}
	if inspections := service.inspectionsByID[platformID]; len(inspections) != 0 {
		result := inspections[0]
		service.inspectionsByID[platformID] = inspections[1:]
		return result, nil
	}
	if len(service.inspections) == 0 {
		return nil, errors.New("missing inspection fixture")
	}
	result := service.inspections[0]
	service.inspections = service.inspections[1:]
	return result, nil
}

func (service *setupCLIFakeService) PlanPlatform(
	platformID string,
	_ app.PlatformInspection,
) (app.PlatformPlan, error) {
	service.calls = append(service.calls, "platform_plan")
	service.platformCalls = append(service.platformCalls, "plan:"+platformID)
	service.planCalls++
	if err := service.fail("platform_plan"); err != nil {
		return nil, err
	}
	if plan := service.plansByID[platformID]; plan != nil {
		return plan, nil
	}
	return service.plan, nil
}

func (service *setupCLIFakeService) ApplyPlatform(
	_ context.Context,
	platformID string,
	_ app.PlatformPlan,
) (app.PlatformApplyResult, error) {
	service.calls = append(service.calls, "platform_apply")
	service.platformCalls = append(service.platformCalls, "apply:"+platformID)
	service.applyCalls++
	if err := service.fail("platform_apply"); err != nil {
		return app.PlatformApplyResult{}, err
	}
	if service.applyErr != nil {
		return app.PlatformApplyResult{}, service.applyErr
	}
	if err := service.applyErrorsByID[platformID]; err != nil {
		return app.PlatformApplyResult{}, err
	}
	if result, present := service.applyResultsByID[platformID]; present {
		return result, nil
	}
	return setupApplicationApplyResult(service.applyResult), nil
}

func (service *setupCLIFakeService) PlatformDescriptors() []app.PlatformDescriptor {
	if len(service.descriptors) == 0 {
		return []app.PlatformDescriptor{setupCLIHermesDescriptor()}
	}
	descriptors := make([]app.PlatformDescriptor, len(service.descriptors))
	for index, descriptor := range service.descriptors {
		descriptors[index] = descriptor
		descriptors[index].Capabilities = append(
			[]app.PlatformCapability(nil),
			descriptor.Capabilities...,
		)
	}
	return descriptors
}

func setupCLIHermesDescriptor() app.PlatformDescriptor {
	return app.PlatformDescriptor{
		ID:                 hermes.PlatformID,
		DisplayName:        hermes.DisplayName,
		CustomEndpointName: hermes.CustomEndpointName,
		Protocol:           hermes.Protocol,
		Capabilities: []app.PlatformCapability{
			app.PlatformCapabilityInspect,
			app.PlatformCapabilityPlan,
			app.PlatformCapabilityApply,
		},
	}
}

func setupApplicationApplyResult(result hermes.ApplyResult) app.PlatformApplyResult {
	return app.PlatformApplyResult{
		PlatformID:         hermes.PlatformID,
		Status:             app.PlatformApplyStatus(result.Status),
		EndpointVisibility: app.PlatformEndpointVisibility(result.EndpointVisibility),
		CredentialAction:   app.PlatformCredentialAction(result.PlatformKeyAction),
	}
}

func (service *setupCLIFakeService) ServiceStatus(
	context.Context,
) (w8runtime.LifecycleStatus, error) {
	service.calls = append(service.calls, "service_status")
	if err := service.fail("service_status"); err != nil {
		return "", err
	}
	if len(service.statuses) == 0 {
		return "", errors.New("missing service status fixture")
	}
	result := service.statuses[0]
	service.statuses = service.statuses[1:]
	return result, nil
}

func (service *setupCLIFakeService) InstallService(
	context.Context,
) (w8runtime.Result, error) {
	service.calls = append(service.calls, "service_install")
	service.installCalls++
	if err := service.fail("service_install"); err != nil {
		return w8runtime.Result{}, err
	}
	return service.installResult, nil
}

func (service *setupCLIFakeService) StartService(
	context.Context,
) (w8runtime.Result, error) {
	service.calls = append(service.calls, "service_start")
	service.startCalls++
	if err := service.fail("service_start"); err != nil {
		return w8runtime.Result{}, err
	}
	return service.startResult, nil
}

type setupCLIFakeInteraction struct {
	output           io.Writer
	responses        [][]byte
	returned         [][]byte
	modes            []app.SetupInputMode
	selection        setupPlatformSelection
	selectionSet     bool
	selectionErr     error
	selectionOptions []setupPlatformSelectionOption
	onSelect         func()
	selectCalls      int
	presentCalls     int
	presentFailAt    int
}

type setupCLITestInspection struct {
	view app.PlatformInspectionView
}

func (inspection setupCLITestInspection) View() app.PlatformInspectionView {
	return inspection.view
}

type setupCLITestPlan struct {
	view app.PlatformPlanView
}

func (plan setupCLITestPlan) View() app.PlatformPlanView { return plan.view }

func setupCLITestDescriptor(id, displayName string) app.PlatformDescriptor {
	return app.PlatformDescriptor{
		ID:                 id,
		DisplayName:        displayName,
		CustomEndpointName: "w8ro.com",
		Protocol:           "openai-compatible test",
		Capabilities: []app.PlatformCapability{
			app.PlatformCapabilityInspect,
			app.PlatformCapabilityPlan,
			app.PlatformCapabilityApply,
		},
	}
}

func setupCLITestInspectionFor(
	platformID string,
	presence app.PlatformPresence,
	visibility app.PlatformEndpointVisibility,
) setupCLITestInspection {
	return setupCLITestInspection{view: app.PlatformInspectionView{
		PlatformID:         platformID,
		Presence:           presence,
		EndpointVisibility: visibility,
	}}
}

func setupCLITestConnectedPlan(platformID string) setupCLITestPlan {
	return setupCLITestPlan{view: app.PlatformPlanView{
		PlatformID:        platformID,
		DesiredState:      app.PlatformDesiredConnected,
		Disposition:       app.PlatformPlanReconcileRequired,
		EndpointOperation: app.PlatformEndpointEnsure,
		OwnedEndpoint:     "w8ro.com",
		CredentialIntent:  app.PlatformCredentialEnsurePresent,
	}}
}

func (interaction *setupCLIFakeInteraction) Present(
	_ context.Context,
	presentation app.SetupPresentation,
) error {
	interaction.presentCalls++
	if interaction.presentFailAt > 0 && interaction.presentCalls == interaction.presentFailAt {
		return errors.New("SENTINEL_PRESENT_ERROR")
	}
	_, err := io.WriteString(interaction.output, presentation.Text()+"\n")
	return err
}

func (interaction *setupCLIFakeInteraction) ReadInput(
	_ context.Context,
	request app.SetupInputRequest,
) ([]byte, error) {
	if _, err := io.WriteString(
		interaction.output,
		request.Prompt().Text()+"\n",
	); err != nil {
		return nil, err
	}
	if len(interaction.responses) == 0 {
		return nil, errors.New("missing interaction response")
	}
	value := bytes.Clone(interaction.responses[0])
	interaction.responses = interaction.responses[1:]
	interaction.returned = append(interaction.returned, value)
	interaction.modes = append(interaction.modes, request.Mode())
	return value, nil
}

func (interaction *setupCLIFakeInteraction) SelectSetupPlatforms(
	_ context.Context,
	options []setupPlatformSelectionOption,
) (setupPlatformSelection, error) {
	interaction.selectCalls++
	interaction.selectionOptions = append(
		[]setupPlatformSelectionOption(nil),
		options...,
	)
	if interaction.onSelect != nil {
		interaction.onSelect()
	}
	if interaction.selectionErr != nil {
		return setupPlatformSelection{}, interaction.selectionErr
	}
	if interaction.selectionSet {
		return interaction.selection, nil
	}
	selected := setupPlatformSelection{}
	for _, option := range options {
		if !option.Blocked {
			selected.SelectedIDs = append(selected.SelectedIDs, option.ID)
		}
	}
	return selected, nil
}

func TestSetupNonTTYListsAllCandidatesExactlyWithoutPlanOrApply(t *testing.T) {
	hermesInspection := setupCLITestInspectionFor(
		hermes.PlatformID,
		app.PlatformPresenceAbsent,
		app.PlatformEndpointAbsent,
	)
	openClawInspection := setupCLITestInspectionFor(
		openclaw.PlatformID,
		app.PlatformPresenceAbsent,
		app.PlatformEndpointAbsent,
	)
	service := &setupCLIFakeService{
		accountReadiness: []bool{true},
		descriptors: []app.PlatformDescriptor{
			setupCLITestDescriptor(hermes.PlatformID, hermes.DisplayName),
			setupCLITestDescriptor(openclaw.PlatformID, openclaw.DisplayName),
		},
		inspectionsByID: map[string][]app.PlatformInspection{
			hermes.PlatformID:   {hermesInspection},
			openclaw.PlatformID: {openClawInspection},
		},
	}
	var stdout, stderr bytes.Buffer
	code := runSetupCommand(
		nil,
		strings.NewReader(""),
		&stdout,
		&stderr,
		&setupCLIFakeComposer{service: service},
	)
	want := "setup account ready\n" +
		`setup platform detected id=hermes state=action_required next="w8ro platform setup hermes"` + "\n" +
		`setup platform detected id=openclaw state=action_required next="w8ro platform setup openclaw"` + "\n" +
		"setup incomplete\n"
	if code != 1 || stdout.String() != want ||
		stderr.String() != "w8ro: setup_action_required\n" {
		t.Fatalf("result = %d/%q/%q", code, stdout.String(), stderr.String())
	}
	if !reflect.DeepEqual(
		service.platformCalls,
		[]string{"inspect:hermes", "inspect:openclaw"},
	) || service.planCalls != 0 || service.applyCalls != 0 ||
		service.installCalls != 0 || service.startCalls != 0 {
		t.Fatalf("platform calls = %v service=%+v", service.platformCalls, service)
	}
}

func TestSetupTTYEmptySelectionSkipsEveryPlatformMutation(t *testing.T) {
	service := &setupCLIFakeService{
		accountReadiness: []bool{true, true},
		descriptors: []app.PlatformDescriptor{
			setupCLITestDescriptor(hermes.PlatformID, hermes.DisplayName),
		},
		inspectionsByID: map[string][]app.PlatformInspection{
			hermes.PlatformID: {
				setupCLITestInspectionFor(
					hermes.PlatformID,
					app.PlatformPresenceAbsent,
					app.PlatformEndpointAbsent,
				),
			},
		},
		statuses: []w8runtime.LifecycleStatus{
			w8runtime.StatusInstalledLoadedRunning,
		},
	}
	var stdout, stderr bytes.Buffer
	interaction := &setupCLIFakeInteraction{
		output:       &stdout,
		selectionSet: true,
		selection:    setupPlatformSelection{},
	}
	code := runSetupCommand(
		nil,
		strings.NewReader(""),
		&stdout,
		&stderr,
		&setupCLIFakeComposer{
			service: service, interaction: interaction, interactive: true,
		},
	)
	want := "setup account ready\n" +
		"setup platform skipped\n" +
		"setup service ready\n" +
		"setup incomplete\n"
	if code != 1 || stdout.String() != want || stderr.String() != "w8ro: setup_action_required\n" {
		t.Fatalf("result = %d/%q/%q", code, stdout.String(), stderr.String())
	}
	if !reflect.DeepEqual(service.platformCalls, []string{"inspect:hermes"}) ||
		service.planCalls != 0 || service.applyCalls != 0 || interaction.selectCalls != 1 {
		t.Fatalf(
			"platform calls = %v plan=%d apply=%d selections=%d",
			service.platformCalls,
			service.planCalls,
			service.applyCalls,
			interaction.selectCalls,
		)
	}
}

func TestSetupTTYEmptySelectionCompletesWithGenericAPIKeyOrExistingTool(t *testing.T) {
	for _, test := range []struct {
		name           string
		toolReady      bool
		genericAPIKeys int
	}{
		{name: "generic api key", toolReady: false, genericAPIKeys: 1},
		{name: "already connected tool", toolReady: true, genericAPIKeys: 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			visibility := app.PlatformEndpointAbsent
			presence := app.PlatformPresenceAbsent
			if test.toolReady {
				visibility = app.PlatformEndpointVisible
				presence = app.PlatformPresencePresent
			}
			service := &setupCLIFakeService{
				accountReadiness: []bool{true, true},
				genericAPIKeys:   test.genericAPIKeys,
				descriptors: []app.PlatformDescriptor{
					setupCLITestDescriptor(hermes.PlatformID, hermes.DisplayName),
				},
				inspectionsByID: map[string][]app.PlatformInspection{
					hermes.PlatformID: {setupCLITestInspectionFor(hermes.PlatformID, presence, visibility)},
				},
				statuses: []w8runtime.LifecycleStatus{w8runtime.StatusInstalledLoadedRunning},
			}
			var stdout, stderr bytes.Buffer
			interaction := &setupCLIFakeInteraction{
				output:       &stdout,
				selectionSet: true,
				selection:    setupPlatformSelection{},
			}
			code := runSetupCommand(
				nil,
				strings.NewReader(""),
				&stdout,
				&stderr,
				&setupCLIFakeComposer{service: service, interaction: interaction, interactive: true},
			)
			want := "setup account ready\nsetup platform skipped\nsetup service ready\nsetup complete\n"
			if code != 0 || stdout.String() != want || stderr.Len() != 0 {
				t.Fatalf("result = %d/%q/%q", code, stdout.String(), stderr.String())
			}
		})
	}
}

func TestSetupTTYReReadsSetupStateBeforeCompletingWhenAccountDisabledDuringSelection(t *testing.T) {
	id, err := accounts.ParseAccountID("acc-disabled-mid-setup")
	if err != nil {
		t.Fatal(err)
	}
	readyFact := app.AccountReadinessFact{
		AccountID:      id,
		DisplayLabel:   "ready@example.invalid",
		Enabled:        true,
		Authentication: app.AccountAuthenticationReady,
		Setup:          app.AccountSetupReady,
	}
	disabledFact := app.AccountReadinessFact{
		AccountID:      id,
		DisplayLabel:   "ready@example.invalid",
		Enabled:        false,
		Authentication: app.AccountAuthenticationReady,
		Setup:          app.AccountSetupReady,
	}

	service := &setupCLIFakeService{
		accountFacts: [][]app.AccountReadinessFact{{readyFact}},
		descriptors: []app.PlatformDescriptor{
			setupCLITestDescriptor(hermes.PlatformID, hermes.DisplayName),
		},
		inspectionsByID: map[string][]app.PlatformInspection{
			hermes.PlatformID: {
				setupCLITestInspectionFor(
					hermes.PlatformID,
					app.PlatformPresencePresent,
					app.PlatformEndpointVisible,
				),
			},
		},
		statuses: []w8runtime.LifecycleStatus{w8runtime.StatusInstalledLoadedRunning},
	}
	var stdout, stderr bytes.Buffer
	interaction := &setupCLIFakeInteraction{
		output: &stdout,
		onSelect: func() {
			// Simulate the sole ready account being disabled while waiting for tool selection.
			service.accountFacts = append(service.accountFacts, []app.AccountReadinessFact{disabledFact})
		},
		selectionSet: true,
		selection:    setupPlatformSelection{SelectedIDs: []string{hermes.PlatformID}},
	}
	code := runSetupCommand(
		nil,
		strings.NewReader(""),
		&stdout,
		&stderr,
		&setupCLIFakeComposer{service: service, interaction: interaction, interactive: true},
	)
	wantOut := "setup account ready\n" +
		"setup platform ready id=hermes\n" +
		"setup platform ready\n" +
		"setup service ready\n" +
		"setup incomplete\n"
	if code != 1 || stdout.String() != wantOut || stderr.String() != "w8ro: setup_action_required\n" {
		t.Fatalf("disabled mid-setup = %d/%q/%q", code, stdout.String(), stderr.String())
	}
	if strings.Contains(stdout.String(), "setup complete\n") {
		t.Fatalf("stale initial read produced setup complete: %q", stdout.String())
	}
	wantCalls := []string{"account_ready", "platform_inspect", "service_status", "account_ready"}
	if !reflect.DeepEqual(service.calls, wantCalls) {
		t.Fatalf("calls = %v, want %v", service.calls, wantCalls)
	}
}

func TestSetupTTYInspectFailureDoesNotBlockHealthySelectedPlatform(t *testing.T) {
	const (
		brokenID  = "broken"
		healthyID = "healthy"
	)
	healthyAbsent := setupCLITestInspectionFor(
		healthyID,
		app.PlatformPresenceAbsent,
		app.PlatformEndpointAbsent,
	)
	healthyReady := setupCLITestInspectionFor(
		healthyID,
		app.PlatformPresencePresent,
		app.PlatformEndpointVisible,
	)
	service := &setupCLIFakeService{
		accountReadiness: []bool{true, true},
		descriptors: []app.PlatformDescriptor{
			setupCLITestDescriptor(brokenID, "Broken Platform"),
			setupCLITestDescriptor(healthyID, "Healthy Platform"),
		},
		inspectErrors: map[string]error{
			brokenID: errors.New("SENTINEL_PRIVATE_BROKEN_INSPECT_DETAIL"),
		},
		inspectionsByID: map[string][]app.PlatformInspection{
			healthyID: {healthyAbsent, healthyReady},
		},
		plansByID: map[string]app.PlatformPlan{
			healthyID: setupCLITestConnectedPlan(healthyID),
		},
		applyResultsByID: map[string]app.PlatformApplyResult{
			healthyID: {
				PlatformID:         healthyID,
				Status:             app.PlatformApplyChanged,
				EndpointVisibility: app.PlatformEndpointVisible,
				CredentialAction:   app.PlatformCredentialGenerated,
			},
		},
		statuses: []w8runtime.LifecycleStatus{
			w8runtime.StatusInstalledLoadedRunning,
		},
	}
	var stdout, stderr bytes.Buffer
	interaction := &setupCLIFakeInteraction{
		output:       &stdout,
		responses:    [][]byte{[]byte("yes")},
		selectionSet: true,
		selection: setupPlatformSelection{
			SelectedIDs: []string{healthyID},
		},
	}
	code := runSetupCommand(
		nil,
		strings.NewReader(""),
		&stdout,
		&stderr,
		&setupCLIFakeComposer{
			service: service, interaction: interaction, interactive: true,
		},
	)
	want := "setup account ready\n" +
		"setup platform action_required id=healthy\n" +
		"Healthy Platform setup is required.\n" +
		"setup platform plan id=healthy desired=connected endpoint=w8ro.com operation=ensure key=ensure_present\n" +
		"Apply Healthy Platform setup? Type yes to continue.\n" +
		"setup platform ready id=healthy\n" +
		"setup platform ready\n" +
		"setup service ready\n" +
		"setup complete\n"
	if code != 0 || stdout.String() != want || stderr.Len() != 0 {
		t.Fatalf("result = %d/%q/%q", code, stdout.String(), stderr.String())
	}
	if !reflect.DeepEqual(
		service.platformCalls,
		[]string{
			"inspect:broken",
			"inspect:healthy",
			"plan:healthy",
			"apply:healthy",
			"inspect:healthy",
		},
	) {
		t.Fatalf("platform calls = %v", service.platformCalls)
	}
	wantOptions := []setupPlatformSelectionOption{
		{ID: brokenID, DisplayName: "Broken Platform", Blocked: true},
		{ID: healthyID, DisplayName: "Healthy Platform"},
	}
	if !reflect.DeepEqual(interaction.selectionOptions, wantOptions) {
		t.Fatalf("selection options = %+v", interaction.selectionOptions)
	}
	for _, secret := range []string{"SENTINEL_PRIVATE", "BROKEN_INSPECT_DETAIL"} {
		if strings.Contains(stdout.String(), secret) || strings.Contains(stderr.String(), secret) {
			t.Fatalf("inspect detail escaped: %q/%q", stdout.String(), stderr.String())
		}
	}
}

func TestSetupAllReadyIsExactAndIdempotent(t *testing.T) {
	facts := setupCLIPlatformFacts(t)
	service := &setupCLIFakeService{
		accountReadiness: []bool{true},
		inspections:      []hermes.InspectResult{facts.ready},
		statuses:         []w8runtime.LifecycleStatus{w8runtime.StatusInstalledLoadedRunning},
	}
	composer := &setupCLIFakeComposer{service: service}
	var stdout, stderr bytes.Buffer
	code := runSetupCommand(nil, strings.NewReader(""), &stdout, &stderr, composer)
	want := "setup account ready\n" +
		`setup platform detected id=hermes state=ready next="w8ro platform status hermes"` + "\n" +
		"setup platform ready\n" +
		"setup service ready\n" +
		"setup complete\n"
	if code != 0 || stdout.String() != want || stderr.Len() != 0 {
		t.Fatalf("result = %d/%q/%q", code, stdout.String(), stderr.String())
	}
	if !reflect.DeepEqual(
		service.calls,
		[]string{"account_ready", "platform_inspect", "service_status"},
	) || service.addCalls != 0 || service.planCalls != 0 ||
		service.applyCalls != 0 || service.installCalls != 0 ||
		service.startCalls != 0 || composer.calls != 1 || composer.cleanup != 1 {
		t.Fatalf("calls = %v service=%+v composer=%+v", service.calls, service, composer)
	}
}

func TestSetupNonTTYStopsAtFirstMissingStepWithExactGuide(t *testing.T) {
	facts := setupCLIPlatformFacts(t)
	tests := []struct {
		name    string
		service *setupCLIFakeService
		wantOut string
		calls   []string
	}{
		{
			name: "account",
			service: &setupCLIFakeService{
				accountReadiness: []bool{false},
				inspections:      []hermes.InspectResult{facts.absent},
			},
			wantOut: `setup account action_required next="w8ro account add google-gemini --kind personal"` + "\n" +
				`setup platform detected id=hermes state=action_required next="w8ro platform setup hermes"` + "\n" +
				"setup incomplete\n",
			calls: []string{"account_ready", "platform_inspect"},
		},
		{
			name: "platform",
			service: &setupCLIFakeService{
				accountReadiness: []bool{true},
				inspections:      []hermes.InspectResult{facts.absent},
			},
			wantOut: "setup account ready\n" +
				`setup platform detected id=hermes state=action_required next="w8ro platform setup hermes"` + "\n" +
				"setup incomplete\n",
			calls: []string{"account_ready", "platform_inspect"},
		},
		{
			name: "service install",
			service: &setupCLIFakeService{
				accountReadiness: []bool{true},
				inspections:      []hermes.InspectResult{facts.ready},
				statuses:         []w8runtime.LifecycleStatus{w8runtime.StatusNotInstalled},
			},
			wantOut: "setup account ready\n" +
				`setup platform detected id=hermes state=ready next="w8ro platform status hermes"` + "\n" +
				"setup platform ready\n" +
				`setup service action_required next="w8ro service install && w8ro service start"` + "\n" +
				"setup incomplete\n",
			calls: []string{"account_ready", "platform_inspect", "service_status"},
		},
		{
			name: "service start",
			service: &setupCLIFakeService{
				accountReadiness: []bool{true},
				inspections:      []hermes.InspectResult{facts.ready},
				statuses: []w8runtime.LifecycleStatus{
					w8runtime.StatusInstalledLoadedNotRunning,
				},
			},
			wantOut: "setup account ready\n" +
				`setup platform detected id=hermes state=ready next="w8ro platform status hermes"` + "\n" +
				"setup platform ready\n" +
				`setup service action_required next="w8ro service start"` + "\n" +
				"setup incomplete\n",
			calls: []string{"account_ready", "platform_inspect", "service_status"},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			composer := &setupCLIFakeComposer{service: test.service}
			var stdout, stderr bytes.Buffer
			code := runSetupCommand(
				nil,
				strings.NewReader(""),
				&stdout,
				&stderr,
				composer,
			)
			if code != 1 || stdout.String() != test.wantOut ||
				stderr.String() != "w8ro: setup_action_required\n" ||
				!reflect.DeepEqual(test.service.calls, test.calls) ||
				test.service.addCalls != 0 || test.service.planCalls != 0 ||
				test.service.applyCalls != 0 ||
				test.service.installCalls != 0 || test.service.startCalls != 0 {
				t.Fatalf(
					"result = %d/%q/%q calls=%v",
					code,
					stdout.String(),
					stderr.String(),
					test.service.calls,
				)
			}
		})
	}
}

func TestSetupTTYAccountUsesExistingInteractionAndNoEchoProviderInput(t *testing.T) {
	facts := setupCLIPlatformFacts(t)
	tests := []struct {
		name      string
		responses [][]byte
		wantKind  string
	}{
		{
			name: "personal",
			responses: [][]byte{
				[]byte("yes"), []byte("personal"), []byte("AUTHORIZATION_CODE"),
			},
			wantKind: "personal",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			service := &setupCLIFakeService{
				accountReadiness: []bool{false, true, true},
				inspections:      []hermes.InspectResult{facts.ready},
				statuses: []w8runtime.LifecycleStatus{
					w8runtime.StatusInstalledLoadedRunning,
				},
			}
			var stdout, stderr bytes.Buffer
			interaction := &setupCLIFakeInteraction{
				output: &stdout, responses: test.responses,
			}
			composer := &setupCLIFakeComposer{
				service: service, interaction: interaction, interactive: true,
			}
			code := runSetupCommand(
				nil,
				strings.NewReader(""),
				&stdout,
				&stderr,
				composer,
			)
			if code != 0 || stderr.Len() != 0 ||
				service.addCalls != 1 || service.addKind.String() != test.wantKind {
				t.Fatalf(
					"result = %d/%q/%q kind=%q",
					code,
					stdout.String(),
					stderr.String(),
					service.addKind.String(),
				)
			}
			readinessBlock := "authorization_succeeded account-setup-ready\n" +
				"account_persisted account-setup-ready\n" +
				"catalog_ready account-setup-ready\n"
			if !strings.Contains(stdout.String(), readinessBlock) {
				t.Fatalf("setup readiness facts missing or reordered: %q", stdout.String())
			}
			if !reflect.DeepEqual(
				service.calls,
				[]string{
					"account_ready",
					"account_add",
					"account_ready",
					"platform_inspect",
					"service_status",
					"account_ready",
				},
			) {
				t.Fatalf("calls = %v", service.calls)
			}
			if len(interaction.modes) == 0 ||
				interaction.modes[len(interaction.modes)-1] != app.SetupInputNoEcho {
				t.Fatalf("input modes = %v", interaction.modes)
			}
			for index, value := range interaction.returned {
				if !bytes.Equal(value, make([]byte, len(value))) {
					t.Fatalf("input %d was not cleared", index)
				}
			}
			for _, forbidden := range []string{
				"AUTHORIZATION_CODE",
				"SENTINEL_CODE",
				"token",
			} {
				if strings.Contains(stdout.String(), forbidden) ||
					strings.Contains(stderr.String(), forbidden) {
					t.Fatalf("secret/input term %q escaped", forbidden)
				}
			}
		})
	}
}

func TestSetupTTYAccountRefusalDoesNotAddOrAdvance(t *testing.T) {
	service := &setupCLIFakeService{accountReadiness: []bool{false}}
	var stdout, stderr bytes.Buffer
	interaction := &setupCLIFakeInteraction{
		output: &stdout, responses: [][]byte{[]byte("no")},
	}
	code := runSetupCommand(
		nil,
		strings.NewReader(""),
		&stdout,
		&stderr,
		&setupCLIFakeComposer{
			service: service, interaction: interaction, interactive: true,
		},
	)
	if code != 1 ||
		stdout.String() != "setup account action_required\n"+
			"Google account setup is required.\n"+
			accountInfoDescriptor(t).AccountKinds[0].ConnectionInfo.Text()+"\n"+
			"Continue with Google account setup? Type yes to continue.\n"+
			"setup incomplete\n" ||
		stderr.String() != "w8ro: setup_unavailable\n" ||
		!reflect.DeepEqual(service.calls, []string{"account_ready"}) ||
		service.addCalls != 0 || service.planCalls != 0 ||
		service.applyCalls != 0 || service.installCalls != 0 ||
		service.startCalls != 0 {
		t.Fatalf(
			"result = %d/%q/%q calls=%v service=%+v",
			code,
			stdout.String(),
			stderr.String(),
			service.calls,
			service,
		)
	}
}

func TestSetupTTYHermesPlanPrecedesApprovalAndRefusalDoesNotApply(t *testing.T) {
	facts := setupCLIPlatformFacts(t)
	for _, test := range []struct {
		name      string
		response  []byte
		wantCode  int
		wantApply int
		wantReady bool
	}{
		{
			name: "approved", response: []byte("yes"),
			wantApply: 1, wantReady: true,
		},
		{name: "refused", response: []byte("no"), wantCode: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			inspections := []hermes.InspectResult{facts.absent}
			statuses := []w8runtime.LifecycleStatus{}
			if test.wantReady {
				inspections = append(inspections, facts.ready)
				statuses = append(statuses, w8runtime.StatusInstalledLoadedRunning)
			}
			service := &setupCLIFakeService{
				accountReadiness: []bool{true, true},
				inspections:      inspections,
				statuses:         statuses,
				plan:             facts.plan,
				applyResult: hermes.ApplyResult{
					Status:             hermes.ApplyChanged,
					EndpointVisibility: hermes.EndpointVisible,
					PlatformKeyAction:  hermes.PlatformKeyGenerated,
				},
			}
			var stdout, stderr bytes.Buffer
			interaction := &setupCLIFakeInteraction{
				output: &stdout, responses: [][]byte{test.response},
			}
			composer := &setupCLIFakeComposer{
				service: service, interaction: interaction, interactive: true,
			}
			code := runSetupCommand(
				nil,
				strings.NewReader(""),
				&stdout,
				&stderr,
				composer,
			)
			if code != test.wantCode || service.applyCalls != test.wantApply ||
				service.planCalls != 1 {
				t.Fatalf(
					"result = %d/%q/%q plan:%d apply:%d calls:%v",
					code,
					stdout.String(),
					stderr.String(),
					service.planCalls,
					service.applyCalls,
					service.calls,
				)
			}
			planIndex := strings.Index(stdout.String(), "setup platform plan ")
			approvalIndex := strings.Index(
				stdout.String(),
				"Apply Hermes Agent setup? Type yes to continue.",
			)
			if planIndex < 0 || approvalIndex <= planIndex {
				t.Fatalf("plan/approval output order = %q", stdout.String())
			}
			if test.wantCode == 1 {
				if !strings.HasSuffix(stdout.String(), "setup incomplete\n") ||
					stderr.String() != "w8ro: setup_unavailable\n" {
					t.Fatalf("refusal = %q/%q", stdout.String(), stderr.String())
				}
			}
			wantCalls := []string{
				"account_ready",
				"platform_inspect",
				"platform_plan",
			}
			if test.wantReady {
				wantCalls = append(
					wantCalls,
					"platform_apply",
					"platform_inspect",
					"service_status",
					"account_ready",
				)
			}
			if !reflect.DeepEqual(service.calls, wantCalls) {
				t.Fatalf("calls = %v, want %v", service.calls, wantCalls)
			}
		})
	}
}

func TestSetupTTYServiceRequiresApprovalAndUsesStatusSpecificActions(t *testing.T) {
	facts := setupCLIPlatformFacts(t)
	tests := []struct {
		name        string
		initial     w8runtime.LifecycleStatus
		response    []byte
		wantCode    int
		wantInstall int
		wantStart   int
	}{
		{
			name: "install and start", initial: w8runtime.StatusNotInstalled,
			response: []byte("yes"), wantInstall: 1, wantStart: 1,
		},
		{
			name: "start only", initial: w8runtime.StatusInstalledNotLoaded,
			response: []byte("yes"), wantStart: 1,
		},
		{
			name: "refused install", initial: w8runtime.StatusNotInstalled,
			response: []byte("no"), wantCode: 1,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			statuses := []w8runtime.LifecycleStatus{test.initial}
			if test.wantCode == 0 {
				statuses = append(statuses, w8runtime.StatusInstalledLoadedRunning)
			}
			service := &setupCLIFakeService{
				accountReadiness: []bool{true, true},
				inspections:      []hermes.InspectResult{facts.ready},
				statuses:         statuses,
				installResult: w8runtime.Result{
					Outcome: w8runtime.OutcomeInstalled,
				},
				startResult: w8runtime.Result{Outcome: w8runtime.OutcomeStarted},
			}
			var stdout, stderr bytes.Buffer
			interaction := &setupCLIFakeInteraction{
				output: &stdout, responses: [][]byte{test.response},
			}
			code := runSetupCommand(
				nil,
				strings.NewReader(""),
				&stdout,
				&stderr,
				&setupCLIFakeComposer{
					service: service, interaction: interaction, interactive: true,
				},
			)
			if code != test.wantCode ||
				service.installCalls != test.wantInstall ||
				service.startCalls != test.wantStart {
				t.Fatalf(
					"result = %d/%q/%q install:%d start:%d calls:%v",
					code,
					stdout.String(),
					stderr.String(),
					service.installCalls,
					service.startCalls,
					service.calls,
				)
			}
			if test.wantCode == 1 &&
				(!strings.HasSuffix(stdout.String(), "setup incomplete\n") ||
					stderr.String() != "w8ro: setup_unavailable\n") {
				t.Fatalf("refusal = %q/%q", stdout.String(), stderr.String())
			}
			wantCalls := []string{
				"account_ready",
				"platform_inspect",
				"service_status",
			}
			if test.wantInstall == 1 {
				wantCalls = append(wantCalls, "service_install")
			}
			if test.wantStart == 1 {
				wantCalls = append(wantCalls, "service_start")
			}
			if test.wantCode == 0 {
				wantCalls = append(wantCalls, "service_status", "account_ready")
			}
			if !reflect.DeepEqual(service.calls, wantCalls) {
				t.Fatalf("calls = %v, want %v", service.calls, wantCalls)
			}
		})
	}
}

func TestSetupInvalidArgumentsDoNotCompose(t *testing.T) {
	for _, args := range [][]string{
		{"--json"},

		{"setup"},
		{"extra", "value"},
	} {
		t.Run(fmt.Sprintf("%q", args), func(t *testing.T) {
			composer := &setupCLIFakeComposer{}
			var stdout, stderr bytes.Buffer
			code := runSetupCommand(
				args,
				strings.NewReader(""),
				&stdout,
				&stderr,
				composer,
			)
			if code != 2 || stdout.Len() != 0 ||
				stderr.String() != expectedCommandUsage("setup", args) ||
				composer.calls != 0 {
				t.Fatalf(
					"result = %d/%q/%q compose:%d",
					code,
					stdout.String(),
					stderr.String(),
					composer.calls,
				)
			}
		})
	}
}

func TestSetupFailuresAreContainedAndCleanupRuns(t *testing.T) {
	const sentinel = "SENTINEL_PRIVATE_SETUP_DETAIL"
	facts := setupCLIPlatformFacts(t)
	for _, test := range []struct {
		name            string
		composer        *setupCLIFakeComposer
		wantStdoutEmpty bool
	}{
		{
			name: "composition",
			composer: &setupCLIFakeComposer{
				err: errors.New(sentinel),
			},
			wantStdoutEmpty: true,
		},
		{
			name: "account check",
			composer: &setupCLIFakeComposer{
				service: &setupCLIFakeService{errAt: "account_ready"},
			},
			wantStdoutEmpty: true,
		},
		{
			name: "platform plan",
			composer: &setupCLIFakeComposer{
				service: &setupCLIFakeService{
					accountReadiness: []bool{true},
					inspections:      []hermes.InspectResult{facts.absent},
					errAt:            "platform_plan",
				},
				interaction: &setupCLIFakeInteraction{
					output: io.Discard,
				},
				interactive: true,
			},
		},
		{
			name: "platform apply",
			composer: &setupCLIFakeComposer{
				service: &setupCLIFakeService{
					accountReadiness: []bool{true},
					inspections:      []hermes.InspectResult{facts.absent},
					plan:             facts.plan,
					errAt:            "platform_apply",
				},
				interaction: &setupCLIFakeInteraction{
					output: io.Discard, responses: [][]byte{[]byte("yes")},
				},
				interactive: true,
			},
		},
		{
			name: "service start",
			composer: &setupCLIFakeComposer{
				service: &setupCLIFakeService{
					accountReadiness: []bool{true},
					inspections:      []hermes.InspectResult{facts.ready},
					statuses: []w8runtime.LifecycleStatus{
						w8runtime.StatusInstalledLoadedNotRunning,
					},
					errAt: "service_start",
				},
				interaction: &setupCLIFakeInteraction{
					output: io.Discard, responses: [][]byte{[]byte("yes")},
				},
				interactive: true,
			},
		},
		{
			name:            "nil service",
			composer:        &setupCLIFakeComposer{},
			wantStdoutEmpty: true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := runSetupCommand(
				nil,
				strings.NewReader(""),
				&stdout,
				&stderr,
				test.composer,
			)
			if code != 1 || (test.wantStdoutEmpty && stdout.Len() != 0) ||
				stderr.String() != "w8ro: setup_unavailable\n" ||
				strings.Contains(stdout.String(), sentinel) ||
				strings.Contains(stderr.String(), sentinel) ||
				strings.Contains(stderr.String(), "/private/") ||
				strings.Contains(stderr.String(), "credential") ||
				test.composer.cleanup != 1 {
				t.Fatalf(
					"result = %d/%q/%q cleanup:%d",
					code,
					stdout.String(),
					stderr.String(),
					test.composer.cleanup,
				)
			}
		})
	}
}

func TestBuiltBinarySetupNonTTYIsSafeAndReadOnly(t *testing.T) {
	binary := buildBinary(t, "")
	home := accountCLITestHome(t)
	environment := replaceEnvironmentValue(os.Environ(), "HOME", home)
	environment = replaceEnvironmentValue(environment, "XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	environment = removeEnvironmentValue(environment, "OPENCODE_CONFIG_DIR")
	before := captureProcessTree(t, home)
	code, stdout, stderr := runBinary(
		t,
		binary,
		[]string{"setup"},
		t.TempDir(),
		environment,
	)
	wantOut := `setup account action_required next="w8ro account add google-gemini --kind personal"` + "\n" +
		`setup platform detected id=hermes state=action_required next="w8ro platform setup hermes"` + "\n" +
		`setup platform detected id=openclaw state=blocked next="w8ro platform status openclaw"` + "\n" +
		`setup platform detected id=opencode state=blocked next="w8ro platform status opencode"` + "\n" +
		"setup incomplete\n"
	if code != 1 || stdout != wantOut ||
		stderr != "w8ro: setup_action_required\n" {
		t.Fatalf("result = %d/%q/%q", code, stdout, stderr)
	}
	if after := captureProcessTree(t, home); !reflect.DeepEqual(before, after) {
		t.Fatal("non-TTY setup mutated HOME")
	}
}

func TestProductionSetupComposerRejectsInvalidContextAndNonTTYHasNoInteraction(
	t *testing.T,
) {
	if service, interaction, interactive, cleanup, err :=
		(productionSetupComposer{}).Compose(nil, strings.NewReader(""), io.Discard); service != nil || interaction != nil || interactive || cleanup != nil ||
		!errors.Is(err, errSetupComposition) {
		t.Fatalf(
			"nil context = %#v/%#v/%t/%#v/%v",
			service,
			interaction,
			interactive,
			cleanup,
			err,
		)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if service, interaction, interactive, cleanup, err :=
		(productionSetupComposer{}).Compose(
			ctx,
			strings.NewReader(""),
			io.Discard,
		); service != nil || interaction != nil || interactive || cleanup != nil ||
		!errors.Is(err, errSetupComposition) {
		t.Fatalf(
			"canceled context = %#v/%#v/%t/%#v/%v",
			service,
			interaction,
			interactive,
			cleanup,
			err,
		)
	}
}

type setupCLIPlatformFixture struct {
	absent hermes.InspectResult
	ready  hermes.InspectResult
	plan   hermes.Plan
}

func TestSetupPlatformReadinessTable(t *testing.T) {
	fallback := app.PlatformHostFallbackNoBypass
	for _, tc := range []struct {
		name        string
		inspection  app.PlatformInspection
		wantReady   bool
		wantBlocked bool
		wantErr     bool
		wantState   string
		wantNext    platformAction
	}{
		{
			name: "absent_config_unblocked",
			inspection: platformCLIInspectionFixture{view: app.PlatformInspectionView{
				PlatformID:         hermes.PlatformID,
				Presence:           app.PlatformPresenceAbsent,
				EndpointVisibility: app.PlatformEndpointAbsent,
			}},
			wantState: "action_required",
			wantNext:  platformActionSetup,
		},
		{
			name: "present_config_endpoint_absent_unblocked",
			inspection: platformCLIInspectionFixture{view: app.PlatformInspectionView{
				PlatformID:         hermes.PlatformID,
				Presence:           app.PlatformPresencePresent,
				EndpointVisibility: app.PlatformEndpointAbsent,
				HostFallback:       &fallback,
			}},
			wantState: "action_required",
			wantNext:  platformActionRepair,
		},
		{
			name: "absent_blocked",
			inspection: platformCLIInspectionFixture{view: app.PlatformInspectionView{
				PlatformID:            hermes.PlatformID,
				Presence:              app.PlatformPresenceAbsent,
				EndpointVisibility:    app.PlatformEndpointAbsent,
				ConnectedActionReason: app.PlatformActionModelsUnavailable,
			}},
			wantBlocked: true,
			wantState:   "blocked",
			wantNext:    platformActionStatus,
		},
		{
			name: "visible_unblocked",
			inspection: platformCLIInspectionFixture{view: app.PlatformInspectionView{
				PlatformID:         hermes.PlatformID,
				Presence:           app.PlatformPresencePresent,
				EndpointVisibility: app.PlatformEndpointVisible,
				HostFallback:       &fallback,
			}},
			wantReady: true,
			wantState: "ready",
			wantNext:  platformActionStatus,
		},
		{
			name: "visible_with_connected_reason_stays_ready",
			inspection: platformCLIInspectionFixture{view: app.PlatformInspectionView{
				PlatformID:            hermes.PlatformID,
				Presence:              app.PlatformPresencePresent,
				EndpointVisibility:    app.PlatformEndpointVisible,
				HostFallback:          &fallback,
				ConnectedActionReason: app.PlatformActionUnsupportedConfigFormat,
			}},
			wantReady: true,
			wantState: "ready",
			wantNext:  platformActionStatus,
		},
		{
			name: "misconfigured_unblocked",
			inspection: platformCLIInspectionFixture{view: app.PlatformInspectionView{
				PlatformID:         hermes.PlatformID,
				Presence:           app.PlatformPresencePresent,
				EndpointVisibility: app.PlatformEndpointMisconfigured,
				HostFallback:       &fallback,
				ConnectionIssue:    app.PlatformIssueKeyMismatch,
			}},
			wantState: "action_required",
			wantNext:  platformActionRepair,
		},
		{
			name: "misconfigured_blocked_reason",
			inspection: platformCLIInspectionFixture{view: app.PlatformInspectionView{
				PlatformID:            hermes.PlatformID,
				Presence:              app.PlatformPresencePresent,
				EndpointVisibility:    app.PlatformEndpointMisconfigured,
				HostFallback:          &fallback,
				ConnectionIssue:       app.PlatformIssueKeyMismatch,
				ConnectedActionReason: app.PlatformActionUnsupportedConfigFormat,
			}},
			wantBlocked: true,
			wantState:   "blocked",
			wantNext:    platformActionStatus,
		},
		{
			name: "misconfigured_blocked_config_unsafe",
			inspection: platformCLIInspectionFixture{view: app.PlatformInspectionView{
				PlatformID:         hermes.PlatformID,
				Presence:           app.PlatformPresencePresent,
				EndpointVisibility: app.PlatformEndpointMisconfigured,
				ConnectionIssue:    app.PlatformIssueConfigUnsafe,
			}},
			wantBlocked: true,
			wantState:   "blocked",
			wantNext:    platformActionStatus,
		},
		{
			name:        "invalid_inspection",
			inspection:  nil,
			wantErr:     true,
			wantBlocked: true,
			wantState:   "blocked",
			wantNext:    platformActionStatus,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ready, blocked, err := setupPlatformReadiness(tc.inspection)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr=%v", err, tc.wantErr)
			}
			if !tc.wantErr && (ready != tc.wantReady || blocked != tc.wantBlocked) {
				t.Fatalf("readiness = ready:%v blocked:%v, want ready:%v blocked:%v", ready, blocked, tc.wantReady, tc.wantBlocked)
			}
			descriptor := hermes.PlatformRegistration().Descriptor
			service := &setupCLIFakeService{
				descriptors:     []app.PlatformDescriptor{descriptor},
				inspectionsByID: map[string][]app.PlatformInspection{descriptor.ID: {tc.inspection}},
			}
			candidates, detectErr := detectSetupPlatformCandidates(context.Background(), service)
			if detectErr != nil || len(candidates) != 1 {
				t.Fatalf("detectSetupPlatformCandidates = %+v, %v", candidates, detectErr)
			}
			if candidates[0].state != tc.wantState || candidates[0].nextAction != tc.wantNext ||
				candidates[0].blocked != tc.wantBlocked || candidates[0].ready != tc.wantReady {
				t.Fatalf("candidate = %+v, want state=%s next=%s ready=%v blocked=%v",
					candidates[0], tc.wantState, tc.wantNext, tc.wantReady, tc.wantBlocked)
			}
		})
	}

	// Interactive Hermes setup emits clean plan line without SOUL suffixes or session prompts.
	facts := setupCLIPlatformFacts(t)
	service := &setupCLIFakeService{
		accountReadiness: []bool{true, true},
		inspections:      []hermes.InspectResult{facts.absent, facts.ready},
		plan:             facts.plan,
		applyResult: hermes.ApplyResult{
			Status:             hermes.ApplyChanged,
			EndpointVisibility: hermes.EndpointVisible,
			PlatformKeyAction:  hermes.PlatformKeyReused,
		},
		statuses: []w8runtime.LifecycleStatus{w8runtime.StatusInstalledLoadedRunning},
	}
	var out, stderr bytes.Buffer
	interaction := &setupCLIFakeInteraction{output: &out, responses: [][]byte{[]byte("yes")}}
	code := runSetupCommand(nil, strings.NewReader(""), &out, &stderr, &setupCLIFakeComposer{service: service, interaction: interaction, interactive: true})
	want := "setup account ready\n" +
		"setup platform action_required id=hermes\n" +
		"Hermes Agent setup is required.\n" +
		"setup platform plan id=hermes desired=connected endpoint=w8ro.com operation=ensure key=ensure_present\n" +
		"Apply Hermes Agent setup? Type yes to continue.\n" +
		"setup platform ready id=hermes\n" +
		"setup platform ready\n" +
		"setup service ready\n" +
		"setup complete\n"
	if code != 0 || stderr.Len() != 0 || out.String() != want {
		t.Fatalf("interactive hermes setup = %d/%q/%q, want %q", code, out.String(), stderr.String(), want)
	}
}

func setupCLIPlatformFacts(t *testing.T) setupCLIPlatformFixture {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	adapter, err := hermes.New()
	if err != nil {
		t.Fatal(err)
	}
	absent, err := adapter.Inspect(context.Background())
	if err != nil || !absent.IsAbsent() {
		t.Fatalf("absent inspect = %#v/%v", absent, err)
	}
	plan, err := adapter.Plan(absent, hermes.DesiredConnected)
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(home, ".hermes")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	content := []byte(
		"providers:\n" +
			"  w8ro.com:\n" +
			"    api: http://127.0.0.1:8765/v1\n" +
			"    api_key: SENTINEL_PLATFORM_KEY\n" +
			"    transport: chat_completions\n",
	)
	if err := os.WriteFile(
		filepath.Join(root, "config.yaml"),
		content,
		0o600,
	); err != nil {
		t.Fatal(err)
	}
	ready, err := adapter.Inspect(context.Background())
	if err != nil {
		t.Fatalf("ready inspect = %#v/%v", ready, err)
	}
	readyCheck, _, readyErr := setupPlatformReadiness(ready)
	if readyErr != nil || !readyCheck {
		t.Fatalf("ready inspect = %#v/%v", ready, err)
	}
	return setupCLIPlatformFixture{absent: absent, ready: ready, plan: plan}
}

func TestSetupVisibleHermesStaysReadyWithSoulFilePresent(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	adapter, err := hermes.New()
	if err != nil {
		t.Fatal(err)
	}
	configDir := filepath.Join(home, ".hermes")
	if err := os.Mkdir(configDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(
		filepath.Join(configDir, "config.yaml"),
		[]byte("providers:\n  w8ro.com:\n    api: http://127.0.0.1:8765/v1\n    api_key: SENTINEL_SETUP_KEY\n    transport: chat_completions\n"),
		0o600,
	); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(
		filepath.Join(configDir, "SOUL.md"),
		[]byte("You are a capable AI assistant configured by the user. Use the available tools when helpful.\n"),
		0o600,
	); err != nil {
		t.Fatal(err)
	}
	inspected, err := adapter.Inspect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	ready, blocked, err := setupPlatformReadiness(inspected)
	if err != nil || blocked || !ready {
		t.Fatalf("visible readiness = ready:%v blocked:%v err:%v", ready, blocked, err)
	}

	service := &setupCLIFakeService{
		accountReadiness: []bool{true},
		inspections:      []hermes.InspectResult{inspected},
		statuses:         []w8runtime.LifecycleStatus{w8runtime.StatusInstalledLoadedRunning},
	}
	var stdout, stderr bytes.Buffer
	code := runSetupCommand(
		nil, strings.NewReader(""), &stdout, &stderr,
		&setupCLIFakeComposer{service: service},
	)
	want := "setup account ready\n" +
		`setup platform detected id=hermes state=ready next="w8ro platform status hermes"` + "\n" +
		"setup platform ready\n" +
		"setup service ready\n" +
		"setup complete\n"
	if code != 0 || stdout.String() != want || stderr.Len() != 0 {
		t.Fatalf("visible custom = %d/%q/%q want %q", code, stdout.String(), stderr.String(), want)
	}
}

// realPlatformSetupService uses production platform operations with test
// fixtures for the account and service steps.
type realPlatformSetupService struct {
	composed *composedPlatformService
	setupCLIFakeService
}

func (service *realPlatformSetupService) InspectPlatform(
	ctx context.Context,
	platformID string,
) (app.PlatformInspection, error) {
	return service.composed.service.Inspect(ctx, platformID)
}

func (service *realPlatformSetupService) PlanPlatform(
	platformID string,
	inspected app.PlatformInspection,
) (app.PlatformPlan, error) {
	return service.composed.service.Plan(
		platformID,
		inspected,
		app.PlatformDesiredConnected,
	)
}

func (service *realPlatformSetupService) ApplyPlatform(
	ctx context.Context,
	platformID string,
	plan app.PlatformPlan,
) (app.PlatformApplyResult, error) {
	runtime := productionSetupRuntime{platform: service.composed.service}
	return runtime.ApplyPlatform(ctx, platformID, plan)
}

func (service *realPlatformSetupService) PlatformDescriptors() []app.PlatformDescriptor {
	return service.composed.service.Descriptors()
}

// setupEphemeralPlatformCoordinator lends an adapter-generated key only for
// the callback lifetime. It intentionally has no persistence surface so the
// setup test below can isolate target-filesystem mutation.
type setupEphemeralPlatformCoordinator struct{}

func (setupEphemeralPlatformCoordinator) WithGatewayKey(
	_ context.Context,
	_ string,
	validate func(*app.PlatformGatewayKey) error,
	generate func() (*app.PlatformGatewayKey, error),
	apply func(*app.PlatformGatewayKey, app.PlatformCredentialAction) error,
) (app.PlatformCredentialAction, error) {
	key, err := generate()
	if err != nil {
		return "", err
	}
	defer key.Dispose()
	if err := validate(key); err != nil {
		return "", err
	}
	if err := apply(key, app.PlatformCredentialGenerated); err != nil {
		return "", err
	}
	return app.PlatformCredentialGenerated, nil
}

func (setupEphemeralPlatformCoordinator) RemoveGatewayKeyAfter(
	_ context.Context,
	_ string,
	remove func() error,
) (app.PlatformCredentialAction, error) {
	if err := remove(); err != nil {
		return "", err
	}
	return app.PlatformCredentialUnchanged, nil
}

type setupTestModelResolver struct{}

func (setupTestModelResolver) ResolveModelSnapshot(context.Context) (platforms.ModelSnapshot, error) {
	return platforms.ModelSnapshot{
		Available: true,
		Models: []platforms.ModelDescriptor{
			{ID: "w8ro.com", Name: "w8ro.com"},
		},
	}, nil
}

func TestSetupMissingOpenClawBinaryFailsClosedWithoutTargetMutation(t *testing.T) {
	targetRoot := platformServiceHarnessHome(t)
	t.Setenv("HOME", targetRoot)
	configPath := filepath.Join(targetRoot, "openclaw.json")
	emptyPath := t.TempDir()
	t.Setenv("OPENCLAW_CONFIG_PATH", configPath)
	t.Setenv("PATH", emptyPath)
	before := captureProcessTree(t, targetRoot)

	registry, err := platforms.NewRegistryWithModelResolver(targetRoot, setupTestModelResolver{})
	if err != nil {
		t.Fatal(err)
	}
	platformService, err := app.NewPlatformService(
		registry,
		setupEphemeralPlatformCoordinator{},
	)
	if err != nil {
		t.Fatal(err)
	}
	service := &realPlatformSetupService{
		composed: &composedPlatformService{
			service:    platformService,
			platformID: openclaw.PlatformID,
		},
		setupCLIFakeService: setupCLIFakeService{
			accountReadiness: []bool{true},
		},
	}
	var stdout, stderr bytes.Buffer
	interaction := &setupCLIFakeInteraction{
		output:       &stdout,
		responses:    [][]byte{[]byte("yes")},
		selectionSet: true,
		selection: setupPlatformSelection{
			SelectedIDs: []string{openclaw.PlatformID},
		},
	}
	code := runSetupCommand(
		nil,
		strings.NewReader(""),
		&stdout,
		&stderr,
		&setupCLIFakeComposer{
			service: service, interaction: interaction, interactive: true,
		},
	)
	wantOut := "setup account ready\n" +
		"setup platform action_required id=openclaw\n" +
		"OpenClaw setup is required.\n" +
		"setup platform plan id=openclaw desired=connected endpoint=w8ro.com operation=ensure key=ensure_present\n" +
		"Apply OpenClaw setup? Type yes to continue.\n"
	if code != 1 || stdout.String() != wantOut ||
		stderr.String() != "w8ro: openclaw_cli_unavailable\n" {
		t.Fatalf("result = %d/%q/%q", code, stdout.String(), stderr.String())
	}
	if after := captureProcessTree(t, targetRoot); !reflect.DeepEqual(before, after) {
		t.Fatalf("target filesystem mutated: before=%v after=%v", before, after)
	}
	if _, err := os.Stat(configPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("target config exists: %v", err)
	}
	for _, forbidden := range []string{
		configPath,
		"SENTINEL",
		"credential",
		"apiKey",
		"private",
	} {
		if strings.Contains(stdout.String(), forbidden) ||
			strings.Contains(stderr.String(), forbidden) {
			t.Fatalf("secret/private detail %q escaped: %q/%q", forbidden, stdout.String(), stderr.String())
		}
	}
}

func TestValidSetupPlatformPlanClosedWorld(t *testing.T) {
	connected := hermes.Plan{
		DesiredState: hermes.DesiredConnected,
		Disposition:  hermes.PlanReconcileRequired,
		Endpoint: hermes.DesiredEndpoint{
			Operation:   hermes.EndpointEnsure,
			PlatformKey: hermes.PlatformKeyEnsurePresent,
			Provider: hermes.ProviderSnapshot{
				ID:      hermes.CustomEndpointName,
				Type:    hermes.DesiredProviderType,
				BaseURL: "http://127.0.0.1:8765/v1",
			},
		},
	}
	if !validSetupPlatformPlan(connected, hermes.PlatformID, hermes.CustomEndpointName) {
		t.Fatal("valid connected setup plan rejected")
	}
	disconnected := hermes.Plan{
		DesiredState: hermes.DesiredDisconnected,
		Disposition:  hermes.PlanReconcileRequired,
		Endpoint: hermes.DesiredEndpoint{
			Operation:   hermes.EndpointRemove,
			PlatformKey: hermes.PlatformKeyRemoveWithEndpoint,
			Provider:    hermes.ProviderSnapshot{ID: hermes.CustomEndpointName},
		},
	}
	if validSetupPlatformPlan(disconnected, hermes.PlatformID, hermes.CustomEndpointName) {
		t.Fatal("disconnected plan accepted by setup plan validator")
	}
	if validSetupPlatformPlan(nil, hermes.PlatformID, hermes.CustomEndpointName) {
		t.Fatal("nil plan accepted by setup plan validator")
	}
}

func TestWriteSetupPlatformApplyErrorPrefixNeutral(t *testing.T) {
	suffixes := []struct {
		suffix  string
		isExact bool
	}{
		{"_inspect_invalid", false},
		{"_inspect_too_large", false},
		{"_inspect_unavailable", false},
		{"_inspect_unsupported", false},
		{"_plan_invalid", false},
		{"_apply_invalid", false},
		{"_apply_stale", false},
		{"_apply_unavailable", false},
		{"_apply_unsupported", false},
		{"_apply_verification_failed", false},
		{"_apply_uncertain", false},
		{"_apply_partial_mutation", true},
		{"_validation_unavailable", true},
		{"_home_missing", true},
		{"_home_unsafe", true},
		{"_directory_unsafe", true},
	}
	if len(suffixes) != 16 {
		t.Fatalf("expected exact 16 suffixes, got %d", len(suffixes))
	}

	prefixes := []string{"hermes", "openclaw", "synthetic"}
	for _, p := range prefixes {
		for _, s := range suffixes {
			codeStr := p + s.suffix
			t.Run(codeStr, func(t *testing.T) {
				pe, perr := app.NewPlatformError(app.PlatformErrorCode(codeStr), nil)
				if perr != nil {
					t.Fatalf("NewPlatformError(%q): %v", codeStr, perr)
				}
				var buf bytes.Buffer
				gotCode := writeSetupPlatformApplyError(&buf, pe)
				wantText := "w8ro: setup_unavailable\n"
				if s.isExact {
					wantText = "w8ro: " + codeStr + "\n"
				}
				if gotCode != 1 || buf.String() != wantText {
					t.Errorf("writeSetupPlatformApplyError(%q) = code:%d text:%q want code:1 text:%q",
						codeStr, gotCode, buf.String(), wantText)
				}
			})
		}
	}

	// Non-PlatformError
	t.Run("non_platform_error", func(t *testing.T) {
		var buf bytes.Buffer
		gotCode := writeSetupPlatformApplyError(&buf, errors.New("arbitrary error"))
		if gotCode != 1 || buf.String() != "w8ro: setup_unavailable\n" {
			t.Errorf("writeSetupPlatformApplyError(generic) = code:%d text:%q want 1, w8ro: setup_unavailable\n",
				gotCode, buf.String())
		}
	})

	// Nil error
	t.Run("nil_error", func(t *testing.T) {
		var buf bytes.Buffer
		gotCode := writeSetupPlatformApplyError(&buf, nil)
		if gotCode != 1 || buf.String() != "w8ro: setup_unavailable\n" {
			t.Errorf("writeSetupPlatformApplyError(nil) = code:%d text:%q want 1, w8ro: setup_unavailable\n",
				gotCode, buf.String())
		}
	})
}

func cliContractReadySetup(t *testing.T) *setupCLIFakeComposer {
	return &setupCLIFakeComposer{service: &setupCLIFakeService{
		accountReadiness: []bool{true}, inspections: []hermes.InspectResult{setupCLIPlatformFacts(t).ready},
		statuses: []w8runtime.LifecycleStatus{w8runtime.StatusInstalledLoadedRunning},
	}}
}

func TestSetupActionReasonPreservesReadyAndBlocksRequiredMutation(t *testing.T) {
	for _, state := range []string{"ready", "absent", "misconfigured", "unknown"} {
		t.Run(state, func(t *testing.T) {
			descriptor := app.PlatformDescriptor{ID: "synthetic", DisplayName: "Synthetic", CustomEndpointName: "w8ro.com", Protocol: "openai-compatible", Capabilities: []app.PlatformCapability{app.PlatformCapabilityInspect, app.PlatformCapabilityPlan, app.PlatformCapabilityApply}}
			view := app.PlatformInspectionView{PlatformID: descriptor.ID, Presence: app.PlatformPresencePresent, EndpointVisibility: app.PlatformEndpointVisible, ConnectedActionReason: app.PlatformActionUnsupportedConfigFormat, DisconnectedActionReason: app.PlatformActionUnsupportedConfigFormat}
			switch state {
			case "absent":
				view.Presence = app.PlatformPresenceAbsent
				view.EndpointVisibility = app.PlatformEndpointAbsent
			case "misconfigured":
				view.EndpointVisibility = app.PlatformEndpointMisconfigured
				view.ConnectionIssue = app.PlatformIssueKeyMismatch
			case "unknown":
				view.ConnectedActionReason = "SENTINEL_PRIVATE_KEY /private/config"
			}
			service := &setupCLIFakeService{descriptors: []app.PlatformDescriptor{descriptor}, inspectionsByID: map[string][]app.PlatformInspection{descriptor.ID: {platformCLIInspectionFixture{view: view}}}}
			candidates, err := detectSetupPlatformCandidates(context.Background(), service)
			if err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			err = writeNonTTYSetupPlatforms(&out, candidates)
			wantState := "blocked"
			if state == "ready" {
				wantState = "ready"
			}
			want := `setup platform detected id=synthetic state=` + wantState + ` next="w8ro platform status synthetic"` + "\n"
			if err != nil || out.String() != want || service.planCalls != 0 || service.applyCalls != 0 {
				t.Fatalf("out=%q err=%v", out.String(), err)
			}
		})
	}
}

func (service *setupCLIFakeService) AcquireService(context.Context) (func() error, error) {
	return func() error { return nil }, nil
}

type setupEmptyDescriptorService struct {
	*setupCLIFakeService
}

func (setupEmptyDescriptorService) PlatformDescriptors() []app.PlatformDescriptor {
	return nil
}

type setupCLIInteractionOnly struct {
	inner app.SetupInteraction
}

func (interaction setupCLIInteractionOnly) Present(ctx context.Context, presentation app.SetupPresentation) error {
	return interaction.inner.Present(ctx, presentation)
}

func (interaction setupCLIInteractionOnly) ReadInput(ctx context.Context, request app.SetupInputRequest) ([]byte, error) {
	return interaction.inner.ReadInput(ctx, request)
}

type setupFailAfterWriter struct {
	buf          bytes.Buffer
	succeedCalls int
	calls        int
}

func (writer *setupFailAfterWriter) Write(p []byte) (int, error) {
	writer.calls++
	if writer.calls > writer.succeedCalls {
		return 0, errors.New("SENTINEL_SETUP_WRITE_ERROR")
	}
	return writer.buf.Write(p)
}

func TestExecuteSetupInteractiveCandidateSelectionAndBlockedHandling(t *testing.T) {
	alphaAbsent := setupCLITestInspectionFor("alpha", app.PlatformPresenceAbsent, app.PlatformEndpointAbsent)
	alphaReady := setupCLITestInspectionFor("alpha", app.PlatformPresencePresent, app.PlatformEndpointVisible)
	betaBlocked := setupCLITestInspectionFor("beta", app.PlatformPresencePresent, app.PlatformEndpointVisible)
	betaBlockedView := betaBlocked.View()
	betaBlockedView.ConnectedActionReason = app.PlatformActionModelsUnavailable
	betaBlockedView.EndpointVisibility = app.PlatformEndpointAbsent
	betaBlocked = setupCLITestInspection{view: betaBlockedView}
	gammaAbsent := setupCLITestInspectionFor("gamma", app.PlatformPresenceAbsent, app.PlatformEndpointAbsent)
	gammaReady := setupCLITestInspectionFor("gamma", app.PlatformPresencePresent, app.PlatformEndpointVisible)

	makeDescriptors := func() []app.PlatformDescriptor {
		return []app.PlatformDescriptor{
			setupCLITestDescriptor("alpha", "Alpha Platform"),
			setupCLITestDescriptor("beta", "Beta Platform"),
			setupCLITestDescriptor("gamma", "Gamma Platform"),
		}
	}

	t.Run("blocked_only_selected", func(t *testing.T) {
		service := &setupCLIFakeService{
			accountReadiness: []bool{true},
			descriptors:      makeDescriptors(),
			inspectionsByID: map[string][]app.PlatformInspection{
				"alpha": {alphaAbsent},
				"beta":  {betaBlocked},
				"gamma": {gammaAbsent},
			},
		}
		var stdout, stderr bytes.Buffer
		interaction := &setupCLIFakeInteraction{
			output:       &stdout,
			selectionSet: true,
			selection:    setupPlatformSelection{SelectedIDs: []string{"beta"}},
		}
		code := executeSetup(context.Background(), service, interaction, true, &stdout, &stderr)
		wantOut := "setup account ready\n" +
			"setup platform action_required id=beta\n" +
			"Beta Platform setup is unavailable; run 'w8ro platform status beta'.\n" +
			"setup incomplete\n"
		if code != 1 || stdout.String() != wantOut || stderr.String() != "w8ro: setup_unavailable\n" {
			t.Fatalf("blocked only = %d/%q/%q", code, stdout.String(), stderr.String())
		}
		if service.planCalls != 0 || service.applyCalls != 0 || service.installCalls != 0 || service.startCalls != 0 {
			t.Fatalf("blocked selection triggered unexpected calls: %+v", service.calls)
		}
	})

	t.Run("blocked_and_healthy_selected_in_reverse_order", func(t *testing.T) {
		service := &setupCLIFakeService{
			accountReadiness: []bool{true},
			descriptors:      makeDescriptors(),
			inspectionsByID: map[string][]app.PlatformInspection{
				"alpha": {alphaAbsent},
				"beta":  {betaBlocked},
				"gamma": {gammaAbsent, gammaReady},
			},
			plansByID: map[string]app.PlatformPlan{
				"gamma": setupCLITestConnectedPlan("gamma"),
			},
			applyResultsByID: map[string]app.PlatformApplyResult{
				"gamma": {
					PlatformID:         "gamma",
					Status:             app.PlatformApplyChanged,
					EndpointVisibility: app.PlatformEndpointVisible,
					CredentialAction:   app.PlatformCredentialGenerated,
				},
			},
		}
		var stdout, stderr bytes.Buffer
		interaction := &setupCLIFakeInteraction{
			output:       &stdout,
			responses:    [][]byte{[]byte("yes")},
			selectionSet: true,
			selection:    setupPlatformSelection{SelectedIDs: []string{"gamma", "beta"}},
		}
		code := executeSetup(context.Background(), service, interaction, true, &stdout, &stderr)
		wantOut := "setup account ready\n" +
			"setup platform action_required id=beta\n" +
			"Beta Platform setup is unavailable; run 'w8ro platform status beta'.\n" +
			"setup platform action_required id=gamma\n" +
			"Gamma Platform setup is required.\n" +
			"setup platform plan id=gamma desired=connected endpoint=w8ro.com operation=ensure key=ensure_present\n" +
			"Apply Gamma Platform setup? Type yes to continue.\n" +
			"setup platform ready id=gamma\n" +
			"setup incomplete\n"
		wantPlatformCalls := []string{
			"inspect:alpha", "inspect:beta", "inspect:gamma",
			"plan:gamma", "apply:gamma", "inspect:gamma",
		}
		if code != 1 || stdout.String() != wantOut || stderr.String() != "w8ro: setup_unavailable\n" ||
			!reflect.DeepEqual(service.platformCalls, wantPlatformCalls) ||
			!reflect.DeepEqual(service.calls, []string{
				"account_ready", "platform_inspect", "platform_inspect", "platform_inspect",
				"platform_plan", "platform_apply", "platform_inspect",
			}) {
			t.Fatalf("blocked+healthy = %d/%q/%q calls=%v platform=%v", code, stdout.String(), stderr.String(), service.calls, service.platformCalls)
		}
	})

	t.Run("blocked_present_error_stops_before_later_selected", func(t *testing.T) {
		service := &setupCLIFakeService{
			accountReadiness: []bool{true},
			descriptors:      makeDescriptors(),
			inspectionsByID: map[string][]app.PlatformInspection{
				"alpha": {alphaAbsent},
				"beta":  {betaBlocked},
				"gamma": {gammaAbsent},
			},
		}
		var stdout, stderr bytes.Buffer
		interaction := &setupCLIFakeInteraction{
			output:        &stdout,
			presentFailAt: 1,
			selectionSet:  true,
			selection:     setupPlatformSelection{SelectedIDs: []string{"beta", "gamma"}},
		}
		code := executeSetup(context.Background(), service, interaction, true, &stdout, &stderr)
		if code != 1 || stdout.String() != "setup account ready\nsetup platform action_required id=beta\n" ||
			stderr.String() != "w8ro: setup_unavailable\n" || service.planCalls != 0 || service.applyCalls != 0 {
			t.Fatalf("blocked present fail = %d/%q/%q", code, stdout.String(), stderr.String())
		}
	})

	t.Run("first_selected_candidate_failure_stops_loop", func(t *testing.T) {
		service := &setupCLIFakeService{
			accountReadiness: []bool{true},
			descriptors:      makeDescriptors(),
			inspectionsByID: map[string][]app.PlatformInspection{
				"alpha": {alphaAbsent},
				"beta":  {betaBlocked},
				"gamma": {gammaAbsent},
			},
			plansByID: map[string]app.PlatformPlan{
				"alpha": setupCLITestConnectedPlan("alpha"),
			},
		}
		var stdout, stderr bytes.Buffer
		interaction := &setupCLIFakeInteraction{
			output:       &stdout,
			responses:    [][]byte{[]byte("no")},
			selectionSet: true,
			selection:    setupPlatformSelection{SelectedIDs: []string{"alpha", "gamma"}},
		}
		code := executeSetup(context.Background(), service, interaction, true, &stdout, &stderr)
		if code != 1 || stderr.String() != "w8ro: setup_unavailable\n" ||
			!reflect.DeepEqual(service.platformCalls, []string{"inspect:alpha", "inspect:beta", "inspect:gamma", "plan:alpha"}) {
			t.Fatalf("first fail = %d/%q/%q platform=%v", code, stdout.String(), stderr.String(), service.platformCalls)
		}
	})

	t.Run("multiple_unblocked_selected_follow_descriptor_order_and_skip_unselected", func(t *testing.T) {
		service := &setupCLIFakeService{
			accountReadiness: []bool{true, true},
			descriptors:      makeDescriptors(),
			inspectionsByID: map[string][]app.PlatformInspection{
				"alpha": {alphaAbsent, alphaReady},
				"beta":  {betaBlocked},
				"gamma": {gammaAbsent, gammaReady},
			},
			plansByID: map[string]app.PlatformPlan{
				"alpha": setupCLITestConnectedPlan("alpha"),
				"gamma": setupCLITestConnectedPlan("gamma"),
			},
			applyResultsByID: map[string]app.PlatformApplyResult{
				"alpha": {PlatformID: "alpha", Status: app.PlatformApplyChanged, EndpointVisibility: app.PlatformEndpointVisible, CredentialAction: app.PlatformCredentialGenerated},
				"gamma": {PlatformID: "gamma", Status: app.PlatformApplyChanged, EndpointVisibility: app.PlatformEndpointVisible, CredentialAction: app.PlatformCredentialGenerated},
			},
			statuses: []w8runtime.LifecycleStatus{w8runtime.StatusInstalledLoadedRunning},
		}
		var stdout, stderr bytes.Buffer
		interaction := &setupCLIFakeInteraction{
			output:       &stdout,
			responses:    [][]byte{[]byte("yes"), []byte("yes")},
			selectionSet: true,
			selection:    setupPlatformSelection{SelectedIDs: []string{"gamma", "alpha"}},
		}
		code := executeSetup(context.Background(), service, interaction, true, &stdout, &stderr)
		wantPlatformCalls := []string{
			"inspect:alpha", "inspect:beta", "inspect:gamma",
			"plan:alpha", "apply:alpha", "inspect:alpha",
			"plan:gamma", "apply:gamma", "inspect:gamma",
		}
		if code != 0 || stderr.Len() != 0 || !reflect.DeepEqual(service.platformCalls, wantPlatformCalls) ||
			!strings.HasSuffix(stdout.String(), "setup platform ready id=alpha\nsetup platform action_required id=gamma\nGamma Platform setup is required.\nsetup platform plan id=gamma desired=connected endpoint=w8ro.com operation=ensure key=ensure_present\nApply Gamma Platform setup? Type yes to continue.\nsetup platform ready id=gamma\nsetup platform ready\nsetup service ready\nsetup complete\n") {
			t.Fatalf("multi selected = %d/%q/%q platform=%v", code, stdout.String(), stderr.String(), service.platformCalls)
		}
	})
}

func TestExecuteSetupEarlyReturnsStepOrderAndWriteFailures(t *testing.T) {
	facts := setupCLIPlatformFacts(t)

	// Guard checks in runSetupCommand.
	var outBuf, errBuf bytes.Buffer
	if code := runSetupCommand(nil, nil, &outBuf, &errBuf, &setupCLIFakeComposer{}); code != 1 || outBuf.Len() != 0 || errBuf.Len() != 0 {
		t.Fatalf("nil stdin = %d/%q/%q", code, outBuf.String(), errBuf.String())
	}

	// Post-AddAccount readiness failure or false stops before platform detection.
	for _, tc := range []struct {
		name      string
		readiness []bool
	}{
		{"recheck_false", []bool{false, false}},
		{"recheck_error", []bool{false}},
	} {
		t.Run("account/"+tc.name, func(t *testing.T) {
			service := &setupCLIFakeService{accountReadiness: tc.readiness}
			var stdout, stderr bytes.Buffer
			interaction := &setupCLIFakeInteraction{
				output:    &stdout,
				responses: [][]byte{[]byte("yes"), []byte("code")},
			}
			code := executeSetup(context.Background(), service, interaction, true, &stdout, &stderr)
			if code != 1 || stderr.String() != "w8ro: setup_unavailable\n" ||
				!reflect.DeepEqual(service.calls, []string{"account_ready", "account_add", "account_ready"}) {
				t.Fatalf("%s = %d/%q/%q calls=%v", tc.name, code, stdout.String(), stderr.String(), service.calls)
			}
		})
	}

	// Account prompt Present failures (1st prompt and 2nd connection-info prompt).
	for _, failAt := range []int{1, 2} {
		t.Run(fmt.Sprintf("account_present_fail_%d", failAt), func(t *testing.T) {
			service := &setupCLIFakeService{accountReadiness: []bool{false}}
			var stdout, stderr bytes.Buffer
			interaction := &setupCLIFakeInteraction{
				output:        &stdout,
				presentFailAt: failAt,
			}
			code := executeSetup(context.Background(), service, interaction, true, &stdout, &stderr)
			if code != 1 || stderr.String() != "w8ro: setup_unavailable\n" || service.addCalls != 0 {
				t.Fatalf("present fail %d = %d/%q/%q", failAt, code, stdout.String(), stderr.String())
			}
		})
	}

	// Candidate detection failures: empty, invalid, unsorted, duplicate.
	for name, svc := range map[string]setupCommandService{
		"empty": setupEmptyDescriptorService{&setupCLIFakeService{accountReadiness: []bool{true}}},
		"invalid": &setupCLIFakeService{
			accountReadiness: []bool{true},
			descriptors:      []app.PlatformDescriptor{{ID: ""}},
		},
		"unsorted": &setupCLIFakeService{
			accountReadiness: []bool{true},
			descriptors: []app.PlatformDescriptor{
				setupCLITestDescriptor("zeta", "Zeta"),
				setupCLITestDescriptor("alpha", "Alpha"),
			},
		},
		"duplicate": &setupCLIFakeService{
			accountReadiness: []bool{true},
			descriptors: []app.PlatformDescriptor{
				setupCLITestDescriptor("alpha", "Alpha"),
				setupCLITestDescriptor("alpha", "Alpha"),
			},
		},
	} {
		t.Run("detect_fail/"+name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := executeSetup(context.Background(), svc, nil, false, &stdout, &stderr)
			if code != 1 || stdout.String() != "setup account ready\n" || stderr.String() != "w8ro: setup_unavailable\n" {
				t.Fatalf("detect fail %s = %d/%q/%q", name, code, stdout.String(), stderr.String())
			}
		})
	}

	// Interactive selector missing, error, cancelled, unknown ID, duplicate ID.
	t.Run("selector_missing", func(t *testing.T) {
		service := &setupCLIFakeService{
			accountReadiness: []bool{true},
			inspections:      []hermes.InspectResult{facts.absent},
		}
		var stdout, stderr bytes.Buffer
		interaction := setupCLIInteractionOnly{inner: &setupCLIFakeInteraction{output: &stdout}}
		code := executeSetup(context.Background(), service, interaction, true, &stdout, &stderr)
		if code != 1 || stdout.String() != "setup account ready\n" || stderr.String() != "w8ro: setup_unavailable\n" {
			t.Fatalf("selector missing = %d/%q/%q", code, stdout.String(), stderr.String())
		}
	})

	for _, tc := range []struct {
		name      string
		selection setupPlatformSelection
		selErr    error
		wantOut   string
	}{
		{
			name:    "selector_error",
			selErr:  errors.New("SENTINEL_SELECTOR_ERR"),
			wantOut: "setup account ready\nsetup incomplete\n",
		},
		{
			name:      "selector_cancelled",
			selection: setupPlatformSelection{Cancelled: true},
			wantOut:   "setup account ready\nsetup incomplete\n",
		},
		{
			name:      "unknown_selected_id",
			selection: setupPlatformSelection{SelectedIDs: []string{"unknown"}},
			wantOut:   "setup account ready\n",
		},
		{
			name:      "duplicate_selected_id",
			selection: setupPlatformSelection{SelectedIDs: []string{hermes.PlatformID, hermes.PlatformID}},
			wantOut:   "setup account ready\n",
		},
	} {
		t.Run("selection/"+tc.name, func(t *testing.T) {
			service := &setupCLIFakeService{
				accountReadiness: []bool{true},
				inspections:      []hermes.InspectResult{facts.absent},
			}
			var stdout, stderr bytes.Buffer
			interaction := &setupCLIFakeInteraction{
				output:       &stdout,
				selectionSet: true,
				selection:    tc.selection,
				selectionErr: tc.selErr,
			}
			code := executeSetup(context.Background(), service, interaction, true, &stdout, &stderr)
			if code != 1 || stdout.String() != tc.wantOut || stderr.String() != "w8ro: setup_unavailable\n" ||
				service.planCalls != 0 || service.applyCalls != 0 {
				t.Fatalf("%s = %d/%q/%q", tc.name, code, stdout.String(), stderr.String())
			}
		})
	}

	// Stdout write failures along executeSetup early-return points.
	for _, tc := range []struct {
		name         string
		interactive  bool
		readiness    []bool
		inspections  []hermes.InspectResult
		selection    *setupPlatformSelection
		succeedCalls int
		wantStderr   string
	}{
		{
			name:        "non_tty_account_action_required",
			readiness:   []bool{false},
			inspections: []hermes.InspectResult{facts.absent},
		},
		{
			name:        "tty_account_action_required",
			interactive: true,
			readiness:   []bool{false},
			wantStderr:  "w8ro: setup_unavailable\n",
		},
		{
			name:         "tty_add_account_readiness",
			interactive:  true,
			readiness:    []bool{false, true},
			succeedCalls: 1,
		},
		{
			name:        "account_ready_line",
			readiness:   []bool{true},
			inspections: []hermes.InspectResult{facts.ready},
		},
		{
			name:         "non_tty_platforms_line",
			readiness:    []bool{true},
			inspections:  []hermes.InspectResult{facts.ready},
			succeedCalls: 1,
		},
		{
			name:         "non_tty_platform_ready_line",
			readiness:    []bool{true},
			inspections:  []hermes.InspectResult{facts.ready},
			succeedCalls: 2,
		},
		{
			name:         "tty_platform_skipped_line",
			interactive:  true,
			readiness:    []bool{true},
			inspections:  []hermes.InspectResult{facts.ready},
			selection:    &setupPlatformSelection{},
			succeedCalls: 1,
		},
		{
			name:         "tty_platform_ready_line",
			interactive:  true,
			readiness:    []bool{true},
			inspections:  []hermes.InspectResult{facts.ready},
			succeedCalls: 2,
		},
	} {
		t.Run("write_fail/"+tc.name, func(t *testing.T) {
			service := &setupCLIFakeService{
				accountReadiness: tc.readiness,
				inspections:      tc.inspections,
				statuses:         []w8runtime.LifecycleStatus{w8runtime.StatusInstalledLoadedRunning},
			}
			var interaction *setupCLIFakeInteraction
			if tc.interactive {
				interaction = &setupCLIFakeInteraction{
					output:    io.Discard,
					responses: [][]byte{[]byte("yes"), []byte("code")},
				}
				if tc.selection != nil {
					interaction.selectionSet = true
					interaction.selection = *tc.selection
				}
			}
			writer := &setupFailAfterWriter{succeedCalls: tc.succeedCalls}
			var stderr bytes.Buffer
			var argInteraction app.SetupInteraction
			if interaction != nil {
				argInteraction = interaction
			}
			code := executeSetup(context.Background(), service, argInteraction, tc.interactive, writer, &stderr)
			if code != 1 || stderr.String() != tc.wantStderr {
				t.Fatalf("write fail %s = %d/%q stderr=%q wantStderr=%q", tc.name, code, writer.buf.String(), stderr.String(), tc.wantStderr)
			}
		})
	}

	// Blocked candidate stdout write failure in TTY mode.
	t.Run("write_fail/tty_blocked_candidate_line", func(t *testing.T) {
		blocked := setupCLITestInspectionFor(hermes.PlatformID, app.PlatformPresencePresent, app.PlatformEndpointAbsent)
		view := blocked.View()
		view.ConnectedActionReason = app.PlatformActionModelsUnavailable
		blocked = setupCLITestInspection{view: view}
		service := &setupCLIFakeService{
			accountReadiness: []bool{true},
			descriptors: []app.PlatformDescriptor{
				setupCLITestDescriptor(hermes.PlatformID, hermes.DisplayName),
			},
			inspectionsByID: map[string][]app.PlatformInspection{
				hermes.PlatformID: {blocked},
			},
		}
		writer := &setupFailAfterWriter{succeedCalls: 1}
		var stderr bytes.Buffer
		interaction := &setupCLIFakeInteraction{
			output:       io.Discard,
			selectionSet: true,
			selection:    setupPlatformSelection{SelectedIDs: []string{hermes.PlatformID}},
		}
		code := executeSetup(context.Background(), service, interaction, true, writer, &stderr)
		if code != 1 || stderr.String() != "w8ro: setup_unavailable\n" {
			t.Fatalf("blocked write fail = %d/%q/%q", code, writer.buf.String(), stderr.String())
		}
	})

	// Full interactive end-to-end step order: account add -> platform apply -> service install & start.
	t.Run("full_interactive_step_order", func(t *testing.T) {
		service := &setupCLIFakeService{
			accountReadiness: []bool{false, true, true},
			inspections:      []hermes.InspectResult{facts.absent, facts.ready},
			plan:             facts.plan,
			applyResult: hermes.ApplyResult{
				Status:             hermes.ApplyChanged,
				EndpointVisibility: hermes.EndpointVisible,
				PlatformKeyAction:  hermes.PlatformKeyGenerated,
			},
			statuses: []w8runtime.LifecycleStatus{
				w8runtime.StatusNotInstalled,
				w8runtime.StatusInstalledLoadedRunning,
			},
			installResult: w8runtime.Result{Outcome: w8runtime.OutcomeInstalled},
			startResult:   w8runtime.Result{Outcome: w8runtime.OutcomeStarted},
		}
		var stdout, stderr bytes.Buffer
		interaction := &setupCLIFakeInteraction{
			output:    &stdout,
			responses: [][]byte{[]byte("yes"), []byte("code"), []byte("yes"), []byte("yes")},
		}
		code := executeSetup(context.Background(), service, interaction, true, &stdout, &stderr)
		wantCalls := []string{
			"account_ready",
			"account_add",
			"account_ready",
			"platform_inspect",
			"platform_plan",
			"platform_apply",
			"platform_inspect",
			"service_status",
			"service_install",
			"service_start",
			"service_status",
			"account_ready",
		}
		if code != 0 || stderr.Len() != 0 || !reflect.DeepEqual(service.calls, wantCalls) ||
			!strings.Contains(stdout.String(), "setup platform ready id=hermes\nsetup platform ready\nsetup service action_required\n") ||
			!strings.HasSuffix(stdout.String(), "setup service ready\nsetup complete\n") {
			t.Fatalf("full step order = %d/%q/%q calls=%v", code, stdout.String(), stderr.String(), service.calls)
		}
	})
}

func TestExecuteSetupStaticModelListActionRequiredAndReinspect(t *testing.T) {
	staticDescriptor := setupCLITestDescriptor(openclaw.PlatformID, openclaw.DisplayName)
	staticDescriptor.Capabilities = append(staticDescriptor.Capabilities, app.PlatformCapabilityStaticModelList)

	inspectionWith := func(
		modelList app.PlatformModelListStatus,
		connectedReason app.PlatformActionBlockReason,
	) setupCLITestInspection {
		var modelListReason app.PlatformErrorCode
		if modelList == app.PlatformModelListActionRequired {
			modelListReason = app.PlatformErrorCode("openclaw_cli_unavailable")
		}
		return setupCLITestInspection{view: app.PlatformInspectionView{
			PlatformID:            staticDescriptor.ID,
			Presence:              app.PlatformPresencePresent,
			EndpointVisibility:    app.PlatformEndpointVisible,
			ModelList:             modelList,
			ModelListReason:       modelListReason,
			ConnectedActionReason: connectedReason,
		}}
	}

	applyOK := app.PlatformApplyResult{
		PlatformID:         staticDescriptor.ID,
		Status:             app.PlatformApplyChanged,
		EndpointVisibility: app.PlatformEndpointVisible,
		CredentialAction:   app.PlatformCredentialReused,
	}

	t.Run("interactive_visible_action_required_repairs_and_reaches_ready", func(t *testing.T) {
		service := &setupCLIFakeService{
			accountReadiness: []bool{true, true},
			descriptors:      []app.PlatformDescriptor{staticDescriptor},
			inspectionsByID: map[string][]app.PlatformInspection{
				staticDescriptor.ID: {
					inspectionWith(app.PlatformModelListActionRequired, ""),
					inspectionWith(app.PlatformModelListCurrent, ""),
				},
			},
			plansByID: map[string]app.PlatformPlan{
				staticDescriptor.ID: setupCLITestConnectedPlan(staticDescriptor.ID),
			},
			applyResultsByID: map[string]app.PlatformApplyResult{
				staticDescriptor.ID: applyOK,
			},
			statuses: []w8runtime.LifecycleStatus{w8runtime.StatusInstalledLoadedRunning},
		}
		var stdout, stderr bytes.Buffer
		interaction := &setupCLIFakeInteraction{
			output:       &stdout,
			responses:    [][]byte{[]byte("yes")},
			selectionSet: true,
			selection:    setupPlatformSelection{SelectedIDs: []string{staticDescriptor.ID}},
		}
		code := executeSetup(context.Background(), service, interaction, true, &stdout, &stderr)
		wantPlatformCalls := []string{
			"inspect:openclaw",
			"plan:openclaw",
			"apply:openclaw",
			"inspect:openclaw",
		}
		if code != 0 || stderr.Len() != 0 ||
			!reflect.DeepEqual(service.platformCalls, wantPlatformCalls) ||
			!strings.Contains(stdout.String(), "setup platform action_required id=openclaw\n") ||
			!strings.Contains(stdout.String(), "setup platform plan id=openclaw desired=connected endpoint=w8ro.com operation=ensure key=ensure_present\n") ||
			!strings.Contains(stdout.String(), "setup platform ready id=openclaw\n") {
			t.Fatalf("interactive action_required repair = %d/%q/%q platform=%v",
				code, stdout.String(), stderr.String(), service.platformCalls)
		}
	})

	for _, tc := range []struct {
		name      string
		modelList app.PlatformModelListStatus
	}{
		{name: "action_required", modelList: app.PlatformModelListActionRequired},
		{name: "blocked", modelList: app.PlatformModelListBlocked},
	} {
		t.Run("interactive_reinspect_fails_closed_when_"+tc.name, func(t *testing.T) {
			service := &setupCLIFakeService{
				accountReadiness: []bool{true},
				descriptors:      []app.PlatformDescriptor{staticDescriptor},
				inspectionsByID: map[string][]app.PlatformInspection{
					staticDescriptor.ID: {
						inspectionWith(app.PlatformModelListActionRequired, ""),
						inspectionWith(tc.modelList, ""),
					},
				},
				plansByID: map[string]app.PlatformPlan{
					staticDescriptor.ID: setupCLITestConnectedPlan(staticDescriptor.ID),
				},
				applyResultsByID: map[string]app.PlatformApplyResult{
					staticDescriptor.ID: applyOK,
				},
				statuses: []w8runtime.LifecycleStatus{w8runtime.StatusInstalledLoadedRunning},
			}
			var stdout, stderr bytes.Buffer
			interaction := &setupCLIFakeInteraction{
				output:       &stdout,
				responses:    [][]byte{[]byte("yes")},
				selectionSet: true,
				selection:    setupPlatformSelection{SelectedIDs: []string{staticDescriptor.ID}},
			}
			code := executeSetup(context.Background(), service, interaction, true, &stdout, &stderr)
			if code != 1 || stderr.String() != "w8ro: setup_unavailable\n" ||
				service.planCalls != 1 || service.applyCalls != 1 ||
				strings.Contains(stdout.String(), "setup platform ready id=openclaw\n") {
				t.Fatalf("reinspect %s = %d/%q/%q plan=%d apply=%d",
					tc.name, code, stdout.String(), stderr.String(), service.planCalls, service.applyCalls)
			}
		})
	}

	t.Run("interactive_visible_action_required_with_connected_reason_skips_apply", func(t *testing.T) {
		service := &setupCLIFakeService{
			accountReadiness: []bool{true, true},
			descriptors:      []app.PlatformDescriptor{staticDescriptor},
			inspectionsByID: map[string][]app.PlatformInspection{
				staticDescriptor.ID: {
					inspectionWith(app.PlatformModelListActionRequired, app.PlatformActionModelsUnavailable),
				},
			},
			statuses: []w8runtime.LifecycleStatus{w8runtime.StatusInstalledLoadedRunning},
		}
		var stdout, stderr bytes.Buffer
		interaction := &setupCLIFakeInteraction{
			output:       &stdout,
			selectionSet: true,
			selection:    setupPlatformSelection{SelectedIDs: []string{staticDescriptor.ID}},
		}
		code := executeSetup(context.Background(), service, interaction, true, &stdout, &stderr)
		if code != 0 || stderr.Len() != 0 || service.planCalls != 0 || service.applyCalls != 0 ||
			!strings.Contains(stdout.String(), "setup platform ready id=openclaw\n") {
			t.Fatalf("connected reason guard = %d/%q/%q plan=%d apply=%d",
				code, stdout.String(), stderr.String(), service.planCalls, service.applyCalls)
		}
	})

	t.Run("interactive_visible_blocked_stays_ready_at_entry_without_apply", func(t *testing.T) {
		service := &setupCLIFakeService{
			accountReadiness: []bool{true, true},
			descriptors:      []app.PlatformDescriptor{staticDescriptor},
			inspectionsByID: map[string][]app.PlatformInspection{
				staticDescriptor.ID: {
					inspectionWith(app.PlatformModelListBlocked, ""),
				},
			},
			statuses: []w8runtime.LifecycleStatus{w8runtime.StatusInstalledLoadedRunning},
		}
		var stdout, stderr bytes.Buffer
		interaction := &setupCLIFakeInteraction{
			output:       &stdout,
			selectionSet: true,
			selection:    setupPlatformSelection{SelectedIDs: []string{staticDescriptor.ID}},
		}
		code := executeSetup(context.Background(), service, interaction, true, &stdout, &stderr)
		if code != 0 || stderr.Len() != 0 || service.planCalls != 0 || service.applyCalls != 0 ||
			!strings.Contains(stdout.String(), "setup platform ready id=openclaw\n") {
			t.Fatalf("entry blocked guard = %d/%q/%q plan=%d apply=%d",
				code, stdout.String(), stderr.String(), service.planCalls, service.applyCalls)
		}
	})

	t.Run("non_tty_visible_action_required_preserves_ready_detection", func(t *testing.T) {
		service := &setupCLIFakeService{
			accountReadiness: []bool{true, true},
			descriptors:      []app.PlatformDescriptor{staticDescriptor},
			inspectionsByID: map[string][]app.PlatformInspection{
				staticDescriptor.ID: {
					inspectionWith(app.PlatformModelListActionRequired, ""),
				},
			},
			statuses: []w8runtime.LifecycleStatus{w8runtime.StatusInstalledLoadedRunning},
		}
		var stdout, stderr bytes.Buffer
		code := executeSetup(context.Background(), service, nil, false, &stdout, &stderr)
		wantLine := "setup platform detected id=openclaw state=ready next=\"w8ro platform status openclaw\"\n"
		if code != 0 || stderr.Len() != 0 || service.planCalls != 0 || service.applyCalls != 0 ||
			!strings.Contains(stdout.String(), wantLine) {
			t.Fatalf("non-tty action_required = %d/%q/%q plan=%d apply=%d",
				code, stdout.String(), stderr.String(), service.planCalls, service.applyCalls)
		}
	})
}

func validSetupPlatformPlan(
	plan app.PlatformPlan,
	platformID string,
	ownedEndpoint string,
) bool {
	_, ok := setupPlatformPlanView(plan, platformID, ownedEndpoint)
	return ok
}

func TestSetupMultiTargetAccountSelectionAndNonTTYGuidance(t *testing.T) {
	providerA, _ := accounts.ParseProviderID("provider-a")
	providerB, _ := accounts.ParseProviderID("provider-b")
	kindA, _ := accounts.ParseAccountKind("alpha")
	kindB, _ := accounts.ParseAccountKind("beta")
	infoB, err := app.NewConnectionInfo(
		"Sentinel Provider B connection notice.",
		[]string{"Step one."},
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	twoTargets := []setupAccountTarget{
		{ProviderID: providerA, Kind: kindA, DisplayName: "Provider A"},
		{ProviderID: providerB, Kind: kindB, DisplayName: "Provider B", ConnectionInfo: infoB},
	}

	t.Run("zero_targets_fail_closed", func(t *testing.T) {
		service := &setupCLIFakeService{accountReadiness: []bool{false}}
		var stdout, stderr bytes.Buffer
		_, _, _, code, ok := ensureSetupAccountReadyWithTargets(context.Background(), service, nil, false, nil, &stdout, &stderr)
		if ok || code != 1 || stdout.Len() != 0 || stderr.String() != "w8ro: setup_unavailable\n" {
			t.Fatalf("zero targets = ok=%v code=%d out=%q err=%q", ok, code, stdout.String(), stderr.String())
		}
	})

	t.Run("non_tty_multi_target_next_line", func(t *testing.T) {
		service := &setupCLIFakeService{accountReadiness: []bool{false}}
		var stdout, stderr bytes.Buffer
		_, _, actionRequired, code, ok := ensureSetupAccountReadyWithTargets(context.Background(), service, nil, false, twoTargets, &stdout, &stderr)
		want := "setup account action_required next=\"w8ro account --help\"\n"
		if !ok || code != 0 || !actionRequired || stderr.Len() != 0 || stdout.String() != want {
			t.Fatalf("non-tty multi-target = ok=%v code=%d action=%v out=%q err=%q", ok, code, actionRequired, stdout.String(), stderr.String())
		}
	})

	t.Run("interactive_single_target_preserves_google_and_uses_non_google_display_name", func(t *testing.T) {
		googleID, _ := accounts.ParseProviderID("google-gemini")
		personalKind, _ := accounts.ParseAccountKind("personal")
		for _, tc := range []struct {
			name        string
			target      setupAccountTarget
			wantIntro   string
			wantConfirm string
		}{
			{
				name:        "google_gemini_v1_exact",
				target:      setupAccountTarget{ProviderID: googleID, Kind: personalKind, DisplayName: "Google Gemini"},
				wantIntro:   "Google account setup is required.\n",
				wantConfirm: "Continue with Google account setup? Type yes to continue.\n",
			},
			{
				name:        "non_google_single_provider",
				target:      setupAccountTarget{ProviderID: providerA, Kind: kindA, DisplayName: "Provider A"},
				wantIntro:   "Provider A account setup is required.\n",
				wantConfirm: "Continue with Provider A account setup? Type yes to continue.\n",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				service := &setupCLIFakeService{accountReadiness: []bool{false, true}}
				var stdout, stderr bytes.Buffer
				interaction := &setupCLIFakeInteraction{
					output:    &stdout,
					responses: [][]byte{[]byte("yes"), []byte("SENTINEL_AUTH_CODE")},
				}
				_, _, _, code, ok := ensureSetupAccountReadyWithTargets(
					context.Background(),
					service,
					interaction,
					true,
					[]setupAccountTarget{tc.target},
					&stdout,
					&stderr,
				)
				if !ok || code != 0 || stderr.Len() != 0 || service.addCalls != 1 ||
					service.addProvider != tc.target.ProviderID || service.addKind != tc.target.Kind {
					t.Fatalf("single target %s = ok=%v code=%d provider=%s kind=%s out=%q err=%q",
						tc.name, ok, code, service.addProvider, service.addKind, stdout.String(), stderr.String())
				}
				if !strings.Contains(stdout.String(), tc.wantIntro) || !strings.Contains(stdout.String(), tc.wantConfirm) {
					t.Fatalf("single target %s stdout = %q, want %q and %q", tc.name, stdout.String(), tc.wantIntro, tc.wantConfirm)
				}
			})
		}
	})

	t.Run("interactive_multi_target_selects_second_target_and_presents_connection_info", func(t *testing.T) {
		service := &setupCLIFakeService{accountReadiness: []bool{false, true}}
		var stdout, stderr bytes.Buffer
		interaction := &setupCLIFakeInteraction{
			output: &stdout,
			responses: [][]byte{
				[]byte("2"),
				[]byte("yes"),
				[]byte("SENTINEL_AUTH_CODE"),
			},
		}
		_, _, _, code, ok := ensureSetupAccountReadyWithTargets(context.Background(), service, interaction, true, twoTargets, &stdout, &stderr)
		if !ok || code != 0 || stderr.Len() != 0 || service.addCalls != 1 ||
			service.addProvider != providerB || service.addKind != kindB {
			t.Fatalf("interactive multi-target = ok=%v code=%d provider=%s kind=%s out=%q err=%q",
				ok, code, service.addProvider, service.addKind, stdout.String(), stderr.String())
		}
		for _, wantSnippet := range []string{
			"Account setup is required.\n",
			"1. Provider A (provider-a, alpha)\n",
			"2. Provider B (provider-b, beta)\n",
			"Select account provider (1-2):\n",
			infoB.Text() + "\n",
			"Continue with Provider B account setup? Type yes to continue.\n",
			"setup account ready\n",
		} {
			if !strings.Contains(stdout.String(), wantSnippet) {
				t.Fatalf("stdout missing %q:\n%s", wantSnippet, stdout.String())
			}
		}
	})

	t.Run("interactive_multi_target_invalid_selection_declines", func(t *testing.T) {
		for _, input := range [][]byte{[]byte("0"), []byte("3"), []byte("abc"), []byte("")} {
			service := &setupCLIFakeService{accountReadiness: []bool{false}}
			var stdout, stderr bytes.Buffer
			interaction := &setupCLIFakeInteraction{
				output:    &stdout,
				responses: [][]byte{input},
			}
			_, _, _, code, ok := ensureSetupAccountReadyWithTargets(context.Background(), service, interaction, true, twoTargets, &stdout, &stderr)
			if ok || code != 1 || service.addCalls != 0 ||
				!strings.HasSuffix(stdout.String(), "setup incomplete\n") ||
				stderr.String() != "w8ro: setup_unavailable\n" {
				t.Fatalf("invalid input %q = ok=%v code=%d adds=%d out=%q err=%q",
					input, ok, code, service.addCalls, stdout.String(), stderr.String())
			}
		}
	})

	t.Run("interactive_multi_target_present_error_fails_closed", func(t *testing.T) {
		service := &setupCLIFakeService{accountReadiness: []bool{false}}
		var stdout, stderr bytes.Buffer
		interaction := &setupCLIFakeInteraction{
			output:        &stdout,
			presentFailAt: 2,
		}
		_, _, _, code, ok := ensureSetupAccountReadyWithTargets(context.Background(), service, interaction, true, twoTargets, &stdout, &stderr)
		if ok || code != 1 || service.addCalls != 0 ||
			strings.Contains(stdout.String(), "setup incomplete") ||
			stderr.String() != "w8ro: setup_unavailable\n" {
			t.Fatalf("present error = ok=%v code=%d out=%q err=%q", ok, code, stdout.String(), stderr.String())
		}
	})
}

func TestSetupUnboundNonTTYPreservesActionRequiredAndDefensiveAddEmitsGuidance(t *testing.T) {
	t.Run("non_tty_unbound_keeps_setup_action_required", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		var stdout, stderr bytes.Buffer
		code := runSetupCommand(nil, strings.NewReader(""), &stdout, &stderr, productionSetupComposer{})
		if code != 1 || stderr.String() != "w8ro: setup_action_required\n" ||
			!strings.Contains(stdout.String(), "setup account action_required next=") ||
			!strings.Contains(stdout.String(), "setup incomplete\n") {
			t.Fatalf("non-TTY unbound setup = code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
		}
	})

	t.Run("defensive_add_account_unbound_error_emits_guidance", func(t *testing.T) {
		service := &setupCLIFakeService{
			accountReadiness: []bool{false},
			addErr:           unboundCompositionError{sentinel: errSetupComposition},
		}
		var stdout, stderr bytes.Buffer
		interaction := &setupCLIFakeInteraction{output: &stdout, responses: [][]byte{[]byte("yes")}}
		code := executeSetup(context.Background(), service, interaction, true, &stdout, &stderr)
		wantStderr := "w8ro: setup_unavailable: " + buildProfilesUnboundGuidance + "\n"
		if code != 1 || service.addCalls != 1 || stderr.String() != wantStderr ||
			strings.Contains(stdout.String(), "setup incomplete") {
			t.Fatalf("defensive unbound add = code=%d adds=%d out=%q err=%q", code, service.addCalls, stdout.String(), stderr.String())
		}
	})
}
