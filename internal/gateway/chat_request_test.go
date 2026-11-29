package gateway

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/abenzerps/w8ro/internal/app"
)

func decodeChatRequest(r *http.Request) (normalizedChatRequest, bool) {
	result := decodeChatRequestClassified(r)
	return result.request, result.localCode == ""
}

func TestDecodeStrictChatJSONEnforcesDepthTokenAndKeyCaps(t *testing.T) {
	t.Run("depth_boundary", func(t *testing.T) {
		atLimit := `{"a":` + strings.Repeat("[", maxChatJSONDepth-1) + `0` + strings.Repeat("]", maxChatJSONDepth-1) + `}`
		if _, err := decodeStrictChatJSON([]byte(atLimit)); err != nil {
			t.Fatalf("depth %d rejected: %v", maxChatJSONDepth, err)
		}
		overLimit := `{"a":` + strings.Repeat("[", maxChatJSONDepth) + `0` + strings.Repeat("]", maxChatJSONDepth) + `}`
		if _, err := decodeStrictChatJSON([]byte(overLimit)); err == nil {
			t.Fatalf("depth %d unexpectedly accepted", maxChatJSONDepth+1)
		}
	})

	t.Run("token_cap_rejects_flat_array_and_accepts_at_limit", func(t *testing.T) {
		buildArray := func(elements int) []byte {
			var b strings.Builder
			b.Grow(elements*2 + 2)
			b.WriteByte('[')
			for i := 0; i < elements; i++ {
				if i > 0 {
					b.WriteByte(',')
				}
				b.WriteByte('0')
			}
			b.WriteByte(']')
			return []byte(b.String())
		}
		// '[' + elements scalars = maxChatJSONTokens.
		if _, err := decodeStrictChatJSON(buildArray(maxChatJSONTokens - 1)); err != nil {
			t.Fatalf("exact token cap rejected: %v", err)
		}
		if _, err := decodeStrictChatJSON(buildArray(maxChatJSONTokens)); err == nil {
			t.Fatal("over token cap unexpectedly accepted")
		}
	})

	t.Run("key_cap_rejects_flat_object_and_accepts_at_limit", func(t *testing.T) {
		buildObject := func(keys int) []byte {
			var b strings.Builder
			b.Grow(keys*10 + 2)
			b.WriteByte('{')
			for i := 0; i < keys; i++ {
				if i > 0 {
					b.WriteByte(',')
				}
				b.WriteString(`"k`)
				b.WriteString(strconv.Itoa(i))
				b.WriteString(`":0`)
			}
			b.WriteByte('}')
			return []byte(b.String())
		}
		if _, err := decodeStrictChatJSON(buildObject(maxChatJSONKeys)); err != nil {
			t.Fatalf("exact key cap rejected: %v", err)
		}
		if _, err := decodeStrictChatJSON(buildObject(maxChatJSONKeys + 1)); err == nil {
			t.Fatal("over key cap unexpectedly accepted")
		}
	})

	t.Run("preserves_max_request_tool_schema_nodes", func(t *testing.T) {
		// 32 tools * 8192 schema nodes = 262,144 == app.MaxRequestToolSchemaNodes.
		// Each schema has root object (1) + "type":"object" (1) + "properties":{} (1)
		// + 4094 properties each with {"type":"string"} (2 nodes each: object + scalar)
		// + 1 extra property with {} (1 node) = 1 + 1 + 1 + 8188 + 1 = 8192 nodes.
		var schemaBuilder strings.Builder
		schemaBuilder.WriteString(`{"type":"object","properties":{"p0":{}`)
		for i := 1; i <= 4094; i++ {
			schemaBuilder.WriteString(`,"p`)
			schemaBuilder.WriteString(strconv.Itoa(i))
			schemaBuilder.WriteString(`":{"type":"string"}`)
		}
		schemaBuilder.WriteString(`}}`)
		oneSchema := schemaBuilder.String()

		var reqBuilder strings.Builder
		reqBuilder.WriteString(`{"model":"chat-host-model","messages":[{"role":"user","content":"hi"}],"tools":[`)
		for i := 0; i < 32; i++ {
			if i > 0 {
				reqBuilder.WriteByte(',')
			}
			reqBuilder.WriteString(`{"type":"function","function":{"name":"tool_`)
			reqBuilder.WriteString(strconv.Itoa(i))
			reqBuilder.WriteString(`","parameters":`)
			reqBuilder.WriteString(oneSchema)
			reqBuilder.WriteString(`}}`)
		}
		reqBuilder.WriteString(`]}`)

		req := gatewayHTTPRequest(http.MethodPost, chatCompletionsPath, strings.NewReader(reqBuilder.String()))
		outcome := decodeChatRequestClassified(req)
		if outcome.localCode != "" || len(outcome.request.tools) != 32 {
			t.Fatalf("max request tool schema nodes request failed: code=%s reason=%s tools=%d", outcome.localCode, outcome.reason, len(outcome.request.tools))
		}
	})

	t.Run("rejects_nested_tool_call_arguments_dos", func(t *testing.T) {
		deepArgs := `{\"a\":` + strings.Repeat("[", 129) + `0` + strings.Repeat("]", 129) + `}`
		body := `{"model":"chat-host-model","messages":[` +
			`{"role":"user","content":"hi"},` +
			`{"role":"assistant","tool_calls":[{"id":"c1","type":"function","function":{"name":"lookup","arguments":"` + deepArgs + `"}}]},` +
			`{"role":"tool","tool_call_id":"c1","content":"ok"}]}`
		outcome := decodeChatRequestClassified(gatewayHTTPRequest(http.MethodPost, chatCompletionsPath, strings.NewReader(body)))
		if outcome.localCode != LocalCodeInvalidRequest || outcome.reason != app.ExecutionObservationReasonAssistantToolCallInvalid {
			t.Fatalf("nested deep tool args = %s/%s, want invalid_request/assistant_tool_call_invalid", outcome.localCode, outcome.reason)
		}

		var manyTokens strings.Builder
		manyTokens.WriteString(`{\"a\":[`)
		for i := 0; i < 262144; i++ {
			if i > 0 {
				manyTokens.WriteByte(',')
			}
			manyTokens.WriteByte('0')
		}
		manyTokens.WriteString(`]}`)
		bodyTokens := `{"model":"chat-host-model","messages":[` +
			`{"role":"user","content":"hi"},` +
			`{"role":"assistant","tool_calls":[{"id":"c1","type":"function","function":{"name":"lookup","arguments":"` + manyTokens.String() + `"}}]},` +
			`{"role":"tool","tool_call_id":"c1","content":"ok"}]}`
		outcomeTokens := decodeChatRequestClassified(gatewayHTTPRequest(http.MethodPost, chatCompletionsPath, strings.NewReader(bodyTokens)))
		if outcomeTokens.localCode != LocalCodeInvalidRequest || outcomeTokens.reason != app.ExecutionObservationReasonAssistantToolCallInvalid {
			t.Fatalf("nested token-bomb tool args = %s/%s, want invalid_request/assistant_tool_call_invalid", outcomeTokens.localCode, outcomeTokens.reason)
		}
	})
}

