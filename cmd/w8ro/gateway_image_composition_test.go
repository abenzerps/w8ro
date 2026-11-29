package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/models"
	corerouter "github.com/abenzerps/w8ro/internal/core/router"
	"github.com/abenzerps/w8ro/internal/providers/imageconformance"
)

const (
	imageChatPath              = "/v1/chat/completions"
	imageObservationPath       = "/internal/v1/execution-observations"
	imageBase64Sentinel        = "U0VOVElORUw="
	imageDataURL               = "data:image/png;base64," + imageBase64Sentinel
	imageAddressSentinel       = "https://images.example.test/SENTINEL.PNG"
	imageErrorMessageSentinel  = "SENTINEL_UPSTREAM_IMAGE_MESSAGE"
	imageErrorMetadataSentinel = "SENTINEL_UPSTREAM_IMAGE_METADATA"
	imageErrorHeaderSentinel   = "SENTINEL_UPSTREAM_IMAGE_HEADER"
)

type imageWirePart struct {
	InlineData struct {
		Data string `json:"data"`
	} `json:"inlineData"`
	FileData struct {
		URI string `json:"fileUri"`
	} `json:"fileData"`
}

type imageWireContent struct {
	Role  string
	Parts []struct {
		imageWirePart
		FunctionCall     imageconformance.ToolIdentity
		FunctionResponse *struct {
			imageconformance.ToolIdentity
			Parts []imageWirePart
		}
		ThoughtSignature string
	}
}

type imageGatewayHarness struct {
	client      *http.Client
	address     string
	mgmtWireKey string
}

func newImageGatewayHarness(t *testing.T, respond func(*http.Request) (*http.Response, error)) imageGatewayHarness {
	t.Helper()
	home := gatewayHarnessHome(t)
	seedGatewayHarnessStateAndCatalog(t, home, true, gatewayImageVariant(t, gatewayHarnessHostModel))
	control := &gatewayHarnessRoundTripper{}
	transport := benchmarkRewriteFunc(func(req *http.Request) (*http.Response, error) {
		if req.Body != nil {
			defer req.Body.Close()
		}
		if strings.HasSuffix(req.URL.Path, ":streamGenerateContent") {
			return respond(req)
		}
		return control.RoundTrip(req)
	})
	listener := newGatewayHarnessListener()
	input := gatewayKeylessCompositionInput(t, home, transport, strings.NewReader(strings.Repeat("E", 4096)), listener.newServer)
	input.clock = func() time.Time { return time.Date(2026, 7, 27, 10, 0, 0, 0, time.UTC) }
	runtime, err := composeGatewayServe(input)
	if err != nil {
		t.Fatal(err)
	}
	mgmtWireKey := readTestManagementWireKey(t, runtime.repository)
	client, address, _ := startGatewayKeylessServe(t, runtime, listener)
	t.Cleanup(client.CloseIdleConnections)
	return imageGatewayHarness{client, address, mgmtWireKey}
}

func newImageCapture(t *testing.T, respond func([]byte) *http.Response) (imageGatewayHarness, <-chan []byte) {
	t.Helper()
	captures := make(chan []byte, 4)
	harness := newImageGatewayHarness(t, func(req *http.Request) (*http.Response, error) {
		wire, err := io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
		reply := respond(wire)
		select {
		case captures <- wire:
			return reply, nil
		default:
			_ = reply.Body.Close()
			return nil, errors.New("too many image test attempts")
		}
	})
	return harness, captures
}

func (h imageGatewayHarness) request(t *testing.T, method, path, body string) (int, string) {
	t.Helper()
	token := gatewayHarnessKey
	if strings.HasPrefix(path, "/internal/") {
		token = h.mgmtWireKey
	}
	return gatewayHarnessRequestWithStatus(t, h.client, h.address, method, path, body, token)
}

func gatewayImageVariant(t *testing.T, model string) models.ServingVariant {
	t.Helper()
	base := gatewayHarnessVariant(t, model)
	variant, err := models.NewServingVariant(models.ServingVariantInput{
		HostModelID: base.HostModelID(), ProviderModelID: base.ProviderModelID(), UpstreamExecutionModelID: base.UpstreamExecutionModelID(),
		FamilyID: base.FamilyID(), DisplayName: base.DisplayName(), Freshness: base.Freshness(),
		Capabilities: append(base.Capabilities(), models.CapabilityImageInput),
	})
	if err != nil {
		t.Fatal(err)
	}
	return variant
}

