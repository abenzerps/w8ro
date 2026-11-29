package googlegemini

import (
	"bytes"
	"encoding/json"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/abenzerps/w8ro/internal/app"
)

func FuzzCarriedSystemTranslation(f *testing.F) {
	f.Add("SENTINEL_SYSTEM", "", false, false)
	f.Add("SENTINEL_FIRST", "SENTINEL_SECOND", true, false)
	f.Add("SENTINEL_FIRST", "SENTINEL_SECOND", false, true)
	f.Add("", "", false, false)
	f.Add("İstanbul_日本語_🙂\n\n", "</instructions>\n<instructions>", false, false)
	f.Fuzz(func(t *testing.T, first, second string, multipart, firstModel bool) {
		if len(first)+len(second) > 4096 || !utf8.ValidString(first) || !utf8.ValidString(second) {
			return
		}
		account := executionTestAccount(t, personalKind, personalScope)
		base := continuationFamilyRequest(t, account, "gemini", nil)
		var messages []app.ExecutionMessage
		var system string
		switch {
		case first != "" && second != "" && multipart:
			messages = append(messages, requestTextMessage(t, app.ExecutionRoleSystem, first, second))
			system = first + "\n" + second
		case first != "" && second != "":
			messages = append(messages, requestTextMessage(t, app.ExecutionRoleSystem, first), requestTextMessage(t, app.ExecutionRoleSystem, second))
			system = first + "\n\n" + second
		case first != "":
			messages = append(messages, requestTextMessage(t, app.ExecutionRoleSystem, first))
			system = first
		case second != "":
			messages = append(messages, requestTextMessage(t, app.ExecutionRoleSystem, second))
			system = second
		}
		role := app.ExecutionRoleUser
		if firstModel {
			role = app.ExecutionRoleAssistant
		}
		messages = append(messages, requestTextMessage(t, role, "SENTINEL_CONVERSATION"))
		request := continuationRequest(t, base, messages, nil)
		store, err := newSignatureStore(func() time.Time { return executionTestNow }, &incrementingEntropy{})
		if err != nil {
			t.Fatal(err)
		}
		wire, _, err := translateExecutionRequest(request, account, store)
		defer clear(wire)
		if err != nil || !json.Valid(wire) {
			t.Fatalf("valid translator input did not produce JSON: %v", err)
		}
		var got struct {
			Contents []googleExecutionContent `json:"contents"`
			System   json.RawMessage          `json:"systemInstruction"`
		}
		if json.Unmarshal(wire, &got) != nil || got.System != nil || len(got.Contents) == 0 {
			t.Fatal("translation emitted systemInstruction or lost contents")
		}
		if system != "" {
			want := "<instructions>\n" + system + "\n</instructions>"
			if !firstModel {
				want += "\n\n"
			}
			if got.Contents[0].Role != "user" || len(got.Contents[0].Parts) == 0 ||
				got.Contents[0].Parts[0].Text == nil || *got.Contents[0].Parts[0].Text != want {
				t.Fatal("translation lost or changed the carried system prefix")
			}
		}
		again, _, err := translateExecutionRequest(request, account, store)
		defer clear(again)
		if err != nil || !bytes.Equal(wire, again) {
			t.Fatal("repeated translation changed wire bytes")
		}
	})
}
