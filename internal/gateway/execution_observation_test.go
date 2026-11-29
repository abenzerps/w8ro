package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/iotest"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/models"
)

func TestGatewayPreExecutionObservationStoreSaturatesAndDetaches(t *testing.T) {
	store := newGatewayExecutionObservationStore()
	store.recordNonDecode(gatewayPreExecutionAuthorization)
	store.mu.Lock()
	store.counts[gatewayPreExecutionAuthorization] = math.MaxUint64
	store.mu.Unlock()
	store.recordNonDecode(gatewayPreExecutionAuthorization)

	first := store.snapshot()
	if len(first) != 1 || first[0].Count != math.MaxUint64 ||
		first[0].Kind != app.ExecutionObservationGatewayPreExecution ||
		first[0].Fact != app.ExecutionObservationGatewayRejected ||
		first[0].Stage != app.ExecutionObservationAuthorization ||
		first[0].Reason != "" {
		t.Fatalf("unexpected saturated gateway snapshot: %+v", first)
	}
	first[0].Count = 1
	second := store.snapshot()
	if len(second) != 1 || second[0].Count != math.MaxUint64 {
		t.Fatalf("gateway snapshot was not detached: %+v", second)
	}

	store.recordDecode(LocalCodeInvalidRequest, app.ExecutionObservationReasonMethodNotAllowed)
	slot, ok := gatewayDecodeReasonSlot(app.ExecutionObservationReasonMethodNotAllowed)
	if !ok {
		t.Fatal("slot not found")
	}
	store.mu.Lock()
	store.counts[slot] = math.MaxUint64
	store.mu.Unlock()
	store.recordDecode(LocalCodeInvalidRequest, app.ExecutionObservationReasonMethodNotAllowed)
	third := store.snapshot()
	if len(third) != 2 {
		t.Fatalf("expected 2 counts, got %+v", third)
	}
	for _, c := range third {
		if c.Count != math.MaxUint64 {
			t.Fatalf("count not saturated: %+v", c)
		}
	}
}

func TestGatewayPreExecutionObservationConcurrentSnapshots(t *testing.T) {
	store := newGatewayExecutionObservationStore()
	const workers = 20
	const incrementsPerWorker = 100
	var group sync.WaitGroup
	for worker := 0; worker < workers; worker++ {
		group.Add(1)
		go func() {
			defer group.Done()
			for index := 0; index < incrementsPerWorker; index++ {
				store.recordNonDecode(gatewayPreExecutionAuthorization)
				store.recordDecode(LocalCodeInvalidRequest, app.ExecutionObservationReasonQueryForbidden)
				_ = store.snapshot()
			}
		}()
	}
	group.Wait()

	counts := store.snapshot()
	if len(counts) != 2 {
		t.Fatalf("concurrent count len = %d, want 2: %+v", len(counts), counts)
	}
	for _, c := range counts {
		if c.Count != workers*incrementsPerWorker {
			t.Fatalf("concurrent count = %d, want %d", c.Count, workers*incrementsPerWorker)
		}
	}
}

func TestGatewayExecutionObservationMergePreservesAllProducingStages(t *testing.T) {
	executor := &controlObservationExecution{snapshot: app.ExecutionObservationSnapshot{
		SchemaVersion: app.ExecutionObservationSchemaVersion,
		Counts:        executorObservationPreimage128(t),
	}}
	server, err := NewServer(
		&controlKeyProvider{key: []byte(controlTestKey)},
		&foundationAccountAccessor{},
		&foundationAccountActivator{},
		&foundationHostModelResolver{},
		&foundationModelListResolver{},
		executor,
		net.Listen,
	)
	if err != nil {
		t.Fatal(err)
	}
	for stage := gatewayPreExecutionObservationStage(0); stage < gatewayPreExecutionNonDecodeCount; stage++ {
		server.recordGatewayPreExecutionRejection(stage)
	}
	for _, reason := range gatewayDecodeReasons {
		server.recordGatewayDecodeRejection(GatewayDecodeLocalCode(reasonPublicCode(reason)), reason)
	}
	var classification gatewayClassificationTally
	for _, label := range gatewayIgnoredLabels {
		classification.recordIgnored(label)
	}
	for _, label := range gatewayMappedLabels {
		classification.recordMapped(label)
	}
	server.recordGatewayClassification(classification)

	snapshot, ok := server.executionObservationSnapshot()
	if !ok || snapshot.Validate() != nil ||
		len(snapshot.Counts) != len(executorObservationPreimage128(t))+gatewayObservationSlotCount {
		t.Fatalf("merged snapshot = ok:%v snapshot:%+v (len=%d)", ok, snapshot, len(snapshot.Counts))
	}
	for index := 1; index < len(snapshot.Counts); index++ {
		previous, current := snapshot.Counts[index-1], snapshot.Counts[index]
		if previous.Kind > current.Kind ||
			previous.Kind == current.Kind && previous.Fact > current.Fact ||
			previous.Kind == current.Kind && previous.Fact == current.Fact && previous.Stage > current.Stage ||
			previous.Kind == current.Kind && previous.Fact == current.Fact && previous.Stage == current.Stage && previous.Reason > current.Reason {
			t.Fatalf("merged snapshot is not deterministic at %d: %+v then %+v", index, previous, current)
		}
	}
	for _, count := range executor.snapshot.Counts {
		if !containsObservation(snapshot.Counts, count) {
			t.Fatalf("executor observation was lost: %+v", count)
		}
	}
	for stage := gatewayPreExecutionObservationStage(0); stage < gatewayPreExecutionNonDecodeCount; stage++ {
		want := app.ExecutionObservationCount{
			Kind: app.ExecutionObservationGatewayPreExecution, Fact: app.ExecutionObservationGatewayRejected,
			Stage: gatewayPreExecutionObservationStageName(stage), Count: 1,
		}
		if !containsObservation(snapshot.Counts, want) {
			t.Fatalf("gateway observation missing: %+v", want)
		}
	}
	for _, reason := range gatewayDecodeReasons {
		want := app.ExecutionObservationCount{
			Kind: app.ExecutionObservationGatewayPreExecution, Fact: app.ExecutionObservationGatewayRejected,
			Stage: app.ExecutionObservationRequestDecode, Reason: reason, Count: 1,
		}
		if !containsObservation(snapshot.Counts, want) {
			t.Fatalf("gateway decode observation missing: %+v", want)
		}
	}
}