func imageFixtureParts(dataURL, address string) []map[string]any {
	var parts []map[string]any
	for _, value := range []string{dataURL, address} {
		if value != "" {
			parts = append(parts, map[string]any{"type": "image_url", "image_url": map[string]string{"url": value}})
		}
	}
	return parts
}

func imageUser(content any) map[string]any {
	return map[string]any{"role": "user", "content": content}
}

func imageToolTurn(publicID string, result any) []map[string]any {
	return []map[string]any{
		imageUser("Look up the result."),
		{"role": "assistant", "content": "", "tool_calls": []map[string]any{continuationCall(publicID, "{}")}},
		{"role": "tool", "tool_call_id": publicID, "content": result},
	}
}

func imageChatBody(t *testing.T, model string, stream, tools bool, messages ...map[string]any) string {
	t.Helper()
	request := map[string]any{"model": model, "stream": stream, "messages": messages}
	if tools {
		request["tools"] = []any{map[string]any{"type": "function", "function": map[string]any{"name": "lookup", "parameters": map[string]any{"type": "object"}}}}
	}
	body, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

func imageCaptureBody(t *testing.T, captures <-chan []byte) []byte {
	t.Helper()
	select {
	case wire := <-captures:
		return wire
	default:
		t.Fatal("no outbound execution request")
		return nil
	}
}

func imageCaptureContents(t *testing.T, captures <-chan []byte) []imageWireContent {
	t.Helper()
	wire := imageCaptureBody(t, captures)
	defer clear(wire)
	var decoded struct {
		Request struct{ Contents []imageWireContent }
	}
	if err := json.Unmarshal(wire, &decoded); err != nil {
		t.Fatal("invalid Google execution capture")
	}
	return decoded.Request.Contents
}

func imageWirePartsAt(t *testing.T, contents []imageWireContent, index int) []imageWirePart {
	t.Helper()
	if index >= len(contents) || contents[index].Role != "user" {
		t.Fatal("expected user content was absent")
	}
	var parts []imageWirePart
	for _, part := range contents[index].Parts {
		parts = append(parts, part.imageWirePart)
	}
	return parts
}

func imageWireImages(parts []imageWirePart) []imageconformance.Image {
	var images []imageconformance.Image
	for _, part := range parts {
		images = append(images, imageconformance.Image{Base64: part.InlineData.Data, URL: part.FileData.URI})
	}
	return images
}

func imageWireToolResult(t *testing.T, contents []imageWireContent) (imageconformance.ToolIdentity, []imageWirePart) {
	t.Helper()
	if len(contents) < 3 || contents[2].Role != "user" || len(contents[2].Parts) != 1 ||
		contents[2].Parts[0].FunctionResponse == nil {
		t.Fatal("tool response was not kept in one user part")
	}
	result := contents[2].Parts[0].FunctionResponse
	return result.ToolIdentity, result.Parts
}

func TestGoogleImageInputPathsReachUpstream(t *testing.T) {
	t.Parallel()
	images := imageFixtureParts(imageDataURL, imageAddressSentinel)
	for _, tc := range []struct {
		name      string
		messages  []map[string]any
		userIndex int
	}{
		{"user", []map[string]any{imageUser(images)}, 0},
		{"tool", imageToolTurn("sentinel-tool-call", images), -1},
		{"user_after_tool", append(imageToolTurn("sentinel-tool-call", "text result"), imageUser(images)), 3},
		{"history", []map[string]any{imageUser(images), {"role": "assistant", "content": "Seen."}, imageUser("Follow up.")}, 0},
	} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", tc.name, stream), func(t *testing.T) {
				harness, captures := newImageCapture(t, func([]byte) *http.Response { return continuationOK() })
				request := imageChatBody(t, gatewayHarnessHostModel, stream, false, tc.messages...)
				status, reply := harness.request(t, http.MethodPost, imageChatPath, request)
				if status != http.StatusOK || !strings.Contains(reply, "ok") {
					t.Fatalf("image request returned HTTP %d", status)
				}
				contents := imageCaptureContents(t, captures)
				var parts []imageWirePart
				if tc.userIndex < 0 {
					_, parts = imageWireToolResult(t, contents)
				} else {
					parts = imageWirePartsAt(t, contents, tc.userIndex)
				}
				want := []imageconformance.Image{{Base64: imageBase64Sentinel}, {URL: imageAddressSentinel}}
				if !slices.Equal(imageWireImages(parts), want) {
					t.Fatal("image bytes or their position changed before the upstream POST")
				}
			})
		}
	}
}

