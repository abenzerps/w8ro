package gateway

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"unsafe"

	"github.com/abenzerps/w8ro/internal/app"
)

const (
	testImageUnsupportedBody = `{"error":{"message":"The model 'chat-host-model' does not support image input.","type":"invalid_request_error","code":"image_input_unsupported"}}` + "\n"
	testInvalidImageBody     = `{"error":{"message":"The image data you provided does not represent a valid image, or its format is not supported by this model.","type":"invalid_request_error","code":"invalid_image"}}` + "\n"
	testRequestTooLargeBody  = `{"error":{"message":"The request body exceeds the 50 MiB limit. Send fewer or smaller images.","type":"invalid_request_error","code":"request_too_large"}}` + "\n"
	testImageRoleErrorBody   = `{"error":{"message":"Image parts are allowed only in user and tool messages.","type":"invalid_request_error","code":"invalid_request"}}` + "\n"

	testImageCall = `{"role":"assistant","tool_calls":[{"id":"call-image","type":"function","function":{"name":"capture","arguments":"{}"}}]}`
)

const testImageURLUnsupportedBody = `{"error":{"message":"This model does not accept image URLs. Send the image as a base64 data URL instead.","type":"invalid_request_error","code":"image_url_unsupported"}}` + "\n"

func testUnsupportedContentBody(partType string) string {
	return fmt.Sprintf(`{"error":{"message":"This request contains an unsupported content type (%s). Only text and image content are supported.","type":"invalid_request_error","code":"unsupported_content"}}`+"\n", partType)
}

func imageChatBody(messages string, stream bool) string {
	return fmt.Sprintf(`{"model":"chat-host-model","messages":[%s],"stream":%t}`, messages, stream)
}

func chatImageDecode(body string) chatDecodeResult {
	return decodeChatRequestClassified(gatewayHTTPRequest(http.MethodPost, chatCompletionsPath, strings.NewReader(body)))
}

