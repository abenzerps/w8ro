package googlegemini

import (
	"context"
	"crypto/tls"
	"io"
	"math"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
)

type executionReadStep struct {
	delay time.Duration
	data  string
}
type timedExecutionBody struct {
	ctx    context.Context
	steps  []executionReadStep
	closed bool
}

func (body *timedExecutionBody) Read(buffer []byte) (int, error) {
	if len(body.steps) == 0 {
		return 0, io.EOF
	}
	step := &body.steps[0]
	if step.delay > 0 {
		timer := time.NewTimer(step.delay)
		defer timer.Stop()
		select {
		case <-body.ctx.Done():
			return 0, body.ctx.Err()
		case <-timer.C:
		}
		step.delay = 0
	}
	n := copy(buffer, step.data)
	step.data = step.data[n:]
	if len(step.data) == 0 {
		body.steps = body.steps[1:]
	}
	return n, nil
}
func (body *timedExecutionBody) Close() error { body.closed = true; return nil }

func TestExecutionTransportClonesConcreteAndPreservesWrapper(t *testing.T) {
	proxy, _ := url.Parse("http://sentinel.invalid:8080")
	source := &http.Transport{Proxy: http.ProxyURL(proxy), TLSClientConfig: &tls.Config{ServerName: "sentinel.invalid", MinVersion: tls.VersionTLS12}, ResponseHeaderTimeout: time.Second}
	transport, err := NewHTTPTransport(source)
	if err != nil {
		t.Fatal(err)
	}
	personalClone := transport.personalClient.Transport.(*http.Transport)
	clone := transport.executionClient.Transport.(*http.Transport)
	if personalClone == source || personalClone == clone || clone == source ||
		transport.client.Transport != source ||
		personalClone.TLSClientConfig == source.TLSClientConfig ||
		clone.TLSClientConfig == source.TLSClientConfig {
		t.Fatal("transport/TLS ownership was not cloned")
	}
	if transport.ownedPersonalTransport != personalClone || transport.ownedExecutionTransport != clone {
		t.Fatal("owned transport references mismatch")
	}
	gotProxy, _ := clone.Proxy(&http.Request{})
	if gotProxy.String() != proxy.String() || clone.TLSClientConfig.ServerName != "sentinel.invalid" || clone.TLSClientConfig.MinVersion != tls.VersionTLS12 {
		t.Fatal("proxy/TLS settings lost")
	}
	gotPersonalProxy, _ := personalClone.Proxy(&http.Request{})
	if gotPersonalProxy.String() != proxy.String() || personalClone.TLSClientConfig.ServerName != "sentinel.invalid" || personalClone.TLSClientConfig.MinVersion != tls.VersionTLS12 {
		t.Fatal("personal proxy/TLS settings lost")
	}
	if clone.DialContext == nil || clone.TLSHandshakeTimeout != 10*time.Second || clone.ResponseHeaderTimeout != 900*time.Second || source.ResponseHeaderTimeout != time.Second {
		t.Fatal("execution transport limits incorrect or source mutated")
	}
	custom := &identityExecutionTransport{}
	wrapped, _ := NewHTTPTransport(custom)
	if wrapped.personalClient.Transport != custom || wrapped.executionClient.Transport != custom ||
		wrapped.client.Transport != custom || wrapped.executionClient.Timeout != 0 ||
		wrapped.ownedPersonalTransport != nil || wrapped.ownedExecutionTransport != nil {
		t.Fatal("custom transport bypassed or execution client has a total timeout")
	}
}

type identityExecutionTransport struct{}

func (*identityExecutionTransport) RoundTrip(*http.Request) (*http.Response, error) { panic("unused") }

