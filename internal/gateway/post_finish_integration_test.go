package gateway

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	"github.com/abenzerps/w8ro/internal/core/models"
	corerouter "github.com/abenzerps/w8ro/internal/core/router"
	"github.com/abenzerps/w8ro/internal/providers/googlegemini"
)

type postFinishRoundTripFunc func(*http.Request) (*http.Response, error)

func (roundTrip postFinishRoundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return roundTrip(request)
}

type postFinishCredentialPort struct {
	account accounts.Account
}

func (port *postFinishCredentialPort) UseCredential(
	ctx context.Context,
	accountID accounts.AccountID,
	consumer app.CredentialUseConsumer,
) error {
	if consumer == nil || accountID != port.account.ID {
		return io.ErrUnexpectedEOF
	}
	token := []byte("SENTINEL_POST_FINISH_ACCESS_TOKEN")
	defer clear(token)
	return consumer(ctx, port.account, port.account.CredentialGeneration, token)
}

func TestPersonalToolPostFinishGatewayWritesFinishUsageAndDoneInOrder(t *testing.T) {
	fixture := newPostFinishGatewayFixture(t)
	calls := 0
	transport, err := googlegemini.NewHTTPTransport(postFinishRoundTripFunc(func(
		req *http.Request,
	) (*http.Response, error) {
		calls++
		if calls == 1 {
			return postFinishHTTPResponse(
				http.StatusOK,
				`{"cloudaicompanionProject":"personal-project"}`,
			), nil
		}
		if calls == 2 && strings.Contains(req.URL.Path, "fetchAvailableModels") {
			return postFinishHTTPResponse(
				http.StatusOK,
				`{"models":{},"agentModelSorts":[]}`,
			), nil
		}
		if calls != 3 {
			t.Fatal("unexpected offline provider request")
		}
		return postFinishHTTPResponse(
			http.StatusOK,
			"data: {\"response\":{\"candidates\":[{\"content\":{\"parts\":["+
				"{\"functionCall\":{\"name\":\"lookup\",\"args\":{\"city\":\"Istanbul\"}}}"+
				"]},\"finishReason\":\"STOP\"}]}}\n\n"+
				"data: {\"response\":{\"candidates\":[{\"content\":{\"parts\":["+
				"{\"text\":\"SENTINEL_POST_FINISH_CONTENT\"}]}}]}}\n\n"+
				"data: {\"response\":{\"usageMetadata\":{\"promptTokenCount\":5,"+
				"\"candidatesTokenCount\":4}}}\n\n",
		), nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	executor, err := googlegemini.NewExecutor(
		&postFinishCredentialPort{account: fixture.account},
		transport,
		func() time.Time { return controlTestTime() },
	)
	if err != nil {
		t.Fatal(err)
	}
	routing, err := corerouter.NewRouter(func() time.Time { return controlTestTime() })
	if err != nil {
		t.Fatal(err)
	}
	useCase, err := app.NewChatExecutionUseCase(routing, executor)
	if err != nil {
		t.Fatal(err)
	}
	server := chatTestServer(
		t,
		&controlKeyProvider{key: []byte(controlTestKey)},
		&chatResolverFake{resolution: fixture.resolution, found: true},
		useCase,
		StatusReady,
	)
	writer := newRecordingFlusher()
	request := authenticatedChatHTTPRequest(t, postFinishToolChatRequest())
	server.httpServer.Handler.ServeHTTP(writer, request)

	if calls != 3 || writer.statusCode() != http.StatusOK || writer.flushCount() != 4 {
		t.Fatalf(
			"offline gateway result = calls:%d status:%d flushes:%d",
			calls,
			writer.statusCode(),
			writer.flushCount(),
		)
	}
	frames := strings.Split(strings.TrimSuffix(writer.bodyString(), "\n\n"), "\n\n")
	if len(frames) != 4 ||
		!strings.Contains(frames[0], `"tool_calls"`) ||
		strings.Contains(frames[0], `"finish_reason":"tool_calls"`) ||
		!strings.Contains(frames[1], `"finish_reason":"tool_calls"`) ||
		!strings.Contains(frames[2], `"choices":[],"usage":{"prompt_tokens":5,"completion_tokens":4,"total_tokens":9}`) ||
		frames[3] != "data: [DONE]" {
		t.Fatalf("gateway SSE frame order mismatch: %q", frames)
	}
	if strings.Contains(writer.bodyString(), "SENTINEL_POST_FINISH_CONTENT") ||
		strings.Contains(writer.bodyString(), "event: error") {
		t.Fatal("post-finish anomaly crossed into the OpenAI stream")
	}

	unauthorized := serveGateway(
		server, http.MethodGet, internalExecutionObservationsPath, "", nil,
	)
	if unauthorized.Code != http.StatusUnauthorized {
		t.Fatalf("unauthorized observation status = %d", unauthorized.Code)
	}
	authorized := serveGateway(
		server,
		http.MethodGet,
		internalExecutionObservationsPath,
		"",
		[]string{"Bearer " + controlManagementWireKey},
	)
	if authorized.Code != http.StatusOK {
		t.Fatalf("authorized observation status = %d", authorized.Code)
	}
	var snapshot app.ExecutionObservationSnapshot
	if json.Unmarshal(authorized.Body.Bytes(), &snapshot) != nil || snapshot.Validate() != nil {
		t.Fatal("authenticated observation snapshot is invalid")
	}
	assertGatewayObservationCount(
		t,
		snapshot,
		app.ExecutionObservationContentDropped,
		app.ExecutionObservationTolerated,
		1,
	)
	assertGatewayObservationCount(
		t,
		snapshot,
		app.ExecutionObservationUsageForwarded,
		app.ExecutionObservationTolerated,
		1,
	)
}

func newPostFinishGatewayFixture(t *testing.T) chatFixture {
	t.Helper()
	now := controlTestTime()
	accountID, _ := accounts.ParseAccountID("post-finish-personal")
	providerID, _ := accounts.ParseProviderID("google-gemini")
	kind, _ := accounts.ParseAccountKind("personal")
	scope, _ := accounts.ParseScopeKey("personal")
	label, _ := accounts.ParseDisplayLabel("Post Finish Personal")
	generation, _ := accounts.NewGeneration(1)
	timestamp, err := accounts.ParseTimestamp(now.Format(time.RFC3339Nano))
	if err != nil {
		t.Fatal(err)
	}
	account := accounts.Account{
		ID: accountID, ProviderID: providerID, Kind: kind, ScopeKey: scope,
		DisplayLabel: label, AuthenticationState: accounts.AuthenticationReady,
		SetupState: accounts.SetupReady, CredentialGeneration: generation,
		CreatedAt: timestamp, UpdatedAt: timestamp,
	}
	if err := account.Validate(); err != nil {
		t.Fatal(err)
	}
	host, _ := models.ParseHostModelID("chat-host-model")
	providerModel, _ := models.ParseProviderModelID("gpt-oss-120b-medium")
	upstream, _ := models.ParseUpstreamExecutionModelID("gpt-oss-120b-medium")
	family, _ := models.ParseFamilyID("gpt-oss")
	display, _ := models.ParseDisplayName("Post Finish Tool Model")
	contextLimit, _ := models.NewTokenLimit(4096)
	outputLimit, _ := models.NewTokenLimit(256)
	variant, err := models.NewServingVariant(models.ServingVariantInput{
		HostModelID: host, ProviderModelID: providerModel,
		UpstreamExecutionModelID: upstream, FamilyID: family, DisplayName: display,
		Capabilities:      []models.Capability{models.CapabilityText},
		ContextTokenLimit: contextLimit, OutputTokenLimit: outputLimit,
		Freshness: models.FreshnessFresh,
	})
	if err != nil {
		t.Fatal(err)
	}
	identity, err := app.NewExecutionModelIdentity(providerID, variant)
	if err != nil {
		t.Fatal(err)
	}
	variants, err := models.NewServingVariants([]models.ServingVariant{variant})
	if err != nil {
		t.Fatal(err)
	}
	accessor := &controlVariantAccessor{
		host: host,
		byAccount: map[accounts.AccountID]models.ServingVariants{
			account.ID: variants,
		},
	}
	return chatFixture{
		account: account, host: host, identity: identity, variants: accessor,
		resolution: HostModelResolution{
			Identity: identity, AvailableAccounts: []accounts.Account{account},
			Variants: accessor,
		},
	}
}

func postFinishToolChatRequest() string {
	return `{"model":"chat-host-model","messages":[{"role":"user","content":"hello"}],` +
		`"tools":[{"type":"function","function":{"name":"lookup","parameters":{` +
		`"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}}}],` +
		`"stream":true,"stream_options":{"include_usage":true}}`
}

func postFinishHTTPResponse(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func assertGatewayObservationCount(
	t *testing.T,
	snapshot app.ExecutionObservationSnapshot,
	fact app.ExecutionObservationFact,
	stage app.ExecutionObservationStage,
	want uint64,
) {
	t.Helper()
	for _, count := range snapshot.Counts {
		if count.Kind == app.ExecutionObservationPersonalPostFinish &&
			count.Fact == fact && count.Stage == stage {
			if count.Count != want {
				t.Fatalf("gateway observation %s/%s = %d, want %d", fact, stage, count.Count, want)
			}
			return
		}
	}
	t.Fatalf("gateway observation %s/%s missing", fact, stage)
}