func TestGatewayExecutionObservationMergeRejectsInvalidExecutorSnapshot(t *testing.T) {
	invalid := app.ExecutionObservationCount{
		Kind: app.ExecutionObservationPersonalPostFinish, Fact: app.ExecutionObservationResponses,
		Stage: app.ExecutionObservationObserved, Count: 1,
	}
	executor := &controlObservationExecution{snapshot: app.ExecutionObservationSnapshot{
		SchemaVersion: app.ExecutionObservationSchemaVersion,
		Counts:        []app.ExecutionObservationCount{invalid, invalid},
	}}
	server, err := NewServer(
		&controlKeyProvider{key: []byte(controlTestKey)},
		&foundationAccountAccessor{},
		&foundationAccountActivator{},
		&foundationHostModelResolver{},
		&foundationModelListResolver{},
		executor,
		net.Listen,
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := server.executionObservationSnapshot(); ok {
		t.Fatal("duplicate executor snapshot was merged")
	}
}

func TestGatewayIngressCountersAreChatOnlyAndSecretFree(t *testing.T) {
	fixture := newChatFixture(t)
	server := chatTestServer(
		t,
		&controlKeyProvider{key: []byte(controlTestKey)},
		&chatResolverFake{resolution: fixture.resolution, found: true},
		successfulChatExecution(t, "ok"),
		StatusReady,
	)

	models := serveGateway(server, http.MethodGet, modelsPath, "", nil)
	if models.Code != http.StatusUnauthorized {
		t.Fatalf("models status = %d", models.Code)
	}
	internal := serveGateway(server, http.MethodGet, internalExecutionObservationsPath, "", nil)
	if internal.Code != http.StatusUnauthorized {
		t.Fatalf("internal status = %d", internal.Code)
	}
	if counts := server.gatewayObservations.snapshot(); len(counts) != 0 {
		t.Fatalf("non-chat traffic polluted gateway observations: %+v", counts)
	}

	callID := "SENTINEL_CALL_ID_DO_NOT_LEAK"
	response := serveGateway(
		server,
		http.MethodPost,
		chatCompletionsPath,
		strings.Replace(pendingToolResultRequest(callID), `"tool_call_id":"`+callID+`"`, `"tool_call_id":"orphan"`, 1),
		[]string{"Bearer " + controlTestKey},
	)
	if response.Code != http.StatusBadRequest {
		t.Fatalf("structural rejection status = %d", response.Code)
	}
	counts := server.gatewayObservations.snapshot()
	if len(counts) != 1 || counts[0].Stage != app.ExecutionObservationRequestDecode || counts[0].Count != 1 {
		t.Fatalf("structural rejection observation = %+v", counts)
	}
	raw, err := json.Marshal(app.ExecutionObservationSnapshot{
		SchemaVersion: app.ExecutionObservationSchemaVersion,
		Counts:        counts,
	})
	if err != nil || strings.Contains(string(raw), callID) || strings.Contains(string(raw), controlTestKey) {
		t.Fatalf("gateway observation leaked request or credential material: %q", raw)
	}
}

func TestChatTerminalPreExecutionRejectionStages(t *testing.T) {
	fixture := newChatFixture(t)
	unsupportedToolSchema := `{"model":"chat-host-model","messages":[{"role":"user","content":"x"}],` +
		`"tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object","properties":{"x":{"$ref":"#/$defs/missing"}}}}}],` +
		`"tool_choice":"auto"}`
	tests := []struct {
		name                    string
		stage                   app.ExecutionObservationStage
		wantReason              app.ExecutionObservationReason
		method                  string
		target                  string
		body                    string
		status                  Status
		found                   bool
		disposition             app.ModelHostDisposition
		resolution              HostModelResolution
		resolveErr              error
		cancelBefore            bool
		cancelAfterResolve      bool
		cancelAfterRequestBuild bool
		initialURLNil           bool
		becomeUnavailable       bool
		executionRequestFail    bool
		wantStatus              int
		wantCode                string
		wantAllow               string
		wantResolverCalls       int
	}{
		{
			name: "authorization", stage: app.ExecutionObservationAuthorization,
			body: validChatRequest(false), status: StatusReady,
			resolution: fixture.resolution, found: true,
			wantStatus: http.StatusUnauthorized, wantCode: codeGatewayUnauthorized,
		},
		{
			name: "method", stage: app.ExecutionObservationRequestDecode,
			wantReason: app.ExecutionObservationReasonMethodNotAllowed,
			method:     http.MethodGet, body: validChatRequest(false), status: StatusReady,
			resolution: fixture.resolution, found: true,
			wantStatus: http.StatusMethodNotAllowed, wantCode: codeInvalidRequest,
			wantAllow: http.MethodPost,
		},
		{
			name: "initial_control", stage: app.ExecutionObservationPreExecutionControl,
			body: validChatRequest(false), status: StatusStarting,
			resolution: fixture.resolution, found: true,
			wantStatus: http.StatusServiceUnavailable, wantCode: codeRuntimeUnavailable,
		},
		{
			name: "initial_context", stage: app.ExecutionObservationPreExecutionControl,
			body: validChatRequest(false), status: StatusReady, cancelBefore: true,
			resolution: fixture.resolution, found: true,
			wantStatus: http.StatusServiceUnavailable, wantCode: codeRuntimeUnavailable,
		},
		{
			name: "url_nil", stage: app.ExecutionObservationRequestDecode,
			wantReason: app.ExecutionObservationReasonQueryForbidden,
			body:       validChatRequest(false), status: StatusReady, initialURLNil: true,
			resolution: fixture.resolution, found: true,
			wantStatus: http.StatusBadRequest, wantCode: codeInvalidRequest,
		},
		{
			name: "query", stage: app.ExecutionObservationRequestDecode,
			wantReason: app.ExecutionObservationReasonQueryForbidden,
			target:     chatCompletionsPath + "?unexpected=1", body: validChatRequest(false), status: StatusReady,
			resolution: fixture.resolution, found: true,
			wantStatus: http.StatusBadRequest, wantCode: codeInvalidRequest,
		},
		{
			name: "decoder_invalid_request", stage: app.ExecutionObservationRequestDecode,
			wantReason: app.ExecutionObservationReasonMessagesNotNonemptyArray,
			body:       `{"model":"chat-host-model","messages":[]}`, status: StatusReady,
			resolution: fixture.resolution, found: true,
			wantStatus: http.StatusBadRequest, wantCode: codeInvalidRequest,
		},
		{
			name: "decoder_unsupported_tool_schema", stage: app.ExecutionObservationRequestDecode,
			wantReason: app.ExecutionObservationReasonToolSchemaUnsupported,
			body:       unsupportedToolSchema, status: StatusReady,
			resolution: fixture.resolution, found: true,
			wantStatus: http.StatusBadRequest, wantCode: codeUnsupportedToolSchema,
		},
		{
			name: "resolver_error", stage: app.ExecutionObservationModelResolution,
			body: validChatRequest(false), status: StatusReady,
			resolution: fixture.resolution, found: true, resolveErr: errors.New("resolver unavailable"),
			wantStatus: http.StatusServiceUnavailable, wantCode: codeRuntimeUnavailable, wantResolverCalls: 1,
		},
		{
			name: "resolver_context", stage: app.ExecutionObservationPreExecutionControl,
			body: validChatRequest(false), status: StatusReady, cancelAfterResolve: true,
			resolution: fixture.resolution, found: true,
			wantStatus: http.StatusServiceUnavailable, wantCode: codeRuntimeUnavailable, wantResolverCalls: 1,
		},
		{
			name: "disposition_identity_conflict", stage: app.ExecutionObservationModelResolution,
			body: validChatRequest(false), status: StatusReady, disposition: app.ModelHostIdentityConflict,
			resolution: fixture.resolution, found: true,
			wantStatus: http.StatusServiceUnavailable, wantCode: codeModelCatalogIdentityConflict, wantResolverCalls: 1,
		},
		{
			name: "disposition_refresh_required", stage: app.ExecutionObservationModelResolution,
			body: validChatRequest(false), status: StatusReady, disposition: app.ModelHostRefreshRequired,
			resolution: fixture.resolution, found: true,
			wantStatus: http.StatusServiceUnavailable, wantCode: codeModelCatalogRefreshRequired, wantResolverCalls: 1,
		},
		{
			name: "disposition_unknown", stage: app.ExecutionObservationModelResolution,
			body: validChatRequest(false), status: StatusReady,
			resolution: fixture.resolution,
			wantStatus: http.StatusNotFound, wantCode: codeUnsupportedModel, wantResolverCalls: 1,
		},
		{
			name: "disposition_invalid", stage: app.ExecutionObservationModelResolution,
			body: validChatRequest(false), status: StatusReady, disposition: app.ModelHostDisposition(255),
			resolution: fixture.resolution, found: true,
			wantStatus: http.StatusServiceUnavailable, wantCode: codeRuntimeUnavailable, wantResolverCalls: 1,
		},
		{
			name: "invalid_resolution", stage: app.ExecutionObservationModelResolution,
			body: validChatRequest(false), status: StatusReady,
			found:      true,
			wantStatus: http.StatusServiceUnavailable, wantCode: codeRuntimeUnavailable, wantResolverCalls: 1,
		},
		{
			name: "execution_request", stage: app.ExecutionObservationExecutionRequest,
			body: validChatRequest(false), status: StatusReady, executionRequestFail: true,
			resolution: fixture.resolution, found: true,
			wantStatus: http.StatusBadRequest, wantCode: codeInvalidRequest,
		},
		{
			name: "execution_request_precedes_final_context", stage: app.ExecutionObservationExecutionRequest,
			body: validChatRequest(false), status: StatusReady, executionRequestFail: true, cancelAfterRequestBuild: true,
			resolution: fixture.resolution, found: true,
			wantStatus: http.StatusBadRequest, wantCode: codeInvalidRequest,
		},
		{
			name: "final_control", stage: app.ExecutionObservationPreExecutionControl,
			body: validChatRequest(false), status: StatusReady, becomeUnavailable: true,
			resolution: fixture.resolution, found: true,
			wantStatus: http.StatusServiceUnavailable, wantCode: codeRuntimeUnavailable, wantResolverCalls: 1,
		},
		{
			name: "final_context", stage: app.ExecutionObservationPreExecutionControl,
			body: validChatRequest(false), status: StatusReady, cancelAfterRequestBuild: true,
			resolution: fixture.resolution, found: true,
			wantStatus: http.StatusServiceUnavailable, wantCode: codeRuntimeUnavailable,
		},
	}
	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			status := test.status
			if status == "" {
				status = StatusReady
			}
			method := test.method
			if method == "" {
				method = http.MethodPost
			}
			target := test.target
			if target == "" {
				target = chatCompletionsPath
			}
			var server *Server
			resolverBase := &chatResolverFake{
				resolution:  test.resolution,
				found:       test.found,
				disposition: test.disposition,
				err:         test.resolveErr,
			}
			resolver := &terminalChatResolver{base: resolverBase}
			execution := &chatExecutionFake{}
			server = chatTestServer(
				t,
				&controlKeyProvider{key: []byte(controlTestKey)},
				resolver,
				execution,
				status,
			)

			var cancel context.CancelFunc
			ctx := context.Background()
			if test.cancelBefore || test.cancelAfterResolve || test.cancelAfterRequestBuild {
				ctx, cancel = context.WithCancel(ctx)
				defer cancel()
			}
			if test.cancelAfterResolve {
				resolver.afterResolve = cancel
			}
			if test.becomeUnavailable {
				resolver.afterResolve = func() {
					server.lifecycleMu.Lock()
					server.status = StatusStarting
					server.lifecycleMu.Unlock()
				}
			}
			if test.cancelBefore || test.cancelAfterRequestBuild {
				cancel()
			}
			request := gatewayHTTPRequest(
				method,
				"http://"+Address+target,
				strings.NewReader(test.body),
			).WithContext(ctx)
			if test.name != "authorization" {
				request.Header.Set("Authorization", "Bearer "+controlTestKey)
			}
			response := httptest.NewRecorder()
			switch {
			case test.executionRequestFail:
				server.dispatchChatExecution(response, request, normalizedChatRequest{}, test.resolution)
			case test.cancelAfterRequestBuild:
				decoded := decodeChatRequestClassified(gatewayHTTPRequest(method, "http://"+Address+target, strings.NewReader(test.body)))
				if decoded.localCode != "" {
					t.Fatalf("unexpected decode failure: %s", decoded.localCode)
				}
				server.dispatchChatExecution(response, request, decoded.request, test.resolution)
			case test.initialURLNil:
				request.URL = nil
				server.protectOpenAI(http.HandlerFunc(server.handleChatCompletions)).ServeHTTP(response, request)
			default:
				server.httpServer.Handler.ServeHTTP(response, request)
			}

			assertChatTerminalRejectionResponse(
				t,
				response,
				test.wantStatus,
				func() string {
					if test.name == "decoder_unsupported_tool_schema" {
						return schemaRejectionBody(test.wantCode, 0, "lookup", "schema_ref_unresolved")
					}
					return testOpenAIErrorBody(test.wantCode)
				}(),
				test.wantAllow,
			)
			if resolverBase.callCount() != test.wantResolverCalls {
				t.Fatalf("resolver calls = %d, want %d", resolverBase.callCount(), test.wantResolverCalls)
			}
			if execution.callCount() != 0 {
				t.Fatalf("terminal pre-execution rejection reached execution %d times", execution.callCount())
			}
			counts := server.gatewayObservations.snapshot()
			if len(counts) != 1 || counts[0].Stage != test.stage || counts[0].Reason != test.wantReason || counts[0].Count != 1 {
				t.Fatalf("terminal stage counts = %+v, want stage %s reason %s", counts, test.stage, test.wantReason)
			}
		})
	}
}