func TestGoogleImageConformance(t *testing.T) {
	var logs bytes.Buffer
	previousLog := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(previousLog)
	imageconformance.Run(t, imageconformance.Fixture{
		UserImages: func(t *testing.T, dataURL, address string) []imageconformance.Image {
			harness, captures := newImageCapture(t, func([]byte) *http.Response { return continuationOK() })
			request := imageChatBody(t, gatewayHarnessHostModel, false, false, imageUser(imageFixtureParts(dataURL, address)))
			status, _ := harness.request(t, http.MethodPost, imageChatPath, request)
			if status != http.StatusOK {
				t.Fatalf("image request returned HTTP %d", status)
			}
			return imageWireImages(imageWirePartsAt(t, imageCaptureContents(t, captures), 0))
		},
		ToolImages:  checkGoogleImageContinuation,
		RejectImage: checkGoogleImageRejection,
		TextBody: func(t *testing.T) ([]byte, []byte) {
			harness, captures := newImageCapture(t, func([]byte) *http.Response { return continuationOK() })
			request := imageChatBody(t, gatewayHarnessHostModel, false, false, imageUser("Text only <&>."))
			status, _ := harness.request(t, http.MethodPost, imageChatPath, request)
			if status != http.StatusOK {
				t.Fatalf("text request returned HTTP %d", status)
			}
			want, err := os.ReadFile("testdata/google_personal_text_wire.json")
			if err != nil {
				t.Fatal(err)
			}
			return imageConformanceStaticBody(t, imageCaptureBody(t, captures)), imageConformanceStaticBody(t, want)
		},
	})
	log.SetOutput(previousLog)
	assertNoImageSentinels(t, logs.String())
}

// Both compositions generate their own request and session IDs. Keep every
// other byte from the captured and baseline documents in place.
func imageConformanceStaticBody(t *testing.T, body []byte) []byte {
	t.Helper()
	var ids struct {
		RequestID string
		Request   struct{ SessionID string }
	}
	if json.Unmarshal(body, &ids) != nil || !strings.HasPrefix(ids.RequestID, "agent/") {
		t.Fatal("invalid execution identity")
	}
	parsedSession, sessionErr := strconv.ParseInt(ids.Request.SessionID, 10, 64)
	if sessionErr != nil || strconv.FormatInt(parsedSession, 10) != ids.Request.SessionID {
		t.Fatal("invalid execution identity")
	}
	for _, id := range []struct{ field, value string }{{"requestId", ids.RequestID}, {"sessionId", ids.Request.SessionID}} {
		previous := []byte(fmt.Sprintf(`"%s":%q`, id.field, id.value))
		if bytes.Count(body, previous) != 1 {
			t.Fatal("execution identity field changed")
		}
		body = bytes.Replace(body, previous, []byte(fmt.Sprintf(`"%s":"sentinel"`, id.field)), 1)
	}
	return body
}

func checkGoogleImageContinuation(t *testing.T, dataURL, address string) (imageconformance.ToolIdentity, imageconformance.ToolIdentity, []imageconformance.Image) {
	t.Helper()
	const upstreamID = "SENTINEL_UPSTREAM_IMAGE_TOOL_ID"
	const signature = "SENTINEL_UPSTREAM_IMAGE_SIGNATURE"
	harness, captures := newImageCapture(t, func(wire []byte) *http.Response {
		if bytes.Contains(wire, []byte(`"functionResponse"`)) {
			return continuationOK()
		}
		return continuationResponse(http.StatusOK, "data: "+`{"response":{"candidates":[{"content":{"parts":[{"functionCall":{"name":"lookup","args":{},"id":"`+upstreamID+`"},"thoughtSignature":"`+signature+`"}]},"finishReason":"STOP"}]}}`+"\n\n")
	})
	first := imageChatBody(t, gatewayHarnessHostModel, false, true, imageUser("Look up the result."))
	status, response := harness.request(t, http.MethodPost, imageChatPath, first)
	if status != http.StatusOK {
		t.Fatalf("tool call returned HTTP %d", status)
	}
	publicID := continuationPublicCall(t, response)
	clear(imageCaptureBody(t, captures))
	second := imageChatBody(t, gatewayHarnessHostModel, false, true, imageToolTurn(publicID, imageFixtureParts(dataURL, address))...)
	status, _ = harness.request(t, http.MethodPost, imageChatPath, second)
	if status != http.StatusOK {
		t.Fatalf("image continuation returned HTTP %d", status)
	}
	contents := imageCaptureContents(t, captures)
	want := imageconformance.ToolIdentity{ID: upstreamID, Name: "lookup"}
	if len(contents) != 3 || contents[1].Role != "model" || len(contents[1].Parts) != 1 ||
		contents[1].Parts[0].FunctionCall != want || contents[1].Parts[0].ThoughtSignature != signature {
		t.Fatal("the originating call's upstream identity or signature was not replayed")
	}
	result, parts := imageWireToolResult(t, contents)
	return want, result, imageWireImages(parts)
}

