package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	"github.com/abenzerps/w8ro/internal/providers"
)

type modelSyncStatusPort struct {
	lifecycleModelListPort
	models  app.PlatformModelListStatus
	failure error
	cancel  context.CancelFunc
	panics  bool
}

func (p *modelSyncStatusPort) InspectModelList(context.Context, app.PlatformCredentialCoordinator) (app.PlatformInspection, error) {
	return platformCLIInspectionFixture{view: app.PlatformInspectionView{PlatformID: p.descriptor.ID, Presence: app.PlatformPresencePresent, EndpointVisibility: app.PlatformEndpointVisible, ModelList: p.models}}, nil
}

func (p *modelSyncStatusPort) SynchronizeModelList(ctx context.Context, _ app.PlatformCredentialCoordinator) (app.PlatformModelListStatus, error) {
	if p.panics {
		panic("SENTINEL_PRIVATE_ADAPTER_PANIC")
	}
	if _, ok := ctx.Deadline(); !ok {
		return "", errors.New("SENTINEL_MISSING_DEADLINE")
	}
	if p.cancel != nil {
		p.cancel()
	}
	return p.models, p.failure
}

func TestGatewayModelSyncFailureReplacesSuccessAndWarnsAndPanicPropagates(t *testing.T) {
	l := &gatewayClientPresentationLifecycle{
		now:              func() time.Time { return time.Date(2026, 11, 14, 5, 0, 0, 0, time.UTC) },
		modelListResults: map[string]app.PlatformModelSyncStatus{"openclaw": {Result: "not_attempted"}},
	}
	port, service := modelSyncCommandFixture(t, app.PlatformModelListCurrent)
	var warning bytes.Buffer
	logger := newServiceLogger(&warning)
	synchronize := gatewayModelListSynchronization(service, l.recordModelListResult, func(descriptor app.PlatformDescriptor, status app.PlatformModelListStatus, err error) {
		if err != nil {
			logModelListWarning(logger, descriptor, status, err)
		}
	})
	synchronize(context.Background())
	if got, _ := l.modelListResult("openclaw"); got.Result != "success" || warning.Len() != 0 {
		t.Fatal("initial synchronization failed")
	}
	port.models = app.PlatformModelListUnavailable
	port.failure = errors.New("SENTINEL_SYNC_FAILURE")
	synchronize(context.Background())
	got, _ := l.modelListResult("openclaw")
	if got.Validate() != nil || got.Result != "failed" || got.Models != app.PlatformModelListUnavailable || got.Code != "platform_model_sync_unavailable" {
		t.Fatalf("failure retained previous result: %+v", got)
	}
	line := strings.TrimSpace(warning.String())
	wantSuffix := `level=WARN msg=platform_model_sync_failed platform=openclaw models=unavailable reason=platform_model_sync_unavailable next="w8ro platform status openclaw"`
	if !strings.HasSuffix(line, wantSuffix) || strings.Contains(line, "SENTINEL") {
		t.Fatalf("failure warning=%q", warning.String())
	}
	port.panics = true
	panicked := false
	func() {
		defer func() {
			if recover() != nil {
				panicked = true
			}
		}()
		synchronize(context.Background())
	}()
	if !panicked {
		t.Fatal("expected model sync adapter panic to propagate to lifecycle boundary")
	}
}

func modelSyncCommandFixture(t *testing.T, models app.PlatformModelListStatus) (*modelSyncStatusPort, *app.PlatformService) {
	t.Helper()
	descriptor := app.PlatformDescriptor{
		ID:                  "openclaw",
		DisplayName:         "OpenClaw",
		CustomEndpointName:  "w8ro.com",
		Protocol:            "sentinel",
		Capabilities:        []app.PlatformCapability{app.PlatformCapabilityInspect, app.PlatformCapabilityPlan, app.PlatformCapabilityApply, app.PlatformCapabilityStaticModelList},
		ModelSyncErrorCodes: []app.PlatformErrorCode{"openclaw_validation_unavailable"},
	}
	port := &modelSyncStatusPort{lifecycleModelListPort: lifecycleModelListPort{descriptor: descriptor}, models: models}
	registry, err := app.NewPlatformRegistry([]app.PlatformRegistration{{Descriptor: descriptor, Factory: func() (app.PlatformPort, error) { return port, nil }}})
	if err != nil {
		t.Fatal(err)
	}
	service, err := app.NewPlatformService(registry, &statePlatformKeyCoordinator{})
	if err != nil {
		t.Fatal(err)
	}
	return port, service
}

