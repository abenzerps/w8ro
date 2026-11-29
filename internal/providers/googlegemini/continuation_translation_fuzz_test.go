package googlegemini

import (
	"bytes"
	"encoding/json"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
)

func FuzzContinuationTranslation(f *testing.F) {
	f.Add("external-call", []byte(`{"x":1}`), "gemini", false, false, "", false)
	f.Add("call_client", []byte(`{"x":2}`), "claude", true, true, "", false)
	f.Add("callshort", []byte(`{"b":2,"a":1}`), "gpt-oss", false, true, "", false)
	f.Add("external-call", []byte(`{"x":1}`), "gemini", false, false, wireInlineImage, true)
	f.Add("call_client", []byte(`{"x":2}`), "claude", true, true, wireRemoteQuery, false)
	f.Add("callshort", []byte(`{"b":2,"a":1}`), "gpt-oss", false, true, wireRemoteOther, true)
	f.Fuzz(func(t *testing.T, id string, args []byte, family string, otherAccount, previous bool, imageAddress string, imageInTool bool) {
		if len(args) > 4096 || len(id) > 255 || len(family) > 64 || len(imageAddress) > 4096 {
			return
		}
		arguments, err := app.NewToolArguments(args)
		if err != nil {
			return
		}
		name, _ := app.ParseToolName("tool")
		call, err := app.NewToolCall(id, name, arguments)
		if err != nil {
			return
		}
		if family != "gemini" && family != "claude" && family != "gpt-oss" {
			family = "other"
		}
		account := executionTestAccount(t, personalKind, personalScope)
		base := continuationFamilyRequest(t, account, family, nil)
		store, _ := newSignatureStore(func() time.Time { return executionTestNow }, &incrementingEntropy{})
		binding := continuationBinding{accountID: account.ID, upstream: base.Model().Variant().UpstreamExecutionModelID()}
		otherModel := len(id)%3 == 0
		if otherModel {
			origin := continuationFamilyRequest(t, account, "foreign", nil)
			binding.upstream = origin.Model().Variant().UpstreamExecutionModelID()
		}
		ids, err := store.putBatch([]continuationPut{{binding: binding, name: "tool", arguments: []byte(`{"x":1}`), signature: []byte(`"SENTINEL_SIGNATURE"`), upstreamCallID: []byte(`"SENTINEL_UPSTREAM_ID"`)}})
		if err != nil {
			t.Fatal(err)
		}
		// Half the input space exercises a real lookup, the rest arbitrary public IDs.
		if len(id)%2 == 0 {
			call, err = app.NewToolCall(ids[0], name, arguments)
			if err != nil {
				t.Fatal(err)
			}
		}
		selected := account
		if otherAccount {
			selected = testAccount(t, mustKind(t, personalKind), mustSubject(t, "fuzz-other"), personalScope)
		}
		messages := []app.ExecutionMessage{base.Messages()[0], assistantToolCallMessage(t, []app.ToolCall{call}), toolResultMessage(t, []app.ToolCall{call}, []string{"ok"})}
		var image app.ExecutionImage
		if imageAddress != "" {
			image, err = app.ParseExecutionImage(imageAddress)
			if err != nil {
				return
			}
			if imageInTool {
				messages[2] = testWireImageToolResult(t, call, testWireImagePart(t, image))
			} else {
				messages[0] = testWireUser(t, testWireImageContent(t, image))
			}
		}
		if previous {
			messages = append(messages, base.Messages()[0])
		}
		request := continuationRequest(t, base, messages, nil)
		first, _, err := translateExecutionRequest(request, selected, store)
		defer clear(first)
		second, _, againErr := translateExecutionRequest(request, selected, store)
		defer clear(second)
		if err != nil || againErr != nil || !bytes.Equal(first, second) {
			t.Fatal("valid cache-independent history failed or was nondeterministic")
		}
		var translated googleExecutionRequest
		if json.Unmarshal(first, &translated) != nil {
			t.Fatal("invalid wire JSON")
		}
		defer clearGoogleRequestSignatures(&translated)
		if imageAddress != "" {
			userPart := translated.Contents[0].Parts[0]
			imagePart := googleImagePart{InlineData: userPart.InlineData, FileData: userPart.FileData}
			if imageInTool {
				response := translated.Contents[2].Parts[0].FunctionResponse
				if response == nil || len(response.Parts) != 1 {
					t.Fatal("tool image association lost")
				}
				imagePart = response.Parts[0]
			}
			if mime, data, inline := image.Inline(); inline {
				inlineData := imagePart.InlineData
				if inlineData == nil || inlineData.Data == nil || inlineData.MIMEType == nil ||
					string(*inlineData.Data) != data || string(*inlineData.MIMEType) != mime {
					t.Fatal("inline image changed")
				}
			} else if imagePart.FileData == nil || imagePart.FileData.FileURI == nil || string(*imagePart.FileData.FileURI) != imageAddress {
				t.Fatal("image address changed")
			}
		}
		part := translated.Contents[1].Parts[0]
		if (otherAccount || otherModel) && bytes.Equal(part.ThoughtSignature, []byte(`"SENTINEL_SIGNATURE"`)) {
			t.Fatal("signature crossed account/model boundary")
		}
		if (otherAccount || otherModel) && bytes.Equal(part.FunctionCall.ID, []byte(`"SENTINEL_UPSTREAM_ID"`)) {
			t.Fatal("upstream ID crossed account/model boundary")
		}
		if (family != "gemini" || previous) && bytes.Equal(part.ThoughtSignature, []byte(`"skip_thought_signature_validator"`)) {
			t.Fatal("fallback outside current Gemini turn")
		}
	})
}
