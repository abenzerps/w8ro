package openclaw

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/abenzerps/w8ro/internal/app"
)

func TestEndpointVisibilityValidatesRetainedModelsBeforeCatalogEquality(t *testing.T) {
	const compat = `"compat":{"supportsStore":false,"supportsDeveloperRole":false,"supportsStrictMode":false,"supportsTools":true,"toolSchemaProfile":"gemini"}`
	const imageInput = `,"input":["text","image"]`
	const maxTokens = `,"maxTokens":32`
	const auth = `,"auth":"api-key"`
	const timeout = `,"timeoutSeconds":3900`
	const first = `{"id":"first","name":"First","contextWindow":64` + maxTokens + `,` + compat + imageInput + `}`
	const second = `{"id":"second","name":"Second",` + compat + `,"input":["text"]}`
	const provider = `{"baseUrl":"http://127.0.0.1:8765/v1","api":"openai-completions","apiKey":"SENTINEL_VISIBILITY_KEY"` + auth + timeout + `,"models":[` + first + `,` + second + `]}`
	limit, err := NewContextLimit(64)
	if err != nil {
		t.Fatal(err)
	}
	output, err := NewTokenLimit(32)
	if err != nil {
		t.Fatal(err)
	}
	models := []ModelDescriptor{{ID: "first", Name: "First", ContextWindow: limit, OutputTokenLimit: output, ImageInput: true}, {ID: "second", Name: "Second"}}
	for _, tc := range []struct {
		name, owned string
		retained    app.PlatformEndpointVisibility
		fresh       app.PlatformEndpointVisibility
	}{
		{"canonical", provider, app.PlatformEndpointVisible, app.PlatformEndpointVisible},
		{"absent_auth", strings.Replace(provider, auth, "", 1), app.PlatformEndpointMisconfigured, app.PlatformEndpointMisconfigured},
		{"wrong_auth", strings.Replace(provider, auth, `,"auth":"oauth"`, 1), app.PlatformEndpointMisconfigured, app.PlatformEndpointMisconfigured},
		{"nonstring_auth", strings.Replace(provider, auth, `,"auth":true`, 1), app.PlatformEndpointMisconfigured, app.PlatformEndpointMisconfigured},
		{"null_auth", strings.Replace(provider, auth, `,"auth":null`, 1), app.PlatformEndpointMisconfigured, app.PlatformEndpointMisconfigured},
		{"duplicate_auth", strings.Replace(provider, auth, auth+auth, 1), app.PlatformEndpointMisconfigured, app.PlatformEndpointMisconfigured},
		{"absent_timeout", strings.Replace(provider, timeout, "", 1), app.PlatformEndpointMisconfigured, app.PlatformEndpointMisconfigured},
		{"wrong_timeout", strings.Replace(provider, timeout, `,"timeoutSeconds":3901`, 1), app.PlatformEndpointMisconfigured, app.PlatformEndpointMisconfigured},
		{"noncanonical_timeout", strings.Replace(provider, timeout, `,"timeoutSeconds":3.9e3`, 1), app.PlatformEndpointMisconfigured, app.PlatformEndpointMisconfigured},
		{"absent_output", strings.Replace(provider, maxTokens, "", 1), app.PlatformEndpointVisible, app.PlatformEndpointMisconfigured},
		{"wrong_output", strings.Replace(provider, maxTokens, `,"maxTokens":33`, 1), app.PlatformEndpointVisible, app.PlatformEndpointMisconfigured},
		{"unexpected_output", strings.Replace(provider, `"name":"Second"`, `"name":"Second"`+maxTokens, 1), app.PlatformEndpointVisible, app.PlatformEndpointMisconfigured},
		{"extra_owned_provider_field", strings.Replace(provider, `"baseUrl":`, `"future":true,"baseUrl":`, 1), app.PlatformEndpointMisconfigured, app.PlatformEndpointMisconfigured},
		{"extra_owned_model_field", strings.Replace(provider, `"name":"First"`, `"name":"First","extra":true`, 1), app.PlatformEndpointMisconfigured, app.PlatformEndpointMisconfigured},
		{"duplicate_model_id", strings.Replace(provider, `"id":"second"`, `"id":"first"`, 1), app.PlatformEndpointMisconfigured, app.PlatformEndpointMisconfigured},
		{"reordered", strings.Replace(provider, first+`,`+second, second+`,`+first, 1), app.PlatformEndpointVisible, app.PlatformEndpointMisconfigured},
		{"shorter", strings.Replace(provider, `,`+second, ``, 1), app.PlatformEndpointVisible, app.PlatformEndpointMisconfigured},
		{"missing_compat", strings.ReplaceAll(provider, `,`+compat, ``), app.PlatformEndpointMisconfigured, app.PlatformEndpointMisconfigured},
		{"legacy_4_field_compat", strings.Replace(provider, `,"toolSchemaProfile":"gemini"`, ``, 1), app.PlatformEndpointMisconfigured, app.PlatformEndpointMisconfigured},
		{"extra_compat_field", strings.Replace(provider, `"toolSchemaProfile":"gemini"`, `"toolSchemaProfile":"gemini","extra":true`, 1), app.PlatformEndpointMisconfigured, app.PlatformEndpointMisconfigured},
		{"wrong_compat_value", strings.Replace(provider, `"supportsTools":true`, `"supportsTools":false`, 1), app.PlatformEndpointMisconfigured, app.PlatformEndpointMisconfigured},
		{"different_name", strings.Replace(provider, `"First"`, `"Other"`, 1), app.PlatformEndpointVisible, app.PlatformEndpointMisconfigured},
		{"different_context", strings.Replace(provider, `:64`, `:65`, 1), app.PlatformEndpointVisible, app.PlatformEndpointMisconfigured},
		{"absent_context", strings.Replace(provider, `,"contextWindow":64`, ``, 1), app.PlatformEndpointVisible, app.PlatformEndpointMisconfigured},
		{"absent_input", strings.Replace(provider, imageInput, "", 1), app.PlatformEndpointMisconfigured, app.PlatformEndpointMisconfigured},
		{"null_input", strings.Replace(provider, imageInput, `,"input":null`, 1), app.PlatformEndpointMisconfigured, app.PlatformEndpointMisconfigured},
		{"text_input", strings.Replace(provider, imageInput, `,"input":["text"]`, 1), app.PlatformEndpointVisible, app.PlatformEndpointMisconfigured},
		{"invalid_input", strings.Replace(provider, imageInput, `,"input":["image","text"]`, 1), app.PlatformEndpointMisconfigured, app.PlatformEndpointMisconfigured},
		{"duplicate_input", strings.Replace(provider, imageInput, imageInput+`,"input":null`, 1), app.PlatformEndpointMisconfigured, app.PlatformEndpointMisconfigured},
		{"scalar_owned", `false`, app.PlatformEndpointMisconfigured, app.PlatformEndpointMisconfigured},
		{"duplicate_owned_field", strings.Replace(provider, `"api":`, `"api":false,"api":`, 1), app.PlatformEndpointMisconfigured, app.PlatformEndpointMisconfigured},
		{"nonobject_model", strings.Replace(provider, first, `null`, 1), app.PlatformEndpointMisconfigured, app.PlatformEndpointMisconfigured},
		{"duplicate_model_field", strings.Replace(provider, `"id":"first"`, `"id":"first","id":"first"`, 1), app.PlatformEndpointMisconfigured, app.PlatformEndpointMisconfigured},
		{"nonobject_compat", strings.Replace(provider, strings.TrimPrefix(compat, `"compat":`), `[]`, 1), app.PlatformEndpointMisconfigured, app.PlatformEndpointMisconfigured},
		{"null_compat", strings.Replace(provider, strings.TrimPrefix(compat, `"compat":`), `null`, 1), app.PlatformEndpointMisconfigured, app.PlatformEndpointMisconfigured},
		{"duplicate_compat_field", strings.Replace(provider, `"supportsStore":false`, `"supportsStore":false,"supportsStore":false`, 1), app.PlatformEndpointMisconfigured, app.PlatformEndpointMisconfigured},
		{"empty_id", strings.Replace(provider, `"id":"first"`, `"id":""`, 1), app.PlatformEndpointMisconfigured, app.PlatformEndpointMisconfigured},
		{"nonstring_name", strings.Replace(provider, `"name":"First"`, `"name":false`, 1), app.PlatformEndpointMisconfigured, app.PlatformEndpointMisconfigured},
		{"wrong_base", strings.Replace(provider, `127.0.0.1`, `localhost`, 1), app.PlatformEndpointMisconfigured, app.PlatformEndpointMisconfigured},
		{"wrong_api", strings.Replace(provider, `openai-completions`, `other`, 1), app.PlatformEndpointMisconfigured, app.PlatformEndpointMisconfigured},
		{"empty_key", strings.Replace(provider, `SENTINEL_VISIBILITY_KEY`, ``, 1), app.PlatformEndpointMisconfigured, app.PlatformEndpointMisconfigured},
		{"empty_models", strings.Replace(provider, first+`,`+second, ``, 1), app.PlatformEndpointMisconfigured, app.PlatformEndpointMisconfigured},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := []byte(`{"agents":{"defaults":{"model":{"primary":"foreign/model","fallbacks":["foreign/backup"]}}},"models":{"providers":{"before":{},"w8ro.com":` + tc.owned + `,"after":{}}}}`)
			root, err := parseJSON5(raw)
			if err != nil {
				t.Fatal(err)
			}
			for _, snapshot := range []ModelSnapshot{
				{}, {Available: true, ModelSyncUnavailable: true, Models: models}, {Available: true, Models: models},
			} {
				want := tc.fresh
				if !snapshot.Available || snapshot.ModelSyncUnavailable {
					want = tc.retained
				}
				got, err := endpointVisibility(raw, root, snapshot, "http://127.0.0.1:8765/v1")
				if err != nil || got != want {
					t.Fatalf("available=%t syncUnavailable=%t: visibility=%s error=%v, want %s", snapshot.Available, snapshot.ModelSyncUnavailable, got, err, want)
				}
			}
		})
	}
}

