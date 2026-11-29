package googlegemini

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
)

const (
	wireInlineImage = "data:ImAgE/pNg;name=SENTINEL_MIME;base64,U0VOVElORUw="
	wireSecondImage = "data:image/webp;base64,U0VOVElORUwy"
	wireRemoteImage = "https://images.example.test/SENTINEL.PNG"
	wireRemoteQuery = "http://images.example.test/SENTINEL.JpEg?format=.gif&mode=full#fragment"
	wireRemoteOther = "https://images.example.test/SENTINEL.bin?format=.jpg"
)

func TestPersonalExecutionImageWireGoldens(t *testing.T) {
	account := executionTestAccount(t, personalKind, personalScope)
	base := continuationFamilyRequest(t, account, "gemini", nil)
	store, err := newSignatureStore(func() time.Time { return executionTestNow }, &incrementingEntropy{})
	if err != nil {
		t.Fatal(err)
	}
	binding := continuationBinding{
		accountID: account.ID, upstream: base.Model().Variant().UpstreamExecutionModelID(),
		identity: fixedPersonalContinuationIdentity(),
	}
	ids, err := store.putBatch([]continuationPut{
		{binding: binding, name: "lookup", arguments: []byte("{}"), signature: []byte(`"SENTINEL_SIGNATURE"`), upstreamCallID: []byte(`"SENTINEL_FIRST"`)},
		{binding: binding, name: "time", arguments: []byte("{}"), upstreamCallID: []byte(`"SENTINEL_SECOND"`)},
	})
	if err != nil {
		t.Fatal(err)
	}
	args, _ := app.NewToolArguments([]byte("{}"))
	newCall := func(id, name string) app.ToolCall {
		t.Helper()
		toolName, _ := app.ParseToolName(name)
		call, err := app.NewToolCall(id, toolName, args)
		if err != nil {
			t.Fatal(err)
		}
		return call
	}
	first, second := newCall(ids[0], "lookup"), newCall(ids[1], "time")
	inline := testWireImage(t, wireInlineImage)
	remote := testWireImage(t, wireRemoteImage)
	imageUser := testWireUser(t, testWireImageContent(t, inline))
	mixedUser := testWireUser(t, testWireText(t, "before"), testWireImageContent(t, inline), testWireText(t, "between"), testWireImageContent(t, remote), testWireText(t, "after"))
	user := func(text string) app.ExecutionMessage { return requestTextMessage(t, app.ExecutionRoleUser, text) }
	system := requestTextMessage(t, app.ExecutionRoleSystem, "Inspect & classify.")
	assistant := assistantToolCallMessage(t, []app.ToolCall{first})
	toolInline := testWireImagePart(t, inline)
	toolRemote := testWireImagePart(t, remote)
	textPart := func(text string) app.ToolResultPart {
		t.Helper()
		part, err := app.NewToolResultTextPart(text)
		if err != nil {
			t.Fatal(err)
		}
		return part
	}
	for _, tt := range []struct {
		name     string
		messages []app.ExecutionMessage
	}{
		{"user_inline", []app.ExecutionMessage{imageUser}},
		{"user_mixed", []app.ExecutionMessage{mixedUser}},
		{"user_multiple", []app.ExecutionMessage{testWireUser(t, testWireImageContent(t, inline), testWireImageContent(t, testWireImage(t, wireSecondImage)), testWireImageContent(t, remote))}},
		{"user_remote", []app.ExecutionMessage{testWireUser(t, testWireImageContent(t, remote), testWireImageContent(t, testWireImage(t, wireRemoteQuery)), testWireImageContent(t, testWireImage(t, wireRemoteOther)))}},
		{"tool_image_only", []app.ExecutionMessage{user("lookup"), assistant, testWireImageToolResult(t, first, toolInline, toolRemote)}},
		{"tool_mixed", []app.ExecutionMessage{user("lookup"), assistant, testWireImageToolResult(t, first, textPart("before"), toolInline, textPart(""), toolRemote, textPart("after"))}},
		{"parallel_tool_result", []app.ExecutionMessage{user("lookup"), assistantToolCallMessage(t, []app.ToolCall{first, second}), toolResultMessage(t, []app.ToolCall{second}, []string{"time result"}), testWireImageToolResult(t, first, toolInline)}},
		{"adjacent_user", []app.ExecutionMessage{user("one"), user("two"), imageUser, user("three"), user("four")}},
		{"system_image_only", []app.ExecutionMessage{system, imageUser}},
		{"system_text_image", []app.ExecutionMessage{system, mixedUser}},
		{"history_image", []app.ExecutionMessage{imageUser, requestTextMessage(t, app.ExecutionRoleAssistant, "seen"), user("follow up")}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			request := continuationRequest(t, base, tt.messages, nil)
			wire := parityPersonalExecutionWire(t, request, account, store)
			defer clear(wire)
			want, err := os.ReadFile(filepath.Join("testdata", "personal_wire", tt.name+".json"))
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(wire, want) {
				t.Fatal("Personal image wire did not match the golden body")
			}
		})
	}
}

