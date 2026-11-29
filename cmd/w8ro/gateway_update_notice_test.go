package main

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/abenzerps/w8ro/internal/update"
	"github.com/abenzerps/w8ro/internal/version"
)

func TestGatewayUpdateNoticeSeesBackgroundChangesWithoutRestart(t *testing.T) {
	home := noticeHome(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var now, requests atomic.Int64
	now.Store(1793577600)
	updater := &update.Updater{Home: home, Version: "v1.4.2", Now: func() time.Time { return time.Unix(now.Load(), 0) }, Do: func(*http.Request) (*http.Response, error) {
		requests.Add(1)
		return nil, errors.New("SENTINEL_CHANNEL_UNAVAILABLE")
	}}
	checked := make(chan int64, 1)
	resume := make(chan struct{})
	lifecycle, ok := newGatewayUpdateNoticeLifecycle(func(ctx context.Context) time.Duration {
		next := updater.RefreshChannel(ctx)
		checked <- requests.Load()
		return next
	}, func(ctx context.Context, _ time.Duration) bool {
		select {
		case <-resume:
			return true
		case <-ctx.Done():
			return false
		}
	}, nil)
	if !ok || !lifecycle.start(ctx) {
		t.Fatal("gateway update lifecycle failed to start")
	}
	defer lifecycle.stop()
	await := func(want int64) {
		t.Helper()
		select {
		case got := <-checked:
			if got != want {
				t.Fatalf("requests = %d, want %d", got, want)
			}
		case <-ctx.Done():
			t.Fatal("gateway did not reevaluate preference")
		}
	}
	await(1)
	stamp := filepath.Join(home, ".w8ro", "product-channel-check.json")
	before, err := os.ReadFile(stamp)
	if err != nil {
		t.Fatal(err)
	}
	if err := update.SetBackgroundChecks(ctx, home, false); err != nil {
		t.Fatal(err)
	}
	now.Add(int64((24 * time.Hour) / time.Second))
	select {
	case resume <- struct{}{}:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	await(1)
	after, err := os.ReadFile(stamp)
	if err != nil || string(before) != string(after) {
		t.Fatal("disabled turn changed stamp", err)
	}
	if err := update.SetBackgroundChecks(ctx, home, true); err != nil {
		t.Fatal(err)
	}
	select {
	case resume <- struct{}{}:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	await(2)
}

func noticeHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, ".w8ro"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(home, ".w8ro"), 0o700); err != nil {
		t.Fatal(err)
	}
	return home
}

func TestGatewayUpdateNoticeLifecycleChecksThenWaits(t *testing.T) {
	checks := make(chan struct{}, 4)
	waits := make(chan time.Duration, 4)
	lifecycle, ok := newGatewayUpdateNoticeLifecycle(
		func(context.Context) time.Duration {
			checks <- struct{}{}
			return time.Hour
		},
		func(ctx context.Context, interval time.Duration) bool {
			waits <- interval
			<-ctx.Done()
			return false
		},
		nil,
	)
	if !ok {
		t.Fatal("lifecycle rejected")
	}
	if !lifecycle.start(context.Background()) {
		t.Fatal("start failed")
	}
	if lifecycle.start(context.Background()) {
		t.Fatal("second start accepted")
	}
	select {
	case <-checks:
	case <-time.After(5 * time.Second):
		t.Fatal("initial check did not run")
	}
	select {
	case interval := <-waits:
		if interval != time.Hour {
			t.Fatalf("wait = %s", interval)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("wait did not start")
	}
	stopDone := make(chan struct{})
	go func() {
		lifecycle.stop()
		close(stopDone)
	}()
	select {
	case <-stopDone:
	case <-time.After(5 * time.Second):
		t.Fatal("stop did not join")
	}
	lifecycle.stop()
	if lifecycle.start(context.Background()) {
		t.Fatal("restart accepted after stop")
	}
}

func TestGatewayUpdateNoticeLifecycleClampsWait(t *testing.T) {
	for _, returned := range []time.Duration{0, -time.Second, 72 * time.Hour} {
		recorded := make(chan time.Duration, 1)
		released := make(chan struct{})
		lifecycle, ok := newGatewayUpdateNoticeLifecycle(
			func(context.Context) time.Duration { return returned },
			func(ctx context.Context, interval time.Duration) bool {
				recorded <- interval
				<-released
				return false
			},
			nil,
		)
		if !ok {
			t.Fatal("lifecycle rejected")
		}
		if !lifecycle.start(context.Background()) {
			t.Fatal("start failed")
		}
		select {
		case interval := <-recorded:
			if interval != gatewayUpdateNoticePollInterval {
				t.Fatalf("returned %s clamped to %s", returned, interval)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("wait did not start")
		}
		close(released)
		lifecycle.stop()
	}
}

func TestWaitGatewayUpdateNoticeInterval(t *testing.T) {
	canceledContext := func() context.Context {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		return ctx
	}
	for _, test := range []struct {
		name        string
		context     func() context.Context
		interval    time.Duration
		wantElapsed time.Duration
	}{
		{"nil context", func() context.Context { return nil }, time.Millisecond, 0},
		{"canceled context", canceledContext, time.Millisecond, 0},
		{"zero interval", context.Background, 0, 0},
		{"negative interval", context.Background, -time.Nanosecond, 0},
		{"above one hour", context.Background, time.Hour + time.Nanosecond, 0},
		{"exactly one hour", context.Background, time.Hour, time.Hour},
		{"short interval", context.Background, time.Millisecond, time.Millisecond},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				got := waitGatewayUpdateNoticeInterval(test.context(), test.interval)
				want := test.wantElapsed > 0
				if elapsed := time.Since(start); got != want || elapsed != test.wantElapsed {
					t.Fatalf("wait = (%t, %s), want (%t, %s)", got, elapsed, want, test.wantElapsed)
				}
			})
		})
	}
}

