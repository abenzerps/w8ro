package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/gateway"
	"github.com/abenzerps/w8ro/internal/providers"
)

const (
	benchmarkNoncePrefix       = "SENTINEL_S0B_"
	benchmarkStreamEvents      = 24
	benchmarkConcurrentStreams = 8
	benchmarkConcurrentEvents  = 8
	benchmarkLargeEventBytes   = 512 << 10
	benchmarkHostModel         = gatewayHarnessHostModel
)

type benchmarkUpstreamConfig struct {
	events        int
	contentBytes  int
	failureStatus int
}

type benchmarkUpstream struct {
	server         *httptest.Server
	config         benchmarkUpstreamConfig
	frames         [][]byte
	terminalFrame  []byte
	tokenCalls     atomic.Int64
	loadCalls      atomic.Int64
	executionCalls atomic.Int64
	mu             sync.Mutex
	writes         map[string][]time.Time
}

func newBenchmarkUpstream(tb testing.TB, config benchmarkUpstreamConfig) *benchmarkUpstream {
	tb.Helper()
	if config.events < 1 || config.contentBytes < 0 {
		tb.Fatal("invalid benchmark upstream config")
	}
	upstream := &benchmarkUpstream{
		config: config,
		writes: make(map[string][]time.Time),
	}
	upstream.frames = make([][]byte, config.events)
	for index := range upstream.frames {
		upstream.frames[index] = benchmarkContentFrame(config.contentBytes, index)
	}
	upstream.terminalFrame = benchmarkTerminalFrame(config.events)
	upstream.server = httptest.NewServer(http.HandlerFunc(upstream.handle))
	tb.Cleanup(upstream.server.Close)
	return upstream
}

func (upstream *benchmarkUpstream) handle(writer http.ResponseWriter, request *http.Request) {
	switch {
	case request.Method == http.MethodPost && request.URL.Path == "/token":
		upstream.tokenCalls.Add(1)
		_, _ = io.Copy(io.Discard, request.Body)
		writer.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(writer, `{"access_token":"SENTINEL_S0B_ACCESS_TOKEN","token_type":"Bearer","expires_in":3600}`)
	case request.Method == http.MethodPost && strings.HasSuffix(request.URL.Path, ":loadCodeAssist"):
		upstream.loadCalls.Add(1)
		_, _ = io.Copy(io.Discard, request.Body)
		writer.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(writer, `{"cloudaicompanionProject":"sentinel-s0b-project"}`)
	case request.Method == http.MethodPost && strings.HasSuffix(request.URL.Path, ":fetchAvailableModels"):
		_, _ = io.Copy(io.Discard, request.Body)
		writer.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(writer, `{"models":{},"agentModelSorts":[]}`)
	case request.Method == http.MethodPost && strings.HasSuffix(request.URL.Path, ":streamGenerateContent"):
		upstream.executionCalls.Add(1)
		body, err := io.ReadAll(io.LimitReader(request.Body, 16<<20))
		if err != nil {
			writer.WriteHeader(http.StatusBadRequest)
			return
		}
		nonce := benchmarkNonceFromBody(body)
		if upstream.config.failureStatus != 0 {
			upstream.writeGoogleError(writer, upstream.config.failureStatus)
			return
		}
		flusher, ok := writer.(http.Flusher)
		if !ok {
			writer.WriteHeader(http.StatusInternalServerError)
			return
		}
		writer.Header().Set("Content-Type", "text/event-stream")
		writer.WriteHeader(http.StatusOK)
		for _, frame := range upstream.frames {
			eventTime := time.Now()
			if _, err := writer.Write(frame); err != nil {
				return
			}
			flusher.Flush()
			upstream.recordWrite(nonce, eventTime)
		}
		_, _ = writer.Write(upstream.terminalFrame)
		flusher.Flush()
	default:
		upstream.writeGoogleError(writer, http.StatusNotFound)
	}
}