type terminalChatResolver struct {
	base         *chatResolverFake
	afterResolve func()
}

func (resolver *terminalChatResolver) ResolveHostModel(
	ctx context.Context,
	host models.HostModelID,
) (HostModelResolution, app.ModelHostDisposition, error) {
	resolution, disposition, err := resolver.base.ResolveHostModel(ctx, host)
	if resolver.afterResolve != nil {
		resolver.afterResolve()
	}
	return resolution, disposition, err
}

func assertChatTerminalRejectionResponse(
	t *testing.T,
	response *httptest.ResponseRecorder,
	wantStatus int,
	wantBody string,
	wantAllow string,
) {
	t.Helper()
	if response.Code != wantStatus || response.Body.String() != wantBody {
		t.Fatalf(
			"response = status %d body %q, want status %d body %q",
			response.Code,
			response.Body.String(),
			wantStatus,
			wantBody,
		)
	}
	wantHeaders := http.Header{"Content-Type": []string{"application/json"}}
	if wantAllow != "" {
		wantHeaders["Allow"] = []string{wantAllow}
	}
	if !reflect.DeepEqual(response.Header(), wantHeaders) {
		t.Fatalf("headers = %#v, want %#v", response.Header(), wantHeaders)
	}
}

func containsObservation(counts []app.ExecutionObservationCount, want app.ExecutionObservationCount) bool {
	for _, count := range counts {
		if count == want {
			return true
		}
	}
	return false
}