func TestGatewayUpdateNoticeLifecyclePollsWallClockHourly(t *testing.T) {
	start := time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC)
	now := start
	var mu sync.Mutex
	requestTimes := make([]time.Time, 0, 2)
	home := noticeHome(t)
	updater := &update.Updater{
		Home: home, Version: "v1.4.2", Platform: "darwin/arm64",
		Now: func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return now
		},
		Do: func(*http.Request) (*http.Response, error) {
			mu.Lock()
			defer mu.Unlock()
			requestTimes = append(requestTimes, now)
			return nil, errors.New("SENTINEL_CHANNEL_UNAVAILABLE")
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	writeCheckStampForTest(t, home, start, update.Channel())
	finished := make(chan struct{})
	wakeups := 0
	lifecycle, ok := newGatewayUpdateNoticeLifecycle(
		updater.RefreshChannel,
		func(ctx context.Context, interval time.Duration) bool {
			mu.Lock()
			defer mu.Unlock()
			if interval <= 0 || interval > gatewayUpdateNoticePollInterval {
				t.Errorf("wait = %s", interval)
			}
			if elapsed := now.Sub(start); elapsed < update.NotificationInterval && len(requestTimes) != 0 {
				t.Errorf("request before the interval at %s", elapsed)
			}
			now = now.Add(interval)
			wakeups++
			if wakeups >= 30 {
				close(finished)
				return false
			}
			return true
		},
		nil,
	)
	if !ok {
		t.Fatal("lifecycle rejected")
	}
	if !lifecycle.start(ctx) {
		t.Fatal("start failed")
	}
	select {
	case <-finished:
	case <-time.After(30 * time.Second):
		t.Fatal("lifecycle did not finish its hourly wakeups")
	}
	lifecycle.stop()
	mu.Lock()
	defer mu.Unlock()
	if len(requestTimes) != 1 {
		t.Fatalf("requests = %d", len(requestTimes))
	}
	if requestTimes[0] != start.Add(update.NotificationInterval) {
		t.Fatalf("request at %s, want %s", requestTimes[0].Sub(start), update.NotificationInterval)
	}
}