func (upstream *benchmarkUpstream) writeGoogleError(writer http.ResponseWriter, status int) {
	statusName := "INTERNAL"
	if status == http.StatusTooManyRequests {
		statusName = "RESOURCE_EXHAUSTED"
	}
	body, err := json.Marshal(map[string]any{
		"error": map[string]any{
			"code":    status,
			"status":  statusName,
			"message": "sentinel upstream failure",
		},
	})
	if err != nil {
		writer.WriteHeader(http.StatusInternalServerError)
		return
	}
	writer.Header().Set("Content-Type", "application/json")
	writer.WriteHeader(status)
	_, _ = writer.Write(body)
}

func (upstream *benchmarkUpstream) recordWrite(nonce string, at time.Time) {
	if nonce == "" {
		return
	}
	upstream.mu.Lock()
	upstream.writes[nonce] = append(upstream.writes[nonce], at)
	upstream.mu.Unlock()
}

func (upstream *benchmarkUpstream) takeWrites(nonce string) []time.Time {
	upstream.mu.Lock()
	writes := upstream.writes[nonce]
	delete(upstream.writes, nonce)
	upstream.mu.Unlock()
	return writes
}

func (upstream *benchmarkUpstream) resetCounters() {
	upstream.tokenCalls.Store(0)
	upstream.loadCalls.Store(0)
	upstream.executionCalls.Store(0)
}

func benchmarkNonceFromBody(body []byte) string {
	start := bytes.Index(body, []byte(benchmarkNoncePrefix))
	if start < 0 {
		return ""
	}
	rest := body[start:]
	end := bytes.IndexAny(rest, "\"\\")
	if end < 0 {
		return ""
	}
	return string(rest[:end])
}

func benchmarkContentFrame(contentBytes int, index int) []byte {
	text := fmt.Sprintf("chunk-%03d", index)
	if contentBytes > 0 {
		text = strings.Repeat("a", contentBytes)
	}
	payload, err := json.Marshal(map[string]any{
		"response": map[string]any{
			"candidates": []any{map[string]any{
				"content": map[string]any{
					"role":  "model",
					"parts": []any{map[string]any{"text": text}},
				},
			}},
		},
	})
	if err != nil {
		panic(err)
	}
	return []byte("data: " + string(payload) + "\n\n")
}

func benchmarkTerminalFrame(eventCount int) []byte {
	payload, err := json.Marshal(map[string]any{
		"response": map[string]any{
			"candidates": []any{map[string]any{"finishReason": "STOP"}},
			"usageMetadata": map[string]any{
				"promptTokenCount":     3,
				"candidatesTokenCount": eventCount,
				"totalTokenCount":      eventCount + 3,
			},
		},
	})
	if err != nil {
		panic(err)
	}
	return []byte("data: " + string(payload) + "\n\n")
}

type benchmarkRewriteFunc func(*http.Request) (*http.Response, error)

func (rewrite benchmarkRewriteFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return rewrite(request)
}