func TestGatewayModelSyncResultsLifecycleAndConcurrentReaders(t *testing.T) {
	clock := func() time.Time { return time.Date(2026, 11, 14, 5, 0, 0, 123, time.UTC) }
	l := &gatewayClientPresentationLifecycle{now: clock, modelListResults: map[string]app.PlatformModelSyncStatus{"openclaw": {Result: "not_attempted"}}}
	port, service := modelSyncCommandFixture(t, app.PlatformModelListCurrent)
	allowlist, err := port.descriptor.SyncCodeAllowlist()
	if err != nil {
		t.Fatal(err)
	}
	synchronize := gatewayModelListSynchronization(service, l.recordModelListResult)
	if got, _ := l.modelListResult("openclaw"); got.Result != "not_attempted" {
		t.Fatal("invented an attempt")
	}
	failure, _ := app.NewPlatformError("openclaw_validation_unavailable", errors.New("SENTINEL_PRIVATE"))
	foreignFailure, _ := app.NewPlatformError("hermes_apply_stale", nil)
	for _, tc := range []struct {
		models   app.PlatformModelListStatus
		failure  error
		result   string
		wantCode app.PlatformErrorCode
	}{
		{app.PlatformModelListCurrent, nil, "success", ""},
		{app.PlatformModelListUnavailable, nil, "skipped", ""},
		{app.PlatformModelListPending, foreignFailure, "failed", app.PlatformCodeModelSyncUnavailable},
		{app.PlatformModelListPending, failure, "failed", "openclaw_validation_unavailable"},
	} {
		port.models, port.failure = tc.models, tc.failure
		synchronize(context.Background())
		got, found := l.modelListResult("openclaw")
		if !found || got.ValidateForPlatform("openclaw", allowlist) != nil || got.Result != tc.result || got.Code != tc.wantCode || got.CompletedAt != "2026-11-14T05:00:00Z" {
			t.Fatalf("result=%+v want result=%s code=%s", got, tc.result, tc.wantCode)
		}
	}
	before, _ := l.modelListResult("openclaw")
	ctx, cancel := context.WithCancel(context.Background())
	port.cancel = cancel
	synchronize(ctx)
	if after, _ := l.modelListResult("openclaw"); after != before {
		t.Fatal("parent cancellation replaced completed result")
	}
	if _, found := l.modelListResult("unknown"); found {
		t.Fatal("unknown platform acquired a result")
	}
	var readers sync.WaitGroup
	for range 4 {
		readers.Go(func() {
			for range 100 {
				if got, _ := l.modelListResult("openclaw"); got.ValidateForPlatform("openclaw", allowlist) != nil {
					t.Error("torn snapshot")
				}
			}
		})
	}
	for range 100 {
		l.recordModelListResult(port.descriptor, app.PlatformModelListCurrent, nil)
	}
	readers.Wait()
}