func TestChatImageFormsAndRoles(t *testing.T) {
	const user = `{"role":"user","content":"look"}`
	const inlinePart = `{"type":"image_url","image_url":"data:Image/Vnd.Test+Png;charset=utf-8;name=a%20b;base64,QUJD"}`
	for _, tt := range []struct {
		name, messages string
		code           GatewayDecodeLocalCode
		reason         app.ExecutionObservationReason
		ignoredOther   uint64
		ignoredNull    uint64
	}{
		{"user direct string", `{"role":"user","content":[` + inlinePart + `]}`, "", "", 0, 0},
		{"user object detail and format", `{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://images.invalid/p","detail":"arbitrary","format":"png"}}]}`, "", "", 1, 0},
		{"detail absent", `{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://images.invalid/p"}}]}`, "", "", 0, 0},
		{"detail null", `{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://images.invalid/p","detail":null}}]}`, "", "", 0, 1},
		{"detail number", `{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://images.invalid/p","detail":1}}]}`, LocalCodeInvalidImage, app.ExecutionObservationReasonInvalidImage, 0, 0},
		{"detail object", `{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://images.invalid/p","detail":{}}}]}`, LocalCodeInvalidImage, app.ExecutionObservationReasonInvalidImage, 0, 0},
		{"detail array", `{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://images.invalid/p","detail":[]}}]}`, LocalCodeInvalidImage, app.ExecutionObservationReasonInvalidImage, 0, 0},
		{"detail boolean", `{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://images.invalid/p","detail":false}}]}`, LocalCodeInvalidImage, app.ExecutionObservationReasonInvalidImage, 0, 0},
		{"duplicate nested property", `{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://images.invalid/p","url":"https://images.invalid/q"}}]}`, LocalCodeInvalidRequest, app.ExecutionObservationReasonJSONSyntaxOrDuplicate, 0, 0},
		{"missing URL", `{"role":"user","content":[{"type":"image_url","image_url":{"detail":"auto"}}]}`, LocalCodeInvalidImage, app.ExecutionObservationReasonInvalidImage, 0, 0},
		{"image field absent", `{"role":"user","content":[{"type":"image_url"}]}`, LocalCodeInvalidImage, app.ExecutionObservationReasonInvalidImage, 0, 0},
		{"missing type", `{"role":"user","content":[{"image_url":"https://images.invalid/p"}]}`, LocalCodeInvalidRequest, app.ExecutionObservationReasonTextMessageInvalid, 0, 0},
		{"system", `{"role":"system","content":[` + inlinePart + `]},` + user, LocalCodeInvalidRequest, app.ExecutionObservationReasonImageRoleUnsupported, 0, 0},
		{"developer", `{"role":"developer","content":[` + inlinePart + `]},` + user, LocalCodeInvalidRequest, app.ExecutionObservationReasonImageRoleUnsupported, 0, 0},
		{"assistant", user + `,{"role":"assistant","content":[` + inlinePart + `]}`, LocalCodeInvalidRequest, app.ExecutionObservationReasonImageRoleUnsupported, 0, 0},
		{"tool", user + `,` + testImageCall + `,{"role":"tool","tool_call_id":"call-image","content":[` + inlinePart + `]}`, "", "", 0, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			result := chatImageDecode(imageChatBody(tt.messages, false))
			if result.localCode != tt.code || result.reason != tt.reason {
				t.Fatalf("decode code/reason = %q/%q, want %q/%q", result.localCode, result.reason, tt.code, tt.reason)
			}
			ignoredOther := result.classification.ignoredCount(app.ExecutionObservationIgnoredOther)
			ignoredNull := result.classification.ignoredCount(app.ExecutionObservationIgnoredNullOptional)
			if ignoredOther != tt.ignoredOther || ignoredNull != tt.ignoredNull {
				t.Fatalf("ignored other/null = %d/%d, want %d/%d", ignoredOther, ignoredNull, tt.ignoredOther, tt.ignoredNull)
			}
			if tt.code != "" {
				return
			}
			message := result.request.messages[len(result.request.messages)-1]
			if !message.HasImageInput() {
				t.Fatal("normalized message lost image input")
			}
			if tt.name == "user direct string" {
				image, _ := message.Content()[0].Image()
				if mimeType, data, ok := image.Inline(); !ok || mimeType != "Image/Vnd.Test+Png" || data != "QUJD" {
					t.Fatal("inline image lost exact MIME name or base64 bytes")
				}
			}
			switch tt.name {
			case "user object detail and format", "detail absent", "detail null":
				image, _ := message.Content()[0].Image()
				if address, ok := image.URL(); !ok || address != "https://images.invalid/p" {
					t.Fatal("remote image lost exact address")
				}
			}
		})
	}
}

func TestChatSystemOnlyStructurePrecedesContentRejection(t *testing.T) {
	for _, role := range []string{"system", "developer"} {
		for _, part := range []struct{ name, content string }{
			{"image", `{"type":"image_url","image_url":"https://images.invalid/p"}`},
			{"audio", `{"type":"input_audio"}`},
		} {
			t.Run(role+"/"+part.name, func(t *testing.T) {
				message := fmt.Sprintf(`{"role":%q,"content":[%s]}`, role, part.content)
				result := chatImageDecode(imageChatBody(message, false))
				if result.localCode != LocalCodeInvalidRequest || result.reason != app.ExecutionObservationReasonMessagesNotNonemptyArray {
					t.Fatalf("decode code/reason = %q/%q, want invalid_request/messages_not_nonempty_array", result.localCode, result.reason)
				}
			})
		}
	}
}