func TestReadBoundedRequestBodySingleBufferAndEdgeCases(t *testing.T) {
	t.Run("exact_content_length_single_buffer", func(t *testing.T) {
		payload := []byte(validChatRequest(false))
		body, err := readBoundedRequestBody(bytes.NewReader(payload), int64(len(payload)), maxChatRequestBytes)
		if err != nil {
			t.Fatalf("readBoundedRequestBody: %v", err)
		}
		if !bytes.Equal(body, payload) {
			t.Fatalf("body mismatch: got %d bytes, want %d", len(body), len(payload))
		}
		if cap(body) != len(payload)+1 {
			t.Fatalf("cap(body) = %d, want exact single-buffer capacity %d", cap(body), len(payload)+1)
		}
		outcome := decodeChatRequestBody(body, err)
		if outcome.localCode != "" {
			t.Fatalf("decodeChatRequestBody = %s/%s, want valid", outcome.localCode, outcome.reason)
		}
		for i, b := range body {
			if b != 0 {
				t.Fatalf("byte %d not zeroed: %02x", i, b)
			}
		}
	})

	t.Run("short_body_early_eof_rejected_and_zeroed", func(t *testing.T) {
		payload := []byte(`{"model":"chat-host-model"}`)
		body, err := readBoundedRequestBody(bytes.NewReader(payload), int64(len(payload)+10), maxChatRequestBytes)
		if !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("err = %v, want ErrUnexpectedEOF", err)
		}
		outcome := decodeChatRequestBody(body, err)
		if outcome.localCode != LocalCodeInvalidRequest || outcome.reason != app.ExecutionObservationReasonBodyReadInvalid {
			t.Fatalf("short body = %s/%s, want invalid_request/body_read_invalid", outcome.localCode, outcome.reason)
		}
		for i, b := range body {
			if b != 0 {
				t.Fatalf("short body byte %d not zeroed: %02x", i, b)
			}
		}
	})

	t.Run("body_exceeding_declared_content_length_returns_request_too_large", func(t *testing.T) {
		payload := []byte(validChatRequest(false))
		req := gatewayHTTPRequest(http.MethodPost, chatCompletionsPath, bytes.NewReader(payload))
		req.ContentLength = int64(len(payload) - 1)
		outcome := decodeChatRequestClassified(req)
		if outcome.localCode != LocalCodeRequestTooLarge || outcome.reason != app.ExecutionObservationReasonBodySizeExceeded {
			t.Fatalf("exceeded ContentLength = %s/%s, want request_too_large/body_size_exceeded", outcome.localCode, outcome.reason)
		}
	})

	t.Run("read_error_mid_stream_rejected_and_zeroed", func(t *testing.T) {
		partial := []byte(`{"model":"secret-prompt`)
		reader := io.MultiReader(bytes.NewReader(partial), iotest.ErrReader(errors.New("read failed")))
		body, err := readBoundedRequestBody(reader, 100, maxChatRequestBytes)
		if err == nil {
			t.Fatal("expected read error")
		}
		outcome := decodeChatRequestBody(body, err)
		if outcome.localCode != LocalCodeInvalidRequest || outcome.reason != app.ExecutionObservationReasonBodyReadInvalid {
			t.Fatalf("read error = %s/%s, want invalid_request/body_read_invalid", outcome.localCode, outcome.reason)
		}
		for i, b := range body {
			if b != 0 {
				t.Fatalf("partial byte %d not zeroed: %02x", i, b)
			}
		}
	})

	t.Run("declared_50mib_early_eof_or_error_does_not_preallocate", func(t *testing.T) {
		bodyEOF, errEOF := readBoundedRequestBody(bytes.NewReader(nil), maxChatRequestBytes, maxChatRequestBytes)
		if !errors.Is(errEOF, io.ErrUnexpectedEOF) {
			t.Fatalf("empty 50MiB read err = %v, want ErrUnexpectedEOF", errEOF)
		}
		if cap(bodyEOF) > 8192 {
			t.Fatalf("cap(bodyEOF) = %d, want <= 8192 (no upfront 50MiB allocation)", cap(bodyEOF))
		}

		bodyErr, errRead := readBoundedRequestBody(iotest.ErrReader(errors.New("stall timeout")), maxChatRequestBytes, maxChatRequestBytes)
		if errRead == nil {
			t.Fatal("expected read error")
		}
		if cap(bodyErr) > 8192 {
			t.Fatalf("cap(bodyErr) = %d, want <= 8192 (no upfront 50MiB allocation)", cap(bodyErr))
		}
	})

	t.Run("chunked_growth_and_overflow", func(t *testing.T) {
		payload := []byte(validChatRequest(false) + strings.Repeat(" ", 10000))
		body, err := readBoundedRequestBody(bytes.NewReader(payload), -1, maxChatRequestBytes)
		if err != nil || !bytes.Equal(body, payload) {
			t.Fatalf("chunked read = len %d err %v", len(body), err)
		}
		outcome := decodeChatRequestBody(body, err)
		if outcome.localCode != "" {
			t.Fatalf("chunked decode = %s/%s, want valid", outcome.localCode, outcome.reason)
		}
		for i, b := range body {
			if b != 0 {
				t.Fatalf("chunked byte %d not zeroed: %02x", i, b)
			}
		}

		over, err := readBoundedRequestBody(io.LimitReader(&repeatingByteReader{val: 'a'}, 200), -1, 100)
		if err != nil || len(over) != 101 {
			t.Fatalf("chunked overflow = len %d err %v, want len 101 err nil", len(over), err)
		}
	})
}

