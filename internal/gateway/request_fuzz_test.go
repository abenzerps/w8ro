package gateway

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/abenzerps/w8ro/internal/app"
)

func FuzzDecodeChatRequest(f *testing.F) {
	for _, seed := range [][]byte{
		[]byte(`{"model":"host-model","messages":[{"role":"user","content":"safe"}],"stream":true}`),
		[]byte(`{"model":"host-model","messages":[{"role":"user","content":"safe"}],"stream_options":{"include_usage":true}}`),
		[]byte(`{"model":"host-model","messages":[{"role":"tool","tool_call_id":"call-1","content":"safe"}]}`),
		[]byte(`{"model":"host-model","model":"duplicate","messages":[]}`),
		[]byte(`{"model":"host-model","messages":[{"role":"user","content":"\ud800"}]}`),
		[]byte(`{"model":"host-model","messages":[{"role":"user","content":""},{"role":"user","content":"safe"}]}`),
		[]byte(`{"model":"host-model","messages":[{"role":"system","content":"s"},{"role":"user","content":""}]}`),
		[]byte(`{"model":"host-model","messages":[{"role":"user","content":"q"},{"role":"assistant","tool_calls":[{"id":"c1","type":"function","function":{"name":"lookup","arguments":"{}"}}]},{"role":"tool","tool_call_id":"c1","content":"r"},{"role":"assistant","content":"a"},{"role":"user","content":""},{"role":"assistant","tool_calls":[{"id":"c2","type":"function","function":{"name":"lookup","arguments":"{}"}}]},{"role":"tool","tool_call_id":"c2","content":"r"}]}`),
		[]byte(`{"model":"host-model","messages":[{"role":"user","content":"q"},{"role":"assistant","content":"a"},{"role":"user","content":""}]}`),
		[]byte(`{"model":"host-model","messages":[{"role":"user","content":"safe"}],"stream":true,"stream_options":{}}`),
		[]byte(`{"model":"host-model","messages":[{"role":"user","content":"safe"}],"tools":[{"type":"function","function":{"name":"lookup","description":""}}]}`),
		[]byte(`{"model":"host-model","messages":[{"role":"developer","content":"safe"}],"reasoning_effort":123,"parallel_tool_calls":true}`),
		[]byte(`{"model":"host-model","messages":[{"role":"user","content":[{"type":"text","text":"safe","cache_control":{"type":"ephemeral"}}]}],"unknown":true}`),
		[]byte(`{"model":"host-model","messages":[{"role":"assistant","content":"","tool_calls":[{"id":"call-1","type":"function","function":{"name":"lookup","arguments":"{}"},"index":0}]},{"role":"tool","tool_call_id":"call-1","content":[{"type":"text","text":"ok"}],"name":"alias"}]}`),
		[]byte(`{"model":"host-model","messages":[{"role":"user","content":"safe"}],"tools":[],"stop":[],"logprobs":false,"top_logprobs":0,"n":1,"modalities":["text"]}`),
		[]byte(`{"model":"host-model","messages":[{"role":"user","content":"safe"}],"functions":[],"function_call":{"name":"x"},"stop":["x"]}`),
		[]byte(`{"model":"host-model","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:x"}}]}]}`),
		{0xff, 0xfe, 0xfd},
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, raw []byte) {
		if len(raw) > int(maxChatRequestBytes)+1 {
			return
		}
		request := httptest.NewRequest(
			http.MethodPost,
			chatCompletionsPath,
			bytes.NewReader(raw),
		)
		result := decodeChatRequestClassified(request)
		if result.localCode != "" {
			if result.classification != (gatewayClassificationTally{}) {
				t.Fatal("rejected decode recorded classification counters")
			}
			switch result.localCode {
			case LocalCodeUnsupportedParameter:
				if result.param == "" {
					t.Fatal("unsupported_parameter rejection has no param")
				}
				if _, ok := chatRejectParamSlot(result.param); !ok {
					t.Fatalf("unsupported_parameter rejection has unknown param %q", result.param)
				}
			case LocalCodeUnsupportedContent:
				if result.reason != app.ExecutionObservationReasonUnsupportedContent {
					t.Fatalf("unsupported_content rejection reason = %q", result.reason)
				}
			}
			return
		}
		decoded := result.request
		if decoded.hostModel.Validate() != nil ||
			len(decoded.messages) == 0 ||
			decoded.generation.Validate() != nil {
			t.Fatal("successful chat decode violated normalized invariants")
		}
		for _, message := range decoded.messages {
			if message.Validate() != nil {
				t.Fatal("successful chat decode returned invalid message")
			}
			for _, content := range message.Content() {
				if text, ok := content.Text(); ok && text == "" {
					t.Fatal("successful chat decode produced an empty text content")
				}
			}
		}
		for _, tool := range decoded.tools {
			if tool.Validate() != nil {
				t.Fatal("successful chat decode returned invalid tool")
			}
		}
	})
}

func FuzzDecodeActiveAccountRequest(f *testing.F) {
	for _, seed := range [][]byte{
		[]byte(`{"account_id":"account-123"}`),
		[]byte(`{"account_id":"account-123","extra":true}`),
		[]byte(`{"account_id":"account-123","account_id":"duplicate"}`),
		[]byte(`null`),
		{0xff, 0xfe, 0xfd},
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, raw []byte) {
		if len(raw) > maxInternalControlBytes+1 {
			return
		}
		request := httptest.NewRequest(
			http.MethodPut,
			internalActiveAccountPath,
			bytes.NewReader(raw),
		)
		decoded, ok := decodeActiveAccountRequest(request)
		if ok && decoded.accountID.Validate() != nil {
			t.Fatal("successful activation decode returned invalid account")
		}
	})
}