func executorObservationPreimage128(t *testing.T) []app.ExecutionObservationCount {
	t.Helper()
	facts := []app.ExecutionFailureFact{
		app.ExecutionFailureRateLimited,
		app.ExecutionFailureDefinitiveAuthRejection,
		app.ExecutionFailureDefinitivePreExecutionUnavailable,
		app.ExecutionFailurePermissionDenied,
		app.ExecutionFailureInvalidRequest,
		app.ExecutionFailureUnsupportedModel,
		app.ExecutionFailureAmbiguousTransport,
		app.ExecutionFailureResponseStarted,
		app.ExecutionFailureCancellation,
	}
	stages := []app.ExecutionObservationStage{
		app.ExecutionObservationProviderError,
		app.ExecutionObservationTranslateEvent,
		app.ExecutionObservationContinuation,
		app.ExecutionObservationUndeclaredTool,
		app.ExecutionObservationToolConstruction,
		app.ExecutionObservationMissingFinish,
		app.ExecutionObservationConsumer,
		app.ExecutionObservationContext,
		app.ExecutionObservationPostFinishTool,
		app.ExecutionObservationContinuationDuplicatePublicID,
		app.ExecutionObservationContinuationResultUnresolved,
		app.ExecutionObservationContinuationResultDuplicate,
		app.ExecutionObservationContinuationUnconsumedResolved,
		app.ExecutionObservationContinuationNameMismatch,
		app.ExecutionObservationContinuationUnavailable,
		app.ExecutionObservationContextLengthExceeded,
	}
	counts := make([]app.ExecutionObservationCount, 0, 128)
	for _, fact := range facts {
		for _, stage := range stages {
			counts = append(counts, app.ExecutionObservationCount{
				Kind: app.ExecutionObservationInternalFailure, Fact: app.ExecutionObservationFact(fact),
				Stage: stage, Count: 1,
			})
			if len(counts) == 128 {
				return counts
			}
		}
	}
	t.Fatal("could not construct 128 executor observations")
	return nil
}

