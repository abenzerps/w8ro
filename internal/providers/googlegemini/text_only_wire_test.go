package googlegemini

import (
	"bytes"
	"os"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
)

func TestPersonalExecutionTextOnlyWireParity(t *testing.T) {
	body := textOnlyExecutionWire(t)
	defer clear(body)
	want, err := os.ReadFile("testdata/personal_wire/text_only.json")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(body, want) {
		t.Fatal("text-only execution body changed")
	}
}

func textOnlyExecutionWire(t *testing.T) []byte {
	t.Helper()
	account := executionTestAccount(t, personalKind, personalScope)
	base := continuationFamilyRequest(t, account, "gemini", continuationTestTools(t))
	store, err := newSignatureStore(func() time.Time { return executionTestNow }, &incrementingEntropy{})
	if err != nil {
		t.Fatal(err)
	}
	binding := continuationBinding{
		accountID: account.ID, upstream: base.Model().Variant().UpstreamExecutionModelID(),
		identity: fixedPersonalContinuationIdentity(),
	}
	argumentJSON := []byte(`{"city":"<A>&B"}`)
	ids, err := store.putBatch([]continuationPut{
		{binding: binding, name: "lookup_weather", arguments: argumentJSON, signature: []byte(`"SENTINEL_SIGNATURE"`), upstreamCallID: []byte(`"SENTINEL_FIRST"`)},
		{binding: binding, name: "lookup_time", arguments: argumentJSON, upstreamCallID: []byte(`"SENTINEL_SECOND"`)},
	})
	if err != nil {
		t.Fatal(err)
	}
	args, _ := app.NewToolArguments(argumentJSON)
	calls := make([]app.ToolCall, len(ids))
	for i, name := range []string{"lookup_weather", "lookup_time"} {
		tool, _ := app.ParseToolName(name)
		calls[i], err = app.NewToolCall(ids[i], tool, args)
		if err != nil {
			t.Fatal(err)
		}
	}
	temperature, limit := 0.25, uint64(123)
	generation, err := app.NewGenerationParameters(app.GenerationParametersInput{Temperature: &temperature, MaxOutputTokens: &limit})
	if err != nil {
		t.Fatal(err)
	}
	request, err := app.NewExecutionRequest(app.ExecutionRequestInput{
		Model: base.Model(), Tools: base.Tools(), Generation: generation,
		Messages: []app.ExecutionMessage{
			requestTextMessage(t, app.ExecutionRoleSystem, "Manage <text> & tools.", "Second instruction."),
			requestTextMessage(t, app.ExecutionRoleUser, "First question"),
			requestTextMessage(t, app.ExecutionRoleAssistant, "First answer"),
			requestTextMessage(t, app.ExecutionRoleUser, "Look up the weather & time."),
			assistantToolCallMessage(t, calls),
			toolResultMessage(t, calls[1:], []string{"Earlier\n<time>"}),
			toolResultMessage(t, calls[:1], []string{"Expected weather"}),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return parityPersonalExecutionWire(t, request, account, store)
}

func parityPersonalExecutionWire(t *testing.T, request app.ExecutionRequest, account accounts.Account, store *signatureStore) []byte {
	t.Helper()
	common, _, err := prepareExecutionRequest(request, account, store, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer clearGoogleRequestSignatures(common)
	body, err := personalExecutionEnvelope(request, []byte("sentinel-project"), "", fixedPersonalExecutionIdentity(), common)
	if err != nil {
		t.Fatal(err)
	}
	return body
}