func TestPlatformStatusTextAndJSONGolden(t *testing.T) {
	openclawDescriptor := app.PlatformDescriptor{
		ID:                  "openclaw",
		DisplayName:         "OpenClaw",
		CustomEndpointName:  "w8ro.com",
		Protocol:            "sentinel",
		Capabilities:        []app.PlatformCapability{app.PlatformCapabilityInspect, app.PlatformCapabilityPlan, app.PlatformCapabilityApply, app.PlatformCapabilityStaticModelList},
		ModelSyncErrorCodes: []app.PlatformErrorCode{"openclaw_validation_unavailable"},
	}
	failed := app.PlatformModelSyncStatus{Result: "failed", Models: "pending", Code: "openclaw_validation_unavailable", CompletedAt: "2026-11-14T05:00:00Z"}
	service := &platformCLIFakeDescriptorService{
		platformCLIFakeService: platformCLIFakeService{lastSync: failed, inspected: platformCLIInspectionFixture{view: app.PlatformInspectionView{PlatformID: "openclaw", Presence: "present", EndpointVisibility: "visible", ModelList: "pending"}}},
		descriptor:             openclawDescriptor,
	}
	composer := &platformCLIFakeComposer{id: "openclaw", service: service}
	for _, tc := range []struct {
		json bool
		want string
	}{
		{false, "platform openclaw status present visible unknown models=pending last_sync=failed last_sync_models=pending last_sync_code=openclaw_validation_unavailable last_sync_at=2026-11-14T05:00:00Z next=\"w8ro platform repair openclaw\"\n"},
		{true, "{\"schema_version\":1,\"platform_id\":\"openclaw\",\"presence\":\"present\",\"endpoint_visibility\":\"visible\",\"host_fallback\":\"unknown\",\"models\":\"pending\",\"last_sync\":{\"result\":\"failed\",\"models\":\"pending\",\"code\":\"openclaw_validation_unavailable\",\"completed_at\":\"2026-11-14T05:00:00Z\"},\"next_command\":\"w8ro platform repair openclaw\"}\n"},
	} {
		args := []string{"status", "openclaw"}
		if tc.json {
			args = append(args, "--json")
		}
		var out, stderr bytes.Buffer
		if code := runPlatformCommand(args, &out, &stderr, composer); code != 0 || stderr.Len() != 0 || out.String() != tc.want {
			t.Fatalf("exit=%d out=%q error=%q", code, out.String(), stderr.String())
		}
	}
	for _, args := range [][]string{{"repair", "openclaw", "--json"}, {"inspect", "openclaw", "--json"}, {"status", "openclaw", "--json", "--json"}} {
		var out, stderr bytes.Buffer
		before := composer.calls
		if runPlatformCommand(args, &out, &stderr, composer) != 2 || out.Len() != 0 || composer.calls != before {
			t.Fatal("invalid JSON invocation composed dependencies")
		}
	}
	// Action blockers retain precedence over the pending repair suggestion.
	view := service.inspected.View()
	view.ConnectedActionReason = app.PlatformActionModelsUnavailable
	service.inspected = platformCLIInspectionFixture{view: view}
	var out, stderr bytes.Buffer
	runPlatformCommand([]string{"status", "openclaw"}, &out, &stderr, composer)
	if strings.Count(out.String(), "next=") != 1 || !strings.Contains(out.String(), `next="w8ro platform status openclaw"`) {
		t.Fatal("pending bypassed action blocker")
	}
	view.ConnectionIssue = app.PlatformIssueConfigUnsafe
	service.inspected = platformCLIInspectionFixture{view: view}
	out.Reset()
	runPlatformCommand([]string{"status", "openclaw"}, &out, &stderr, composer)
	if strings.Contains(out.String(), "next=") {
		t.Fatal("unsafe config offered repair")
	}
	view.ModelList, view.ConnectionIssue, view.ConnectedActionReason = "", "", ""
	service.inspected = platformCLIInspectionFixture{view: view}
	out.Reset()
	runPlatformCommand([]string{"status", "openclaw", "--json"}, &out, &stderr, composer)
	if strings.Contains(out.String(), "models") || strings.Contains(out.String(), "last_sync") {
		t.Fatal("dynamic platform emitted static fields")
	}
}

func TestPlatformModelSyncStatusCLIChild(t *testing.T) {
	if os.Getenv("W8RO_MODEL_SYNC_CLI_CHILD") != "1" {
		return
	}
	port, platform := modelSyncCommandFixture(t, app.PlatformModelListStatus(os.Getenv("W8RO_MODEL_SYNC_MODELS")))
	allowlist, err := port.descriptor.SyncCodeAllowlist()
	if err != nil {
		t.Fatal(err)
	}
	repo, err := composeStateRepository(os.Getenv("HOME"), composeProviderRegistry())
	if err != nil {
		t.Fatal(err)
	}
	client := newPlatformModelSyncHTTPClient(nil, os.Getenv("W8RO_MODEL_SYNC_ADDRESS"))
	composed := &composedPlatformService{service: platform, platformID: "openclaw", readModelSyncStatus: func(ctx context.Context, id string) app.PlatformModelSyncStatus {
		return readPlatformModelSyncStatus(ctx, repo, client, id, allowlist)
	}}
	args := []string{"status", "openclaw"}
	if os.Getenv("W8RO_MODEL_SYNC_JSON") == "1" {
		args = append(args, "--json")
	}
	code := runPlatformCommand(args, os.Stdout, os.Stderr, &platformCLIFakeComposer{id: "openclaw", service: composed})
	os.Exit(code)
}