func TestRawToolParametersCaptureEdgeCases(t *testing.T) {
	t.Run("whitespace_multibyte_and_escaped_braces_survive_body_zeroing", func(t *testing.T) {
		rawBody := []byte("{\n\t\"model\": \"chat-host-model\",\n\t\"messages\": [{\"role\": \"user\", \"content\": \"merhaba dünya 🚀\"}],\n\t\"tools\": [\n\t\t{\n\t\t\t\"type\": \"function\",\n\t\t\t\"function\": {\n\t\t\t\t\"name\": \"lookup-item\",\n\t\t\t\t\"description\": \"türkçe açıklaması { }\",\n\t\t\t\t\"parameters\"  :  \n\t\t\t\t{ \"type\" : \"object\" , \"properties\" : { \"q\" : { \"type\" : \"string\" , \"description\" : \"brace } and { and \\\"quoted\\\"\" } } }\n\t\t\t}\n\t\t}\n\t]\n}")
		bodyCopy := bytes.Clone(rawBody)
		outcome := decodeChatRequestBody(bodyCopy, nil)
		if outcome.localCode != "" || len(outcome.request.tools) != 1 {
			t.Fatalf("raw parameters decode = %s/%s tools=%d", outcome.localCode, outcome.reason, len(outcome.request.tools))
		}
		// Verify bodyCopy was zeroed while ToolSchema kept an independent compact copy.
		for i, b := range bodyCopy {
			if b != 0 {
				t.Fatalf("bodyCopy[%d] not zeroed: %02x", i, b)
			}
		}
		got := string(outcome.request.tools[0].Schema().JSON())
		want := `{"type":"object","properties":{"q":{"type":"string","description":"brace } and { and \"quoted\""}}}`
		if got != want {
			t.Fatalf("ToolSchema.JSON() = %s, want %s", got, want)
		}
	})

	t.Run("null_and_non_object_parameters", func(t *testing.T) {
		nullBody := `{"model":"chat-host-model","messages":[{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":"lookup","parameters":null}}]}`
		nullOutcome := decodeChatRequestClassified(gatewayHTTPRequest(http.MethodPost, chatCompletionsPath, strings.NewReader(nullBody)))
		if nullOutcome.localCode != "" || len(nullOutcome.request.tools) != 1 || string(nullOutcome.request.tools[0].Schema().JSON()) != `{"type":"object","properties":{}}` {
			t.Fatalf("null parameters = %s/%s", nullOutcome.localCode, nullOutcome.reason)
		}

		arrayBody := `{"model":"chat-host-model","messages":[{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":"lookup","parameters":[1,2]}}]}`
		arrayOutcome := decodeChatRequestClassified(gatewayHTTPRequest(http.MethodPost, chatCompletionsPath, strings.NewReader(arrayBody)))
		if arrayOutcome.localCode != LocalCodeInvalidRequest || arrayOutcome.reason != app.ExecutionObservationReasonToolParametersInvalid {
			t.Fatalf("array parameters = %s/%s, want invalid_request/tool_parameters_invalid", arrayOutcome.localCode, arrayOutcome.reason)
		}
	})

	t.Run("duplicate_key_inside_parameters_rejected_before_unsupported_parameter", func(t *testing.T) {
		body := `{"model":"chat-host-model","n":2,"messages":[{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object","properties":{"a":{"type":"string"},"a":{"type":"number"}}}}}]}`
		outcome := decodeChatRequestClassified(gatewayHTTPRequest(http.MethodPost, chatCompletionsPath, strings.NewReader(body)))
		if outcome.localCode != LocalCodeInvalidRequest || outcome.reason != app.ExecutionObservationReasonJSONSyntaxOrDuplicate {
			t.Fatalf("duplicate key in parameters = %s/%s, want invalid_request/json_syntax_or_duplicate", outcome.localCode, outcome.reason)
		}
	})

	t.Run("whitespace_padded_schema_over_256kib_raw_compacts_and_accepted", func(t *testing.T) {
		paddedSchema := `{"type":"object","properties":{}` + strings.Repeat(" ", app.MaxToolSchemaBytes+1024) + `}`
		body := `{"model":"chat-host-model","messages":[{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":"lookup","parameters":` + paddedSchema + `}}]}`
		outcome := decodeChatRequestClassified(gatewayHTTPRequest(http.MethodPost, chatCompletionsPath, strings.NewReader(body)))
		if outcome.localCode != "" || len(outcome.request.tools) != 1 {
			t.Fatalf("whitespace-padded valid schema = %s/%s tools=%d, want accepted", outcome.localCode, outcome.reason, len(outcome.request.tools))
		}
		if got := string(outcome.request.tools[0].Schema().JSON()); got != `{"type":"object","properties":{}}` {
			t.Fatalf("compacted schema = %s", got)
		}
	})

	t.Run("whitespace_padded_invalid_schema_root_keeps_structure_precedence_over_unsupported_parameter", func(t *testing.T) {
		paddedInvalid := `{"type":123` + strings.Repeat(" ", app.MaxToolSchemaBytes+1024) + `}`
		body := `{"model":"chat-host-model","n":2,"messages":[{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":"lookup","parameters":` + paddedInvalid + `}}]}`
		outcome := decodeChatRequestClassified(gatewayHTTPRequest(http.MethodPost, chatCompletionsPath, strings.NewReader(body)))
		if outcome.localCode != LocalCodeInvalidRequest || outcome.schemaFailure == nil || outcome.schemaFailure.rule != "schema_root_not_object" {
			t.Fatalf("padded invalid root + n=2 = %s/%s failure=%+v, want invalid_request/schema_root_not_object", outcome.localCode, outcome.reason, outcome.schemaFailure)
		}
	})
}

