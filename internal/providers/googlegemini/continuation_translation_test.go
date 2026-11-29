package googlegemini

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"sync"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	"github.com/abenzerps/w8ro/internal/core/models"
)

func continuationFamilyRequest(t *testing.T, account accounts.Account, family string, tools []app.ToolDeclaration) app.ExecutionRequest {
	t.Helper()
	modelID := family + "-continuation-test"
	host, _ := models.ParseHostModelID("continuation-test")
	providerModel, _ := models.ParseProviderModelID(modelID)
	upstream, _ := models.ParseUpstreamExecutionModelID(modelID)
	familyID, _ := models.ParseFamilyID(family)
	variant, err := models.NewServingVariant(models.ServingVariantInput{HostModelID: host, ProviderModelID: providerModel, UpstreamExecutionModelID: upstream, FamilyID: familyID, DisplayName: models.AbsentDisplayName(), Capabilities: []models.Capability{models.CapabilityText}, ContextTokenLimit: models.AbsentTokenLimit(), OutputTokenLimit: models.AbsentTokenLimit(), Freshness: models.FreshnessFresh})
	if err != nil {
		t.Fatal(err)
	}
	identity, err := app.NewExecutionModelIdentity(account.ProviderID, variant)
	if err != nil {
		t.Fatal(err)
	}
	userText, _ := app.NewTextExecutionContent("continue")
	user, _ := app.NewExecutionMessage(app.ExecutionRoleUser, []app.ExecutionContent{userText})
	generation, _ := app.NewGenerationParameters(app.GenerationParametersInput{})
	request, err := app.NewExecutionRequest(app.ExecutionRequestInput{Model: identity, Messages: []app.ExecutionMessage{user}, Tools: tools, Generation: generation, Stream: true})
	if err != nil {
		t.Fatal(err)
	}
	return request
}

func TestContinuationDecisionObservations(t *testing.T) {
	cases := []struct {
		name           string
		storeSignature []byte
		storeUpstream  []byte
		wantFallback   uint64
		wantSynthetic  uint64
		wantUnsigned   uint64
	}{
		{
			name: "record missing", wantFallback: 1, wantSynthetic: 1,
		},
		{
			name: "record without signature", storeUpstream: []byte(`"upstream"`),
			wantFallback: 1,
		},
		{
			name: "record without upstream id", storeSignature: []byte(`"signature"`),
			wantSynthetic: 1,
		},
		{
			name: "record complete", storeSignature: []byte(`"signature"`), storeUpstream: []byte(`"upstream"`),
		},
	}
	for _, family := range []string{"gemini", "claude", "gpt-oss"} {
		for _, test := range cases {
			t.Run(family+"/"+test.name, func(t *testing.T) {
				account := executionTestAccount(t, personalKind, personalScope)
				base := continuationFamilyRequest(t, account, family, nil)
				store, _ := newSignatureStore(func() time.Time { return executionTestNow }, &incrementingEntropy{})
				publicID := "call_public"
				if test.storeSignature != nil || test.storeUpstream != nil {
					binding := continuationBinding{
						accountID: account.ID,
						upstream:  base.Model().Variant().UpstreamExecutionModelID(),
					}
					ids, err := store.putBatch([]continuationPut{{
						binding: binding, name: "lookup", arguments: []byte(`{"x":1}`),
						signature: test.storeSignature, upstreamCallID: test.storeUpstream,
					}})
					if err != nil {
						t.Fatal(err)
					}
					publicID = ids[0]
				}
				name, _ := app.ParseToolName("lookup")
				arguments, _ := app.NewToolArguments([]byte(`{"x":1}`))
				call, _ := app.NewToolCall(publicID, name, arguments)
				messages := []app.ExecutionMessage{
					base.Messages()[0],
					assistantToolCallMessage(t, []app.ToolCall{call}),
					toolResultMessage(t, []app.ToolCall{call}, []string{"result"}),
				}
				request := continuationRequest(t, base, messages, nil)
				observations := &executionObservationStore{}
				wire, _, err := translateExecutionRequestWithObservations(request, account, store, observations)
				clear(wire)
				if err != nil {
					t.Fatal(err)
				}
				snapshot := observations.snapshot()
				if err := snapshot.Validate(); err != nil {
					t.Fatalf("observation snapshot invalid: %v", err)
				}
				counts := make(map[app.ExecutionObservationFact]uint64)
				for _, count := range snapshot.Counts {
					if count.Kind != app.ExecutionObservationContinuationDecision ||
						count.Stage != app.ExecutionObservationTolerated {
						t.Fatalf("unexpected continuation observation: %+v", count)
					}
					counts[count.Fact] = count.Count
				}
				wantFallback, wantUnsigned := test.wantFallback, test.wantUnsigned
				if family == "claude" {
					wantFallback, wantUnsigned = 0, test.wantFallback
				} else if family == "gpt-oss" {
					wantFallback, wantUnsigned = 0, 0
				}
				if counts[app.ExecutionObservationFallbackSignature] != wantFallback ||
					counts[app.ExecutionObservationSyntheticUpstreamID] != test.wantSynthetic ||
					counts[app.ExecutionObservationUnsignedContinuation] != wantUnsigned {
					t.Fatalf(
						"continuation counters = %v, want fallback=%d synthetic=%d unsigned=%d",
						counts, wantFallback, test.wantSynthetic, wantUnsigned,
					)
				}
			})
		}
	}
}