func newBenchmarkGateway(tb testing.TB, upstream *benchmarkUpstream) string {
	tb.Helper()
	profiles := gatewayHarnessProfiles(tb)
	tb.Cleanup(profiles.Dispose)
	home := gatewayHarnessHome(tb)
	seedGatewayHarnessStateAndCatalog(tb, home, true)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { _ = listener.Close() })
	target, err := url.Parse(upstream.server.URL)
	if err != nil {
		_ = listener.Close()
		tb.Fatal(err)
	}
	upstreamTransport := upstream.server.Client().Transport
	if transport, ok := upstreamTransport.(*http.Transport); ok {
		tb.Cleanup(transport.CloseIdleConnections)
	}
	rewrite := benchmarkRewriteFunc(func(request *http.Request) (*http.Response, error) {
		clone := request.Clone(request.Context())
		cloneURL := *request.URL
		cloneURL.Scheme = target.Scheme
		cloneURL.Host = target.Host
		clone.URL = &cloneURL
		clone.Host = ""
		return upstreamTransport.RoundTrip(clone)
	})
	fixtureClock := func() time.Time {
		return time.Date(2026, 7, 27, 10, 0, 0, 0, time.UTC)
	}
	serverFactory := func(
		credentialProvider gateway.GatewayCredentialProvider,
		accountAccessor gateway.ActiveAccountAccessor,
		accountActivator gateway.AccountActivator,
		hostModelResolver gateway.HostModelResolver,
		modelListResolver gateway.ModelListResolver,
		chatExecution gateway.ChatExecution,
	) (*gateway.Server, error) {
		return gateway.NewServer(
			credentialProvider,
			accountAccessor,
			accountActivator,
			hostModelResolver,
			modelListResolver,
			chatExecution,
			singleIPv4Listener(listener),
		)
	}
	gatewayRuntime, err := composeGatewayServe(gatewayCompositionInput{
		ctx:                       context.Background(),
		home:                      home,
		profiles:                  profiles,
		roundTripper:              rewrite,
		entropy:                   rand.Reader,
		clock:                     fixtureClock,
		serverFactory:             serverFactory,
		clientPresentationFactory: providers.Assemble,
	})
	if err != nil {
		_ = listener.Close()
		tb.Fatal(err)
	}
	tb.Cleanup(gatewayRuntime.dispose)
	tb.Cleanup(gatewayRuntime.shutdownServer)
	if err := gatewayRuntime.start(); err != nil {
		tb.Fatal(err)
	}
	if err := gatewayRuntime.markReady(); err != nil {
		tb.Fatal(err)
	}
	address := listener.Addr().String()
	waitForGatewayReady(tb, &http.Client{Timeout: 3 * time.Second}, address)
	return address
}

type benchmarkStreamResult struct {
	ttft          time.Duration
	latencies     []time.Duration
	contentEvents int
}

func benchmarkStreamRoundTrip(
	client *http.Client,
	address string,
	upstream *benchmarkUpstream,
	nonce string,
	expectedEvents int,
) (benchmarkStreamResult, error) {
	payload, err := json.Marshal(map[string]any{
		"model":    benchmarkHostModel,
		"messages": []any{map[string]any{"role": "user", "content": nonce}},
		"stream":   true,
	})
	if err != nil {
		return benchmarkStreamResult{}, err
	}
	request, err := http.NewRequest(
		http.MethodPost,
		"http://"+address+"/v1/chat/completions",
		bytes.NewReader(payload),
	)
	if err != nil {
		return benchmarkStreamResult{}, err
	}
	request.Header.Set("Authorization", "Bearer "+gatewayHarnessKey)
	request.Header.Set("Content-Type", "application/json")
	response, err := client.Do(request)
	if err != nil {
		return benchmarkStreamResult{}, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(response.Body, 4096))
		return benchmarkStreamResult{}, fmt.Errorf("gateway status %d: %s", response.StatusCode, body)
	}
	reader := bufio.NewReaderSize(response.Body, 64<<10)
	clientTimes := make([]time.Time, 0, expectedEvents)
	for {
		line, readErr := reader.ReadString('\n')
		if strings.HasPrefix(line, "data: ") {
			data := strings.TrimSpace(strings.TrimPrefix(line, "data: "))
			readAt := time.Now()
			if data != "[DONE]" {
				var chunk struct {
					Choices []struct {
						Delta struct {
							Content string `json:"content"`
						} `json:"delta"`
					} `json:"choices"`
				}
				if json.Unmarshal([]byte(data), &chunk) == nil {
					for _, choice := range chunk.Choices {
						if choice.Delta.Content != "" {
							clientTimes = append(clientTimes, readAt)
						}
					}
				}
			}
		}
		if readErr != nil {
			if readErr == io.EOF {
				break
			}
			return benchmarkStreamResult{}, readErr
		}
	}
	writes := upstream.takeWrites(nonce)
	if len(clientTimes) != expectedEvents || len(writes) != expectedEvents {
		return benchmarkStreamResult{}, fmt.Errorf(
			"stream event mismatch: client=%d upstream=%d expected=%d",
			len(clientTimes),
			len(writes),
			expectedEvents,
		)
	}
	result := benchmarkStreamResult{
		ttft:          clientTimes[0].Sub(writes[0]),
		latencies:     make([]time.Duration, expectedEvents),
		contentEvents: len(clientTimes),
	}
	for index := range clientTimes {
		result.latencies[index] = clientTimes[index].Sub(writes[index])
	}
	return result, nil
}