func TestEndpointVisibilityRejectsNoncanonicalModelLimitsWithoutCatalog(t *testing.T) {
	const compat = `"compat":{"supportsStore":false,"supportsDeveloperRole":false,"supportsStrictMode":false,"supportsTools":true,"toolSchemaProfile":"gemini"}`
	baseRaw := []byte(`{"models":{"providers":{"w8ro.com":{"baseUrl":"http://127.0.0.1:8765/v1","api":"openai-completions","apiKey":"SENTINEL_VISIBILITY_KEY","auth":"api-key","timeoutSeconds":3900,"models":[{"id":"a","name":"A",` + compat + `,"input":["text"]}]}}}}`)
	baseRoot, err := parseJSON5(baseRaw)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := endpointVisibility(baseRaw, baseRoot, ModelSnapshot{}, "http://127.0.0.1:8765/v1"); err != nil || got != app.PlatformEndpointVisible {
		t.Fatalf("canonical baseline visibility=%s error=%v, want visible", got, err)
	}
	for _, field := range []string{"contextWindow", "maxTokens"} {
		for _, token := range []string{`null`, `true`, `"64"`, `0`, `-1`, `1.5`, `1e3`, `9007199254740992`, `18446744073709551616`} {
			t.Run(field+"/"+token, func(t *testing.T) {
				raw := []byte(`{"models":{"providers":{"w8ro.com":{"baseUrl":"http://127.0.0.1:8765/v1","api":"openai-completions","apiKey":"SENTINEL_VISIBILITY_KEY","auth":"api-key","timeoutSeconds":3900,"models":[{"id":"a","name":"A","` + field + `":` + token + `,` + compat + `,"input":["text"]}]}}}}`)
				root, err := parseJSON5(raw)
				if err != nil {
					t.Fatal(err)
				}
				got, err := endpointVisibility(raw, root, ModelSnapshot{}, "http://127.0.0.1:8765/v1")
				if err != nil || got != app.PlatformEndpointMisconfigured {
					t.Fatalf("visibility=%s error=%v", got, err)
				}
			})
		}
	}
}

