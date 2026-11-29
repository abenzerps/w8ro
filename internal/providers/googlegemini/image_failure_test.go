package googlegemini

import (
	"fmt"
	"testing"

	"github.com/abenzerps/w8ro/internal/app"
)

func TestModelImageFailureClassification(t *testing.T) {
	account := executionTestAccount(t, personalKind, personalScope)
	text := continuationFamilyRequest(t, account, "gemini", nil)
	imageMessages := func(address string) []app.ExecutionMessage {
		return []app.ExecutionMessage{testWireUser(t, testWireImageContent(t, testWireImage(t, address)))}
	}
	inline := continuationRequest(t, text, imageMessages(wireInlineImage), nil)
	address := continuationRequest(t, text, imageMessages(wireRemoteImage), nil)
	name, _ := app.ParseToolName("lookup")
	args, _ := app.NewToolArguments([]byte("{}"))
	call, _ := app.NewToolCall("sentinel-tool-call", name, args)
	history := continuationRequest(t, text, []app.ExecutionMessage{
		inline.Messages()[0],
		assistantToolCallMessage(t, []app.ToolCall{call}),
		testWireImageToolResult(t, call, testWireImagePart(t, testWireImage(t, wireRemoteOther))),
		text.Messages()[0],
	}, nil)

	const detail = "type.googleapis.com/google.rpc.ErrorInfo"
	const mime = "Unsupported base64 IMAGE type: sentinel."
	const url = "Unsupported image type: URL."
	const urlNotSupported = "Images of this URL type are not supported."
	const both = mime + " " + url
	const contextLength = "The input is too long."
	for _, tt := range []struct {
		name                                string
		http, code                          int
		status, message, detailType, reason string
		request                             app.ExecutionRequest
		want                                string
	}{
		{"type", 400, 0, "INVALID_ARGUMENT", mime, detail, "INVALID_MEDIA", inline, "invalid_image"},
		{"format", 200, 400, "INVALID_ARGUMENT", "Unsupported base64 image format.", detail, "INVALID_MEDIA", inline, "invalid_image"},
		{"plural images", 400, 400, "INVALID_ARGUMENT", "Base64 decoding failed for images of this format.", detail, "INVALID_MEDIA", inline, "invalid_image"},
		{"plural formats", 400, 400, "INVALID_ARGUMENT", "Base64 decoding failed for these image formats.", detail, "INVALID_MEDIA", inline, "invalid_image"},
		{"url", 400, 400, "INVALID_ARGUMENT", url, detail, "INVALID_MEDIA", address, "image_url_unsupported"},
		{"url not supported", 400, 400, "INVALID_ARGUMENT", urlNotSupported, detail, "INVALID_MEDIA", address, "image_url_unsupported"},
		{"url unsupported reordered", 400, 400, "INVALID_ARGUMENT", "Unsupported image URL type.", detail, "INVALID_MEDIA", address, "image_url_unsupported"},
		{"plural urls", 400, 400, "INVALID_ARGUMENT", "image type not supported for urls", detail, "INVALID_MEDIA", address, "image_url_unsupported"},
		{"plural types cannot support", 400, 400, "INVALID_ARGUMENT", "These image types CANNOT SUPPORT URLs.", detail, "INVALID_MEDIA", address, "image_url_unsupported"},
		{"url in tool history", 400, 400, "INVALID_ARGUMENT", both, detail, "INVALID_MEDIA", history, "image_url_unsupported"},
		{"url words without address", 400, 400, "INVALID_ARGUMENT", url, detail, "INVALID_MEDIA", inline, ""},
		{"url not supported without address", 400, 400, "INVALID_ARGUMENT", urlNotSupported, detail, "INVALID_MEDIA", inline, ""},
		{"url not currently supported", 400, 400, "INVALID_ARGUMENT", "Images of this URL type are not currently supported.", detail, "INVALID_MEDIA", address, ""},
		{"format fallback without address", 400, 400, "INVALID_ARGUMENT", both, detail, "INVALID_MEDIA", inline, "invalid_image"},
		{"keywords absent", 400, 400, "INVALID_ARGUMENT", "Media problem.", detail, "INVALID_MEDIA", inline, ""},
		{"partial keywords", 400, 400, "INVALID_ARGUMENT", "base64 image subtype Unsupported image type URLish", detail, "INVALID_MEDIA", address, "invalid_image"},
		{"words are not substrings", 400, 400, "INVALID_ARGUMENT", "base64 image subtype Unsupported image URLish", detail, "INVALID_MEDIA", address, ""},
		{"base64 is an exact word", 400, 400, "INVALID_ARGUMENT", "Base64s decoding failed for these image formats.", detail, "INVALID_MEDIA", inline, ""},
		{"underscore preserves word", 400, 400, "INVALID_ARGUMENT", "image_types not supported for URLs", detail, "INVALID_MEDIA", address, ""},
		{"missing reason", 400, 400, "INVALID_ARGUMENT", mime, "", "", inline, ""},
		{"other reason", 400, 400, "INVALID_ARGUMENT", mime, detail, "SENTINEL_OTHER", inline, ""},
		{"untyped reason", 400, 400, "INVALID_ARGUMENT", mime, "", "INVALID_MEDIA", inline, ""},
		{"other type", 400, 400, "INVALID_ARGUMENT", mime, "sentinel.invalid.type", "INVALID_MEDIA", inline, ""},
		{"other status", 400, 400, "SENTINEL_OTHER", mime, detail, "INVALID_MEDIA", inline, ""},
		{"other code", 422, 422, "INVALID_ARGUMENT", mime, detail, "INVALID_MEDIA", inline, ""},
		{"text only", 400, 400, "INVALID_ARGUMENT", both, detail, "INVALID_MEDIA", text, ""},
		{"text only url wording", 400, 400, "INVALID_ARGUMENT", urlNotSupported, detail, "INVALID_MEDIA", text, ""},
		{"image over context", 400, 400, "INVALID_ARGUMENT", mime + " " + contextLength, detail, "INVALID_MEDIA", inline, "invalid_image"},
		{"unmatched image falls through to context", 400, 400, "INVALID_ARGUMENT", contextLength, detail, "INVALID_MEDIA", inline, "context_length_exceeded"},
		{"text only context", 400, 400, "INVALID_ARGUMENT", mime + " " + contextLength, detail, "INVALID_MEDIA", text, "context_length_exceeded"},
		{"image over quota wording", 400, 400, "INVALID_ARGUMENT", url + " rate limit", detail, "INVALID_MEDIA", address, "image_url_unsupported"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var details string
			if tt.reason != "" {
				details = fmt.Sprintf(`,"details":[{"@type":%q,"reason":%q}]`, tt.detailType, tt.reason)
			}
			fields, ok := decodeGoogleExecutionError([]byte(fmt.Sprintf(`{"error":{"code":%d,"status":%q,"message":%q%s}}`, tt.code, tt.status, tt.message, details)))
			if !ok {
				t.Fatal("invalid error fixture")
			}
			executor := &Executor{observations: &executionObservationStore{}}
			got := executor.classifyModelExecutionFailure(tt.http, nil, fields, false, tt.request)
			want := newExecutionFailure(app.ExecutionFailureInvalidRequest)
			if tt.want != "" {
				want = invalidRequestPublicCodeFailure(tt.want)
			}
			if got != want || len(executor.observations.snapshot().Counts) != 0 {
				t.Fatal("unexpected image error classification or classifier side effects")
			}
		})
	}
}