func TestBoundedToolParametersCompactionAndClear(t *testing.T) {
	t.Run("preserves_escaped_quotes_backslashes_and_string_whitespace", func(t *testing.T) {
		raw := []byte("{\n\t\"type\" : \"object\" ,\n\t\"properties\" : {\n\t\t\"a\" : { \"type\" : \"string\" , \"description\" : \"keep  spaces\\tand \\\\\\\"quotes\\\" and trailing slash\\\\\" }\n\t}\n}")
		got := compactBoundedToolParameters(raw)
		var want bytes.Buffer
		if err := json.Compact(&want, raw); err != nil {
			t.Fatalf("json.Compact: %v", err)
		}
		if !bytes.Equal(got, want.Bytes()) {
			t.Fatalf("compactBoundedToolParameters mismatch:\ngot:  %s\nwant: %s", got, want.Bytes())
		}
	})

	t.Run("exact_max_tool_schema_bytes_with_outer_whitespace_accepted_and_plus_one_rejected", func(t *testing.T) {
		prefix := `{"type":"object","description":"`
		suffix := `"}`
		exactPayload := prefix + strings.Repeat("a", app.MaxToolSchemaBytes-len(prefix)-len(suffix)) + suffix
		if len(exactPayload) != app.MaxToolSchemaBytes {
			t.Fatalf("fixture len = %d, want %d", len(exactPayload), app.MaxToolSchemaBytes)
		}
		paddedExact := exactPayload[:1] + strings.Repeat(" ", 8192) + exactPayload[1:]
		bodyExact := `{"model":"chat-host-model","messages":[{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":"exact","parameters":` + paddedExact + `}}]}`
		outcomeExact := decodeChatRequestClassified(gatewayHTTPRequest(http.MethodPost, chatCompletionsPath, strings.NewReader(bodyExact)))
		if outcomeExact.localCode != "" || len(outcomeExact.request.tools) != 1 || len(outcomeExact.request.tools[0].Schema().JSON()) != app.MaxToolSchemaBytes {
			t.Fatalf("exact MaxToolSchemaBytes with whitespace failed: %s/%s", outcomeExact.localCode, outcomeExact.reason)
		}

		overPayload := prefix + strings.Repeat("a", app.MaxToolSchemaBytes-len(prefix)-len(suffix)+1) + suffix
		bodyOver := `{"model":"chat-host-model","messages":[{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":"over","parameters":` + overPayload + `}}]}`
		outcomeOver := decodeChatRequestClassified(gatewayHTTPRequest(http.MethodPost, chatCompletionsPath, strings.NewReader(bodyOver)))
		if outcomeOver.localCode != LocalCodeUnsupportedToolSchema || outcomeOver.schemaFailure == nil || outcomeOver.schemaFailure.rule != "schema_too_large" {
			t.Fatalf("MaxToolSchemaBytes+1 = %s/%s failure=%+v, want unsupported_tool_schema/schema_too_large", outcomeOver.localCode, outcomeOver.reason, outcomeOver.schemaFailure)
		}
	})

	t.Run("duplicate_name_precedence_over_oversized_schema", func(t *testing.T) {
		oversized := `{"type":"object","description":"` + strings.Repeat("a", app.MaxToolSchemaBytes+4096) + `"}`
		body := `{"model":"chat-host-model","messages":[{"role":"user","content":"hi"}],"tools":[` +
			`{"type":"function","function":{"name":"lookup","parameters":{"type":"object"}}},` +
			`{"type":"function","function":{"name":"lookup","parameters":` + oversized + `}}]}`
		outcome := decodeChatRequestClassified(gatewayHTTPRequest(http.MethodPost, chatCompletionsPath, strings.NewReader(body)))
		if outcome.localCode != LocalCodeInvalidRequest || outcome.reason != app.ExecutionObservationReasonToolNameDuplicate {
			t.Fatalf("duplicate + oversized = %s/%s, want invalid_request/tool_name_duplicate", outcome.localCode, outcome.reason)
		}
	})

	t.Run("clears_raw_tool_parameters_on_parse_error_paths", func(t *testing.T) {
		cases := []struct {
			name string
			body string
		}{
			{
				name: "duplicate_key_in_later_tool",
				body: `{"model":"chat-host-model","messages":[{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":"first","parameters":{"type":"object","description":"SENTINEL_SECRET_SCHEMA"}}},{"type":"function","function":{"name":"second","name":"dup"}}]}`,
			},
			{
				name: "syntax_error_after_tool",
				body: `{"model":"chat-host-model","tools":[{"type":"function","function":{"name":"first","parameters":{"type":"object","description":"SENTINEL_SECRET_SCHEMA"}}}],"messages":[broken]}`,
			},
			{
				name: "trailing_tokens_after_root",
				body: `{"model":"chat-host-model","messages":[{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":"first","parameters":{"type":"object","description":"SENTINEL_SECRET_SCHEMA"}}}]} trailing`,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				raw := []byte(tc.body)
				decoder := json.NewDecoder(bytes.NewReader(raw))
				decoder.UseNumber()
				var budget chatJSONBudget
				var tracker chatToolSchemaTracker
				_, err := decodeStrictChatValue(decoder, raw, 0, chatPathRoot, &budget, &tracker)
				if err == nil {
					if token, trailingErr := decoder.Token(); trailingErr != io.EOF || token != nil {
						err = errors.New(codeInvalidRequest)
					}
				}
				if err == nil {
					t.Fatal("expected parse error")
				}
				if len(tracker.params) == 0 {
					t.Fatal("expected tool parameters to be captured before later parse error")
				}
				// Verify tracked buffer held data prior to cleanup, then confirm decodeStrictChatJSONTracked clears on error.
				clearRawToolParameters(tracker.params)
				if _, params, aliased, trackedErr := decodeStrictChatJSONTracked(raw); trackedErr == nil || params != nil || aliased {
					t.Fatalf("decodeStrictChatJSONTracked = (%v, %t, %v), want error, nil params, and unaliased", params, aliased, trackedErr)
				}
			})
		}
	})

	t.Run("clears_all_raw_tool_parameters_on_all_object_decode_paths", func(t *testing.T) {
		oversized := `{"type":"object","description":"` + strings.Repeat("s", app.MaxToolSchemaBytes+1024) + `"}`
		var tooManyTools strings.Builder
		tooManyTools.WriteString(`{"model":"chat-host-model","messages":[{"role":"user","content":"hi"}],"tools":[`)
		for i := range app.MaxRequestTools + 1 {
			if i > 0 {
				tooManyTools.WriteByte(',')
			}
			tooManyTools.WriteString(`{"type":"function","function":{"name":"t`)
			tooManyTools.WriteString(strconv.Itoa(i))
			tooManyTools.WriteString(`","parameters":{"type":"object","description":"SENTINEL_MANY"}}}`)
		}
		tooManyTools.WriteString(`]}`)

		cases := []struct {
			name     string
			body     string
			wantCode GatewayDecodeLocalCode
		}{
			{
				name:     "valid_request",
				body:     `{"model":"chat-host-model","messages":[{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":"t1","parameters":{"type":"object","description":"SENTINEL_OK"}}}]}`,
				wantCode: "",
			},
			{
				name:     "missing_messages_before_tool_parse",
				body:     `{"model":"chat-host-model","tools":[{"type":"function","function":{"name":"t1","parameters":{"type":"object","description":"SENTINEL_MISSING"}}}]}`,
				wantCode: LocalCodeInvalidRequest,
			},
			{
				name:     "invalid_model_before_tool_parse",
				body:     `{"model":123,"messages":[{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":"t1","parameters":{"type":"object","description":"SENTINEL_MODEL"}}}]}`,
				wantCode: LocalCodeInvalidRequest,
			},
			{
				name:     "exceeds_max_request_tools",
				body:     tooManyTools.String(),
				wantCode: LocalCodeUnsupportedToolSchema,
			},
			{
				name:     "duplicate_tool_name_with_unvisited_tail",
				body:     `{"model":"chat-host-model","messages":[{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":"dup","parameters":{"type":"object","description":"SENTINEL_0"}}},{"type":"function","function":{"name":"dup","parameters":{"type":"object","description":"SENTINEL_1"}}},{"type":"function","function":{"name":"tail","parameters":{"type":"object","description":"SENTINEL_2"}}}]}`,
				wantCode: LocalCodeInvalidRequest,
			},
			{
				name:     "invalid_second_tool_description",
				body:     `{"model":"chat-host-model","messages":[{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":"t1","parameters":{"type":"object","description":"SENTINEL_0"}}},{"type":"function","function":{"name":"t2","description":42,"parameters":{"type":"object","description":"SENTINEL_1"}}}]}`,
				wantCode: LocalCodeInvalidRequest,
			},
			{
				name:     "oversized_schema",
				body:     `{"model":"chat-host-model","messages":[{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":"big","parameters":` + oversized + `}}]}`,
				wantCode: LocalCodeUnsupportedToolSchema,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				decoded, rawParams, _, err := decodeStrictChatJSONTracked([]byte(tc.body))
				if err != nil {
					t.Fatalf("decodeStrictChatJSONTracked: %v", err)
				}
				if len(rawParams) == 0 {
					t.Fatal("expected at least one tracked rawToolParameters buffer")
				}
				// Hold slice headers to the backing arrays before decodeChatRequestParsed clears them.
				observed := make([][]byte, len(rawParams))
				for i := range rawParams {
					observed[i] = []byte(rawParams[i])
				}
				outcome := decodeChatRequestParsed(decoded, rawParams)
				if outcome.localCode != tc.wantCode {
					t.Fatalf("localCode = %q, want %q (reason=%s)", outcome.localCode, tc.wantCode, outcome.reason)
				}
				for i, buf := range observed {
					for j, b := range buf {
						if b != 0 {
							t.Fatalf("rawToolParameters[%d][%d] not zeroed: %02x", i, j, b)
						}
					}
				}
			})
		}
	})
}