func TestChatImageAddresses(t *testing.T) {
	const remote = "https://images.invalid/"
	const data = "data:image/png;base64,"
	for _, tt := range []struct {
		name, address string
		valid         bool
	}{
		{"unpadded full group", data + "QUJD", true},
		{"one pad", data + "QUI=", true},
		{"two pads", data + "QQ==", true},
		{"parameters", "data:image/svg+xml;charset=utf-8;name=a%3Bb;base64,QUJD", true},
		{"subtype 127", "data:image/" + strings.Repeat("x", 127) + ";base64,QUJD", true},
		{"subtype 128", "data:image/" + strings.Repeat("x", 128) + ";base64,QUJD", false},
		{"subtype must start alphanumeric", "data:image/+png;base64,QUJD", false},
		{"non image", "data:text/plain;base64,QUJD", false},
		{"no encoding marker", "data:image/png,QUJD", false},
		{"encoding marker not last", "data:image/png;base64;name=x,QUJD", false},
		{"parameter missing equals", "data:image/png;name;base64,QUJD", false},
		{"parameter bad escape", "data:image/png;name=%xz;base64,QUJD", false},
		{"empty payload", data, false},
		{"invalid alphabet", data + "QU-D", false},
		{"embedded newline", data + "QUJD\nQUJD", false},
		{"short padding", data + "QQ=", false},
		{"leading padding", data + "=Q==", false},
		{"overpadding", data + "Q===", false},
		{"nonzero pad bits", data + "QR==", false},
		{"http", "http://images.invalid/a?b=c%20d#e", true},
		{"length 8191", remote + strings.Repeat("x", 8191-len(remote)), true},
		{"length 8192", remote + strings.Repeat("x", 8192-len(remote)), true},
		{"length 8193", remote + strings.Repeat("x", 8193-len(remote)), false},
		{"missing host", "https:///path", false},
		{"empty hostname", "https://:443/path", false},
		{"invalid port", "https://images.invalid:test/path", false},
		{"relative", "//images.invalid/path", false},
		{"opaque", "http:images.invalid/path", false},
		{"file", "file:///path", false},
		{"gs", "gs://images.invalid/path", false},
		{"ftp", "ftp://images.invalid/path", false},
		{"unescaped space", remote + "a b", false},
		{"bad query escape", remote + "?b=%2z", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			address, err := json.Marshal(tt.address)
			if err != nil {
				t.Fatal(err)
			}
			result := chatImageDecode(imageChatBody(`{"role":"user","content":[{"type":"image_url","image_url":`+string(address)+`}]}`, false))
			if tt.valid {
				if result.localCode != "" || !result.request.messages[0].HasImageInput() {
					t.Fatal("valid image address was rejected")
				}
			} else if result.localCode != LocalCodeInvalidImage || result.reason != app.ExecutionObservationReasonInvalidImage {
				t.Fatalf("invalid image classification = %q/%q", result.localCode, result.reason)
			}
		})
	}
}

func TestChatToolResultImagesPreservePartOrder(t *testing.T) {
	const textParts = `{"type":"text","text":"first"},{"type":"text","text":""},{"type":"text","text":"last"}`
	const imagePart = `{"type":"image_url","image_url":"https://images.invalid/tool"}`
	for _, tt := range []struct {
		name, parts string
		wantImage   bool
	}{
		{"text only", textParts, false},
		{"mixed", `{"type":"text","text":"first"},` + imagePart + `,{"type":"text","text":""},{"type":"text","text":"last"}`, true},
		{"image only", imagePart, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			decoded := chatImageDecode(imageChatBody(testImageCall+`,{"role":"tool","tool_call_id":"call-image","content":[`+tt.parts+`]}`, false))
			if decoded.localCode != "" {
				t.Fatalf("tool result rejected: %q", decoded.localCode)
			}
			message := decoded.request.messages[1]
			result, ok := message.Content()[0].ToolResult()
			if !ok || result.CallID() != "call-image" || result.Name().String() != "capture" || message.HasImageInput() != tt.wantImage {
				t.Fatal("tool result lost correlation or image presence")
			}
			parts := result.Parts()
			switch tt.name {
			case "text only":
				if parts != nil || result.Content() != "first\nlast" {
					t.Fatal("legacy tool text changed")
				}
			case "mixed":
				if len(parts) != 4 {
					t.Fatal("tool parts were merged or dropped")
				}
				first, _ := parts[0].Text()
				empty, _ := parts[2].Text()
				last, _ := parts[3].Text()
				image, _ := parts[1].Image()
				if addr, _ := image.URL(); first != "first" || empty != "" || last != "last" || addr != "https://images.invalid/tool" {
					t.Fatal("mixed tool result order or payload changed")
				}
				parts[1] = app.ToolResultPart{}
				if _, ok := result.Parts()[1].Image(); !ok {
					t.Fatal("tool result parts were not detached")
				}
			case "image only":
				if len(parts) != 1 {
					t.Fatal("image-only result was not preserved")
				}
			}
		})
	}
}