func TestChatDecodeRejection41ReasonMatrix(t *testing.T) {
	for _, reason := range gatewayDecodeReasons {
		expectedCode := GatewayDecodeLocalCode(reasonPublicCode(reason))
		normalized, ok := normalizeGatewayReason(expectedCode, reason)
		if !ok || normalized != reason {
			t.Fatalf("normalizeGatewayReason(%q, %q) = (%q, %v), want (%q, true)", expectedCode, reason, normalized, ok, reason)
		}
		if reasonPublicCode(normalized) != string(expectedCode) {
			t.Fatalf("normalization invariant broken: reasonPublicCode(%q) = %q, want %q", normalized, reasonPublicCode(normalized), expectedCode)
		}
		if !validReasonForLocalCode(expectedCode, reason) {
			t.Fatalf("validReasonForLocalCode(%q, %q) = false, want true", expectedCode, reason)
		}
	}

	defensiveInvalid, ok := normalizeGatewayReason(LocalCodeInvalidRequest, "unrecognized_invalid_reason")
	if !ok || defensiveInvalid != app.ExecutionObservationReasonUnclassified {
		t.Fatalf("defensive normalization = (%q, %v), want (unclassified, true)", defensiveInvalid, ok)
	}
	defensiveResp, ok := normalizeGatewayReason(LocalCodeUnsupportedResponseFormat, app.ExecutionObservationReasonMethodNotAllowed)
	if !ok || defensiveResp != app.ExecutionObservationReasonResponseFormatUnsupported {
		t.Fatalf("defensive resp format normalization = (%q, %v)", defensiveResp, ok)
	}
	defensiveTool, ok := normalizeGatewayReason(LocalCodeUnsupportedToolSchema, app.ExecutionObservationReasonMethodNotAllowed)
	if !ok || defensiveTool != app.ExecutionObservationReasonToolSchemaUnsupported {
		t.Fatalf("defensive tool schema normalization = (%q, %v)", defensiveTool, ok)
	}
	if _, ok := normalizeGatewayReason("unknown_code", app.ExecutionObservationReasonMethodNotAllowed); ok {
		t.Fatalf("unknown code unexpectedly normalized")
	}

	seenSlots := make(map[int]app.ExecutionObservationReason, len(gatewayDecodeReasons))
	for _, reason := range gatewayDecodeReasons {
		slot, ok := gatewayDecodeReasonSlot(reason)
		if !ok || slot < int(gatewayPreExecutionNonDecodeCount) || slot >= gatewayObservationSlotCount {
			t.Fatalf("gatewayDecodeReasonSlot(%q) = (%d, %v), want in [%d..%d)", reason, slot, ok, gatewayPreExecutionNonDecodeCount, gatewayObservationSlotCount)
		}
		if existing, dup := seenSlots[slot]; dup {
			t.Fatalf("duplicate slot %d for reasons %q and %q", slot, existing, reason)
		}
		seenSlots[slot] = reason
	}
	if len(seenSlots) != 41 {
		t.Fatalf("expected 41 unique slots, got %d", len(seenSlots))
	}

	fixture := newChatFixture(t)
	server := chatTestServer(
		t,
		&controlKeyProvider{key: []byte(controlTestKey)},
		&chatResolverFake{resolution: fixture.resolution, found: true},
		successfulChatExecution(t, "ok"),
		StatusReady,
	)

	for _, reason := range gatewayDecodeReasons {
		expectedCode := GatewayDecodeLocalCode(reasonPublicCode(reason))
		param := ""
		if expectedCode == LocalCodeUnsupportedParameter {
			param = "stop"
		}
		recorder := httptest.NewRecorder()
		server.rejectChatDecode(recorder, chatDecodeResult{localCode: expectedCode, reason: reason, param: param})

		wantStatus := http.StatusBadRequest
		if expectedCode == LocalCodeRequestTooLarge {
			wantStatus = http.StatusRequestEntityTooLarge
		}
		if recorder.Code != wantStatus {
			t.Fatalf("rejectChatDecode(%s) status = %d, want %d", reason, recorder.Code, wantStatus)
		}
		if ct := recorder.Header().Get("Content-Type"); ct != "application/json" {
			t.Fatalf("rejectChatDecode(%s) Content-Type = %q, want application/json", reason, ct)
		}
		wantBody := testOpenAIErrorBody(string(expectedCode))
		if param != "" {
			wantBody = testOpenAIErrorParamBody(string(expectedCode), param)
		}
		if reason == app.ExecutionObservationReasonImageRoleUnsupported {
			wantBody = testImageRoleErrorBody
		}
		if recorder.Body.String() != wantBody {
			t.Fatalf("rejectChatDecode(%s) body = %q, want %q", reason, recorder.Body.String(), wantBody)
		}
	}
}