func TestExecutionTimersUseVirtualTimeAndDistinctCauses(t *testing.T) {
	content := toolTestFrame(`{"text":"chunk"}`, "")
	finish := toolTestFrame("", "STOP")
	activeStream := make([]executionReadStep, 0, 10)
	for range 9 {
		activeStream = append(activeStream, executionReadStep{delay: 10 * time.Minute, data: content})
	}
	activeStream = append(activeStream, executionReadStep{delay: 10 * time.Minute, data: finish})
	firstEvent := executionReadStep{data: content}
	delayedFinish := executionReadStep{delay: 901 * time.Second, data: finish}
	const callerDelay = 10 * time.Second
	for _, test := range []struct {
		name        string
		steps       []executionReadStep
		cancelAfter time.Duration
		elapsed     time.Duration
		events      int
		want        app.ExecutionFailureFact
		stage       app.ExecutionObservationStage
	}{
		{name: "long_silent_success", steps: []executionReadStep{{delay: 342 * time.Second, data: finish}}, elapsed: 342 * time.Second, events: 1},
		{name: "long_active_success", steps: activeStream, elapsed: 100 * time.Minute, events: 10},
		{name: "idle_before_event", steps: []executionReadStep{delayedFinish}, elapsed: 900 * time.Second, want: app.ExecutionFailureAmbiguousTransport, stage: app.ExecutionObservationIdleTimeout},
		{name: "idle_after_event", steps: []executionReadStep{firstEvent, delayedFinish}, elapsed: 900 * time.Second, events: 1, want: app.ExecutionFailureResponseStarted, stage: app.ExecutionObservationIdleTimeout},
		{name: "caller_before_event", steps: []executionReadStep{delayedFinish}, cancelAfter: callerDelay, elapsed: callerDelay, want: app.ExecutionFailureCancellation, stage: app.ExecutionObservationContext},
		{name: "caller_after_event", steps: []executionReadStep{firstEvent, delayedFinish}, cancelAfter: callerDelay, elapsed: callerDelay, events: 1, want: app.ExecutionFailureResponseStarted, stage: app.ExecutionObservationContext},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				account := executionTestAccount(t, personalKind, personalScope)
				request := executionTestRequest(t, "gemini", account, "gemini-timers", true, nil)
				var body *timedExecutionBody
				transport, err := NewHTTPTransport(personalProjectRoundTrip(func(r *http.Request) (*http.Response, error) {
					body = &timedExecutionBody{ctx: r.Context(), steps: test.steps}
					return &http.Response{StatusCode: 200, Header: make(http.Header), Body: body}, nil
				}))
				if err != nil {
					t.Fatal(err)
				}
				executor := executionTestExecutor(t, account, transport)
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				if test.cancelAfter > 0 {
					callerTimer := time.AfterFunc(test.cancelAfter, cancel)
					defer callerTimer.Stop()
				}
				started := time.Now()
				consumed := 0
				failure := executor.Execute(ctx, account, request, func(app.ExecutionEvent) error {
					consumed++
					return nil
				})
				fact, _ := failure.Fact()
				if fact != test.want {
					t.Fatalf("fact=%s want=%s", fact, test.want)
				}
				if body == nil || !body.closed {
					t.Fatal("body not closed")
				}
				if elapsed := time.Since(started); elapsed != test.elapsed {
					t.Fatalf("execution elapsed=%v want=%v", elapsed, test.elapsed)
				}
				if consumed != test.events {
					t.Fatalf("consumed events=%d want=%d", consumed, test.events)
				}
				snapshot := executor.ExecutionObservations()
				assertSingleExecutionFailureObservation(t, snapshot, test.want, test.stage)
				for _, count := range snapshot.Counts {
					if test.cancelAfter == 0 && count.Fact == app.ExecutionObservationFact(app.ExecutionFailureCancellation) {
						t.Fatal("provider timeout counted as caller cancellation")
					}
				}
				if ctx.Err() != nil && test.cancelAfter == 0 {
					t.Fatal("provider timeout cancelled caller")
				}
				before := len(snapshot.Counts)
				time.Sleep(2 * time.Hour)
				if len(executor.ExecutionObservations().Counts) != before {
					t.Fatal("timer survived request cleanup")
				}
			})
		})
	}
}

func TestExecutionIdleResetsOnBytesBeforeCompleteEvent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancelCause(context.Background())
		defer cancel(nil)
		watchdog := newExecutionWatchdog(cancel, 900*time.Second)
		defer watchdog.stop()
		body := &timedExecutionBody{ctx: ctx, steps: []executionReadStep{{800 * time.Second, "data: "}, {800 * time.Second, "{}\n\n"}}}
		reader := executionActivityReader{body, watchdog}
		data, err := io.ReadAll(reader)
		if err != nil || string(data) != "data: {}\n\n" || ctx.Err() != nil {
			t.Fatal("idle was not reset by partial event bytes")
		}
		watchdog.stop()
		time.Sleep(time.Hour)
		if ctx.Err() != nil {
			t.Fatal("stopped callback cancelled request")
		}
	})
}

func TestExecutionWatchdogQueuedExpiryChecksLatestActivity(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancelCause(context.Background())
		defer cancel(nil)
		watchdog := newExecutionWatchdog(cancel, 900*time.Second)
		defer watchdog.stop()
		time.Sleep(899 * time.Second)
		watchdog.activity()
		watchdog.expire() // trigger expiry after activity to verify lazy rearm
		if ctx.Err() != nil {
			t.Fatal("queued expiry ignored new activity")
		}
		time.Sleep(900 * time.Second)
		synctest.Wait()
		if context.Cause(ctx) != errExecutionIdleTimeout {
			t.Fatal("idle cause lost")
		}
	})
}