func TestPlatformStatusReadsGatewayResultInSeparateProcess(t *testing.T) {
	profiles := gatewayHarnessProfiles(t)
	defer profiles.Dispose()
	home := gatewayHarnessHome(t)
	seedGatewayHarnessStateAndCatalog(t, home, true)
	clock := func() time.Time { return time.Date(2026, 11, 14, 5, 0, 0, 0, time.UTC) }
	listener := newGatewayHarnessListener()
	runtime, err := composeGatewayServe(gatewayCompositionInput{ctx: context.Background(), home: home, profiles: profiles, roundTripper: &gatewayHarnessRoundTripper{}, entropy: strings.NewReader(strings.Repeat("S", 4096)), clock: clock, serverFactory: listener.newServer, clientPresentationFactory: providers.Assemble})
	if err != nil {
		t.Fatal(err)
	}
	defer runtime.dispose()
	management, err := app.NewAPIKeyManagement(runtime.repository, clock, strings.NewReader(strings.Repeat("S", 4096)))
	if err != nil {
		t.Fatal(err)
	}
	label, _ := accounts.ParseDisplayLabel("sentinel-model-sync")
	created, err := management.Create(context.Background(), label)
	if err != nil {
		t.Fatal(err)
	}
	created.Dispose()
	// Both sides construct this explicit sentinel; no credential is transported
	// from a real profile, environment or canonical user state.
	openclawDescriptor := app.PlatformDescriptor{
		ID:                  "openclaw",
		DisplayName:         "OpenClaw",
		CustomEndpointName:  "w8ro.com",
		Protocol:            "sentinel",
		Capabilities:        []app.PlatformCapability{app.PlatformCapabilityInspect, app.PlatformCapabilityPlan, app.PlatformCapabilityApply, app.PlatformCapabilityStaticModelList},
		ModelSyncErrorCodes: []app.PlatformErrorCode{"openclaw_validation_unavailable"},
	}
	openclawAllowlist, err := openclawDescriptor.SyncCodeAllowlist()
	if err != nil {
		t.Fatal(err)
	}
	l := &gatewayClientPresentationLifecycle{now: clock, modelListResults: map[string]app.PlatformModelSyncStatus{"openclaw": {Result: "not_attempted"}}}
	if err := runtime.server.SetPlatformModelSyncStatus(func(id string) (app.PlatformModelSyncStatus, app.PlatformSyncCodeAllowlist, bool) {
		status, found := l.modelListResult(id)
		return status, openclawAllowlist, found
	}); err != nil {
		t.Fatal(err)
	}
	if err := runtime.server.Start(); err != nil {
		t.Fatal(err)
	}
	address := listener.waitAddress(t)
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := runtime.server.Shutdown(ctx); err != nil {
			t.Error(err)
		}
		if err := runtime.server.Wait(); err != nil {
			t.Error(err)
		}
	}()
	failure, _ := app.NewPlatformError("openclaw_validation_unavailable", errors.New("SENTINEL_PRIVATE /private/config"))
	for _, tc := range []struct {
		result  string
		models  app.PlatformModelListStatus
		failure error
	}{
		{"starting", "pending", nil}, {"not_attempted", "pending", nil}, {"success", "current", nil}, {"failed", "pending", failure}, {"skipped", "unavailable", nil}, {"unavailable", "pending", nil},
	} {
		if tc.result == "not_attempted" {
			if err := runtime.server.MarkReady(); err != nil {
				t.Fatal(err)
			}
		} else if tc.result != "starting" && tc.result != "unavailable" {
			l.recordModelListResult(openclawDescriptor, tc.models, tc.failure)
		}
		for _, jsonOutput := range []bool{false, true} {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestPlatformModelSyncStatusCLIChild$")
			childAddress := address
			if tc.result == "unavailable" {
				childAddress = "127.0.0.1:0"
			}
			format := "0"
			if jsonOutput {
				format = "1"
			}
			cmd.Env = []string{"HOME=" + home, "PATH=/usr/bin:/bin:/usr/sbin:/sbin", "W8RO_MODEL_SYNC_CLI_CHILD=1", "W8RO_MODEL_SYNC_ADDRESS=" + childAddress, "W8RO_MODEL_SYNC_MODELS=" + string(tc.models), "W8RO_MODEL_SYNC_JSON=" + format}
			var stdout, stderr bytes.Buffer
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			err := cmd.Run()
			cancel()
			unexpectedStderr := strings.ReplaceAll(stderr.String(), "warning: GOCOVERDIR not set, no coverage data emitted\n", "")
			if err != nil || unexpectedStderr != "" || strings.Contains(stdout.String(), "SENTINEL") || strings.Contains(stdout.String(), "/private/") {
				t.Fatalf("child failure=%v stderr=%q", err, stderr.String())
			}
			result := tc.result
			if result == "starting" {
				result = "unavailable"
			}
			want := "last_sync=" + result
			if jsonOutput {
				want = `"last_sync":{"result":"` + result + `"`
			}
			if !strings.Contains(stdout.String(), want) {
				t.Fatalf("child result=%q want=%q", stdout.String(), want)
			}
		}
	}
}

