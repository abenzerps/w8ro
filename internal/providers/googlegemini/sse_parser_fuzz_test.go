package googlegemini

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

func FuzzSSEExecutionParser(f *testing.F) {
	seeds := [][]byte{
		[]byte("data: " + `{"candidates":[{"content":{"parts":[{"text":"visible text","functionCall":null}]},"finishReason":"MAX_TOKENS"}]}` + "\n\n"),
		[]byte("data: " + `{"candidates":[{"content":{"parts":[{"functionCall":{"name":"tool"}}]},"finishReason":"STOP"}]}` + "\n\n"),
		[]byte("data: " + `{"candidates":[{"content":{"parts":[{"functionCall":{"name":"tool","args":null}}]},"finishReason":"STOP"}]}` + "\n\n"),
		[]byte("data: " + `{"candidates":[{"content":{"parts":[{"functionCall":{"name":"tool","args":"incomplete"}}]},"finishReason":"MAX_TOKENS"}]}` + "\n\n"),
		[]byte("data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"ok\"}]},\"finishReason\":\"STOP\"}]}\n\n"),
		[]byte("data: {\"response\":{\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"wrapped\"}]},\"finishReason\":\"STOP\"}]}}\n\n"),
		[]byte("data: {\"response\":{\"candidates\":[{\"content\":{\"role\":\"unexpected\",\"parts\":[{\"text\":\"private\",\"thought\":true},{\"text\":\"visible\",\"unknown\":{\"nested\":true}},{\"thoughtSignature\":\"orphan\"}]},\"finishReason\":\"SAFETY\"},{\"content\":{\"parts\":[{\"text\":\"alternate\"}]}}],\"usageMetadata\":{\"promptTokenCount\":3,\"candidatesTokenCount\":2,\"thoughtsTokenCount\":4,\"totalTokenCount\":9}}}\n\n"),
		[]byte("data: {\"response\":{\"candidates\":[{\"finishReason\":\"SENTINEL_UNKNOWN_FINISH\"}]}}\n\n"),
		[]byte("data: {\"response\":\"not-an-object\",\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"fallback\"}]}}]}\n\n"),
		[]byte("data: {\n\n"),
		[]byte("data: {\"candidates\":["),
		[]byte("event: private\ndata: {}\n\n"),
		[]byte("data: {\"candidates\":[{\"content\":{\"parts\":[{\"functionCall\":{\"name\":\"tool\",\"args\":{}}}]}}]}\n\n"),
		[]byte("data: {\"candidates\":[{\"content\":{\"parts\":[{\"functionCall\":{\"name\":\"tool\",\"args\":{}},\"thoughtSignature\":\"signature\"}]},\"finishReason\":\"STOP\"}]}\n\n"),
		[]byte("data: {\"response\":{\"candidates\":[{\"content\":{\"parts\":[{\"functionCall\":{\"name\":\"tool\",\"args\":{},\"unknown\":{\"nested\":true}}}]},\"finishReason\":\"STOP\"}]}}\n\n"),
		[]byte("data: {\"candidates\":[{\"content\":{\"parts\":[{\"functionCall\":{\"name\":\"tool\",\"args\":{}},\"thoughtSignature\":\"\\u00"),
		[]byte("data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"started\"}]}}]}\n\ndata: {\n\n"),
		[]byte("data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"\\ud800\"}]}}]}\n\n"),
		[]byte("data: " + strings.Repeat("x", maxSSEExecutionEventBytes+1) + "\n\n"),
		[]byte("data: {\"response\":{\"candidates\":[{\"content\":{\"parts\":[{\"functionCall\":{\"name\":\"tool\",\"args\":{},\"id\":\"SENTINEL_UPSTREAM_CALL_ID\"},\"thoughtSignature\":\"SENTINEL_SIGNATURE\"}]},\"finishReason\":\"STOP\"}]}}\n\n"),
		[]byte("data: {\"response\":{\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"SENTINEL_PRIVATE\",\"thought\":true},{\"text\":\"visible\"}]}}],\"usageMetadata\":{\"promptTokenCount\":3,\"candidatesTokenCount\":2,\"thoughtsTokenCount\":2,\"totalTokenCount\":7}}}\n\n"),
		[]byte("data: {\"response\":{}}\n\n"),
		[]byte("data: {\"response\":{\"candidates\":[{\"content\":{\"parts\":[]}}]}}\n\n"),
	}
	for _, seed := range seeds {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, input []byte) {
		before := bytes.Clone(input)
		for _, translator := range []func([]byte) (translatedExecutionChunk, error){
			translateGoogleExecutionChunk,
			translatePersonalGoogleExecutionEvent,
		} {
			firstEvents, firstErr := fuzzParseSSE(input, translator)
			secondEvents, secondErr := fuzzParseSSE(input, translator)
			if !bytes.Equal(input, before) {
				t.Fatal("SSE parser mutated borrowed input")
			}
			if firstEvents != secondEvents || (firstErr == nil) != (secondErr == nil) {
				t.Fatal("SSE parser result is not deterministic")
			}
		}
	})
}

func fuzzParseSSE(
	input []byte,
	translator func([]byte) (translatedExecutionChunk, error),
) (int, error) {
	events := 0
	err := parseSSEExecution(context.Background(), bytes.NewReader(input), func(value []byte) error {
		translated, translateErr := translator(value)
		defer translated.dispose()
		if translated.valid {
			events++
		}
		if translated.providerError != nil {
			events++
		}
		if translateErr != nil {
			return translateErr
		}
		events += len(translated.items)
		return nil
	})
	return events, err
}