func TestChatDecodeRejectionIngressSuite(t *testing.T) {
	fixture := newChatFixture(t)

	tests := []struct {
		name       string
		method     string
		target     string
		headers    map[string]string
		body       string
		bodyReader io.Reader
		nilBody    bool
		wantStatus int
		wantCode   string
		wantParam  string
		wantReason app.ExecutionObservationReason
		wantAllow  string
	}{
		{
			name: "method_not_allowed", method: http.MethodGet,
			wantStatus: http.StatusMethodNotAllowed, wantCode: codeInvalidRequest,
			wantReason: app.ExecutionObservationReasonMethodNotAllowed, wantAllow: http.MethodPost,
		},
		{
			name: "query_forbidden", target: chatCompletionsPath + "?unexpected=1", body: validChatRequest(false),
			wantStatus: http.StatusBadRequest, wantCode: codeInvalidRequest,
			wantReason: app.ExecutionObservationReasonQueryForbidden,
		},
		{
			name: "body_missing", nilBody: true,
			wantStatus: http.StatusBadRequest, wantCode: codeInvalidRequest,
			wantReason: app.ExecutionObservationReasonBodyMissing,
		},
		{
			name: "content_length_zero", headers: map[string]string{"Content-Length": "0"}, body: "",
			wantStatus: http.StatusBadRequest, wantCode: codeInvalidRequest,
			wantReason: app.ExecutionObservationReasonContentLengthZero,
		},
		{
			name: "content_length_exceeded", headers: map[string]string{"Content-Length": "52428801"}, body: "x",
			wantStatus: http.StatusRequestEntityTooLarge, wantCode: codeRequestTooLarge,
			wantReason: app.ExecutionObservationReasonContentLengthExceeded,
		},
		{
			name: "body_read_invalid", headers: map[string]string{"Content-Length": "100"},
			bodyReader: iotest.ErrReader(errors.New("simulated read failure")),
			wantStatus: http.StatusBadRequest, wantCode: codeInvalidRequest,
			wantReason: app.ExecutionObservationReasonBodyReadInvalid,
		},
		{
			name: "json_unicode_invalid", body: string([]byte{0xff}),
			wantStatus: http.StatusBadRequest, wantCode: codeInvalidRequest,
			wantReason: app.ExecutionObservationReasonJSONUnicodeInvalid,
		},
		{
			name: "json_syntax_or_duplicate", body: `{"model":"chat-host-model","model":"chat-host-model"}`,
			wantStatus: http.StatusBadRequest, wantCode: codeInvalidRequest,
			wantReason: app.ExecutionObservationReasonJSONSyntaxOrDuplicate,
		},
		{
			name: "json_root_not_object", body: `[]`,
			wantStatus: http.StatusBadRequest, wantCode: codeInvalidRequest,
			wantReason: app.ExecutionObservationReasonJSONRootNotObject,
		},
		{
			name: "top_level_missing_required", body: `{"messages":[{"role":"user","content":"hi"}]}`,
			wantStatus: http.StatusBadRequest, wantCode: codeInvalidRequest,
			wantReason: app.ExecutionObservationReasonTopLevelMissingRequired,
		},
		{
			name: "model_field_not_string", body: `{"model":123,"messages":[{"role":"user","content":"hi"}]}`,
			wantStatus: http.StatusBadRequest, wantCode: codeInvalidRequest,
			wantReason: app.ExecutionObservationReasonModelFieldNotString,
		},
		{
			name: "model_id_syntax_invalid", body: `{"model":"   ","messages":[{"role":"user","content":"hi"}]}`,
			wantStatus: http.StatusBadRequest, wantCode: codeInvalidRequest,
			wantReason: app.ExecutionObservationReasonModelIDSyntaxInvalid,
		},
		{
			name: "tools_not_array", body: `{"model":"chat-host-model","messages":[{"role":"user","content":"hi"}],"tools":1}`,
			wantStatus: http.StatusBadRequest, wantCode: codeInvalidRequest,
			wantReason: app.ExecutionObservationReasonToolsNotArray,
		},
		{
			name: "tool_declaration_shape_invalid", body: `{"model":"chat-host-model","messages":[{"role":"user","content":"hi"}],"tools":[1]}`,
			wantStatus: http.StatusBadRequest, wantCode: codeInvalidRequest,
			wantReason: app.ExecutionObservationReasonToolDeclarationShapeInvalid,
		},
		{
			name: "tool_function_shape_invalid", body: `{"model":"chat-host-model","messages":[{"role":"user","content":"hi"}],"tools":[{"type":"function","function":1}]}`,
			wantStatus: http.StatusBadRequest, wantCode: codeInvalidRequest,
			wantReason: app.ExecutionObservationReasonToolFunctionShapeInvalid,
		},
		{
			name: "tool_name_missing_or_not_string", body: `{"model":"chat-host-model","messages":[{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":1,"parameters":{"type":"object","properties":{}}}}]}`,
			wantStatus: http.StatusBadRequest, wantCode: codeInvalidRequest,
			wantReason: app.ExecutionObservationReasonToolNameMissingOrNotString,
		},
		{
			name: "tool_description_invalid", body: `{"model":"chat-host-model","messages":[{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":"f","description":true,"parameters":{"type":"object","properties":{}}}}]}`,
			wantStatus: http.StatusBadRequest, wantCode: codeInvalidRequest,
			wantReason: app.ExecutionObservationReasonToolDescriptionInvalid,
		},
		{
			name: "tool_parameters_invalid", body: `{"model":"chat-host-model","messages":[{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":"f","parameters":1}}]}`,
			wantStatus: http.StatusBadRequest, wantCode: codeInvalidRequest,
			wantReason: app.ExecutionObservationReasonToolParametersInvalid,
		},
		{
			name: "tool_name_syntax_invalid", body: `{"model":"chat-host-model","messages":[{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":"!bad","parameters":{"type":"object","properties":{}}}}]}`,
			wantStatus: http.StatusBadRequest, wantCode: codeInvalidRequest,
			wantReason: app.ExecutionObservationReasonToolNameSyntaxInvalid,
		},
		{
			name: "tool_name_duplicate", body: `{"model":"chat-host-model","messages":[{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":"f","parameters":{"type":"object","properties":{}}}},{"type":"function","function":{"name":"f","parameters":{"type":"object","properties":{}}}}]}`,
			wantStatus: http.StatusBadRequest, wantCode: codeInvalidRequest,
			wantReason: app.ExecutionObservationReasonToolNameDuplicate,
		},
		{
			name: "tool_schema_invalid", body: `{"model":"chat-host-model","messages":[{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":"f","parameters":{"type":"object","properties":{"x":"invalid"}}}}]}`,
			wantStatus: http.StatusBadRequest, wantCode: codeInvalidRequest,
			wantReason: app.ExecutionObservationReasonToolSchemaInvalid,
		},
		{
			name: "unsupported_parameter_tool_choice", body: `{"model":"chat-host-model","messages":[{"role":"user","content":"hi"}],"tool_choice":"required"}`,
			wantStatus: http.StatusBadRequest, wantCode: codeUnsupportedParameter,
			wantParam: "tool_choice", wantReason: app.ExecutionObservationReasonUnsupportedParameter,
		},
		{
			name: "unsupported_parameter_stop", body: `{"model":"chat-host-model","messages":[{"role":"user","content":"hi"}],"stop":["x"]}`,
			wantStatus: http.StatusBadRequest, wantCode: codeUnsupportedParameter,
			wantParam: "stop", wantReason: app.ExecutionObservationReasonUnsupportedParameter,
		},
		{
			name: "unsupported_parameter_functions", body: `{"model":"chat-host-model","messages":[{"role":"user","content":"hi"}],"functions":[]}`,
			wantStatus: http.StatusBadRequest, wantCode: codeUnsupportedParameter,
			wantParam: "functions", wantReason: app.ExecutionObservationReasonUnsupportedParameter,
		},
		{
			name: "unsupported_parameter_function_call", body: `{"model":"chat-host-model","messages":[{"role":"user","content":"hi"}],"function_call":{"name":"f"}}`,
			wantStatus: http.StatusBadRequest, wantCode: codeUnsupportedParameter,
			wantParam: "function_call", wantReason: app.ExecutionObservationReasonUnsupportedParameter,
		},
		{
			name: "invalid_image", body: `{"model":"chat-host-model","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:x"}}]}]}`,
			wantStatus: http.StatusBadRequest, wantCode: codeInvalidImage,
			wantReason: app.ExecutionObservationReasonInvalidImage,
		},
		{
			name: "messages_not_nonempty_array", body: `{"model":"chat-host-model","messages":[]}`,
			wantStatus: http.StatusBadRequest, wantCode: codeInvalidRequest,
			wantReason: app.ExecutionObservationReasonMessagesNotNonemptyArray,
		},
		{
			name: "message_envelope_invalid_not_object", body: `{"model":"chat-host-model","messages":[1]}`,
			wantStatus: http.StatusBadRequest, wantCode: codeInvalidRequest,
			wantReason: app.ExecutionObservationReasonMessageEnvelopeInvalid,
		},
		{
			name: "message_envelope_invalid_missing_role", body: `{"model":"chat-host-model","messages":[{"content":"hi"}]}`,
			wantStatus: http.StatusBadRequest, wantCode: codeInvalidRequest,
			wantReason: app.ExecutionObservationReasonMessageEnvelopeInvalid,
		},
		{
			name: "message_envelope_invalid_non_string_role", body: `{"model":"chat-host-model","messages":[{"role":123,"content":"hi"}]}`,
			wantStatus: http.StatusBadRequest, wantCode: codeInvalidRequest,
			wantReason: app.ExecutionObservationReasonMessageEnvelopeInvalid,
		},
		{
			name: "system_message_not_prefix", body: `{"model":"chat-host-model","messages":[{"role":"user","content":"hi"},{"role":"system","content":"sys"}]}`,
			wantStatus: http.StatusBadRequest, wantCode: codeInvalidRequest,
			wantReason: app.ExecutionObservationReasonSystemMessageNotPrefix,
		},
		{
			name: "message_role_unknown", body: `{"model":"chat-host-model","messages":[{"role":"unknown","content":"hi"}]}`,
			wantStatus: http.StatusBadRequest, wantCode: codeInvalidRequest,
			wantReason: app.ExecutionObservationReasonMessageRoleUnknown,
		},
		{
			name: "text_message_invalid", body: `{"model":"chat-host-model","messages":[{"role":"user","content":1}]}`,
			wantStatus: http.StatusBadRequest, wantCode: codeInvalidRequest,
			wantReason: app.ExecutionObservationReasonTextMessageInvalid,
		},
		{
			name: "assistant_message_shape_invalid", body: `{"model":"chat-host-model","messages":[{"role":"assistant","content":1}]}`,
			wantStatus: http.StatusBadRequest, wantCode: codeInvalidRequest,
			wantReason: app.ExecutionObservationReasonAssistantMessageShapeInvalid,
		},
		{
			name: "assistant_tool_call_invalid", body: `{"model":"chat-host-model","messages":[{"role":"assistant","tool_calls":[{"id":"c1","type":"function","function":{"name":"f","arguments":"{}"}},{"id":"c1","type":"function","function":{"name":"g","arguments":"{}"}}]}]}`,
			wantStatus: http.StatusBadRequest, wantCode: codeInvalidRequest,
			wantReason: app.ExecutionObservationReasonAssistantToolCallInvalid,
		},
		{
			name: "tool_result_invalid", body: `{"model":"chat-host-model","messages":[{"role":"tool","tool_call_id":"c1","content":"res"}]}`,
			wantStatus: http.StatusBadRequest, wantCode: codeInvalidRequest,
			wantReason: app.ExecutionObservationReasonToolResultInvalid,
		},
		{
			name: "generation_parameters_invalid", body: `{"model":"chat-host-model","messages":[{"role":"user","content":"hi"}],"temperature":5.0}`,
			wantStatus: http.StatusBadRequest, wantCode: codeInvalidRequest,
			wantReason: app.ExecutionObservationReasonGenerationParametersInvalid,
		},
		{
			name: "stream_not_boolean", body: `{"model":"chat-host-model","messages":[{"role":"user","content":"hi"}],"stream":"true"}`,
			wantStatus: http.StatusBadRequest, wantCode: codeInvalidRequest,
			wantReason: app.ExecutionObservationReasonStreamNotBoolean,
		},
		{
			name: "stream_options_invalid", body: `{"model":"chat-host-model","messages":[{"role":"user","content":"hi"}],"stream":true,"stream_options":{"include_usage":"yes"}}`,
			wantStatus: http.StatusBadRequest, wantCode: codeInvalidRequest,
			wantReason: app.ExecutionObservationReasonStreamOptionsInvalid,
		},
		{
			name: "response_format_unsupported", body: `{"model":"chat-host-model","messages":[{"role":"user","content":"hi"}],"response_format":{"type":"json_object"}}`,
			wantStatus: http.StatusBadRequest, wantCode: codeUnsupportedResponseFormat,
			wantReason: app.ExecutionObservationReasonResponseFormatUnsupported,
		},
		{
			name: "tool_schema_unsupported", body: `{"model":"chat-host-model","messages":[{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object","properties":{"x":{"$ref":"#/$defs/missing"}}}}}]}`,
			wantStatus: http.StatusBadRequest, wantCode: codeUnsupportedToolSchema,
			wantReason: app.ExecutionObservationReasonToolSchemaUnsupported,
		},
	}

	for _, tc := range tests {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			s := chatTestServer(
				t,
				&controlKeyProvider{key: []byte(controlTestKey)},
				&chatResolverFake{resolution: fixture.resolution, found: true},
				successfulChatExecution(t, "ok"),
				StatusReady,
			)

			method := tc.method
			if method == "" {
				method = http.MethodPost
			}
			target := tc.target
			if target == "" {
				target = chatCompletionsPath
			}

			var req *http.Request
			if tc.nilBody {
				req = gatewayHTTPRequest(method, "http://"+Address+target, nil)
				req.Body = nil
			} else if tc.bodyReader != nil {
				req = gatewayHTTPRequest(method, "http://"+Address+target, tc.bodyReader)
			} else {
				req = gatewayHTTPRequest(method, "http://"+Address+target, strings.NewReader(tc.body))
			}
			req.Header.Set("Authorization", "Bearer "+controlTestKey)
			for k, v := range tc.headers {
				req.Header.Set(k, v)
				if strings.EqualFold(k, "Content-Length") {
					if cl, err := strconv.ParseInt(v, 10, 64); err == nil {
						req.ContentLength = cl
					}
				}
			}

			rec := httptest.NewRecorder()
			if tc.nilBody {
				s.protectOpenAI(http.HandlerFunc(s.handleChatCompletions)).ServeHTTP(rec, req)
			} else {
				s.httpServer.Handler.ServeHTTP(rec, req)
			}

			assertChatTerminalRejectionResponse(
				t,
				rec,
				tc.wantStatus,
				func() string {
					switch tc.name {
					case "tool_parameters_invalid":
						return testOpenAIErrorBody(tc.wantCode)
					case "tool_schema_invalid":
						return schemaRejectionBody(tc.wantCode, 0, "f", "schema_invalid_structure")
					case "tool_schema_unsupported":
						return schemaRejectionBody(tc.wantCode, 0, "lookup", "schema_ref_unresolved")
					}
					if tc.wantParam != "" {
						return testOpenAIErrorParamBody(tc.wantCode, tc.wantParam)
					}
					return testOpenAIErrorBody(tc.wantCode)
				}(),
				tc.wantAllow,
			)

			counts := s.gatewayObservations.snapshot()
			if len(counts) != 1 || counts[0].Stage != app.ExecutionObservationRequestDecode || counts[0].Reason != tc.wantReason || counts[0].Count != 1 {
				t.Fatalf("snapshot counts = %+v, want Stage=%s Reason=%s Count=1", counts, app.ExecutionObservationRequestDecode, tc.wantReason)
			}
		})
	}

	t.Run("tool_declaration_invalid", func(t *testing.T) {
		invalidToolsRaw := []any{
			map[string]any{
				"type": "function",
				"function": map[string]any{
					"name":        "valid_name",
					"description": string([]byte{0xff}),
					"parameters":  map[string]any{"type": "object", "properties": map[string]any{}},
				},
			},
		}
		tools, _, localCode, reason, _ := parseChatToolsDetailed(
			invalidToolsRaw,
			&gatewayClassificationTally{},
		)
		if tools != nil || localCode != LocalCodeInvalidRequest || reason != app.ExecutionObservationReasonToolDeclarationInvalid {
			t.Fatalf("parseChatToolsDetailed returned (%v, %s, %s), want (nil, %s, %s)", tools, localCode, reason, LocalCodeInvalidRequest, app.ExecutionObservationReasonToolDeclarationInvalid)
		}

		s := chatTestServer(
			t,
			&controlKeyProvider{key: []byte(controlTestKey)},
			&chatResolverFake{resolution: fixture.resolution, found: true},
			successfulChatExecution(t, "ok"),
			StatusReady,
		)
		rec := httptest.NewRecorder()
		s.rejectChatDecode(rec, chatDecodeFailure(localCode, reason))

		assertChatTerminalRejectionResponse(
			t,
			rec,
			http.StatusBadRequest,
			testOpenAIErrorBody(codeInvalidRequest),
			"",
		)

		counts := s.gatewayObservations.snapshot()
		if len(counts) != 1 || counts[0].Stage != app.ExecutionObservationRequestDecode || counts[0].Reason != app.ExecutionObservationReasonToolDeclarationInvalid || counts[0].Count != 1 {
			t.Fatalf("snapshot counts = %+v, want Stage=%s Reason=%s Count=1", counts, app.ExecutionObservationRequestDecode, app.ExecutionObservationReasonToolDeclarationInvalid)
		}
	})
}