func TestPlatformStatusCurrentAndUnavailableGoldens(t *testing.T) {
	for _, tc := range []struct {
		models     app.PlatformModelListStatus
		report     app.PlatformModelSyncStatus
		text, json string
	}{
		{"current", app.PlatformModelSyncStatus{Result: "success", Models: "current", CompletedAt: "2026-11-14T06:00:00Z"},
			"platform openclaw status present visible unknown models=current last_sync=success last_sync_models=current last_sync_at=2026-11-14T06:00:00Z\n",
			`{"schema_version":1,"platform_id":"openclaw","presence":"present","endpoint_visibility":"visible","host_fallback":"unknown","models":"current","last_sync":{"result":"success","models":"current","completed_at":"2026-11-14T06:00:00Z"}}` + "\n"},
		{"pending", unavailablePlatformModelSyncStatus(),
			"platform openclaw status present visible unknown models=pending last_sync=unavailable last_sync_code=platform_model_sync_status_unavailable next=\"w8ro platform repair openclaw\"\n",
			`{"schema_version":1,"platform_id":"openclaw","presence":"present","endpoint_visibility":"visible","host_fallback":"unknown","models":"pending","last_sync":{"result":"unavailable","code":"platform_model_sync_status_unavailable"},"next_command":"w8ro platform repair openclaw"}` + "\n"},
		{"pending", app.PlatformModelSyncStatus{Result: "not_attempted"},
			"platform openclaw status present visible unknown models=pending last_sync=not_attempted next=\"w8ro platform repair openclaw\"\n",
			`{"schema_version":1,"platform_id":"openclaw","presence":"present","endpoint_visibility":"visible","host_fallback":"unknown","models":"pending","last_sync":{"result":"not_attempted"},"next_command":"w8ro platform repair openclaw"}` + "\n"},
	} {
		service := &platformCLIFakeService{lastSync: tc.report, inspected: platformCLIInspectionFixture{view: app.PlatformInspectionView{PlatformID: "openclaw", Presence: "present", EndpointVisibility: "visible", ModelList: tc.models}}}
		for _, jsonOutput := range []bool{false, true} {
			args, want := []string{"status", "openclaw"}, tc.text
			if jsonOutput {
				args, want = append(args, "--json"), tc.json
			}
			var out, stderr bytes.Buffer
			if code := runPlatformCommand(args, &out, &stderr, &platformCLIFakeComposer{id: "openclaw", service: service}); code != 0 || stderr.Len() != 0 || out.String() != want {
				t.Fatalf("exit=%d out=%q stderr=%q", code, out.String(), stderr.String())
			}
		}
	}
}