func TestChatUnsupportedPartTypeIsBounded(t *testing.T) {
	for _, tt := range []struct{ partType, expected string }{
		{"input_audio", "input_audio"},
		{"file/+", "file/+"},
		{strings.Repeat("!", 64), strings.Repeat("!", 64)},
		{strings.Repeat("x", 65), "unknown"},
		{"", "unknown"},
		{"audio file", "unknown"},
		{"audio\nfile", "unknown"},
		{"audio\x7f", "unknown"},
		{"tür", "unknown"},
	} {
		raw, err := json.Marshal(tt.partType)
		if err != nil {
			t.Fatal(err)
		}
		decoded := chatImageDecode(imageChatBody(`{"role":"user","content":[{"type":`+string(raw)+`}]}`, false))
		if decoded.localCode != LocalCodeUnsupportedContent || decoded.partType != tt.expected {
			t.Fatalf("unexpected unsupported type classification for %q", tt.partType)
		}
	}
}

func TestChatImageErrorsStreamParityAndRedaction(t *testing.T) {
	const base64Sentinel = "U0VOVElORUxfSU1BR0VfQllURVM="
	const urlSentinel = "SENTINEL_IMAGE_ADDRESS"
	const parameterSentinel = "SENTINEL_IMAGE_PARAMETER"
	const inline = `{"type":"image_url","image_url":"data:image/png;key=` + parameterSentinel + `;base64,` + base64Sentinel + `"}`
	const remote = `{"type":"image_url","image_url":"https://images.invalid/` + urlSentinel + `"}`
	for _, stream := range []bool{false, true} {
		for _, tt := range []struct {
			name, messages, expected string
			status, executions       int
		}{
			{"E1", `{"role":"user","content":[` + inline + `,` + remote + `]}`, testImageUnsupportedBody, 400, 1},
			{"E2", `{"role":"user","content":[` + inline + `,{"type":"image_url","image_url":"file:///` + urlSentinel + `"}]}`, testInvalidImageBody, 400, 0},
			{"E3", `{"role":"user","content":[` + inline + `,` + remote + `]}`, testRequestTooLargeBody, 413, 0},
			{"E5", `{"role":"user","content":[` + inline + `,` + remote + `,{"type":"input_audio"}]}`, testUnsupportedContentBody("input_audio"), 400, 0},
			{"developer role", `{"role":"developer","content":[` + inline + `,` + remote + `]},{"role":"user","content":"look"}`, testImageRoleErrorBody, 400, 0},
			{"system role", `{"role":"system","content":[` + inline + `,` + remote + `]},{"role":"user","content":"look"}`, testImageRoleErrorBody, 400, 0},
		} {
			t.Run(fmt.Sprintf("%s/stream=%t", tt.name, stream), func(t *testing.T) {
				h := newReleasedDecoderHarness(t)
				var logs bytes.Buffer
				h.server.httpServer.ErrorLog = log.New(&logs, "", 0)
				req := gatewayHTTPRequest(http.MethodPost, chatCompletionsPath, strings.NewReader(imageChatBody(tt.messages, stream)))
				req.Header.Set("Authorization", "Bearer "+controlTestKey)
				if tt.status == http.StatusRequestEntityTooLarge {
					req.ContentLength = 50*1024*1024 + 1
				}
				response := httptest.NewRecorder()
				h.server.httpServer.Handler.ServeHTTP(response, req)
				observation, err := json.Marshal(h.server.gatewayObservations.snapshot())
				if err != nil {
					t.Fatal(err)
				}
				for _, surface := range []string{response.Body.String(), fmt.Sprint(response.Header()), string(observation), logs.String()} {
					for _, sentinel := range []string{base64Sentinel, urlSentinel, parameterSentinel} {
						if strings.Contains(surface, sentinel) {
							t.Fatal("image data reached a public or diagnostic surface")
						}
					}
				}
				assertGatewayResponse(t, response, tt.status, tt.expected)
				if response.Flushed || response.Header().Get("Retry-After") != "" || h.execution.calls != tt.executions || h.executor.calls != 0 || h.upstream.calls != 0 {
					t.Fatal("image rejection started a response, an upstream attempt, or a retry")
				}
			})
		}
	}
}

