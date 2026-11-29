package gateway

import (
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/abenzerps/w8ro/internal/app"
)

func TestChatDecodeContentTypeDoesNotChangeJSONClassification(t *testing.T) {
	for _, contentType := range []string{"", "application/json", "application/json; charset=utf-8", "text/plain", "application/octet-stream", "SENTINEL_INVALID_MEDIA_TYPE"} {
		t.Run(contentType, func(t *testing.T) {
			fixture := newChatFixture(t)
			resolver := &chatResolverFake{resolution: fixture.resolution, found: true}
			server := chatTestServer(t, &controlKeyProvider{key: []byte(controlTestKey)}, resolver, successfulChatExecution(t, "ok"), StatusReady)
			request := gatewayHTTPRequest(http.MethodPost, chatCompletionsPath, strings.NewReader(validChatRequest(false)))
			request.Header.Set("Authorization", "Bearer "+controlTestKey)
			if contentType != "" {
				request.Header.Set("Content-Type", contentType)
			}
			response := httptest.NewRecorder()
			server.httpServer.Handler.ServeHTTP(response, request)
			assertChatCompletionResponse(t, response, http.StatusOK,
				"{\"object\":\"chat.completion\",\"model\":\"chat-host-model\",\"choices\":[{\"index\":0,\"message\":{\"role\":\"assistant\",\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n")
			if resolver.callCount() != 1 {
				t.Fatal("content type prevented model resolution")
			}
		})
	}
}

func TestChatDecodeMixedFailuresKeepClassificationAndExactResponse(t *testing.T) {
	const messages = `"messages":[{"role":"user","content":"hello"}]`
	const unsupportedSchema = `"tools":[{"type":"function","function":{"name":"lookup","parameters":{"properties":{"x":{"$ref":"#/$defs/missing"}}}}}]`
	for _, tc := range []struct {
		name, fields string
		code         GatewayDecodeLocalCode
		reason       app.ExecutionObservationReason
		param        string
	}{
		{"required before parameter type", `"model":null,` + messages + `,"n":"bad"`, LocalCodeInvalidRequest, app.ExecutionObservationReasonTopLevelMissingRequired, ""},
		{"parameter type before model type", `"model":1,` + messages + `,"n":"bad"`, LocalCodeInvalidRequest, app.ExecutionObservationReasonGenerationParametersInvalid, ""},
		{"model before tools", `"model":1,` + messages + `,"tools":1`, LocalCodeInvalidRequest, app.ExecutionObservationReasonModelFieldNotString, ""},
		{"tools before messages", `"model":"chat-host-model","messages":[],"tools":1`, LocalCodeInvalidRequest, app.ExecutionObservationReasonToolsNotArray, ""},
		{"messages before generation", `"model":"chat-host-model","messages":[{"role":"unknown"}],"temperature":5`, LocalCodeInvalidRequest, app.ExecutionObservationReasonMessageRoleUnknown, ""},
		{"generation before stream", `"model":"chat-host-model",` + messages + `,"temperature":5,"stream":"bad"`, LocalCodeInvalidRequest, app.ExecutionObservationReasonGenerationParametersInvalid, ""},
		{"stream before content", `"model":"chat-host-model","messages":[{"role":"user","content":[{"type":"image_url"}]}],"stream":"bad"`, LocalCodeInvalidRequest, app.ExecutionObservationReasonStreamNotBoolean, ""},
		{"stream options before content", `"model":"chat-host-model","messages":[{"role":"user","content":[{"type":"image_url"}]}],"stream":true,"stream_options":1`, LocalCodeInvalidRequest, app.ExecutionObservationReasonStreamOptionsInvalid, ""},
		{"content before parameter and schema", `"model":"chat-host-model","messages":[{"role":"user","content":[{"type":"file"}]}],"n":2,` + unsupportedSchema, LocalCodeUnsupportedContent, app.ExecutionObservationReasonUnsupportedContent, ""},
		{"parameter order before format and schema", `"model":"chat-host-model",` + messages + `,"stop":["x"],"n":2,"response_format":{},` + unsupportedSchema, LocalCodeUnsupportedParameter, app.ExecutionObservationReasonUnsupportedParameter, "n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := "{" + tc.fields + `,"SENTINEL_UNKNOWN_FIELD":true}`
			result := decodeChatRequestClassified(gatewayHTTPRequest(http.MethodPost, chatCompletionsPath, strings.NewReader(body)))
			if result.localCode != tc.code || result.reason != tc.reason || result.param != tc.param || result.schemaFailure != nil {
				t.Fatalf("decode result = %+v", result)
			}
			if result.classification != (gatewayClassificationTally{}) || !reflect.DeepEqual(result.request, normalizedChatRequest{}) {
				t.Fatal("rejected request retained successful classification or normalized input")
			}
			fixture := newChatFixture(t)
			resolver := &chatResolverFake{resolution: fixture.resolution, found: true}
			server := chatTestServer(t, &controlKeyProvider{key: []byte(controlTestKey)}, resolver, &chatExecutionFake{}, StatusReady)
			response := serveGateway(server, http.MethodPost, chatCompletionsPath, body, []string{"Bearer " + controlTestKey})
			want := testOpenAIErrorBody(string(tc.code))
			if tc.param != "" {
				want = testOpenAIErrorParamBody(string(tc.code), tc.param)
			}
			if tc.code == LocalCodeUnsupportedContent {
				want = testUnsupportedContentBody("file")
			}
			assertChatTerminalRejectionResponse(t, response, http.StatusBadRequest, want, "")
			counts := server.gatewayObservations.snapshot()
			if len(counts) != 1 || counts[0].Reason != tc.reason || counts[0].Count != 1 || resolver.callCount() != 0 {
				t.Fatalf("rejection observations = %+v, resolver calls = %d", counts, resolver.callCount())
			}
		})
	}
}
