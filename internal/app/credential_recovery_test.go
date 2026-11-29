package app

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/core/accounts"
)

func TestCredentialCacheReservesSixtySeconds(t *testing.T) {
	for _, lifetime := range []time.Duration{0, 30 * time.Second, time.Minute, 61 * time.Second, time.Hour} {
		account := credentialLifecycleAccount(t, "cache-margin")
		refresher := &credentialLifecycleRefresher{token: []byte("SENTINEL_ACCESS_TOKEN"), lifetime: lifetime}
		clock := &lockedClock{now: runtimeChatTime()}
		lifecycle := credentialLifecycleFixture(t, credentialLifecycleRepositoryFixture(account), refresher, clock.Now)
		t.Cleanup(lifecycle.Dispose)
		consume := func(context.Context, accounts.Account, accounts.Generation, []byte) error { return nil }
		for index := 0; index < 2; index++ {
			if err := lifecycle.UseCredential(t.Context(), account.ID, consume); err != nil {
				t.Fatal(err)
			}
		}
		want := 2
		if lifetime > time.Minute {
			want = 1
		}
		if calls, _, _ := refresher.counts(); calls != want {
			t.Fatalf("lifetime=%v refreshes=%d want=%d", lifetime, calls, want)
		}
		if lifetime == 61*time.Second {
			clock.Set(runtimeChatTime().Add(time.Second))
			if err := lifecycle.UseCredential(t.Context(), account.ID, consume); err != nil {
				t.Fatal(err)
			}
			if calls, _, _ := refresher.counts(); calls != 2 {
				t.Fatal("exact safety boundary reused token")
			}
		}
	}
}

func TestCredentialCancelledWaiterReleasesParticipant(t *testing.T) {
	account := credentialLifecycleAccount(t, "cancel-waiter")
	refresher := &credentialLifecycleRefresher{token: []byte("SENTINEL_ACCESS_TOKEN"), started: make(chan struct{}), release: make(chan struct{})}
	lifecycle := credentialLifecycleFixture(t, credentialLifecycleRepositoryFixture(account), refresher, func() time.Time { return runtimeChatTime() })
	defer lifecycle.Dispose()
	consume := func(context.Context, accounts.Account, accounts.Generation, []byte) error { return nil }
	leader := make(chan error, 1)
	go func() { leader <- lifecycle.UseCredential(t.Context(), account.ID, consume) }()
	<-refresher.started
	ctx, cancel := context.WithCancel(t.Context())
	waiter := make(chan error, 1)
	go func() { waiter <- lifecycle.UseCredential(ctx, account.ID, consume) }()
	waitForParticipants(t, lifecycle, 2)
	cancel()
	if err := <-waiter; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	waitForParticipants(t, lifecycle, 1)
	close(refresher.release)
	if err := <-leader; err != nil {
		t.Fatal(err)
	}
	lifecycle.mu.Lock()
	defer lifecycle.mu.Unlock()
	if len(lifecycle.flights) != 0 {
		t.Fatal("cancelled participant retained flight")
	}
}

func TestCredentialCancelledLeaderDoesNotPoisonLiveWaiter(t *testing.T) {
	account := credentialLifecycleAccount(t, "cancel-leader")
	refresher := &credentialLifecycleRefresher{token: []byte("SENTINEL_ACCESS_TOKEN"), lifetime: time.Hour, started: make(chan struct{}), release: make(chan struct{})}
	lifecycle := credentialLifecycleFixture(t, credentialLifecycleRepositoryFixture(account), refresher, func() time.Time { return runtimeChatTime() })
	defer lifecycle.Dispose()
	var consumerCalls atomic.Int32
	consume := func(context.Context, accounts.Account, accounts.Generation, []byte) error {
		consumerCalls.Add(1)
		return nil
	}
	ctx, cancel := context.WithCancel(t.Context())
	leader, waiter := make(chan error, 1), make(chan error, 1)
	go func() { leader <- lifecycle.UseCredential(ctx, account.ID, consume) }()
	<-refresher.started
	go func() { waiter <- lifecycle.UseCredential(t.Context(), account.ID, consume) }()
	waitForParticipants(t, lifecycle, 2)
	cancel()
	if err := <-leader; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	waitForRefreshCalls(t, refresher, 2)
	close(refresher.release)
	if err := <-waiter; err != nil {
		t.Fatal(err)
	}
	if consumerCalls.Load() != 1 {
		t.Fatal("live waiter consumer replayed after leader cancellation")
	}
}