func TestRemoteImageMIMETypeUsesOnlyThePathExtension(t *testing.T) {
	for _, tt := range []struct{ path, want string }{
		{"/file.PNG", "image/png"}, {"/file.jpg", "image/jpeg"}, {"/file.JpEg?format=.gif", "image/jpeg"},
		{"/file.webp", "image/webp"}, {"/file.gif", "image/gif"}, {"/file.HÉIC", ""}, {"/dir.V1/file.HEIC", "image/heic"},
		{"/file.unknown", ""}, {"/file?format=.jpg", ""}, {"/file#suffix.jpg", ""},
	} {
		t.Run(tt.path, func(t *testing.T) {
			if got := remoteImageMIMEType("https://images.example.test" + tt.path); got != tt.want {
				t.Fatalf("MIME = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestGoogleImageWireFormattingRedactsThePayload(t *testing.T) {
	inline := translateExecutionImage(testWireImage(t, wireInlineImage))
	remote := translateExecutionImage(testWireImage(t, wireRemoteQuery))
	wire := googleExecutionRequest{Contents: []googleExecutionContent{{Parts: []googleExecutionPart{
		{InlineData: inline.InlineData},
		{FunctionResponse: &googleFunctionResponse{Parts: []googleImagePart{remote}}},
	}}}}
	for _, value := range []any{wire, &wire, inline, *inline.InlineData, remote.FileData} {
		for _, format := range []string{"%v", "%+v", "%#v", "%q"} {
			formatted := fmt.Sprintf(format, value)
			for _, sentinel := range []string{"U0VOVElORUw=", "images.example.test", "ImAgE/pNg", "SENTINEL_MIME"} {
				if strings.Contains(formatted, sentinel) {
					t.Fatalf("diagnostic formatting exposed image data for %T with %q", value, format)
				}
			}
		}
	}
}

func testWireImage(t *testing.T, value string) app.ExecutionImage {
	t.Helper()
	image, err := app.ParseExecutionImage(value)
	if err != nil {
		t.Fatal(err)
	}
	return image
}

func testWireImageContent(t *testing.T, image app.ExecutionImage) app.ExecutionContent {
	t.Helper()
	content, err := app.NewImageExecutionContent(image)
	if err != nil {
		t.Fatal(err)
	}
	return content
}

func testWireText(t *testing.T, text string) app.ExecutionContent {
	t.Helper()
	content, err := app.NewTextExecutionContent(text)
	if err != nil {
		t.Fatal(err)
	}
	return content
}

func testWireUser(t *testing.T, content ...app.ExecutionContent) app.ExecutionMessage {
	t.Helper()
	message, err := app.NewExecutionMessage(app.ExecutionRoleUser, content)
	if err != nil {
		t.Fatal(err)
	}
	return message
}

func testWireImagePart(t *testing.T, image app.ExecutionImage) app.ToolResultPart {
	t.Helper()
	part, err := app.NewToolResultImagePart(image)
	if err != nil {
		t.Fatal(err)
	}
	return part
}

func testWireImageToolResult(t *testing.T, call app.ToolCall, parts ...app.ToolResultPart) app.ExecutionMessage {
	t.Helper()
	result, err := app.NewImageToolResult(call.ID(), call.Name(), parts)
	if err != nil {
		t.Fatal(err)
	}
	content, err := app.NewToolResultExecutionContent(result)
	if err != nil {
		t.Fatal(err)
	}
	message, err := app.NewExecutionMessage(app.ExecutionRoleTool, []app.ExecutionContent{content})
	if err != nil {
		t.Fatal(err)
	}
	return message
}