func TestOpenClawKeyedValidationRejectsWrongAndEmptyKeys(t *testing.T) {
	port, coord, validator, _, raw := modelSyncFixture(t)
	root, err := parseJSON5(raw)
	if err != nil {
		t.Fatal(err)
	}
	validKey := []byte(testGatewayKey)
	wrongKey := []byte("SENTINEL_WRONG_KEY")
	models := []ModelDescriptor{{ID: "old-model", Name: "Old"}}

	if _, ok := ownedModelFactsWithKey(raw, root, validKey, port.baseURL); !ok {
		t.Fatal("matching key rejected by ownedModelFactsWithKey")
	}
	for _, tc := range []struct {
		name string
		key  []byte
	}{
		{"wrong", wrongKey},
		{"nil", nil},
		{"empty", []byte{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, ok := ownedModelFactsWithKey(raw, root, tc.key, port.baseURL); ok {
				t.Fatalf("ownedModelFactsWithKey accepted %s key", tc.name)
			}
			if ownedCanonicalWithKey(raw, root, tc.key, models, port.baseURL) {
				t.Fatalf("ownedCanonicalWithKey accepted %s key", tc.name)
			}
			if port.modelSyncHealthy(raw, root, tc.key) {
				t.Fatalf("modelSyncHealthy accepted %s key", tc.name)
			}
		})
	}

	coord.key.Dispose()
	coord.key, err = app.NewPlatformGatewayKey(wrongKey)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name     string
		resolver ModelResolver
	}{
		{"with_catalog", staticTestResolver{snapshot: ModelSnapshot{Available: true, Models: models}}},
		{"without_catalog", nil},
	} {
		t.Run("InspectConnection/"+tc.name, func(t *testing.T) {
			port.resolver = tc.resolver
			inspected, err := port.InspectConnection(context.Background(), coord)
			if err != nil {
				t.Fatalf("InspectConnection error = %v", err)
			}
			view := inspected.View()
			if view.EndpointVisibility != app.PlatformEndpointMisconfigured ||
				view.ConnectionIssue != app.PlatformIssueKeyMismatch ||
				view.ModelList != app.PlatformModelListBlocked {
				t.Fatalf("wrong key view = %+v, want misconfigured/key_mismatch/blocked", view)
			}
			status, syncErr := port.SynchronizeModelList(context.Background(), coord)
			if status != app.PlatformModelListBlocked || syncErr == nil || validator.calls != 0 {
				t.Fatalf("wrong key sync = %s / %v (validations=%d)", status, syncErr, validator.calls)
			}
		})
	}
}