func TestCredentialOldRejectionCannotEvictNewLeaseEvenWithIdenticalToken(t *testing.T) {
	account := credentialLifecycleAccount(t, "lease-rejection")
	refresher := &credentialLifecycleRefresher{token: []byte("SENTINEL_IDENTICAL_TOKEN"), lifetime: time.Hour}
	lifecycle := credentialLifecycleFixture(t, credentialLifecycleRepositoryFixture(account), refresher, func() time.Time { return runtimeChatTime() })
	defer lifecycle.Dispose()
	oldBorrow, release := make(chan struct{}), make(chan struct{})
	oldDone := make(chan error, 1)
	go func() {
		oldDone <- lifecycle.UseCredential(t.Context(), account.ID, func(context.Context, accounts.Account, accounts.Generation, []byte) error {
			close(oldBorrow)
			<-release
			return ErrCredentialRejected
		})
	}()
	<-oldBorrow
	err := lifecycle.UseCredential(t.Context(), account.ID, func(context.Context, accounts.Account, accounts.Generation, []byte) error {
		return ErrCredentialRejected
	})
	if !errors.Is(err, ErrCredentialRejected) {
		t.Fatal(err)
	}
	consume := func(context.Context, accounts.Account, accounts.Generation, []byte) error { return nil }
	if err := lifecycle.UseCredential(t.Context(), account.ID, consume); err != nil {
		t.Fatal(err)
	}
	close(release)
	if err := <-oldDone; !errors.Is(err, ErrCredentialRejected) {
		t.Fatal(err)
	}
	if err := lifecycle.UseCredential(t.Context(), account.ID, consume); err != nil {
		t.Fatal(err)
	}
	if calls, _, _ := refresher.counts(); calls != 2 {
		t.Fatalf("stale rejection refreshed new lease: %d", calls)
	}
}

