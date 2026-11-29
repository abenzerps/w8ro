package openclaw

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/config"
)

func TestCombinedModelLimitsRoundTrip(t *testing.T) {
	const compat = `"compat":{"supportsStore":false,"supportsDeveloperRole":false,"supportsStrictMode":false,"supportsTools":true,"toolSchemaProfile":"gemini"}`
	const wantProvider = `{"baseUrl":"http://127.0.0.1:8765/v1","apiKey":"` + testGatewayKey + `","api":"openai-completions","auth":"api-key","timeoutSeconds":3900,"models":[` +
		`{"id":"minimum","name":"Minimum","contextWindow":131072,"maxTokens":1,` + compat + `,"input":["text"]},` +
		`{"id":"maximum","name":"Maximum","contextWindow":1048576,"maxTokens":9007199254740991,` + compat + `,"input":["text","image"]}]}`
	const wantConfig = "{\n  \"models\": {\n    \"providers\": {\n      \"w8ro.com\": " + wantProvider + "\n    }\n  }\n}\n"
	models := []ModelDescriptor{
		{ID: "minimum", Name: "Minimum", ContextWindow: ContextLimit{value: 131072, present: true}, OutputTokenLimit: TokenLimit{value: 1, present: true}},
		{ID: "maximum", Name: "Maximum", ContextWindow: ContextLimit{value: 1048576, present: true}, OutputTokenLimit: TokenLimit{value: 9007199254740991, present: true}, ImageInput: true},
	}
	key := []byte(testGatewayKey)
	provider, err := canonicalProvider(key, models, config.GatewayBaseURL())
	if err != nil || string(provider) != wantProvider {
		t.Fatalf("canonical provider did not match the exact combined model limits: %v", err)
	}

	configPath := outputLimitConfigPath(t)
	validator := &syncValidator{}
	port := mustTestPortWithResolver(t, configPath, validator, &countingMutableResolver{models: models}).(*platformPort)
	coord := newTestCoordinator(t)
	connect := func() app.PlatformApplyStatus {
		t.Helper()
		inspected, err := port.Inspect(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		planned, err := port.Plan(inspected, app.PlatformDesiredConnected)
		if err != nil {
			t.Fatal(err)
		}
		result, err := port.Apply(t.Context(), planned, coord)
		if err != nil {
			t.Fatal(err)
		}
		return result.Status
	}

	if status := connect(); status != app.PlatformApplyChanged || validator.calls != 1 {
		t.Fatalf("first apply status=%s validations=%d", status, validator.calls)
	}
	raw, err := os.ReadFile(configPath)
	if err != nil || string(raw) != wantConfig {
		t.Fatalf("written config did not match the exact combined model limits: %v", err)
	}
	root, err := parseJSON5(raw)
	if err != nil {
		t.Fatal(err)
	}
	if !ownedCanonicalWithKey(raw, root, key, models, port.baseURL) {
		t.Fatal("combined model limits were not canonical after read-back")
	}
	if !port.modelSyncHealthy(raw, root, key) {
		t.Fatal("combined model limits were not healthy after read-back")
	}
	facts, ok := ownedModelFactsWithKey(raw, root, key, port.baseURL)
	if !ok || len(facts) != len(models) {
		t.Fatal("read-back lost provider or model facts")
	}
	for i, model := range models {
		if facts[i].contextWindow != model.ContextWindow || facts[i].outputTokenLimit != model.OutputTokenLimit {
			t.Fatalf("read-back limit mismatch for %s", model.ID)
		}
	}

	unchanged := checkUnchangedOutputLimitConfig(t, configPath, wantConfig)
	if status := connect(); status != app.PlatformApplyNoOp || validator.calls != 1 {
		t.Fatalf("repeat apply status=%s validations=%d", status, validator.calls)
	}
	unchanged(t)
	status, err := port.SynchronizeModelList(t.Context(), coord)
	if err != nil || status != app.PlatformModelListCurrent || validator.calls != 1 {
		t.Fatalf("repeat sync status=%s error=%v validations=%d", status, err, validator.calls)
	}
	unchanged(t)
}

func TestInvalidOutputLimitsFailClosedAtEachStage(t *testing.T) {
	for _, test := range []struct {
		name  string
		limit TokenLimit
		cause error
	}{
		{"present_zero", TokenLimit{value: 0, present: true}, ErrContextLimitInvalid},
		{"overflow", TokenLimit{value: MaxSafeContextTokens + 1, present: true}, ErrContextLimitOverflow},
	} {
		t.Run(test.name, func(t *testing.T) {
			const retained = "{\"models\":{\"providers\":{}}}\n"
			configPath := outputLimitConfigPath(t)
			if err := os.WriteFile(configPath, []byte(retained), 0o600); err != nil {
				t.Fatal(err)
			}
			unchanged := checkUnchangedOutputLimitConfig(t, configPath, retained)
			model := ModelDescriptor{
				ID: "sentinel-model", Name: "Sentinel Model",
				ContextWindow:    ContextLimit{value: 131072, present: true},
				OutputTokenLimit: TokenLimit{value: 1, present: true},
			}
			resolver := &countingMutableResolver{models: []ModelDescriptor{model}}
			validator := &syncValidator{}
			port := mustTestPortWithResolver(t, configPath, validator, resolver)
			coord := newTestCoordinator(t)
			inspected, err := port.Inspect(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			planned, err := port.Plan(inspected, app.PlatformDesiredConnected)
			if err != nil {
				t.Fatal(err)
			}
			model.OutputTokenLimit = test.limit
			invalidModels := []ModelDescriptor{model}

			resolver.models = invalidModels
			_, err = port.Inspect(t.Context())
			requireOutputLimitFailure(t, err, "openclaw_inspect_invalid", test.cause)
			unchanged(t)

			// Inject the invalid limit after each preceding stage to isolate each guard.
			invalidInspection := inspected.(inspection)
			invalidInspection.snapshot.Models = invalidModels
			_, err = port.Plan(invalidInspection, app.PlatformDesiredConnected)
			requireOutputLimitFailure(t, err, "openclaw_plan_invalid", test.cause)
			unchanged(t)

			invalidPlan := planned.(plan)
			invalidPlan.models = invalidModels
			_, err = port.Apply(t.Context(), invalidPlan, coord)
			requireOutputLimitFailure(t, err, "openclaw_apply_invalid", test.cause)
			unchanged(t)

			provider, err := canonicalProvider([]byte(testGatewayKey), invalidModels, config.GatewayBaseURL())
			if provider != nil || !errors.Is(err, test.cause) {
				t.Fatalf("canonicalProvider returned %d bytes and %v, want no bytes and %v", len(provider), err, test.cause)
			}
			unchanged(t)
			if validator.calls != 0 || coord.withCalls != 0 {
				t.Fatalf("invalid limit reached validation or credential reuse: validations=%d credential calls=%d", validator.calls, coord.withCalls)
			}
		})
	}
}

func requireOutputLimitFailure(t *testing.T, err error, wantCode app.PlatformErrorCode, wantCause error) {
	t.Helper()
	var failure *app.PlatformError
	if !errors.As(err, &failure) || failure.Code() != wantCode || !errors.Is(err, wantCause) {
		t.Fatalf("error=%v, want code=%s cause=%v", err, wantCode, wantCause)
	}
}

func outputLimitConfigPath(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(dir, "openclaw.json")
}

func checkUnchangedOutputLimitConfig(t *testing.T, configPath, wantConfig string) func(*testing.T) {
	t.Helper()
	stamp := time.Unix(1500000000, 0)
	dir := filepath.Dir(configPath)
	for _, path := range []string{configPath, dir} {
		if err := os.Chtimes(path, stamp, stamp); err != nil {
			t.Fatal(err)
		}
	}
	before, err := os.Stat(configPath)
	if err != nil {
		t.Fatal(err)
	}
	return func(t *testing.T) {
		t.Helper()
		raw, err := os.ReadFile(configPath)
		if err != nil || string(raw) != wantConfig {
			t.Fatalf("config bytes changed: %v", err)
		}
		after, err := os.Stat(configPath)
		if err != nil || !os.SameFile(before, after) || !after.ModTime().Equal(stamp) {
			t.Fatalf("config was written or replaced: %v", err)
		}
		// Creating and unlinking a temporary file would also change the directory mtime.
		info, err := os.Stat(dir)
		if err != nil || !info.ModTime().Equal(stamp) {
			t.Fatalf("config directory entries changed: %v", err)
		}
	}
}