func TestChatImageUsesCatalogAccountDisposition(t *testing.T) {
	const body = `{"model":"chat-host-model","messages":[{"role":"user","content":[{"type":"image_url","image_url":"data:image/png;base64,QUJD"}]}]}`
	for _, tt := range []struct {
		name        string
		host, image app.ModelHostDisposition
		code        string
	}{
		{"unknown model", app.ModelHostUnknown, app.ModelHostUnknown, codeUnsupportedModel},
		{"inactive text-only model", app.ModelHostNoAccount, app.ModelHostImageInputUnsupported, codeImageInputUnsupported},
		{"inactive image model", app.ModelHostNoAccount, app.ModelHostNoAccount, codeNoAccount},
		{"image variant needs account action", app.ModelHostServing, app.ModelHostAccountActionRequired, codeAccountActionRequired},
		{"image variant inactive", app.ModelHostServing, app.ModelHostNoAccount, codeNoAccount},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := newReleasedDecoderHarness(t)
			h.resolver.found = tt.host == app.ModelHostServing
			h.resolver.disposition = tt.host
			h.resolver.resolution.UnavailableImageDisposition = tt.image
			response := serveGateway(h.server, http.MethodPost, chatCompletionsPath, body, []string{"Bearer " + controlTestKey})
			if tt.code == codeImageInputUnsupported {
				assertGatewayResponse(t, response, http.StatusBadRequest, testImageUnsupportedBody)
			} else {
				assertGatewayResponse(t, response, openAIErrorSpecForCode(tt.code).status, testOpenAIErrorBody(tt.code))
			}
			if h.executor.calls != 0 || h.upstream.calls != 0 {
				t.Fatal("unavailable image resolution reached an upstream attempt")
			}
		})
	}
}

func TestChatRequest50MiBBoundary(t *testing.T) {
	const limit = 50 * 1024 * 1024
	fixture := newChatFixture(t)
	body := validChatRequest(false)
	for _, declared := range []bool{false, true} {
		for _, size := range []int64{limit - 1, limit, limit + 1} {
			t.Run(fmt.Sprintf("declared=%t/length=%d", declared, size), func(t *testing.T) {
				resolver := &chatResolverFake{resolution: fixture.resolution, found: true}
				server := chatTestServer(t, &controlKeyProvider{key: []byte(controlTestKey)}, resolver, successfulChatExecution(t, "ok"), StatusReady)
				reader := io.MultiReader(strings.NewReader(body), io.LimitReader(&repeatingByteReader{val: ' '}, size-int64(len(body))))
				req := gatewayHTTPRequest(http.MethodPost, chatCompletionsPath, reader)
				if declared {
					req.ContentLength = size
				}
				req.Header.Set("Authorization", "Bearer "+controlTestKey)
				response := httptest.NewRecorder()
				server.httpServer.Handler.ServeHTTP(response, req)
				if size > limit {
					assertGatewayResponse(t, response, http.StatusRequestEntityTooLarge, testRequestTooLargeBody)
					if resolver.callCount() != 0 {
						t.Fatal("oversized request reached model resolution")
					}
				} else if response.Code != http.StatusOK || resolver.callCount() != 1 {
					t.Fatalf("accepted size returned HTTP %d", response.Code)
				}
			})
		}
	}
}

func TestChatImageErrorHermesPhrases(t *testing.T) {
	// Hermes d923a5eb487a17c0a68801bba9ef0f56c81040a8
	// agent/message_sanitization.py:395-416,422-433.
	rejection := []string{
		"only 'text' content type is supported", "only text content type is supported",
		"image_url is not supported", "image content is not supported",
		"multimodal is not supported", "multimodal content is not supported", "multimodal input is not supported",
		"vision is not supported", "vision input is not supported",
		"does not support images", "does not support image input", "does not support multimodal",
		"does not support vision", "model does not support image",
		"unexpected item type in content", "image_url'. expected",
		"unknown variant `image_url`, expected `text`", "unknown variant image_url, expected text",
		"no endpoints found that support image input",
	}
	corrupt := []string{"image data you provided does not represent a valid image", "failed to decode image"}
	matches := func(body string, phrases []string) bool {
		lower := strings.ToLower(body)
		for _, phrase := range phrases {
			if strings.Contains(lower, phrase) {
				return true
			}
		}
		return false
	}
	for _, tt := range []struct {
		name, body      string
		reject, corrupt bool
	}{
		{"E1", testImageUnsupportedBody, true, false},
		{"E2", testInvalidImageBody, false, true},
		{"E3", testRequestTooLargeBody, false, false},
		{"E4", testImageURLUnsupportedBody, false, false},
		{"E5", testUnsupportedContentBody("input_audio"), false, false},
		{"role", testImageRoleErrorBody, false, false},
	} {
		if matches(tt.body, rejection) != tt.reject || matches(tt.body, corrupt) != tt.corrupt {
			t.Fatalf("%s has unexpected Hermes classification", tt.name)
		}
	}
}