func BenchmarkGatewayStreamSingle(b *testing.B) {
	benchmarkGatewayStreaming(b, 1, benchmarkStreamEvents, 0)
}

func BenchmarkGatewayStreamConcurrent8(b *testing.B) {
	benchmarkGatewayStreaming(b, benchmarkConcurrentStreams, benchmarkConcurrentEvents, 0)
}

func BenchmarkGatewayStreamLargeEvent(b *testing.B) {
	benchmarkGatewayStreaming(b, 1, 1, benchmarkLargeEventBytes)
}

func benchmarkGatewayStreaming(b *testing.B, streams int, events int, contentBytes int) {
	b.Helper()
	upstream := newBenchmarkUpstream(b, benchmarkUpstreamConfig{events: events, contentBytes: contentBytes})
	address := newBenchmarkGateway(b, upstream)
	clientTransport := &http.Transport{
		MaxIdleConns:        64,
		MaxIdleConnsPerHost: 64,
		DisableCompression:  true,
	}
	defer clientTransport.CloseIdleConnections()
	client := &http.Client{
		Timeout:   60 * time.Second,
		Transport: clientTransport,
	}
	warmupNonce := benchmarkNoncePrefix + "warmup"
	if _, err := benchmarkStreamRoundTrip(client, address, upstream, warmupNonce, events); err != nil {
		b.Fatalf("warmup failed: %v", err)
	}
	upstream.resetCounters()
	ttfts := make([]time.Duration, 0, b.N*streams)
	latencies := make([]time.Duration, 0, b.N*streams*events)
	var beforeMem, afterMem runtime.MemStats
	runtime.ReadMemStats(&beforeMem)
	b.ResetTimer()
	for iteration := 0; iteration < b.N; iteration++ {
		type streamOutcome struct {
			result benchmarkStreamResult
			err    error
		}
		outcomes := make(chan streamOutcome, streams)
		var workers sync.WaitGroup
		for stream := 0; stream < streams; stream++ {
			workers.Add(1)
			go func(stream int) {
				defer workers.Done()
				nonce := fmt.Sprintf("%s%d_%d", benchmarkNoncePrefix, iteration, stream)
				result, err := benchmarkStreamRoundTrip(client, address, upstream, nonce, events)
				outcomes <- streamOutcome{result: result, err: err}
			}(stream)
		}
		workers.Wait()
		close(outcomes)
		for outcome := range outcomes {
			if outcome.err != nil {
				b.Fatalf("stream failed: %v", outcome.err)
			}
			ttfts = append(ttfts, outcome.result.ttft)
			latencies = append(latencies, outcome.result.latencies...)
		}
	}
	b.StopTimer()
	runtime.ReadMemStats(&afterMem)
	mallocs := afterMem.Mallocs - beforeMem.Mallocs
	allocatedBytes := afterMem.TotalAlloc - beforeMem.TotalAlloc
	executions := upstream.executionCalls.Load()
	reportBenchmarkMetrics(b, ttfts, latencies, mallocs, allocatedBytes, upstream.loadCalls.Load(), executions)
}