func googleImageErrorResponse(code string, sse bool) *http.Response {
	message := "Unsupported base64 image format. "
	switch code {
	case "image_url_unsupported":
		message = "Images of this URL type are not supported. "
	case "unrecognized":
		message = "Unrecognized media. "
	}
	payload := `{"error":{"code":400,"status":"INVALID_ARGUMENT","message":"` + message + imageErrorMessageSentinel + `","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"INVALID_MEDIA","metadata":{"secret":"` + imageErrorMetadataSentinel + `"}}]}}`
	var reply *http.Response
	if sse {
		reply = continuationResponse(http.StatusOK, "data: "+payload+"\n\n")
	} else {
		reply = gatewayHarnessResponse(http.StatusBadRequest, payload, "application/json")
	}
	reply.Header.Set("X-Sentinel-Test", imageErrorHeaderSentinel)
	return reply
}

func checkGoogleImageRejection(t *testing.T, code string, stream bool) (int, string) {
	t.Helper()
	var status int
	var reply string
	for _, sse := range []bool{false, true} {
		harness := newImageGatewayHarness(t, func(*http.Request) (*http.Response, error) {
			return googleImageErrorResponse(code, sse), nil
		})
		request := imageChatBody(t, gatewayHarnessHostModel, stream, false, imageUser(imageFixtureParts(imageDataURL, imageAddressSentinel)))
		gotStatus, gotBody := harness.request(t, http.MethodPost, imageChatPath, request)
		if sse && (status != gotStatus || reply != gotBody) {
			t.Fatal("HTTP and SSE image errors produced different public replies")
		}
		status, reply = gotStatus, gotBody
		assertNoImageSentinels(t, reply)
		obsStatus, observations := harness.request(t, http.MethodGet, imageObservationPath, "")
		assertImageFailureObservations(t, obsStatus, observations, sse, code)
	}
	return status, reply
}

func assertNoImageSentinels(t *testing.T, output string) {
	t.Helper()
	for _, value := range []string{imageErrorMessageSentinel, imageErrorMetadataSentinel, imageErrorHeaderSentinel, imageBase64Sentinel, imageAddressSentinel, "INVALID_MEDIA"} {
		if strings.Contains(output, value) {
			t.Fatal("observable output exposed an upstream field or image data")
		}
	}
}

func assertImageFailureObservations(t *testing.T, status int, body string, sse bool, stage string) {
	t.Helper()
	assertNoImageSentinels(t, body)
	var snapshot app.ExecutionObservationSnapshot
	if status != http.StatusOK || json.Unmarshal([]byte(body), &snapshot) != nil || snapshot.Validate() != nil {
		t.Fatal("invalid execution observations")
	}
	path := app.ExecutionObservationExecutionHTTPFailure
	if sse {
		path = app.ExecutionObservationProviderError
	}
	want := map[app.ExecutionObservationStage]uint64{path: 1}
	if stage != "" {
		want[app.ExecutionObservationStage(stage)] = 1
	}
	for _, count := range snapshot.Counts {
		switch count.Kind {
		case app.ExecutionObservationInternalFailure:
			if count.Fact != app.ExecutionObservationFact(app.ExecutionFailureInvalidRequest) || want[count.Stage] != count.Count {
				t.Fatal("unexpected internal failure observation")
			}
			delete(want, count.Stage)
		case app.ExecutionObservationFailover, app.ExecutionObservationRetry, app.ExecutionObservationFailureClass:
			t.Fatal("image rejection recorded an execution recovery")
		}
	}
	if len(want) != 0 {
		t.Fatal("expected image failure observation was absent")
	}
}