func writeCheckStampForTest(t *testing.T, home string, at time.Time, channel string) {
	t.Helper()
	raw := "{\n  \"schema\": 1,\n  \"channel\": \"" + channel + "\",\n  \"checked_at\": " + strconv.FormatInt(at.Unix(), 10) + "\n}\n"
	if err := os.WriteFile(filepath.Join(home, ".w8ro", "product-channel-check.json"), []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestGatewayUpdateNoticeLifecycleStopJoinsBlockedCheck(t *testing.T) {
	entered := make(chan struct{})
	var once sync.Once
	lifecycle, ok := newGatewayUpdateNoticeLifecycle(
		func(ctx context.Context) time.Duration {
			once.Do(func() { close(entered) })
			<-ctx.Done()
			return update.NotificationInterval
		},
		func(context.Context, time.Duration) bool { return false },
		nil,
	)
	if !ok {
		t.Fatal("lifecycle rejected")
	}
	if !lifecycle.start(context.Background()) {
		t.Fatal("start failed")
	}
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("check did not start")
	}
	started := time.Now()
	lifecycle.stop()
	if elapsed := time.Since(started); elapsed > gatewayShutdownTimeout {
		t.Fatalf("stop took %s", elapsed)
	}
}

func TestGatewayUpdateNoticeCancelsInFlightRequest(t *testing.T) {
	home := noticeHome(t)
	entered := make(chan struct{})
	var once sync.Once
	updater := &update.Updater{
		Home: home, Version: "v1.4.2", Platform: "darwin/arm64",
		Now: func() time.Time { return time.Now() },
		Do: func(request *http.Request) (*http.Response, error) {
			once.Do(func() { close(entered) })
			<-request.Context().Done()
			return nil, request.Context().Err()
		},
	}
	lifecycle, ok := newGatewayUpdateNoticeLifecycle(
		updater.RefreshChannel,
		func(ctx context.Context, interval time.Duration) bool {
			<-ctx.Done()
			return false
		},
		nil,
	)
	if !ok {
		t.Fatal("lifecycle rejected")
	}
	if !lifecycle.start(context.Background()) {
		t.Fatal("start failed")
	}
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("request did not start")
	}
	started := time.Now()
	lifecycle.stop()
	if elapsed := time.Since(started); elapsed > gatewayShutdownTimeout {
		t.Fatalf("stop took %s", elapsed)
	}
}

func TestGatewayUpdateNoticeLifecycleRejectsInvalidConstruction(t *testing.T) {
	if _, ok := newGatewayUpdateNoticeLifecycle(nil, nil, nil); ok {
		t.Fatal("nil check accepted")
	}
	lifecycle, ok := newGatewayUpdateNoticeLifecycle(func(context.Context) time.Duration {
		return update.NotificationInterval
	}, nil, nil)
	if !ok || lifecycle.wait == nil {
		t.Fatal("default wait missing")
	}
	var nilLifecycle *gatewayUpdateNoticeLifecycle
	if nilLifecycle.start(context.Background()) {
		t.Fatal("nil lifecycle started")
	}
	nilLifecycle.stop()
	if lifecycle.start(nil) {
		t.Fatal("nil parent started")
	}
}