func reportBenchmarkMetrics(
	b *testing.B,
	ttfts []time.Duration,
	latencies []time.Duration,
	mallocs uint64,
	allocatedBytes uint64,
	loadCalls int64,
	executions int64,
) {
	b.Helper()
	if len(ttfts) > 0 {
		b.ReportMetric(benchmarkMilliseconds(benchmarkDurationPercentile(ttfts, 50)), "ttft_p50_ms")
		b.ReportMetric(benchmarkMilliseconds(benchmarkDurationPercentile(ttfts, 99)), "ttft_p99_ms")
	}
	if len(latencies) > 0 {
		b.ReportMetric(benchmarkMilliseconds(benchmarkDurationPercentile(latencies, 50)), "event_p50_ms")
		b.ReportMetric(benchmarkMilliseconds(benchmarkDurationPercentile(latencies, 99)), "event_p99_ms")
	}
	if len(latencies) > 0 {
		b.ReportMetric(float64(mallocs)/float64(len(latencies)), "allocs/event")
		b.ReportMetric(float64(allocatedBytes)/float64(len(latencies)), "bytes/event")
	}
	if executions > 0 {
		b.ReportMetric(float64(loadCalls)/float64(executions), "loadcodeassist/op")
	}
	b.ReportMetric(float64(len(latencies))/float64(b.N), "events/op")
}

func benchmarkDurationPercentile(values []time.Duration, percentile float64) time.Duration {
	if len(values) == 0 {
		return 0
	}
	sorted := append([]time.Duration(nil), values...)
	sort.Slice(sorted, func(left, right int) bool { return sorted[left] < sorted[right] })
	index := int(math.Ceil(percentile/100*float64(len(sorted)))) - 1
	if index < 0 {
		index = 0
	}
	if index >= len(sorted) {
		index = len(sorted) - 1
	}
	return sorted[index]
}

func benchmarkMilliseconds(duration time.Duration) float64 {
	return float64(duration) / float64(time.Millisecond)
}

func TestBenchmarkUpstreamUsesProductionFormats(t *testing.T) {
	upstream := newBenchmarkUpstream(t, benchmarkUpstreamConfig{events: 1})
	request, err := http.NewRequest(
		http.MethodPost,
		upstream.server.URL+"/v1internal:streamGenerateContent?alt=sse",
		strings.NewReader(`{"contents":[{"parts":[{"text":"SENTINEL_S0B_format"}]}]}`),
	)
	if err != nil {
		t.Fatal(err)
	}
	response, err := upstream.server.Client().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK ||
		response.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("unexpected stream response: %d/%q", response.StatusCode, response.Header.Get("Content-Type"))
	}
	line, err := bufio.NewReader(response.Body).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(line, "data: ") {
		t.Fatalf("unexpected SSE frame %q", line)
	}
	var frame struct {
		Response struct {
			Candidates []struct {
				Content struct {
					Parts []struct {
						Text string `json:"text"`
					} `json:"parts"`
				} `json:"content"`
			} `json:"candidates"`
		} `json:"response"`
	}
	if json.Unmarshal([]byte(strings.TrimSpace(strings.TrimPrefix(line, "data: "))), &frame) != nil ||
		len(frame.Response.Candidates) != 1 ||
		len(frame.Response.Candidates[0].Content.Parts) != 1 ||
		frame.Response.Candidates[0].Content.Parts[0].Text == "" {
		t.Fatal("SSE frame does not use the provider envelope")
	}

	failing := newBenchmarkUpstream(t, benchmarkUpstreamConfig{events: 1, failureStatus: http.StatusTooManyRequests})
	errorRequest, err := http.NewRequest(
		http.MethodPost,
		failing.server.URL+"/v1internal:streamGenerateContent?alt=sse",
		strings.NewReader(`{"contents":[]}`),
	)
	if err != nil {
		t.Fatal(err)
	}
	errorResponse, err := failing.server.Client().Do(errorRequest)
	if err != nil {
		t.Fatal(err)
	}
	defer errorResponse.Body.Close()
	errorBody, err := io.ReadAll(errorResponse.Body)
	if err != nil {
		t.Fatal(err)
	}
	var providerError struct {
		Error struct {
			Code    int    `json:"code"`
			Status  string `json:"status"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if errorResponse.StatusCode != http.StatusTooManyRequests ||
		json.Unmarshal(errorBody, &providerError) != nil ||
		providerError.Error.Code != http.StatusTooManyRequests ||
		providerError.Error.Status != "RESOURCE_EXHAUSTED" ||
		providerError.Error.Message == "" {
		t.Fatal("upstream error body does not use the provider shape")
	}
}