func FuzzChatImagePart(f *testing.F) {
	f.Add([]byte(`{"type":"image_url","image_url":{"url":"data:image/png;base64,QUJD","detail":"auto","format":"png"}}`), true)
	f.Add([]byte(`{"type":"image_url","image_url":"https://images.invalid/p"}`), false)
	f.Add([]byte(`{"type":"text","text":"check"}`), true)
	f.Add([]byte(`{"type":"file"}`), false)
	f.Fuzz(func(t *testing.T, raw []byte, allowImage bool) {
		if len(raw) > 16*1024 || !validChatJSONUnicode(raw) {
			return
		}
		object, err := decodeStrictChatJSON(raw)
		if err != nil {
			return
		}
		part, reject, ok := parseChatContentPart(object, allowImage, &gatewayClassificationTally{})
		if !ok {
			return
		}
		if part.image != (app.ExecutionImage{}) && (!allowImage || part.image.Validate() != nil || reject.code != "" || part.text != "") {
			t.Fatal("image part violated its role or normalization invariant")
		}
		if reject.code != "" && !validReasonForLocalCode(reject.code, reject.reason) {
			t.Fatal("content rejection emitted an invalid observation pair")
		}
		if reject.code == LocalCodeUnsupportedContent && safeChatContentType(reject.partType) != reject.partType {
			t.Fatal("unsupported content type was not sanitized")
		}
	})
}

func BenchmarkChatImage48MiB(b *testing.B) {
	const header = `{"model":"chat-host-model","messages":[{"role":"user","content":[{"type":"image_url","image_url":"data:image/png;base64,`
	const footer = `"}]}]}`
	const size = 48 * 1024 * 1024
	const imageLength = (size - len(header) - len(footer)) / 4 * 4
	body := make([]byte, size)
	copy(body, header)
	for index := len(header); index < len(header)+imageLength; index++ {
		body[index] = 'A'
	}
	end := len(header) + imageLength + copy(body[len(header)+imageLength:], footer)
	for index := end; index < len(body); index++ {
		body[index] = ' '
	}
	identity := newChatFixture(b).identity
	decode := func() chatDecodeResult {
		return decodeChatRequestClassified(gatewayHTTPRequest(http.MethodPost, chatCompletionsPath, bytes.NewReader(body)))
	}
	b.Run("JSON", func(b *testing.B) {
		b.ReportAllocs()
		b.SetBytes(size)
		for b.Loop() {
			if _, err := decodeStrictChatJSON(body); err != nil {
				b.Fatal("benchmark JSON was rejected")
			}
		}
	})
	b.Run("GatewayAndApp", func(b *testing.B) {
		b.ReportAllocs()
		b.SetBytes(size)
		for b.Loop() {
			decoded := decode()
			request, err := decoded.request.executionRequest(identity)
			if decoded.localCode != "" || err != nil || !request.RequiresImageInput() {
				b.Fatal("benchmark request failed conversion")
			}
		}
	})
	b.Run("AppConversion", func(b *testing.B) {
		b.ReportAllocs()
		decoded := decode()
		if decoded.localCode != "" {
			b.Fatal("benchmark request failed decoding")
		}
		source, _ := decoded.request.messages[0].Content()[0].Image()
		_, sourceData, _ := source.Inline()
		for b.Loop() {
			request, err := decoded.request.executionRequest(identity)
			if err != nil {
				b.Fatal("benchmark request failed conversion")
			}
			target, _ := request.Messages()[0].Content()[0].Image()
			_, targetData, _ := target.Inline()
			if len(targetData) != imageLength || unsafe.StringData(sourceData) != unsafe.StringData(targetData) {
				b.Fatal("app converted or copied the image payload")
			}
		}
		b.ReportMetric(0, "payload-copies/op")
	})
}