func TestExecutionHeaderWaitUsesIdleCause(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		account := executionTestAccount(t, personalKind, personalScope)
		tr, _ := NewHTTPTransport(personalProjectRoundTrip(func(r *http.Request) (*http.Response, error) { <-r.Context().Done(); return nil, r.Context().Err() }))
		executor := executionTestExecutor(t, account, tr)
		started := time.Now()
		failure := executor.Execute(context.Background(), account, executionTestRequest(t, "gemini", account, "gemini-header", true, nil), func(app.ExecutionEvent) error { return nil })
		if fact, _ := failure.Fact(); fact != app.ExecutionFailureAmbiguousTransport {
			t.Fatal(fact)
		}
		if elapsed := time.Since(started); elapsed != 900*time.Second {
			t.Fatalf("header wait=%v want=900s", elapsed)
		}
		assertSingleExecutionFailureObservation(t, executor.ExecutionObservations(), app.ExecutionFailureAmbiguousTransport, app.ExecutionObservationIdleTimeout)
	})
}

func TestExecutionColdWarmAndHeaderWaitComposite905s(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		account := executionTestAccount(t, personalKind, personalScope)
		tr, err := NewHTTPTransport(roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if strings.Contains(r.URL.String(), "loadCodeAssist") {
				return response(http.StatusOK, `{"cloudaicompanionProject":"personal-project"}`), nil
			}
			// Both cold warm discovery (5s) and model execution header wait (900s) block until context expiry.
			<-r.Context().Done()
			return nil, r.Context().Err()
		}))
		if err != nil {
			t.Fatal(err)
		}
		executor := executionTestExecutor(t, account, tr)
		started := time.Now()
		failure := executor.Execute(context.Background(), account, executionTestRequest(t, "gemini", account, "gemini-cold-header", true, nil), func(app.ExecutionEvent) error { return nil })
		if fact, _ := failure.Fact(); fact != app.ExecutionFailureAmbiguousTransport {
			t.Fatalf("fact=%s want=%s", fact, app.ExecutionFailureAmbiguousTransport)
		}
		if elapsed := time.Since(started); elapsed != 905*time.Second {
			t.Fatalf("cold composite wait=%v want=905s", elapsed)
		}
		assertSingleExecutionFailureObservation(t, executor.ExecutionObservations(), app.ExecutionFailureAmbiguousTransport, app.ExecutionObservationIdleTimeout)
	})
}

func assertSingleExecutionFailureObservation(t *testing.T, snapshot app.ExecutionObservationSnapshot, fact app.ExecutionFailureFact, stage app.ExecutionObservationStage) {
	t.Helper()
	var failures []app.ExecutionObservationCount
	for _, count := range snapshot.Counts {
		if count.Kind == app.ExecutionObservationInternalFailure {
			failures = append(failures, count)
		}
	}
	if fact == "" {
		if len(failures) != 0 {
			t.Fatalf("successful execution recorded failures: %+v", failures)
		}
		return
	}
	if len(failures) != 1 || failures[0].Fact != app.ExecutionObservationFact(fact) || failures[0].Stage != stage || failures[0].Count != 1 {
		t.Fatalf("want one %s/%s failure, got %+v", fact, stage, failures)
	}
}

func TestExecutionPostAndErrorBodyIdleRecordsExactlyOnce(t *testing.T) {
	for _, phase := range []string{"post_or_headers", "http_error_body"} {
		t.Run(phase, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				account := executionTestAccount(t, personalKind, personalScope)
				transport, err := NewHTTPTransport(personalProjectRoundTrip(func(r *http.Request) (*http.Response, error) {
					if phase == "post_or_headers" {
						<-r.Context().Done()
						return nil, r.Context().Err()
					}
					body := &timedExecutionBody{ctx: r.Context(), steps: []executionReadStep{{delay: 901 * time.Second, data: "{}"}}}
					return &http.Response{StatusCode: 400, Header: make(http.Header), Body: body}, nil
				}))
				if err != nil {
					t.Fatal(err)
				}
				executor := executionTestExecutor(t, account, transport)
				failure := executor.Execute(context.Background(), account, executionTestRequest(t, "gemini", account, "gemini-post-timeout", true, nil), func(app.ExecutionEvent) error { return nil })
				if fact, _ := failure.Fact(); fact != app.ExecutionFailureAmbiguousTransport {
					t.Fatal(fact)
				}
				assertSingleExecutionFailureObservation(t, executor.ExecutionObservations(), app.ExecutionFailureAmbiguousTransport, app.ExecutionObservationIdleTimeout)
			})
		})
	}
}