func TestContinuationSignatureDecisionMatrix(t *testing.T) {
	for _, family := range []string{"gemini", "claude", "gpt-oss", "future-family"} {
		for _, current := range []bool{false, true} {
			for _, situation := range []string{"match", "missing", "expired", "evicted", "other-account", "generation", "arguments", "split", "unsigned", "variant", "family-change", "session-conflict"} {
				turn := "previous"
				if current {
					turn = "current"
				}
				t.Run(family+"/"+turn+"/"+situation, func(t *testing.T) {
					account := executionTestAccount(t, personalKind, personalScope)
					base := continuationFamilyRequest(t, account, family, nil) // Historical tools need not remain declared.
					clock := &continuationTestClock{now: executionTestNow}
					store, _ := newSignatureStore(clock.read, &incrementingEntropy{})
					binding := continuationBinding{
						accountID: account.ID,
						upstream:  base.Model().Variant().UpstreamExecutionModelID(),
						identity:  fixedPersonalContinuationIdentity(),
					}
					if situation == "family-change" {
						originFamily := "gemini"
						if family == "gemini" {
							originFamily = "claude"
						}
						origin := continuationFamilyRequest(t, account, originFamily, nil)
						binding.upstream = origin.Model().Variant().UpstreamExecutionModelID()
					}
					secondBinding := binding
					if situation == "session-conflict" {
						secondBinding.identity.sessionID = "987654321098765432"
					}

					signature := []byte(`"SENTINEL_SIGNATURE"`)
					if situation == "unsigned" {
						signature = nil
					}
					ids, err := store.putBatch([]continuationPut{
						{binding: binding, name: "historical_tool", arguments: []byte(`{"x":1}`), signature: signature, upstreamCallID: []byte(`"upstream_first"`)},
						{binding: secondBinding, name: "second_tool", arguments: []byte(`{}`), signature: []byte(`"SENTINEL_SECOND"`), upstreamCallID: []byte(`"upstream_second"`)},
					})
					if err != nil {
						t.Fatal(err)
					}
					if situation == "missing" {
						store, _ = newSignatureStore(clock.read, &incrementingEntropy{})
					}
					if situation == "expired" {
						clock.advance(24 * time.Hour)
					}
					if situation == "evicted" {
						for range maxContinuationRecords {
							if _, err := store.putBatch([]continuationPut{{binding: binding, name: "other", arguments: []byte(`{}`)}}); err != nil {
								t.Fatal(err)
							}
						}
					}
					selected := account
					if situation == "other-account" {
						selected = testAccount(t, mustKind(t, personalKind), mustSubject(t, "other-continuation-account"), personalScope)
					}
					if situation == "generation" {
						selected.CredentialGeneration++
					}
					args := []byte(`{"x":1}`)
					if situation == "arguments" || situation == "split" {
						args = []byte(`{"x":2}`)
					}
					firstArgs, _ := app.NewToolArguments(args)
					secondArgs, _ := app.NewToolArguments([]byte(`{}`))
					firstName, _ := app.ParseToolName("historical_tool")
					secondName, _ := app.ParseToolName("second_tool")
					first, _ := app.NewToolCall(ids[0], firstName, firstArgs)
					secondID := ids[1]
					if situation == "split" {
						secondID = "call_client_split"
					}
					second, _ := app.NewToolCall(secondID, secondName, secondArgs)
					// Text before the first call must not consume the signature position.
					text, _ := app.NewTextExecutionContent("assistant text")
					firstContent, _ := app.NewToolCallExecutionContent(first)
					secondContent, _ := app.NewToolCallExecutionContent(second)
					assistant, _ := app.NewExecutionMessage(app.ExecutionRoleAssistant, []app.ExecutionContent{text, firstContent, secondContent})
					messages := []app.ExecutionMessage{base.Messages()[0], assistant,
						toolResultMessage(t, []app.ToolCall{second}, []string{"second result"}),
						toolResultMessage(t, []app.ToolCall{first}, []string{"first result"}),
					}
					if !current {
						messages = append(messages, base.Messages()[0])
					}
					if situation == "variant" {
						original := base.Model().Variant()
						changedID, _ := models.ParseProviderModelID("changed-model")
						changedUpstream, _ := models.ParseUpstreamExecutionModelID("changed-upstream")
						changedVariant, err := models.NewServingVariant(models.ServingVariantInput{HostModelID: original.HostModelID(), ProviderModelID: changedID, UpstreamExecutionModelID: changedUpstream, FamilyID: original.FamilyID(), DisplayName: models.AbsentDisplayName(), Capabilities: []models.Capability{models.CapabilityText}, ContextTokenLimit: models.AbsentTokenLimit(), OutputTokenLimit: models.AbsentTokenLimit(), Freshness: models.FreshnessFresh})
						if err != nil {
							t.Fatal(err)
						}
						identity, _ := app.NewExecutionModelIdentity(account.ProviderID, changedVariant)
						base, err = app.NewExecutionRequest(app.ExecutionRequestInput{Model: identity, Messages: base.Messages(), Generation: base.Generation(), Stream: true})
						if err != nil {
							t.Fatal(err)
						}
					}
					request := continuationRequest(t, base, messages, nil)
					wire, _, err := translateExecutionRequest(request, selected, store)
					defer clear(wire)
					if err != nil {
						t.Fatal(err)
					}
					var got googleExecutionRequest
					if json.Unmarshal(wire, &got) != nil {
						t.Fatal("invalid translated JSON")
					}
					defer clearGoogleRequestSignatures(&got)
					if len(got.Contents) != 3+btoi(!current) {
						t.Fatalf("tool results not grouped: %d", len(got.Contents))
					}
					calls := got.Contents[1].Parts
					real := situation == "match" || situation == "generation" || situation == "session-conflict"
					want := []byte(nil)
					if real {
						want = []byte(`"SENTINEL_SIGNATURE"`)
					} else if current && family == "gemini" {
						want = []byte(`"skip_thought_signature_validator"`)
					}
					if !bytes.Equal(calls[1].ThoughtSignature, want) || len(calls[2].ThoughtSignature) != 0 {
						t.Fatalf("signature placement/selection mismatch: real=%t", real)
					}
					if bytes.Contains(wire, []byte("SENTINEL_SECOND")) {
						t.Fatal("second call received a signature")
					}
					results := got.Contents[2].Parts
					if got.Contents[2].Role != "user" || len(results) != 2 || results[0].FunctionResponse.Name != "historical_tool" || results[1].FunctionResponse.Name != "second_tool" || results[0].FunctionResponse.Response.Output != "first result" {
						t.Fatal("results not in call order")
					}
					for i := range 2 {
						callID := calls[i+1].FunctionCall.ID
						if !bytes.Equal(callID, results[i].FunctionResponse.ID) {
							t.Fatal("call/result ID differs")
						}
						lost := situation == "missing" || situation == "expired" || situation == "evicted" || situation == "other-account" || situation == "variant" || situation == "family-change" || situation == "split" && i == 1
						if lost {
							var id string
							sum := sha256.Sum256([]byte([]string{first.ID(), second.ID()}[i]))
							if json.Unmarshal(callID, &id) != nil || id != hex.EncodeToString(sum[:]) || !regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`).MatchString(id) {
								t.Fatal("invalid synthetic ID")
							}
						} else if !bytes.Equal(callID, []byte(`"`+[]string{"upstream_first", "upstream_second"}[i]+`"`)) {
							t.Fatal("captured upstream ID changed")
						}
					}
					// A retry has no completion side effect and produces the same wire bytes.
					again, _, err := translateExecutionRequest(request, selected, store)
					defer clear(again)
					if err != nil || !bytes.Equal(wire, again) {
						t.Fatalf("replay changed translation: %v", err)
					}
				})
			}
		}
	}
}

func btoi(value bool) int {
	if value {
		return 1
	}
	return 0
}

func TestContinuationSyntheticIDsAreDeterministic(t *testing.T) {
	account := executionTestAccount(t, personalKind, personalScope)
	base := continuationFamilyRequest(t, account, "gemini", nil)
	store, _ := newSignatureStore(func() time.Time { return executionTestNow }, &incrementingEntropy{})
	name, _ := app.ParseToolName("historical_tool")
	args, _ := app.NewToolArguments([]byte(`{}`))
	seen := map[string]bool{}
	for _, publicID := range []string{"client/id:external", "call_legacy", "call-client-2", "call-client-3"} {
		call, err := app.NewToolCall(publicID, name, args)
		if err != nil {
			t.Fatal(err)
		}
		request := continuationRequest(t, base, []app.ExecutionMessage{base.Messages()[0], assistantToolCallMessage(t, []app.ToolCall{call}), toolResultMessage(t, []app.ToolCall{call}, []string{"ok"})}, nil)
		wire, _, err := translateExecutionRequest(request, account, store)
		if err != nil {
			t.Fatal(err)
		}
		var got googleExecutionRequest
		_ = json.Unmarshal(wire, &got)
		id := string(got.Contents[1].Parts[0].FunctionCall.ID)
		if seen[id] {
			t.Fatal("distinct public IDs collapsed")
		}
		seen[id] = true
		clear(wire)
		clearGoogleRequestSignatures(&got)
	}
}

func TestSignatureStoreSnapshotTTLAndWipe(t *testing.T) {
	clock := &continuationTestClock{now: executionTestNow}
	store, _ := newSignatureStore(clock.read, &incrementingEntropy{})
	binding := continuationTestBinding(t)
	signature := []byte(`"SENTINEL_SIGNATURE"`)
	args := []byte(`{"secret":"SENTINEL_ARGUMENT"}`)
	ids, err := store.putBatch([]continuationPut{{binding: binding, name: "tool", arguments: args, signature: signature, upstreamCallID: []byte(`"upstream"`)}})
	if err != nil {
		t.Fatal(err)
	}
	clear(signature)
	clear(args)
	snapshot, found := store.lookup(ids[0])
	if !found || !bytes.Equal(snapshot.signature, []byte(`"SENTINEL_SIGNATURE"`)) {
		t.Fatal("store aliased caller bytes")
	}
	retainedSignature := snapshot.signature
	retainedID := snapshot.upstreamCallID
	retainedArgs := snapshot.arguments[:]
	snapshot.dispose()
	for _, buffer := range [][]byte{retainedSignature, retainedID, retainedArgs} {
		if !bytes.Equal(buffer, make([]byte, len(buffer))) {
			t.Fatal("snapshot buffer not wiped")
		}
	}
	record := store.records[ids[0]]
	recordSignature := record.signature
	recordArgs := record.arguments[:]
	recordID := record.upstreamCallID
	clock.advance(continuationIdleTTL - time.Second)
	snapshot, found = store.lookup(ids[0])
	snapshot.dispose()
	if !found {
		t.Fatal("idle TTL expired early")
	}
	clock.advance(continuationIdleTTL)
	snapshot, found = store.lookup(ids[0])
	snapshot.dispose()
	if found {
		t.Fatal("idle record retained")
	}
	for _, buffer := range [][]byte{recordSignature, recordArgs, recordID} {
		if !bytes.Equal(buffer, make([]byte, len(buffer))) {
			t.Fatal("expired record buffer not wiped")
		}
	}
	if len(store.records) != 0 || store.totalBytes != 0 || store.lru.Len() != 0 {
		t.Fatal("expired cache bookkeeping retained")
	}
	if _, found = store.lookup("call_legacy"); found {
		t.Fatal("noncanonical ID found in generated-ID cache")
	}
}

func TestSignatureStoreConcurrentPutLookupAndEviction(t *testing.T) {
	clock := &continuationTestClock{now: executionTestNow}
	store, _ := newSignatureStore(clock.read, &incrementingEntropy{})
	binding := continuationTestBinding(t)
	// Prefill to force actual LRU eviction throughout concurrent work.
	for range maxContinuationRecords {
		if _, err := store.putBatch([]continuationPut{{binding: binding, name: "tool", arguments: []byte(`{}`), signature: []byte(`"SENTINEL"`)}}); err != nil {
			t.Fatal(err)
		}
	}
	var wait sync.WaitGroup
	for range 8 {
		wait.Add(1)
		go func() {
			defer wait.Done()
			for range 32 {
				ids, err := store.putBatch([]continuationPut{{binding: binding, name: "tool", arguments: []byte(`{}`), signature: []byte(`"SENTINEL"`)}})
				if err != nil {
					t.Error(err)
					return
				}
				snapshot, found := store.lookup(ids[0])
				if found && !bytes.Equal(snapshot.signature, []byte(`"SENTINEL"`)) {
					t.Error("snapshot changed during eviction")
				}
				snapshot.dispose()
				clock.advance(time.Minute)
			}
		}()
	}
	wait.Wait()
	store.mu.Lock()
	defer store.mu.Unlock()
	if len(store.records) > maxContinuationRecords || store.totalBytes > maxContinuationStoreBytes || len(store.records) != store.lru.Len() {
		t.Fatal("concurrent cache bounds corrupted")
	}
}

func TestExecutorLargeSignatureAndLostCacheContinue(t *testing.T) {
	for _, family := range []string{"gemini", "claude", "gpt-oss"} {
		for _, loss := range []string{"restart", "idle", "eviction", "retained"} {
			t.Run(family+"/"+loss, func(t *testing.T) {
				account := executionTestAccount(t, personalKind, personalScope)
				base := continuationFamilyRequest(t, account, family, continuationTestTools(t))
				clock := &continuationTestClock{now: executionTestNow}
				signature := `"` + string(bytes.Repeat([]byte{'S'}, 70384)) + `"`
				calls := 0
				var continuationBody []byte
				transport, _ := NewHTTPTransport(personalProjectRoundTrip(func(r *http.Request) (*http.Response, error) {
					calls++
					if calls == 1 {
						return response(http.StatusOK, "data: "+`{"response":{"candidates":[{"content":{"parts":[{"functionCall":{"name":"lookup_weather","args":{}},"thoughtSignature":`+signature+`}]},"finishReason":"STOP"}]}}`+"\n\n"), nil
					}
					continuationBody, _ = io.ReadAll(r.Body)
					return response(http.StatusOK, "data: "+`{"response":{"candidates":[{"content":{"parts":[{"text":"ok"}]},"finishReason":"STOP"}]}}`+"\n\n"), nil
				}))
				executor := continuationTestExecutor(t, account, transport, &incrementingEntropy{}, clock.read)
				firstEvents := executeContinuationRequest(t, executor, account, base)
				call := toolCallsFromEvents(t, firstEvents)[0]
				snapshot, found := executor.continuations.lookup(call.ID())
				if !found || len(snapshot.signature) != 70386 {
					t.Fatal("large signature not retained")
				}
				snapshot.dispose()
				switch loss {
				case "restart":
					executor = continuationTestExecutor(t, account, transport, &incrementingEntropy{}, clock.read)
				case "idle":
					clock.advance(24 * time.Hour)
				case "eviction":
					for range maxContinuationRecords {
						_, err := executor.continuations.putBatch([]continuationPut{{binding: continuationBinding{accountID: account.ID, upstream: base.Model().Variant().UpstreamExecutionModelID()}, name: "tool", arguments: []byte(`{}`)}})
						if err != nil {
							t.Fatal(err)
						}
					}
				}
				request := continuationRequest(t, base, []app.ExecutionMessage{base.Messages()[0], assistantToolCallMessage(t, []app.ToolCall{call}), toolResultMessage(t, []app.ToolCall{call}, []string{"ok"})}, nil)
				for range 2 {
					events := executeContinuationRequest(t, executor, account, request)
					if finishFromEvents(t, events) != app.ExecutionFinishStop {
						t.Fatal("continuation did not finish")
					}
				}
				if loss == "retained" {
					if !bytes.Contains(continuationBody, []byte(signature)) {
						t.Fatal("retained signature missing")
					}
				} else {
					if bytes.Contains(continuationBody, []byte(signature)) {
						t.Fatal("lost signature sent")
					}
					if bytes.Contains(continuationBody, []byte("skip_thought_signature_validator")) != (family == "gemini") {
						t.Fatal("family fallback mismatch")
					}
				}
			})
		}
	}
}

func TestSignatureStoreBatchPressureDoesNotReject(t *testing.T) {
	store, _ := newSignatureStore(func() time.Time { return executionTestNow }, &incrementingEntropy{})
	binding := continuationTestBinding(t)
	signature := append([]byte{'"'}, bytes.Repeat([]byte{'S'}, maxContinuationSignatureBytes-2)...)
	signature = append(signature, '"')
	batch := make([]continuationPut, 18)
	for i := range batch {
		batch[i] = continuationPut{binding: binding, name: "tool", arguments: []byte(`{}`), signature: signature}
	}
	ids, err := store.putBatch(batch)
	if err != nil || len(ids) != len(batch) || store.totalBytes > maxContinuationStoreBytes {
		t.Fatalf("batch pressure rejected: %v", err)
	}
	if _, found := store.lookup(ids[0]); found {
		t.Fatal("batch pressure did not evict oldest")
	}
	if snapshot, found := store.lookup(ids[len(ids)-1]); !found {
		t.Fatal("newest record missing")
	} else {
		snapshot.dispose()
	}
}

func TestDecodeOversizeSignatureDoesNotRejectCall(t *testing.T) {
	raw := append([]byte(`{"functionCall":{"name":"tool","args":{}},"thoughtSignature":"`), bytes.Repeat([]byte{'S'}, maxContinuationSignatureBytes)...)
	raw = append(raw, []byte(`"}`)...)
	_, call, _, _, err := decodeGoogleExecutionPart(raw)
	if err != nil || call == nil {
		t.Fatalf("oversize optional signature rejected call: %v", err)
	}
	defer call.dispose()
	if len(call.signature) != 0 {
		t.Fatal("oversize signature retained")
	}
}

func TestExecutorSourceEligibilityAndIDEntropyFailures(t *testing.T) {
	account := executionTestAccount(t, personalKind, personalScope)
	base := continuationFamilyRequest(t, account, "gemini", continuationTestTools(t))
	calls := 0
	transport, _ := NewHTTPTransport(personalProjectRoundTrip(func(*http.Request) (*http.Response, error) {
		calls++
		return response(http.StatusOK, "data: "+`{"response":{"candidates":[{"content":{"parts":[{"functionCall":{"name":"lookup_weather","args":{}}}]},"finishReason":"STOP"}]}}`+"\n\n"), nil
	}))
	for _, mutate := range []func(*accounts.Account){func(a *accounts.Account) { a.ManualInactive = true }, func(a *accounts.Account) { a.AuthenticationState = accounts.AuthenticationReauthRequired }, func(a *accounts.Account) {
		a.SetupState = accounts.SetupIncomplete
		a.SetupReason = accounts.SetupReasonScopeUnavailable
	}} {
		selected := account
		mutate(&selected)
		executor := continuationTestExecutor(t, selected, transport, &incrementingEntropy{}, func() time.Time { return executionTestNow })
		failure := executor.Execute(context.Background(), selected, base, func(app.ExecutionEvent) error { return nil })
		if fact, _ := failure.Fact(); fact != app.ExecutionFailureInvalidRequest || calls != 0 {
			t.Fatal("ineligible account executed")
		}
	}
	executor := continuationTestExecutor(t, account, transport, bytes.NewReader(nil), func() time.Time { return executionTestNow })
	delivered := 0
	failure := executor.Execute(context.Background(), account, base, func(app.ExecutionEvent) error { delivered++; return nil })
	if fact, _ := failure.Fact(); fact != app.ExecutionFailureAmbiguousTransport || delivered != 0 {
		t.Fatal("entropy failure published events")
	}
	t.Run("collision_after_upstream", func(t *testing.T) {
		entropy := bytes.NewReader(bytes.Repeat([]byte{0xaa}, 512))
		executor := continuationTestExecutor(t, account, transport, entropy, func() time.Time { return executionTestNow })
		if _, err := executor.continuations.putBatch([]continuationPut{{binding: continuationBinding{accountID: account.ID, upstream: base.Model().Variant().UpstreamExecutionModelID()}, name: "lookup_weather", arguments: []byte(`{}`)}}); err != nil {
			t.Fatal(err)
		}
		delivered := 0
		before := calls
		failure := executor.Execute(context.Background(), account, base, func(app.ExecutionEvent) error { delivered++; return nil })
		if fact, _ := failure.Fact(); fact != app.ExecutionFailureResponseStarted || delivered != 0 || calls != before+1 {
			t.Fatal("ID collision exhaustion published a tool call or skipped upstream")
		}
	})

}

func TestExecutorParallelSequentialContinuation(t *testing.T) {
	account := executionTestAccount(t, personalKind, personalScope)
	base := continuationFamilyRequest(t, account, "gemini", continuationTestTools(t))
	bodies := [][]byte{}
	replies := []string{
		`{"response":{"candidates":[{"content":{"parts":[{"functionCall":{"name":"lookup_weather","args":{}},"thoughtSignature":"SENTINEL_FIRST"},{"functionCall":{"name":"lookup_time","args":{}},"thoughtSignature":"SENTINEL_SECOND"}]},"finishReason":"STOP"}]}}`,
		`{"response":{"candidates":[{"content":{"parts":[{"functionCall":{"name":"lookup_weather","args":{"city":"Ankara"}},"thoughtSignature":"SENTINEL_NEXT"}]},"finishReason":"STOP"}]}}`,
		`{"response":{"candidates":[{"content":{"parts":[{"text":"final"}]},"finishReason":"STOP"}]}}`,
	}
	transport, _ := NewHTTPTransport(personalProjectRoundTrip(func(r *http.Request) (*http.Response, error) {
		if len(bodies) >= len(replies) {
			t.Fatal("unexpected extra execution")
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatal(err)
		}
		reply := replies[len(bodies)]
		bodies = append(bodies, body)
		return response(http.StatusOK, "data: "+reply+"\n\n"), nil
	}))
	executor := continuationTestExecutor(t, account, transport, &incrementingEntropy{}, func() time.Time { return executionTestNow })
	first := toolCallsFromEvents(t, executeContinuationRequest(t, executor, account, base))
	if len(first) != 2 || first[0].ID() == first[1].ID() {
		t.Fatal("parallel calls lost unique IDs")
	}
	messages := []app.ExecutionMessage{base.Messages()[0], assistantToolCallMessage(t, first), toolResultMessage(t, first, []string{"sunny", "12:00"})}
	nextRequest := continuationRequest(t, base, messages, nil)
	next := toolCallsFromEvents(t, executeContinuationRequest(t, executor, account, nextRequest))
	if len(next) != 1 || next[0].ID() == first[0].ID() || !validPublicToolCallID(next[0].ID()) {
		t.Fatal("sequential tool ID invalid")
	}
	messages = append(messages, assistantToolCallMessage(t, next), toolResultMessage(t, next, []string{"cloudy"}))
	finalRequest := continuationRequest(t, base, messages, nil)
	final := executeContinuationRequest(t, executor, account, finalRequest)
	if finishFromEvents(t, final) != app.ExecutionFinishStop {
		t.Fatal("sequential continuation did not finish")
	}
	var got googleExecutionRequest
	if json.Unmarshal(personalExecutionRequestBody(t, bodies[2]), &got) != nil {
		t.Fatal("invalid final request")
	}
	defer clearGoogleRequestSignatures(&got)
	if len(got.Contents) != 5 || len(got.Contents[2].Parts) != 2 || len(got.Contents[1].Parts[1].ThoughtSignature) != 0 {
		t.Fatal("parallel grouping/signature position invalid")
	}
	if !bytes.Equal(got.Contents[1].Parts[0].ThoughtSignature, []byte(`"SENTINEL_FIRST"`)) || !bytes.Equal(got.Contents[3].Parts[0].ThoughtSignature, []byte(`"SENTINEL_NEXT"`)) {
		t.Fatal("per-model-message signatures lost")
	}
}

func TestContinuationCallsRequireImmediateCompleteResultBlock(t *testing.T) {
	account := executionTestAccount(t, personalKind, personalScope)
	base := continuationFamilyRequest(t, account, "gemini", nil)
	store, _ := newSignatureStore(func() time.Time { return executionTestNow }, &incrementingEntropy{})
	nameA, _ := app.ParseToolName("tool_a")
	nameB, _ := app.ParseToolName("tool_b")
	args, _ := app.NewToolArguments([]byte(`{}`))
	callA, _ := app.NewToolCall("client_a", nameA, args)
	callB, _ := app.NewToolCall("client_b", nameB, args)
	user := base.Messages()[0]
	assistantA := assistantToolCallMessage(t, []app.ToolCall{callA})
	assistantB := assistantToolCallMessage(t, []app.ToolCall{callB})
	assistantAB := assistantToolCallMessage(t, []app.ToolCall{callA, callB})
	resultA := toolResultMessage(t, []app.ToolCall{callA}, []string{"a"})
	resultB := toolResultMessage(t, []app.ToolCall{callB}, []string{"b"})
	for _, test := range []struct {
		name     string
		messages []app.ExecutionMessage
		reject   bool
	}{
		{"next_assistant_before_results", []app.ExecutionMessage{user, assistantA, assistantB, resultA, resultB}, true},
		{"user_between_parallel_results", []app.ExecutionMessage{user, assistantAB, resultA, user, resultB}, true},
		{"incomplete_trailing_block", []app.ExecutionMessage{user, assistantAB, resultA}, true},
		{"parallel_immediate_block", []app.ExecutionMessage{user, assistantAB, resultB, resultA}, false},
		{"sequential_complete_blocks", []app.ExecutionMessage{user, assistantA, resultA, assistantB, resultB}, false},
		{"user_after_complete_block", []app.ExecutionMessage{user, assistantA, resultA, user, assistantB, resultB}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := continuationRequest(t, base, test.messages, nil)
			wire, _, err := translateExecutionRequest(request, account, store)
			defer clear(wire)
			if !test.reject {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			var rejection continuationRejectionError
			if !errors.Is(err, errContinuationUnavailable) || !errors.As(err, &rejection) || rejection.stage != executionInternalFailureContinuationUnconsumedResolved || len(wire) != 0 {
				t.Fatalf("incomplete immediate block not structurally rejected: %v", err)
			}
		})
	}
}