func TestGoogleUnmatchedImageFailurePreservesGenericReplyAndObservations(t *testing.T) {
	t.Parallel()
	const want = `{"error":{"message":"The upstream request was rejected as invalid.","type":"invalid_request_error","code":"upstream_invalid_request"}}` + "\n"
	for _, tt := range []struct {
		name, code string
		content    any
	}{
		{"text_only", "invalid_image", "Text only."},
		{"text_only_url_wording", "image_url_unsupported", "Text only."},
		{"data_url_without_address", "image_url_unsupported", imageFixtureParts(imageDataURL, "")},
		{"unknown_message", "unrecognized", imageFixtureParts(imageDataURL, imageAddressSentinel)},
	} {
		for _, sse := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/sse=%t", tt.name, sse), func(t *testing.T) {
				harness := newImageGatewayHarness(t, func(*http.Request) (*http.Response, error) {
					return googleImageErrorResponse(tt.code, sse), nil
				})
				request := imageChatBody(t, gatewayHarnessHostModel, false, false, imageUser(tt.content))
				status, reply := harness.request(t, http.MethodPost, imageChatPath, request)
				if status != http.StatusBadRequest || reply != want {
					t.Fatal("unmatched 400 did not preserve the generic response")
				}
				obsStatus, observations := harness.request(t, http.MethodGet, imageObservationPath, "")
				assertImageFailureObservations(t, obsStatus, observations, sse, "")
			})
		}
	}
}

func TestGoogleImageRejectionsOnReadyAndProbeAccounts(t *testing.T) {
	t.Parallel()
	const model = "gemini-argon"
	const originalReset = 3 * time.Hour
	for _, code := range []string{"invalid_image", "image_url_unsupported"} {
		for _, probe := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/probe=%t", code, probe), func(t *testing.T) {
				count := 2
				if probe {
					count = 1
				}
				now := time.Date(2026, 10, 31, 12, 0, 0, 0, time.UTC)
				variant := gatewayImageVariant(t, model)
				f := newModelRoutingComposition(t, count, func(_, target string, call int) *http.Response {
					if target != model {
						return continuationOK()
					}
					if probe && call == 1 {
						return modelLimit(now, originalReset)
					}
					if call == 1 || probe && call == 2 {
						return googleImageErrorResponse(code, false)
					}
					return continuationOK()
				}, variant)
				attempts := 1
				if probe {
					if status, _ := f.chat(t, model, false); status != http.StatusBadRequest {
						t.Fatal("probe fixture did not establish a cooldown")
					}
					f.advance(time.Hour)
					attempts++
				}
				request := imageChatBody(t, model, true, false, imageUser(imageFixtureParts(imageDataURL, imageAddressSentinel)))
				status, reply := f.request(t, http.MethodPost, imageChatPath, request)
				var envelope struct{ Error struct{ Code string } }
				if status != http.StatusBadRequest || json.Unmarshal([]byte(reply), &envelope) != nil || envelope.Error.Code != code {
					t.Fatal("the image rejection was reclassified")
				}
				if f.count("sentinel-account-a", model) != attempts || f.count("sentinel-account-b", model) != 0 {
					t.Fatal("image rejection caused a retry or failover")
				}
				if probe {
					if status, _ := f.chat(t, model, false); status != http.StatusBadRequest || f.count("sentinel-account-a", model) != attempts {
						t.Fatal("image rejection disturbed the original probe cooldown")
					}
					f.advance(originalReset - time.Hour + time.Minute)
				}
				key, _ := corerouter.NewOfferingKey(f.accounts[0].ProviderID, variant.ProviderModelID())
				key = key.WithRequirements(corerouter.RequestRequirements{ImageInput: true})
				values, _ := models.NewServingVariants([]models.ServingVariant{variant})
				candidates, err := f.routing.ResolveAfterFailure(key, f.accounts, modelRoutingVariants{host: variant.HostModelID(), values: values}, true)
				if err != nil || len(candidates) != count {
					t.Fatal("image rejection locked or excluded an offering")
				}
				status, reply = f.request(t, http.MethodPost, imageChatPath, request)
				if status != http.StatusOK || !strings.Contains(reply, "ok") || f.count("sentinel-account-a", model) != attempts+1 {
					t.Fatal("the same account and model did not serve the next request")
				}
				status, observations := f.request(t, http.MethodGet, imageObservationPath, "")
				var snapshot app.ExecutionObservationSnapshot
				if status != http.StatusOK || json.Unmarshal([]byte(observations), &snapshot) != nil || snapshot.Validate() != nil {
					t.Fatal("invalid routing observations")
				}
				for _, count := range snapshot.Counts {
					if count.Kind == app.ExecutionObservationFailover || count.Kind == app.ExecutionObservationRetry {
						t.Fatal("image rejection changed the retry or failover counters")
					}
				}
			})
		}
	}
}