func TestGatewayServeRuntimeBindsUpdateNoticeLifecycle(t *testing.T) {
	home := t.TempDir()
	input := productionGatewayCompositionInput(context.Background(), home, nil)
	if input.updateNoticeCheck == nil || input.updateNoticeWaitFn == nil {
		t.Fatal("production input lost the update notice lifecycle")
	}
	lifecycle, ok := newGatewayUpdateNoticeLifecycle(
		func(context.Context) time.Duration { return update.NotificationInterval },
		func(context.Context, time.Duration) bool { return false },
		nil,
	)
	if !ok {
		t.Fatal("lifecycle rejected")
	}
	runtime := &gatewayServeRuntime{updateNoticeLifecycle: lifecycle}
	if err := runtime.startUpdateNotice(context.Background()); err != nil {
		t.Fatal(err)
	}
	lifecycle.stop()
	empty := &gatewayServeRuntime{}
	if err := empty.startUpdateNotice(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := empty.startUpdateNotice(nil); err == nil {
		t.Fatal("nil context accepted")
	}
}

func TestGatewayUpdateNoticeRequestDoesNotRunInTests(t *testing.T) {
	calls := 0
	checked := make(chan struct{})
	check := func(context.Context) time.Duration {
		calls++
		if calls == 1 {
			close(checked)
		}
		return update.NotificationInterval
	}
	lifecycle, ok := newGatewayUpdateNoticeLifecycle(check, func(context.Context, time.Duration) bool {
		return false
	}, nil)
	if !ok {
		t.Fatal("lifecycle rejected")
	}
	if !lifecycle.start(context.Background()) {
		t.Fatal("start failed")
	}
	t.Cleanup(lifecycle.stop)
	select {
	case <-checked:
	case <-time.After(5 * time.Second):
		t.Fatal("lifecycle never checked for an update")
	}
	lifecycle.stop()
	if calls != 1 {
		t.Fatalf("calls = %d", calls)
	}
}

func TestGatewayUpdateNoticeProductionCheckerIsOfflineInDevelopment(t *testing.T) {
	if version.Product() != "v0.0.0-dev" {
		t.Skip("release build has real update behavior")
	}
	home := noticeHome(t)
	check := gatewayUpdateNoticeCheck(home, time.Now)
	if check == nil {
		t.Fatal("missing checker")
	}
	// The development build never reads the network and never writes a stamp.
	if next := check(context.Background()); next != update.NotificationInterval {
		t.Fatalf("next = %s", next)
	}
	if _, err := os.Lstat(filepath.Join(home, ".w8ro", "product-channel-check.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("development check wrote a stamp: %v", err)
	}
}

func TestGatewayUpdateNoticeLifecyclePanicExitsCleanlyAndLogsWithoutSecrets(t *testing.T) {
	sentinels := []string{
		"SENTINEL_UPDATE_PANIC_TOKEN",
		"sentinel-user@example.invalid",
		"/Users/sentinel/private/state.json",
		"SENTINEL_PROVIDER_BODY",
	}
	for _, panicVal := range []any{
		"SENTINEL_UPDATE_PANIC_TOKEN",
		errors.New(strings.Join(sentinels, " ")),
	} {
		buf := newLockedLogBuffer()
		var calls atomic.Int32
		lifecycle, ok := newGatewayUpdateNoticeLifecycle(
			func(context.Context) time.Duration {
				calls.Add(1)
				panic(panicVal)
			},
			func(context.Context, time.Duration) bool {
				t.Error("wait must not be called after panic")
				return true
			},
			newServiceLogger(buf),
		)
		if !ok || !lifecycle.start(context.Background()) {
			t.Fatal("lifecycle failed to start")
		}
		stopDone := make(chan struct{})
		go func() {
			lifecycle.stop()
			close(stopDone)
		}()
		select {
		case <-stopDone:
		case <-time.After(2 * time.Second):
			t.Fatal("stop deadlocked after update notice panic")
		}
		if calls.Load() != 1 {
			t.Fatalf("update notice restarted after panic: calls=%d", calls.Load())
		}
		buf.waitWrites(t, 1)
		lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
		if len(lines) != 1 {
			t.Fatalf("expected 1 log line, got %d: %q", len(lines), buf.String())
		}
		for _, want := range []string{
			"level=ERROR",
			"msg=gateway_update_notice_panic",
			"component=update_notice",
		} {
			if !strings.Contains(lines[0], want) {
				t.Fatalf("log line missing %q: %s", want, lines[0])
			}
		}
		for _, secret := range sentinels {
			if strings.Contains(lines[0], secret) {
				t.Fatalf("log line leaked sentinel %q: %s", secret, lines[0])
			}
		}
	}
}

func TestGatewayUpdateNoticeBlockedLogWriterDoesNotBlockStop(t *testing.T) {
	writer := &cmdBlockingLogWriter{started: make(chan struct{}), release: make(chan struct{})}
	defer close(writer.release)

	lifecycle, ok := newGatewayUpdateNoticeLifecycle(
		func(context.Context) time.Duration {
			panic("SENTINEL_UPDATE_PANIC")
		},
		func(context.Context, time.Duration) bool { return false },
		newServiceLogger(writer),
	)
	if !ok || !lifecycle.start(context.Background()) {
		t.Fatal("update notice lifecycle did not start")
	}
	select {
	case <-writer.started:
	case <-time.After(2 * time.Second):
		t.Fatal("update notice panic log write did not start")
	}
	stopDone := make(chan struct{})
	go func() {
		lifecycle.stop()
		close(stopDone)
	}()
	select {
	case <-stopDone:
	case <-time.After(2 * time.Second):
		t.Fatal("update notice stop blocked behind log write")
	}
}

func TestGatewayUpdateNoticeStopContextBoundsStuckWorker(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	lifecycle, ok := newGatewayUpdateNoticeLifecycle(
		func(context.Context) time.Duration {
			close(entered)
			<-release
			return time.Hour
		},
		func(context.Context, time.Duration) bool { return false },
		newServiceLogger(nil),
	)
	if !ok || !lifecycle.start(context.Background()) {
		t.Fatal("update notice lifecycle did not start")
	}
	select {
	case <-entered:
	case <-time.After(time.Second):
		close(release)
		t.Fatal("update notice worker did not start")
	}

	shortCtx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := lifecycle.stopContext(shortCtx); !errors.Is(err, context.DeadlineExceeded) {
		close(release)
		t.Fatalf("stopContext on stuck worker = %v, want context.DeadlineExceeded", err)
	}

	close(release)
	if err := lifecycle.stopContext(context.Background()); err != nil {
		t.Fatalf("stopContext after unblock = %v, want nil", err)
	}
	canceledCtx, cancelDone := context.WithCancel(context.Background())
	cancelDone()
	if err := lifecycle.stopContext(canceledCtx); err != nil {
		t.Fatalf("stopContext after completion with canceled ctx = %v, want nil", err)
	}
}