type repeatingByteReader struct {
	val byte
}

func (r *repeatingByteReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = r.val
	}
	return len(p), nil
}

func TestDecodeChatRequestBodyZeroingOnAllPaths(t *testing.T) {
	t.Run("valid_path", func(t *testing.T) {
		payload := []byte(validChatRequest(false))
		body, readErr := io.ReadAll(io.LimitReader(bytes.NewReader(payload), maxChatRequestBytes+1))
		if len(body) == 0 {
			t.Fatal("expected non-empty body")
		}
		outcome := decodeChatRequestBody(body, readErr)
		if outcome.localCode != "" {
			t.Fatalf("expected valid decode, got localCode = %s", outcome.localCode)
		}
		for i, b := range body {
			if b != 0 {
				t.Fatalf("valid path: byte at index %d not zeroed: %02x", i, b)
			}
		}
	})

	t.Run("partial_read_error_path", func(t *testing.T) {
		payload := []byte(`{"model":"chat-host-model","messages":[{"role":"user","content":"secret"}`)
		reader := io.MultiReader(bytes.NewReader(payload), iotest.ErrReader(errors.New("simulated network connection reset")))
		body, readErr := io.ReadAll(io.LimitReader(reader, maxChatRequestBytes+1))
		if len(body) == 0 || readErr == nil {
			t.Fatalf("expected non-empty partial body and read error, got len=%d err=%v", len(body), readErr)
		}
		outcome := decodeChatRequestBody(body, readErr)
		if outcome.localCode != LocalCodeInvalidRequest || outcome.reason != app.ExecutionObservationReasonBodyReadInvalid {
			t.Fatalf("expected body_read_invalid, got localCode=%s reason=%s", outcome.localCode, outcome.reason)
		}
		for i, b := range body {
			if b != 0 {
				t.Fatalf("partial read error path: byte at index %d not zeroed: %02x", i, b)
			}
		}
	})

	t.Run("overflow_path", func(t *testing.T) {
		reader := io.LimitReader(&repeatingByteReader{val: 0x55}, maxChatRequestBytes+1)
		body, readErr := io.ReadAll(io.LimitReader(reader, maxChatRequestBytes+1))
		if int64(len(body)) <= maxChatRequestBytes {
			t.Fatalf("expected body > maxChatRequestBytes, got %d", len(body))
		}
		outcome := decodeChatRequestBody(body, readErr)
		if outcome.localCode != LocalCodeRequestTooLarge || outcome.reason != app.ExecutionObservationReasonBodySizeExceeded {
			t.Fatalf("expected body_size_exceeded, got localCode=%s reason=%s", outcome.localCode, outcome.reason)
		}
		for i, b := range body {
			if b != 0 {
				t.Fatalf("overflow path: byte at index %d not zeroed: %02x", i, b)
			}
		}
	})
}

