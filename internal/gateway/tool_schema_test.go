package gateway

import (
	"encoding/json"
	"fmt"
	"github.com/abenzerps/w8ro/internal/app"
	"net/http"
	"strings"
	"testing"
)

// Expected wire literal is independent of the production encoder.
func schemaRejectionBody(code string, index int, name, rule string) string {
	prefix := "The tool schema is not supported: "
	if code == codeInvalidRequest {
		prefix = "The tool schema is invalid: "
	}
	location := fmt.Sprintf("tools[%d]", index)
	message := prefix + location + ": " + rule + "."
	nameField := ""
	if name != "" {
		nameField = fmt.Sprintf(",\"tool_name\":%q", name)
	}
	return fmt.Sprintf("{\"error\":{\"message\":%q,\"type\":\"invalid_request_error\",\"code\":%q,\"param\":%q%s,\"rule\":%q}}\n", message, code, location+".function.parameters", nameField, rule)
}

func TestToolSchemaTypedGatewayRejection(t *testing.T) {
	for _, tc := range []struct{ name, parameters, code, rule string }{
		{"root", `{"type":"array","properties":{}}`, codeInvalidRequest, "schema_root_not_object"},
		{"shape", `{"properties":{"SENTINEL_SCHEMA_SECRET":"bad"}}`, codeInvalidRequest, "schema_invalid_structure"},
		{"ref", `{"properties":{"SENTINEL_SCHEMA_SECRET":{"$ref":"https://SENTINEL_REF_SECRET/schema"}}}`, codeUnsupportedToolSchema, "schema_ref_unresolved"},
		{"cycle", `{"$ref":"#"}`, codeUnsupportedToolSchema, "schema_ref_cycle"},
		{"bytes", `{"default":"` + strings.Repeat("x", app.MaxToolSchemaBytes) + `"}`, codeUnsupportedToolSchema, "schema_too_large"},
		{"depth", `{"x":` + strings.Repeat("[", app.MaxToolSchemaDepth) + `0` + strings.Repeat("]", app.MaxToolSchemaDepth) + `}`, codeUnsupportedToolSchema, "schema_too_deep"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			harness := newReleasedDecoderHarness(t)
			body := `{"model":"chat-host-model","messages":[{"role":"user","content":"x"}],"tools":[{"type":"function","function":{"name":"valid","parameters":{}}},{"type":"function","function":{"name":"lookup","parameters":` + tc.parameters + `}}]}`
			response := serveGateway(harness.server, http.MethodPost, chatCompletionsPath, body, []string{"Bearer " + controlTestKey})
			assertGatewayResponse(t, response, http.StatusBadRequest, schemaRejectionBody(tc.code, 1, "lookup", tc.rule))
			if harness.resolver.callCount() != 0 || harness.execution.calls != 0 || harness.executor.calls != 0 || harness.upstream.calls != 0 {
				t.Fatal("rejected schema reached downstream")
			}
			for _, secret := range []string{"SENTINEL_SCHEMA_SECRET", "SENTINEL_REF_SECRET", "https://"} {
				if strings.Contains(response.Body.String(), secret) {
					t.Fatal("schema/cause leaked into message or metadata")
				}
			}
		})
	}
}

func TestToolSchemaRequestBudgetGateway(t *testing.T) {
	for _, count := range []int{app.MaxRequestTools - 1, app.MaxRequestTools, app.MaxRequestTools + 1} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			tools := make([]any, count)
			for i := range tools {
				tools[i] = map[string]any{"type": "function", "function": map[string]any{"name": fmt.Sprintf("tool_%d", i), "parameters": map[string]any{}}}
			}
			raw, _ := json.Marshal(map[string]any{"model": "chat-host-model", "messages": []any{map[string]any{"role": "user", "content": "x"}}, "tools": tools})
			harness := newReleasedDecoderHarness(t)
			response := serveGateway(harness.server, http.MethodPost, chatCompletionsPath, string(raw), []string{"Bearer " + controlTestKey})
			if count <= app.MaxRequestTools {
				assertGatewayResponse(t, response, http.StatusBadGateway, testOpenAIErrorBody(codeAmbiguousTransport))
				if harness.upstream.calls != 1 {
					t.Fatal("supported MCP-size request rejected")
				}
			} else {
				assertGatewayResponse(t, response, http.StatusBadRequest, schemaRejectionBody(codeUnsupportedToolSchema, app.MaxRequestTools, "", "schema_request_budget"))
				if harness.upstream.calls != 0 {
					t.Fatal("over-budget request reached upstream")
				}
			}
		})
	}
}