func TestConcurrentCredentialRejectionsShareOneFreshFlight(t *testing.T) {
	account := credentialLifecycleAccount(t, "coalesced-rejection")
	refresher := &credentialLifecycleRefresher{token: []byte("SENTINEL_ACCESS_TOKEN"), lifetime: time.Hour}
	lifecycle := credentialLifecycleFixture(t, credentialLifecycleRepositoryFixture(account), refresher, func() time.Time { return runtimeChatTime() })
	defer lifecycle.Dispose()
	consume := func(context.Context, accounts.Account, accounts.Generation, []byte) error { return nil }
	if err := lifecycle.UseCredential(t.Context(), account.ID, consume); err != nil {
		t.Fatal(err)
	}
	const callers = 12
	entered := make(chan struct{}, callers)
	reject := make(chan struct{})
	results := make(chan error, callers)
	for index := 0; index < callers; index++ {
		go func() {
			results <- lifecycle.UseCredential(t.Context(), account.ID, func(context.Context, accounts.Account, accounts.Generation, []byte) error {
				entered <- struct{}{}
				<-reject
				return ErrCredentialRejected
			})
		}()
	}
	for index := 0; index < callers; index++ {
		<-entered
	}
	close(reject)
	for index := 0; index < callers; index++ {
		if err := <-results; !errors.Is(err, ErrCredentialRejected) {
			t.Fatal(err)
		}
	}
	refresher.mu.Lock()
	refresher.startedOnce = sync.Once{}
	refresher.started = make(chan struct{})
	refresher.release = make(chan struct{})
	refresher.mu.Unlock()
	for index := 0; index < callers; index++ {
		go func() { results <- lifecycle.UseCredential(t.Context(), account.ID, consume) }()
	}
	<-refresher.started
	waitForParticipants(t, lifecycle, callers)
	close(refresher.release)
	for index := 0; index < callers; index++ {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	if calls, _, _ := refresher.counts(); calls != 2 {
		t.Fatal("rejections did not coalesce refresh")
	}
}

type pausedCredentialCommit struct {
	StateRepository
	committed, release chan struct{}
}

func (repository *pausedCredentialCommit) Commit(ctx context.Context, request CommitRequest) (CommitResult, error) {
	result, err := repository.StateRepository.Commit(ctx, request)
	close(repository.committed)
	select {
	case <-repository.release:
	case <-ctx.Done():
	}
	return result, err
}

func TestCredentialRotationWaiterAfterCommitJoinsOriginalFlight(t *testing.T) {
	account := credentialLifecycleAccount(t, "rotation-commit-window")
	repository := credentialLifecycleRepositoryFixture(account)
	refresher := &credentialLifecycleRefresher{token: []byte("SENTINEL_ACCESS_TOKEN"), replacement: []byte("SENTINEL_REPLACEMENT_REFRESH"), lifetime: time.Hour}
	lifecycle := credentialLifecycleFixture(t, repository, refresher, func() time.Time { return runtimeChatTime() })
	defer lifecycle.Dispose()
	paused := &pausedCredentialCommit{StateRepository: repository, committed: make(chan struct{}), release: make(chan struct{})}
	lifecycle.repository = paused
	consume := func(_ context.Context, current accounts.Account, generation accounts.Generation, _ []byte) error {
		if current.CredentialGeneration != generation || generation.Uint64() != 2 {
			return errors.New("generation_mismatch")
		}
		return nil
	}
	results := make(chan error, 2)
	go func() { results <- lifecycle.UseCredential(t.Context(), account.ID, consume) }()
	<-paused.committed
	go func() { results <- lifecycle.UseCredential(t.Context(), account.ID, consume) }()
	waitForParticipants(t, lifecycle, 2)
	close(paused.release)
	for index := 0; index < 2; index++ {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	if calls, _, _ := refresher.counts(); calls != 1 {
		t.Fatal("post-commit waiter started duplicate refresh")
	}
}

func TestCompletedFlightCannotBypassTokenSafetyMarginForNewBorrower(t *testing.T) {
	account := credentialLifecycleAccount(t, "completed-flight-expiry")
	refresher := &credentialLifecycleRefresher{token: []byte("SENTINEL_ACCESS_TOKEN"), lifetime: 2 * time.Minute}
	clock := &lockedClock{now: runtimeChatTime()}
	lifecycle := credentialLifecycleFixture(t, credentialLifecycleRepositoryFixture(account), refresher, clock.Now)
	defer lifecycle.Dispose()
	consume := func(context.Context, accounts.Account, accounts.Generation, []byte) error { return nil }
	if err := lifecycle.UseCredential(t.Context(), account.ID, consume); err != nil {
		t.Fatal(err)
	}
	key := credentialCacheKey{accountID: account.ID.String(), generation: account.CredentialGeneration.Uint64()}
	// Model a completed flight whose last original waiter has not resumed yet.
	lifecycle.mu.Lock()
	old := lifecycle.cache[key].lease
	old.participants = 1
	old.token = []byte("SENTINEL_ACCESS_TOKEN")
	lifecycle.flights[key] = old
	lifecycle.mu.Unlock()
	defer lifecycle.releaseFlightParticipant(key, old)
	clock.Set(runtimeChatTime().Add(time.Minute))
	if err := lifecycle.UseCredential(t.Context(), account.ID, consume); err != nil {
		t.Fatal(err)
	}
	if calls, _, _ := refresher.counts(); calls != 2 {
		t.Fatal("completed flight reused token inside safety margin")
	}
}

func TestCredentialWaiterConsumerContextErrorIsReturnedWithoutReplay(t *testing.T) {
	for _, want := range []error{context.Canceled, context.DeadlineExceeded, errors.Join(context.DeadlineExceeded, errors.New("SENTINEL_CONSUMER_ERROR"))} {
		account := credentialLifecycleAccount(t, "waiter-consumer-error")
		refresher := &credentialLifecycleRefresher{token: []byte("SENTINEL_ACCESS_TOKEN"), lifetime: time.Hour, started: make(chan struct{}), release: make(chan struct{})}
		lifecycle := credentialLifecycleFixture(t, credentialLifecycleRepositoryFixture(account), refresher, func() time.Time { return runtimeChatTime() })
		leader, waiter := make(chan error, 1), make(chan error, 1)
		go func() {
			leader <- lifecycle.UseCredential(t.Context(), account.ID, func(context.Context, accounts.Account, accounts.Generation, []byte) error { return nil })
		}()
		<-refresher.started
		calls := 0
		go func() {
			waiter <- lifecycle.UseCredential(t.Context(), account.ID, func(context.Context, accounts.Account, accounts.Generation, []byte) error { calls++; return want })
		}()
		waitForParticipants(t, lifecycle, 2)
		close(refresher.release)
		if err := <-waiter; err != want || calls != 1 {
			t.Fatalf("consumer result/replay mismatch: err=%v calls=%d", err, calls)
		}
		if err := <-leader; err != nil {
			t.Fatal(err)
		}
		if refreshes, _, _ := refresher.counts(); refreshes != 1 {
			t.Fatal("consumer error opened refresh flight")
		}
		lifecycle.Dispose()
	}
}