func TestLargeChatRequestBoundedMemory(t *testing.T) {
	t.Run("50mib_whitespace_padded_schema_does_not_allocate_second_large_buffer", func(t *testing.T) {
		// Spread 48 MiB of whitespace across 1024 small schema properties (48 KiB
		// between tokens) so stdlib json.Decoder slides its read window while the
		// raw schema span stays ~48 MiB. Previously json.Compact preallocated 48 MiB.
		const (
			propCount = 1024
			padPerKey = 48 << 10
		)
		spaces := strings.Repeat(" ", padPerKey)
		var b strings.Builder
		b.Grow(propCount*(padPerKey+28) + 256)
		b.WriteString(`{"model":"chat-host-model","messages":[{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object","properties":{`)
		for i := range propCount {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString(spaces)
			b.WriteString(`"p`)
			b.WriteString(strconv.Itoa(i))
			b.WriteString(`":{"type":"string"}`)
		}
		b.WriteString(`}}}}]}`)
		body := []byte(b.String())

		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		outcome := decodeChatRequestBody(body, nil)
		runtime.ReadMemStats(&after)

		if outcome.localCode != "" || len(outcome.request.tools) != 1 {
			t.Fatalf("50MiB whitespace schema = %s/%s tools=%d, want accepted", outcome.localCode, outcome.reason, len(outcome.request.tools))
		}
		if compactedLen := len(outcome.request.tools[0].Schema().JSON()); compactedLen > 40000 {
			t.Fatalf("compacted schema len = %d, want compact (~29 KiB)", compactedLen)
		}
		if delta := after.TotalAlloc - before.TotalAlloc; delta > 12<<20 {
			t.Fatalf("decodeChatRequestBody TotalAlloc delta = %d bytes, want <= 12 MiB (no second 48 MiB compact buffer)", delta)
		}
		for i, b := range body {
			if b != 0 {
				t.Fatalf("body[%d] not zeroed: %02x", i, b)
			}
		}

		// Also verify 49 MiB of contiguous whitespace directly in compactBoundedToolParameters.
		const contiguousPad = 49 << 20
		rawPrefix := `{"type":"object","properties":{}`
		rawContiguous := make([]byte, len(rawPrefix)+contiguousPad+1)
		copy(rawContiguous, rawPrefix)
		for i := len(rawPrefix); i < len(rawPrefix)+contiguousPad; i++ {
			rawContiguous[i] = ' '
		}
		rawContiguous[len(rawContiguous)-1] = '}'
		var cBefore, cAfter runtime.MemStats
		runtime.ReadMemStats(&cBefore)
		compacted := compactBoundedToolParameters(rawContiguous)
		runtime.ReadMemStats(&cAfter)
		defer clear(compacted)
		if string(compacted) != `{"type":"object","properties":{}}` || cap(compacted) > 4096 {
			t.Fatalf("contiguous whitespace compact = len:%d cap:%d", len(compacted), cap(compacted))
		}
		if delta := cAfter.TotalAlloc - cBefore.TotalAlloc; delta > 64<<10 {
			t.Fatalf("contiguous whitespace TotalAlloc delta = %d, want <= 64 KiB", delta)
		}
	})

	t.Run("50mib_dense_oversized_schema_caps_compact_buffer_at_limit_plus_one", func(t *testing.T) {
		const denseBytes = 49 << 20
		prefix := `{"type":"object","description":"`
		suffix := `"}`
		rawSchema := make([]byte, len(prefix)+denseBytes+len(suffix))
		copy(rawSchema, prefix)
		for i := len(prefix); i < len(prefix)+denseBytes; i++ {
			rawSchema[i] = 'a'
		}
		copy(rawSchema[len(prefix)+denseBytes:], suffix)

		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		compacted := compactBoundedToolParameters(rawSchema)
		runtime.ReadMemStats(&after)
		defer clear(compacted)

		if len(compacted) != app.MaxToolSchemaBytes+1 {
			t.Fatalf("len(compacted) = %d, want %d", len(compacted), app.MaxToolSchemaBytes+1)
		}
		if cap(compacted) > app.MaxToolSchemaBytes+1 {
			t.Fatalf("cap(compacted) = %d, want <= %d", cap(compacted), app.MaxToolSchemaBytes+1)
		}
		if delta := after.TotalAlloc - before.TotalAlloc; delta > 2<<20 {
			t.Fatalf("compactBoundedToolParameters TotalAlloc delta = %d bytes, want <= 2 MiB", delta)
		}
	})

	t.Run("50mib_inline_image_request_clears_raw_body", func(t *testing.T) {
		const imageBase64Bytes = 48 << 20
		prefix := `{"model":"chat-host-model","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,`
		suffix := `"}}]}]}`
		body := make([]byte, len(prefix)+imageBase64Bytes+len(suffix))
		copy(body, prefix)
		for i := len(prefix); i < len(prefix)+imageBase64Bytes; i++ {
			body[i] = 'A'
		}
		copy(body[len(prefix)+imageBase64Bytes:], suffix)

		outcome := decodeChatRequestBody(body, nil)
		if outcome.localCode != "" || len(outcome.request.messages) != 1 || !outcome.request.messages[0].HasImageInput() {
			t.Fatalf("50MiB inline image = %s/%s msgs=%d", outcome.localCode, outcome.reason, len(outcome.request.messages))
		}
		for i, b := range body {
			if b != 0 {
				t.Fatalf("image body[%d] not zeroed: %02x", i, b)
			}
		}
	})

	t.Run("513_tools_48mib_request_caps_detached_buffers_and_clears_body", func(t *testing.T) {
		const (
			toolCount  = app.MaxRequestTools + 1
			schemaSize = 96 << 10
		)
		schema := `{"type":"object","description":"` + strings.Repeat("a", schemaSize-36) + `"}`
		var b strings.Builder
		b.Grow(toolCount*(len(schema)+64) + 128)
		b.WriteString(`{"model":"chat-host-model","messages":[{"role":"user","content":"hi"}],"tools":[`)
		for i := range toolCount {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString(`{"type":"function","function":{"name":"tool_`)
			b.WriteString(strconv.Itoa(i))
			b.WriteString(`","parameters":`)
			b.WriteString(schema)
			b.WriteString(`}}`)
		}
		b.WriteString(`]}`)
		body := []byte(b.String())

		// Verify cumulative detached bytes stay bounded under maxDetachedToolSchemaBytes.
		decoded, rawParams, bodyAliased, err := decodeStrictChatJSONTracked(body)
		if err != nil {
			t.Fatalf("decodeStrictChatJSONTracked(513 tools): %v", err)
		}
		if !bodyAliased {
			t.Fatal("expected bodyAliased=true once cumulative tool schemas exceed detach budget")
		}
		totalDetached := 0
		for _, p := range rawParams {
			totalDetached += len(p)
		}
		if totalDetached > maxDetachedToolSchemaBytes {
			t.Fatalf("detached schema bytes = %d, want <= %d", totalDetached, maxDetachedToolSchemaBytes)
		}
		outcomeTracked := decodeChatRequestParsed(decoded, rawParams)
		if outcomeTracked.localCode != LocalCodeUnsupportedToolSchema || outcomeTracked.schemaFailure == nil || outcomeTracked.schemaFailure.rule != "schema_request_budget" {
			t.Fatalf("513 tools parsed = %s/%s failure=%+v, want unsupported_tool_schema/schema_request_budget", outcomeTracked.localCode, outcomeTracked.reason, outcomeTracked.schemaFailure)
		}

		// Verify full decodeChatRequestBody rejects and zeroes the entire 48 MiB body.
		outcome := decodeChatRequestBody(body, nil)
		if outcome.localCode != LocalCodeUnsupportedToolSchema || outcome.schemaFailure == nil || outcome.schemaFailure.rule != "schema_request_budget" {
			t.Fatalf("513 tools decode = %s/%s failure=%+v, want unsupported_tool_schema/schema_request_budget", outcome.localCode, outcome.reason, outcome.schemaFailure)
		}
		for i, v := range body {
			if v != 0 {
				t.Fatalf("513-tool body[%d] not zeroed: %02x", i, v)
			}
		}
	})

	t.Run("500_tools_aliased_preserves_precedence_and_clears_body", func(t *testing.T) {
		const (
			toolCount  = 500
			schemaSize = 10 << 10
		)
		schema := `{"type":"object","description":"` + strings.Repeat("b", schemaSize-36) + `"}`
		buildBody := func(lastName, lastSchema string) []byte {
			var b strings.Builder
			b.Grow(toolCount*(len(schema)+64) + 128)
			b.WriteString(`{"model":"chat-host-model","messages":[{"role":"user","content":"hi"}],"tools":[`)
			for i := range toolCount {
				if i > 0 {
					b.WriteByte(',')
				}
				name := "tool_" + strconv.Itoa(i)
				params := schema
				if i == toolCount-1 {
					name = lastName
					params = lastSchema
				}
				b.WriteString(`{"type":"function","function":{"name":"`)
				b.WriteString(name)
				b.WriteString(`","parameters":`)
				b.WriteString(params)
				b.WriteString(`}}`)
			}
			b.WriteString(`]}`)
			return []byte(b.String())
		}

		// Duplicate name in an aliased tail tool retains invalid_request precedence over schema_request_budget.
		dupBody := buildBody("tool_0", schema)
		dupOutcome := decodeChatRequestBody(dupBody, nil)
		if dupOutcome.localCode != LocalCodeInvalidRequest || dupOutcome.reason != app.ExecutionObservationReasonToolNameDuplicate {
			t.Fatalf("500-tool aliased duplicate = %s/%s, want invalid_request/tool_name_duplicate", dupOutcome.localCode, dupOutcome.reason)
		}
		for i, v := range dupBody {
			if v != 0 {
				t.Fatalf("dupBody[%d] not zeroed: %02x", i, v)
			}
		}

		// Invalid schema root in an aliased tail tool retains invalid_request precedence over schema_request_budget.
		invalidBody := buildBody("tool_499", `{"type":123}`)
		invalidOutcome := decodeChatRequestBody(invalidBody, nil)
		if invalidOutcome.localCode != LocalCodeInvalidRequest || invalidOutcome.schemaFailure == nil || invalidOutcome.schemaFailure.rule != "schema_root_not_object" {
			t.Fatalf("500-tool aliased invalid schema = %s/%s failure=%+v, want invalid_request/schema_root_not_object", invalidOutcome.localCode, invalidOutcome.reason, invalidOutcome.schemaFailure)
		}
		for i, v := range invalidBody {
			if v != 0 {
				t.Fatalf("invalidBody[%d] not zeroed: %02x", i, v)
			}
		}

		// Valid shapes across 500 aliased tools still fail with schema_request_budget and zero body.
		budgetBody := buildBody("tool_499", schema)
		budgetOutcome := decodeChatRequestBody(budgetBody, nil)
		if budgetOutcome.localCode != LocalCodeUnsupportedToolSchema || budgetOutcome.schemaFailure == nil || budgetOutcome.schemaFailure.rule != "schema_request_budget" {
			t.Fatalf("500-tool aliased budget = %s/%s failure=%+v, want unsupported_tool_schema/schema_request_budget", budgetOutcome.localCode, budgetOutcome.reason, budgetOutcome.schemaFailure)
		}
		for i, v := range budgetBody {
			if v != 0 {
				t.Fatalf("budgetBody[%d] not zeroed: %02x", i, v)
			}
		}
	})
}