func (tally gatewayClassificationTally) ignoredCount(label app.ExecutionObservationReason) uint64 {
	slot, ok := gatewayIgnoredLabelSlot(label)
	if !ok {
		return 0
	}
	return tally.ignored[slot]
}

func (tally gatewayClassificationTally) mappedCount(label app.ExecutionObservationReason) uint64 {
	slot, ok := gatewayMappedLabelSlot(label)
	if !ok {
		return 0
	}
	return tally.mapped[slot]
}

func reasonPublicCode(reason app.ExecutionObservationReason) string {
	switch reason {
	case app.ExecutionObservationReasonResponseFormatUnsupported:
		return string(LocalCodeUnsupportedResponseFormat)
	case app.ExecutionObservationReasonToolSchemaUnsupported:
		return string(LocalCodeUnsupportedToolSchema)
	case app.ExecutionObservationReasonUnsupportedContent:
		return string(LocalCodeUnsupportedContent)
	case app.ExecutionObservationReasonUnsupportedParameter:
		return string(LocalCodeUnsupportedParameter)
	case app.ExecutionObservationReasonInvalidImage:
		return string(LocalCodeInvalidImage)
	case app.ExecutionObservationReasonContentLengthExceeded, app.ExecutionObservationReasonBodySizeExceeded:
		return string(LocalCodeRequestTooLarge)
	default:
		return string(LocalCodeInvalidRequest)
	}
}