func TestOpenClawCanonicalApplyRemainsVisibleWithAndWithoutCatalog(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(dir, "openclaw.json")
	ctxLimit, err := NewContextLimit(131072)
	if err != nil {
		t.Fatal(err)
	}
	outLimit, err := NewTokenLimit(8192)
	if err != nil {
		t.Fatal(err)
	}
	models := []ModelDescriptor{
		{ID: "google-gemini/gemini-2.5-flash", Name: "Gemini 2.5 Flash", ContextWindow: ctxLimit, OutputTokenLimit: outLimit, ImageInput: true},
		{ID: "google-gemini/gemini-2.5-pro", Name: "Gemini 2.5 Pro"},
	}
	coord := newTestCoordinator(t)
	freshResolver := staticTestResolver{snapshot: ModelSnapshot{Available: true, Models: models}}
	port := mustTestPortWithResolver(t, configPath, acceptingValidator{}, freshResolver).(*platformPort)

	inspected, err := port.Inspect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	planned, err := port.Plan(inspected, app.PlatformDesiredConnected)
	if err != nil {
		t.Fatal(err)
	}
	applied, err := port.Apply(context.Background(), planned, coord)
	if err != nil || applied.EndpointVisibility != app.PlatformEndpointVisible {
		t.Fatalf("Apply() = %+v, err = %v", applied, err)
	}
	written, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name       string
		resolver   ModelResolver
		wantModels app.PlatformModelListStatus
	}{
		{"fresh_catalog", freshResolver, app.PlatformModelListCurrent},
		{"nil_resolver", nil, app.PlatformModelListUnavailable},
		{"sync_unavailable_catalog", staticTestResolver{snapshot: ModelSnapshot{Available: true, ModelSyncUnavailable: true, Models: models}}, app.PlatformModelListUnavailable},
	} {
		t.Run("canonical/"+tc.name, func(t *testing.T) {
			port.resolver = tc.resolver
			rawInspected, err := port.Inspect(context.Background())
			if err != nil || rawInspected.View().EndpointVisibility != app.PlatformEndpointVisible {
				t.Fatalf("raw Inspect() = %+v, err = %v", rawInspected, err)
			}
			conn, err := port.InspectConnection(context.Background(), coord)
			if err != nil {
				t.Fatalf("InspectConnection() err = %v", err)
			}
			view := conn.View()
			if view.EndpointVisibility != app.PlatformEndpointVisible || view.ConnectionIssue != "" || view.ModelList != tc.wantModels {
				t.Fatalf("InspectConnection() = %+v, want visible/models=%s", view, tc.wantModels)
			}
		})
	}

	const compat = `,"compat":{"supportsStore":false,"supportsDeveloperRole":false,"supportsStrictMode":false,"supportsTools":true,"toolSchemaProfile":"gemini"}`
	for _, tc := range []struct {
		name   string
		mutate func([]byte) []byte
	}{
		{"missing_compat", func(in []byte) []byte { return bytes.Replace(in, []byte(compat), nil, 1) }},
		{"extra_owned_provider_field", func(in []byte) []byte {
			return bytes.Replace(in, []byte(`"baseUrl":`), []byte(`"future":true,"baseUrl":`), 1)
		}},
		{"extra_owned_model_field", func(in []byte) []byte {
			return bytes.Replace(in, []byte(`"name":"Gemini 2.5 Pro"`), []byte(`"name":"Gemini 2.5 Pro","extra":true`), 1)
		}},
	} {
		t.Run("noncanonical_without_catalog/"+tc.name, func(t *testing.T) {
			edited := tc.mutate(written)
			if bytes.Equal(edited, written) {
				t.Fatalf("mutation %s did not change written config", tc.name)
			}
			if err := os.WriteFile(configPath, edited, 0o600); err != nil {
				t.Fatal(err)
			}
			port.resolver = nil
			rawInspected, err := port.Inspect(context.Background())
			if err != nil || rawInspected.View().EndpointVisibility != app.PlatformEndpointMisconfigured {
				t.Fatalf("raw Inspect() = %+v, err = %v, want misconfigured", rawInspected, err)
			}
			conn, err := port.InspectConnection(context.Background(), coord)
			if err != nil {
				t.Fatalf("InspectConnection() err = %v", err)
			}
			view := conn.View()
			if view.EndpointVisibility != app.PlatformEndpointMisconfigured ||
				view.ConnectionIssue != app.PlatformIssueConfigInvalid ||
				view.ModelList != app.PlatformModelListBlocked {
				t.Fatalf("InspectConnection() = %+v, want misconfigured/config_invalid/blocked", view)
			}
		})
	}
}