type delayedCloseExecutionBody struct {
	io.ReadCloser
	delay time.Duration
}

func (body delayedCloseExecutionBody) Close() error {
	time.Sleep(body.delay)
	return body.ReadCloser.Close()
}

func TestSuccessfulExecutionDoesNotRecordLateCleanupIdle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		account := executionTestAccount(t, personalKind, personalScope)
		transport, err := NewHTTPTransport(personalProjectRoundTrip(func(*http.Request) (*http.Response, error) {
			body := delayedCloseExecutionBody{io.NopCloser(strings.NewReader(toolTestFrame(`{"text":"done"}`, "STOP"))), 901 * time.Second}
			return &http.Response{StatusCode: 200, Header: make(http.Header), Body: body}, nil
		}))
		if err != nil {
			t.Fatal(err)
		}
		executor := executionTestExecutor(t, account, transport)
		failure := executor.Execute(context.Background(), account, executionTestRequest(t, "gemini", account, "gemini-cleanup", true, nil), func(app.ExecutionEvent) error { return nil })
		if _, failed := failure.Fact(); failed {
			t.Fatal("late cleanup changed successful result")
		}
		assertSingleExecutionFailureObservation(t, executor.ExecutionObservations(), "", "")
	})
}

func TestExecutionWatchdogTinyIdleInitializationRace(t *testing.T) {
	for range 256 {
		ctx, cancel := context.WithCancelCause(context.Background())
		watchdog := newExecutionWatchdog(cancel, time.Nanosecond)
		watchdog.activity()
		<-ctx.Done()
		watchdog.stop()
		if context.Cause(ctx) != errExecutionIdleTimeout {
			t.Fatal("idle cause lost")
		}
		cancel(nil)
	}
}

func TestExecutionWatchdogLazyRearmAcrossActivityBursts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancelCause(context.Background())
		defer cancel(nil)
		started := time.Now()
		watchdog := newExecutionWatchdog(cancel, 900*time.Second)
		defer watchdog.stop()

		time.Sleep(400 * time.Second)
		watchdog.activity()
		time.Sleep(400 * time.Second)
		watchdog.activity() // last activity at t=800s

		// Initial timer fires naturally at t=900s and lazily rearms for 800s.
		time.Sleep(100 * time.Second)
		synctest.Wait()
		if ctx.Err() != nil {
			t.Fatal("initial expiry cancelled active stream instead of lazy rearm")
		}

		// Still within the 900s window from t=800s at t=1699s.
		time.Sleep(799 * time.Second)
		synctest.Wait()
		if ctx.Err() != nil {
			t.Fatal("watchdog expired before full idle window elapsed")
		}

		// Exact expiry at t=1700s (800s + 900s).
		time.Sleep(time.Second)
		synctest.Wait()
		if context.Cause(ctx) != errExecutionIdleTimeout {
			t.Fatalf("cause = %v, want idle timeout", context.Cause(ctx))
		}
		if elapsed := time.Since(started); elapsed != 1700*time.Second {
			t.Fatalf("elapsed = %v, want 1700s", elapsed)
		}
	})
}

func TestExecutionWatchdogNonPositiveIdle(t *testing.T) {
	for _, tc := range []struct {
		name string
		idle time.Duration
	}{
		{name: "zero_idle", idle: 0},
		{name: "negative_idle", idle: -time.Second},
		{name: "min_int64_idle", idle: math.MinInt64},
	} {
		t.Run(tc.name+"_synctest", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancelCause(context.Background())
				defer cancel(nil)
				watchdog := newExecutionWatchdog(cancel, tc.idle)
				defer watchdog.stop()
				watchdog.activity()
				synctest.Wait()
				if context.Cause(ctx) != errExecutionIdleTimeout {
					t.Fatalf("cause = %v, want idle timeout", context.Cause(ctx))
				}
			})
		})

		t.Run(tc.name+"_concurrent_activity", func(t *testing.T) {
			for range 64 {
				ctx, cancel := context.WithCancelCause(context.Background())
				watchdog := newExecutionWatchdog(cancel, tc.idle)
				var wg sync.WaitGroup
				wg.Add(1)
				go func() {
					defer wg.Done()
					for range 16 {
						watchdog.activity()
					}
				}()
				<-ctx.Done()
				wg.Wait()
				watchdog.stop()
				if context.Cause(ctx) != errExecutionIdleTimeout {
					t.Fatalf("cause = %v, want idle timeout", context.Cause(ctx))
				}
				cancel(nil)
			}
		})
	}
}