func TestEndpointVisibilityPreservesOwnedPathErrorAndAbsence(t *testing.T) {
	for _, tc := range []struct {
		name, raw string
		wantErr   error
	}{
		{"empty", `{}`, nil},
		{"no_providers", `{"models":{}}`, nil},
		{"only_foreign", `{"models":{"providers":{"foreign":{"models":false}}}}`, nil},
		{"invalid_models", `{"models":false}`, errConfigInvalid},
		{"invalid_providers", `{"models":{"providers":[]}}`, errConfigInvalid},
		{"duplicate_models", `{"models":{},"models":{}}`, errConfigAmbiguous},
		{"duplicate_owned", `{"models":{"providers":{"w8ro.com":{},"w8ro.com":{}}}}`, errConfigAmbiguous},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := []byte(tc.raw)
			root, err := parseJSON5(raw)
			if err != nil {
				t.Fatal(err)
			}
			got, err := endpointVisibility(raw, root, ModelSnapshot{}, "http://127.0.0.1:8765/v1")
			want := app.PlatformEndpointAbsent
			if tc.wantErr != nil {
				want = ""
			}
			if !errors.Is(err, tc.wantErr) || got != want {
				t.Fatalf("visibility=%s error=%v, want %s / %v", got, err, want, tc.wantErr)
			}
		})
	}
}
