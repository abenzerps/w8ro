package quota_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	"github.com/abenzerps/w8ro/internal/core/models"
	"github.com/abenzerps/w8ro/internal/localfs"
	"github.com/abenzerps/w8ro/internal/quota"
)

func TestServingQuotaUnreadableFallbackAndCorruptRebuild(t *testing.T) {
	t.Run("unreadable target latches fallback without mutation", func(t *testing.T) {
		repository, root, checker := setupTestRepository(t)
		path := filepath.Join(root, "quota.json")
		original := []byte("SENTINEL_CORRUPT_QUOTA{{{")
		if err := os.WriteFile(path, original, 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, 0200); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(path, 0600) })
		before, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		serving := quota.NewServingRepository(repository)
		for index := 0; index < 2; index++ {
			snapshot, err := serving.Load(t.Context())
			if err != nil || snapshot.Validate() != nil || snapshot.Revision != 0 || len(snapshot.Owners) != 0 {
				t.Fatal("quota fallback unavailable")
			}
		}
		if !serving.FallbackActive() {
			t.Fatal("expected unreadable quota to latch fallback")
		}
		if _, err := serving.Commit(t.Context(), app.QuotaCommitRequest{}); !errors.Is(err, quota.ErrQuotaUnavailable) {
			t.Fatal("fallback allowed write")
		}
		after, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if before.Mode() != after.Mode() || !before.ModTime().Equal(after.ModTime()) || !os.SameFile(before, after) {
			t.Fatal("fallback mutated quota file")
		}
		if err := os.Chmod(path, 0600); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(data, original) {
			t.Fatal("quota bytes changed")
		}
		snapshot := serving.ExecutionObservations()
		if snapshot.Validate() != nil || len(snapshot.Counts) != 1 || snapshot.Counts[0].Count != 1 {
			t.Fatal("fallback not observed")
		}
		// Once permissions are restored, ordinary Commit on the underlying repository rebuilds it.
		timestamp, _ := accounts.ParseTimestamp("2026-07-25T20:00:00Z")
		envelope := app.QuotaOwnerEnvelope{ProviderID: checker.acc.ProviderID, AccountID: checker.acc.AccountID, CredentialGeneration: checker.acc.CredentialGeneration, CapturedAt: timestamp, Freshness: models.FreshnessFresh, Buckets: []app.QuotaBucketRow{}}
		if _, err := repository.Commit(deadlineContext(t), app.QuotaCommitRequest{
			ExpectedRevision: 0,
			Envelope:         envelope,
			OwnerPreconditions: []app.QuotaOwnerPrecondition{{
				ProviderID: envelope.ProviderID, AccountID: envelope.AccountID,
				ExpectedPresence: false,
			}},
		}); err != nil {
			t.Fatal(err)
		}
		if loaded, err := repository.Load(t.Context()); err != nil || loaded.Revision < app.CacheRebuildRevisionMin || loaded.Revision >= app.CacheRebuildRevisionMin<<1 {
			t.Fatalf("rebuild failed: %#v, %v", loaded, err)
		}
		if _, err := serving.Commit(t.Context(), app.QuotaCommitRequest{}); !errors.Is(err, quota.ErrQuotaUnavailable) {
			t.Fatal("runtime write latch reopened")
		}
	})

	t.Run("corrupt content loads empty without latching fallback and rebuilds on commit", func(t *testing.T) {
		repository, root, checker := setupTestRepository(t)
		path := filepath.Join(root, "quota.json")
		if err := os.WriteFile(path, []byte("SENTINEL_CORRUPT_QUOTA{{{"), 0600); err != nil {
			t.Fatal(err)
		}
		serving := quota.NewServingRepository(repository)
		snapshot, err := serving.Load(t.Context())
		if err != nil || snapshot.Revision != 0 || len(snapshot.Owners) != 0 || serving.FallbackActive() {
			t.Fatalf("corrupt content latched fallback or failed: %#v, err=%v, fallback=%v", snapshot, err, serving.FallbackActive())
		}
		if len(serving.ExecutionObservations().Counts) != 0 {
			t.Fatal("corrupt content recorded unavailable fallback")
		}
		timestamp, _ := accounts.ParseTimestamp("2026-07-25T20:00:00Z")
		envelope := app.QuotaOwnerEnvelope{ProviderID: checker.acc.ProviderID, AccountID: checker.acc.AccountID, CredentialGeneration: checker.acc.CredentialGeneration, CapturedAt: timestamp, Freshness: models.FreshnessFresh, Buckets: []app.QuotaBucketRow{}}
		res, err := serving.Commit(deadlineContext(t), app.QuotaCommitRequest{
			ExpectedRevision: 0,
			Envelope:         envelope,
			OwnerPreconditions: []app.QuotaOwnerPrecondition{{
				ProviderID: envelope.ProviderID, AccountID: envelope.AccountID,
				ExpectedPresence: false,
			}},
		})
		if err != nil || !res.Changed || res.QuotaSnapshot.Revision < app.CacheRebuildRevisionMin || res.QuotaSnapshot.Revision >= app.CacheRebuildRevisionMin<<1 {
			t.Fatalf("serving commit rebuild failed: %#v, %v", res, err)
		}
		reloaded, err := serving.Load(t.Context())
		if err != nil || reloaded.Revision != res.QuotaSnapshot.Revision || len(reloaded.Owners) != 1 {
			t.Fatalf("reload after serving rebuild = %#v, %v", reloaded, err)
		}
	})
}

func TestServingQuotaCancellationDoesNotLatchFallback(t *testing.T) {
	repository, _, _ := setupTestRepository(t)
	serving := quota.NewServingRepository(repository)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := serving.Load(ctx); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err := serving.Load(t.Context()); err != nil {
		t.Fatal(err)
	}
	if counts := serving.ExecutionObservations().Counts; len(counts) != 0 {
		t.Fatal("cancellation counted as corrupt quota")
	}
}

type barrierQuotaRepository struct {
	loadFn   func(context.Context) (app.QuotaSnapshot, error)
	commitFn func(context.Context, app.QuotaCommitRequest) (app.QuotaCommitResult, error)
}

func (r *barrierQuotaRepository) Load(ctx context.Context) (app.QuotaSnapshot, error) {
	if r.loadFn != nil {
		return r.loadFn(ctx)
	}
	return app.QuotaSnapshot{Owners: []app.QuotaOwnerEnvelope{}}, nil
}

func (r *barrierQuotaRepository) Commit(ctx context.Context, req app.QuotaCommitRequest) (app.QuotaCommitResult, error) {
	if r.commitFn != nil {
		return r.commitFn(ctx, req)
	}
	return app.QuotaCommitResult{}, nil
}

func TestServingQuotaNilGuardsFailClosed(t *testing.T) {
	var nilServing *quota.ServingRepository
	if _, err := nilServing.Load(t.Context()); !errors.Is(err, quota.ErrQuotaUnavailable) {
		t.Fatalf("nil ServingRepository.Load() = %v, want ErrQuotaUnavailable", err)
	}
	if _, err := nilServing.Commit(t.Context(), app.QuotaCommitRequest{}); !errors.Is(err, quota.ErrQuotaUnavailable) {
		t.Fatalf("nil ServingRepository.Commit() = %v, want ErrQuotaUnavailable", err)
	}
	if nilServing.FallbackActive() {
		t.Fatal("nil ServingRepository.FallbackActive() = true")
	}
	if len(nilServing.ExecutionObservations().Counts) != 0 {
		t.Fatal("nil ServingRepository.ExecutionObservations() returned counts")
	}

	var typedNilRepo *barrierQuotaRepository
	for _, repo := range []app.QuotaRepository{nil, typedNilRepo} {
		serving := quota.NewServingRepository(repo)
		if _, err := serving.Load(t.Context()); !errors.Is(err, quota.ErrQuotaUnavailable) {
			t.Fatalf("nil underlying Load() = %v, want ErrQuotaUnavailable", err)
		}
		if _, err := serving.Commit(t.Context(), app.QuotaCommitRequest{}); !errors.Is(err, quota.ErrQuotaUnavailable) {
			t.Fatalf("nil underlying Commit() = %v, want ErrQuotaUnavailable", err)
		}
	}

	serving := quota.NewServingRepository(&barrierQuotaRepository{})
	if _, err := serving.Load(nil); !errors.Is(err, quota.ErrQuotaUnavailable) {
		t.Fatalf("Load(nil) = %v, want ErrQuotaUnavailable", err)
	}
	if _, err := serving.Commit(nil, app.QuotaCommitRequest{}); !errors.Is(err, quota.ErrQuotaUnavailable) {
		t.Fatalf("Commit(nil) = %v, want ErrQuotaUnavailable", err)
	}
}

func runBoundedProbe(t *testing.T, label string, probe func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		probe()
	}()
	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
		t.Fatalf("probe timed out (possible lock regression): %s", label)
	}
}

func waitChannelBounded(t *testing.T, label string, ch <-chan struct{}) {
	t.Helper()
	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	select {
	case <-ch:
	case <-timer.C:
		t.Fatalf("timed out waiting for %s", label)
	}
}

func TestServingQuotaLockFreeIOAndSingleLatchUnderConcurrency(t *testing.T) {
	t.Run("blocked Load does not block observations, FallbackActive, or concurrent Load", func(t *testing.T) {
		firstEntered := make(chan struct{})
		releaseFirst := make(chan struct{})
		secondEntered := make(chan struct{})
		releaseSecond := make(chan struct{})
		var closeFirst, closeSecond sync.Once
		cleanupRelease := func() {
			closeFirst.Do(func() { close(releaseFirst) })
			closeSecond.Do(func() { close(releaseSecond) })
		}

		var mu sync.Mutex
		calls := 0
		repo := &barrierQuotaRepository{
			loadFn: func(context.Context) (app.QuotaSnapshot, error) {
				mu.Lock()
				calls++
				callNum := calls
				mu.Unlock()
				if callNum == 1 {
					close(firstEntered)
					<-releaseFirst
				} else {
					close(secondEntered)
					<-releaseSecond
				}
				return app.QuotaSnapshot{Owners: []app.QuotaOwnerEnvelope{}}, nil
			},
		}
		serving := quota.NewServingRepository(repo)

		var wg sync.WaitGroup
		t.Cleanup(func() {
			cleanupRelease()
			wg.Wait()
		})

		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := serving.Load(t.Context()); err != nil {
				t.Errorf("first Load() error = %v", err)
			}
		}()
		waitChannelBounded(t, "first Load entry", firstEntered)

		runBoundedProbe(t, "FallbackActive during blocked Load", func() {
			if serving.FallbackActive() {
				t.Error("FallbackActive unexpectedly true")
			}
		})
		runBoundedProbe(t, "ExecutionObservations during blocked Load", func() {
			if len(serving.ExecutionObservations().Counts) != 0 {
				t.Error("unexpected unavailable counts")
			}
		})

		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := serving.Load(t.Context()); err != nil {
				t.Errorf("second Load() error = %v", err)
			}
		}()
		waitChannelBounded(t, "second concurrent Load entry", secondEntered)

		cleanupRelease()
		wg.Wait()
	})

	t.Run("blocked Commit does not block observations, FallbackActive, or Load", func(t *testing.T) {
		commitEntered := make(chan struct{})
		releaseCommit := make(chan struct{})
		var closeCommit sync.Once
		cleanupRelease := func() {
			closeCommit.Do(func() { close(releaseCommit) })
		}
		repo := &barrierQuotaRepository{
			commitFn: func(context.Context, app.QuotaCommitRequest) (app.QuotaCommitResult, error) {
				close(commitEntered)
				<-releaseCommit
				return app.QuotaCommitResult{Changed: true}, nil
			},
		}
		serving := quota.NewServingRepository(repo)

		done := make(chan error, 1)
		t.Cleanup(func() {
			cleanupRelease()
			<-done
		})
		go func() {
			_, err := serving.Commit(t.Context(), app.QuotaCommitRequest{})
			done <- err
		}()
		waitChannelBounded(t, "Commit entry", commitEntered)

		runBoundedProbe(t, "FallbackActive during blocked Commit", func() {
			if serving.FallbackActive() {
				t.Error("FallbackActive unexpectedly true during Commit")
			}
		})
		runBoundedProbe(t, "ExecutionObservations during blocked Commit", func() {
			if len(serving.ExecutionObservations().Counts) != 0 {
				t.Error("unexpected observations during Commit")
			}
		})
		runBoundedProbe(t, "Load during blocked Commit", func() {
			if _, err := serving.Load(t.Context()); err != nil {
				t.Errorf("Load() during blocked Commit failed: %v", err)
			}
		})

		cleanupRelease()
		if err := <-done; err != nil {
			t.Fatalf("Commit() failed: %v", err)
		}
		// Prevent Cleanup from double-reading done.
		done <- nil
	})

	t.Run("concurrent permanent failures latch once with unavailable count 1", func(t *testing.T) {
		entered := make(chan struct{}, 2)
		release := make(chan struct{})
		var closeRelease sync.Once
		cleanupRelease := func() {
			closeRelease.Do(func() { close(release) })
		}
		repo := &barrierQuotaRepository{
			loadFn: func(context.Context) (app.QuotaSnapshot, error) {
				entered <- struct{}{}
				<-release
				// Invalid snapshot (Revision 1 with invalid owner) triggers permanent fallback latch.
				return app.QuotaSnapshot{Revision: 1, Owners: []app.QuotaOwnerEnvelope{{}}}, nil
			},
		}
		serving := quota.NewServingRepository(repo)

		var wg sync.WaitGroup
		t.Cleanup(func() {
			cleanupRelease()
			wg.Wait()
		})
		wg.Add(2)
		for range 2 {
			go func() {
				defer wg.Done()
				snap, err := serving.Load(t.Context())
				if err != nil || snap.Revision != 0 || len(snap.Owners) != 0 {
					t.Errorf("Load() = (%#v, %v), want empty fallback", snap, err)
				}
			}()
		}
		waitChannelBounded(t, "first permanent Load entry", entered)
		waitChannelBounded(t, "second permanent Load entry", entered)
		cleanupRelease()
		wg.Wait()

		if !serving.FallbackActive() {
			t.Fatal("expected FallbackActive after concurrent permanent failures")
		}
		obs := serving.ExecutionObservations()
		if len(obs.Counts) != 1 || obs.Counts[0].Count != 1 {
			t.Fatalf("observations = %#v, want single unavailable count of 1", obs.Counts)
		}
	})

	t.Run("concurrent permanent and transient failures both count while post-latch Load does not", func(t *testing.T) {
		permEntered := make(chan struct{})
		transEntered := make(chan struct{})
		releasePerm := make(chan struct{})
		releaseTrans := make(chan struct{})
		var closePerm, closeTrans sync.Once
		cleanupRelease := func() {
			closePerm.Do(func() { close(releasePerm) })
			closeTrans.Do(func() { close(releaseTrans) })
		}

		var callSeq atomic.Int64
		repo := &barrierQuotaRepository{
			loadFn: func(context.Context) (app.QuotaSnapshot, error) {
				if callSeq.Add(1) == 1 {
					close(permEntered)
					<-releasePerm
					return app.QuotaSnapshot{Revision: 1, Owners: []app.QuotaOwnerEnvelope{{}}}, nil
				}
				close(transEntered)
				<-releaseTrans
				return app.QuotaSnapshot{}, errors.New("transient_read_error")
			},
		}
		serving := quota.NewServingRepository(repo)

		permDone := make(chan struct{})
		transDone := make(chan struct{})
		t.Cleanup(func() {
			cleanupRelease()
			<-permDone
			<-transDone
		})

		go func() {
			defer close(permDone)
			if snap, err := serving.Load(t.Context()); err != nil || snap.Revision != 0 || len(snap.Owners) != 0 {
				t.Errorf("permanent Load() = (%#v, %v)", snap, err)
			}
		}()
		waitChannelBounded(t, "permanent Load entry", permEntered)

		go func() {
			defer close(transDone)
			if snap, err := serving.Load(t.Context()); err != nil || snap.Revision != 0 || len(snap.Owners) != 0 {
				t.Errorf("transient Load() = (%#v, %v)", snap, err)
			}
		}()
		waitChannelBounded(t, "transient Load entry", transEntered)

		closePerm.Do(func() { close(releasePerm) })
		waitChannelBounded(t, "permanent Load completion", permDone)
		if !serving.FallbackActive() {
			t.Fatal("expected FallbackActive after permanent failure")
		}

		closeTrans.Do(func() { close(releaseTrans) })
		waitChannelBounded(t, "transient Load completion", transDone)

		obs := serving.ExecutionObservations()
		if len(obs.Counts) != 1 || obs.Counts[0].Count != 2 {
			t.Fatalf("observations = %#v, want unavailable count of 2", obs.Counts)
		}

		// Subsequent Load after latch must short-circuit without incrementing unavailable.
		if snap, err := serving.Load(t.Context()); err != nil || snap.Revision != 0 || len(snap.Owners) != 0 {
			t.Fatalf("post-latch Load() = (%#v, %v)", snap, err)
		}
		obsAfter := serving.ExecutionObservations()
		if len(obsAfter.Counts) != 1 || obsAfter.Counts[0].Count != 2 {
			t.Fatalf("post-latch Load incremented unavailable: %#v", obsAfter.Counts)
		}
	})
}

type barrierStateChecker struct {
	acc     app.StateAccountPrecondition
	entered chan struct{}
	release chan struct{}
}

func (c *barrierStateChecker) CheckStatePrecondition(
	ctx context.Context,
	_ accounts.ProviderID,
	_ accounts.AccountID,
) (app.StateAccountPrecondition, bool, error) {
	close(c.entered)
	select {
	case <-ctx.Done():
		return app.StateAccountPrecondition{}, false, ctx.Err()
	case <-c.release:
		return c.acc, true, nil
	}
}

func TestServingQuotaPendingCommitBlockedByPermanentFallback(t *testing.T) {
	t.Run("barrier mock cancels pending commit before write", func(t *testing.T) {
		commitEntered := make(chan struct{})
		releaseCommit := make(chan struct{})
		var closeCommit sync.Once
		cleanupRelease := func() {
			closeCommit.Do(func() { close(releaseCommit) })
		}

		var writes atomic.Int64
		var commitCtxCanceled atomic.Bool
		repo := &barrierQuotaRepository{
			loadFn: func(context.Context) (app.QuotaSnapshot, error) {
				return app.QuotaSnapshot{Revision: 1, Owners: []app.QuotaOwnerEnvelope{{}}}, nil
			},
			commitFn: func(ctx context.Context, _ app.QuotaCommitRequest) (app.QuotaCommitResult, error) {
				close(commitEntered)
				select {
				case <-ctx.Done():
					commitCtxCanceled.Store(true)
					return app.QuotaCommitResult{}, ctx.Err()
				case <-releaseCommit:
					writes.Add(1)
					return app.QuotaCommitResult{Changed: true}, nil
				}
			},
		}
		serving := quota.NewServingRepository(repo)

		commitDone := make(chan error, 1)
		t.Cleanup(func() {
			cleanupRelease()
			<-commitDone
		})
		go func() {
			_, err := serving.Commit(t.Context(), app.QuotaCommitRequest{})
			commitDone <- err
		}()
		waitChannelBounded(t, "mock Commit entry", commitEntered)

		snap, loadErr := serving.Load(t.Context())
		if loadErr != nil || snap.Revision != 0 || len(snap.Owners) != 0 {
			t.Fatalf("Load() = (%#v, %v), want empty fallback", snap, loadErr)
		}

		commitErr := <-commitDone
		commitDone <- nil
		if !commitCtxCanceled.Load() {
			t.Fatal("pending Commit context was not canceled by permanent fallback")
		}
		if writes.Load() != 0 {
			t.Fatalf("pending Commit wrote %d times after permanent fallback", writes.Load())
		}
		if !errors.Is(commitErr, quota.ErrQuotaUnavailable) {
			t.Fatalf("pending Commit error = %v, want ErrQuotaUnavailable", commitErr)
		}
		if !serving.FallbackActive() {
			t.Fatal("expected FallbackActive after permanent fallback drained commit")
		}
		obs := serving.ExecutionObservations()
		if len(obs.Counts) != 1 || obs.Counts[0].Count != 1 {
			t.Fatalf("observations = %#v, want unavailable count 1", obs.Counts)
		}
	})

	t.Run("real fileRepository aborts pending commit without disk write even after chmod 0600", func(t *testing.T) {
		root := repositoryTestRoot(t)
		if err := os.MkdirAll(root, 0700); err != nil {
			t.Fatal(err)
		}
		targetName, _ := localfs.NewEntryName("quota.json")
		lockName, _ := localfs.NewEntryName("mutation.lock")
		scoped, err := localfs.NewScopedEntry(root, targetName, lockName)
		if err != nil {
			t.Fatal(err)
		}

		path := filepath.Join(root, "quota.json")
		original := []byte("SENTINEL_CORRUPT_QUOTA{{{")
		if err := os.WriteFile(path, original, 0600); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(path, 0600) })

		pID, _ := accounts.ParseProviderID("google-gemini")
		aID, _ := accounts.ParseAccountID("acct_test")
		kind, _ := accounts.ParseAccountKind("personal")
		scopeKey, _ := accounts.ParseScopeKey("scope-a")
		gen, _ := accounts.NewGeneration(1)

		entered := make(chan struct{})
		release := make(chan struct{})
		var closeRelease sync.Once
		cleanupRelease := func() {
			closeRelease.Do(func() { close(release) })
		}
		checker := &barrierStateChecker{
			acc: app.StateAccountPrecondition{
				AccountID:            aID,
				ProviderID:           pID,
				Kind:                 kind,
				ScopeKey:             scopeKey,
				AuthenticationState:  accounts.AuthenticationReady,
				SetupState:           accounts.SetupReady,
				CredentialGeneration: gen,
			},
			entered: entered,
			release: release,
		}
		fileRepo := quota.NewRepository(scoped, checker)
		serving := quota.NewServingRepository(fileRepo)

		timestamp, _ := accounts.ParseTimestamp("2026-07-25T20:00:00Z")
		envelope := app.QuotaOwnerEnvelope{
			ProviderID:           pID,
			AccountID:            aID,
			CredentialGeneration: gen,
			CapturedAt:           timestamp,
			Freshness:            models.FreshnessFresh,
			Buckets:              []app.QuotaBucketRow{},
		}
		req := app.QuotaCommitRequest{
			ExpectedRevision: 0,
			Envelope:         envelope,
			OwnerPreconditions: []app.QuotaOwnerPrecondition{{
				ProviderID:       pID,
				AccountID:        aID,
				ExpectedPresence: false,
			}},
		}

		commitDone := make(chan error, 1)
		t.Cleanup(func() {
			cleanupRelease()
			<-commitDone
		})
		go func() {
			_, commitErr := serving.Commit(deadlineContext(t), req)
			commitDone <- commitErr
		}()
		waitChannelBounded(t, "real fileRepository Commit inside CheckStatePrecondition", entered)

		// Make target unreadable so concurrent Load observes permanent filesystem failure.
		if err := os.Chmod(path, 0200); err != nil {
			t.Fatal(err)
		}
		if snap, loadErr := serving.Load(t.Context()); loadErr != nil || snap.Revision != 0 || len(snap.Owners) != 0 {
			t.Fatalf("Load() = (%#v, %v), want empty fallback", snap, loadErr)
		}

		commitErr := <-commitDone
		commitDone <- nil
		if !errors.Is(commitErr, quota.ErrQuotaUnavailable) {
			t.Fatalf("pending real Commit error = %v, want ErrQuotaUnavailable", commitErr)
		}

		// Restoring file mode after fallback must reveal untouched bytes and block new commits.
		if err := os.Chmod(path, 0600); err != nil {
			t.Fatal(err)
		}
		diskData, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(diskData, original) {
			t.Fatalf("quota.json was mutated by pending commit: err=%v data=%q", err, diskData)
		}
		if !serving.FallbackActive() {
			t.Fatal("expected FallbackActive after real fileRepository fallback")
		}
		obs := serving.ExecutionObservations()
		if len(obs.Counts) != 1 || obs.Counts[0].Count != 1 {
			t.Fatalf("observations = %#v, want unavailable count 1", obs.Counts)
		}
		if _, err := serving.Commit(deadlineContext(t), req); !errors.Is(err, quota.ErrQuotaUnavailable) {
			t.Fatalf("post-fallback Commit error = %v, want ErrQuotaUnavailable", err)
		}
	})

	t.Run("FallbackActive stays false while in-flight commit drains then latches", func(t *testing.T) {
		commitEntered := make(chan struct{})
		commitCanceled := make(chan struct{})
		releaseCommit := make(chan struct{})
		loadEntered := make(chan struct{})
		var closeCommit sync.Once
		cleanupRelease := func() {
			closeCommit.Do(func() { close(releaseCommit) })
		}

		repo := &barrierQuotaRepository{
			loadFn: func(context.Context) (app.QuotaSnapshot, error) {
				close(loadEntered)
				return app.QuotaSnapshot{Revision: 1, Owners: []app.QuotaOwnerEnvelope{{}}}, nil
			},
			commitFn: func(ctx context.Context, _ app.QuotaCommitRequest) (app.QuotaCommitResult, error) {
				close(commitEntered)
				// Wait for cancellation from Load, then wait for test release to simulate drain window.
				<-ctx.Done()
				close(commitCanceled)
				<-releaseCommit
				return app.QuotaCommitResult{}, ctx.Err()
			},
		}
		serving := quota.NewServingRepository(repo)

		commitDone := make(chan error, 1)
		loadDone := make(chan error, 1)
		t.Cleanup(func() {
			cleanupRelease()
			<-commitDone
			<-loadDone
		})

		go func() {
			_, err := serving.Commit(t.Context(), app.QuotaCommitRequest{})
			commitDone <- err
		}()
		waitChannelBounded(t, "draining Commit entry", commitEntered)

		go func() {
			_, err := serving.Load(t.Context())
			loadDone <- err
		}()
		waitChannelBounded(t, "permanent Load entry", loadEntered)
		waitChannelBounded(t, "draining Commit cancellation", commitCanceled)

		runBoundedProbe(t, "FallbackActive false before commit drains", func() {
			if serving.FallbackActive() {
				t.Error("FallbackActive became true while commit was still in flight")
			}
		})
		runBoundedProbe(t, "new Commit rejected while latching drain is active", func() {
			if _, err := serving.Commit(t.Context(), app.QuotaCommitRequest{}); !errors.Is(err, quota.ErrQuotaUnavailable) {
				t.Errorf("Commit during drain = %v, want ErrQuotaUnavailable", err)
			}
		})

		cleanupRelease()
		commitErr := <-commitDone
		commitDone <- nil
		loadErr := <-loadDone
		loadDone <- nil
		if !errors.Is(commitErr, quota.ErrQuotaUnavailable) {
			t.Fatalf("draining Commit error = %v, want ErrQuotaUnavailable", commitErr)
		}
		if loadErr != nil {
			t.Fatalf("Load error = %v, want nil", loadErr)
		}
		if !serving.FallbackActive() {
			t.Fatal("FallbackActive did not become true after commit drained")
		}
		obs := serving.ExecutionObservations()
		if len(obs.Counts) != 1 || obs.Counts[0].Count != 1 {
			t.Fatalf("observations = %#v, want unavailable count 1", obs.Counts)
		}
		if _, err := serving.Commit(t.Context(), app.QuotaCommitRequest{}); !errors.Is(err, quota.ErrQuotaUnavailable) {
			t.Fatalf("subsequent Commit error = %v, want ErrQuotaUnavailable", err)
		}
	})
}

type stepErrContext struct {
	context.Context
	failAtCall int64
	err        error
	calls      atomic.Int64
}

func (c *stepErrContext) Err() error {
	if c.calls.Add(1) >= c.failAtCall {
		return c.err
	}
	return nil
}

func TestServingQuotaLoadRechecksContextUnderLock(t *testing.T) {
	for _, tc := range []struct {
		name   string
		loadFn func(context.Context) (app.QuotaSnapshot, error)
	}{
		{
			name: "permanent failure",
			loadFn: func(context.Context) (app.QuotaSnapshot, error) {
				return app.QuotaSnapshot{Revision: 1, Owners: []app.QuotaOwnerEnvelope{{}}}, nil
			},
		},
		{
			name: "transient failure",
			loadFn: func(context.Context) (app.QuotaSnapshot, error) {
				return app.QuotaSnapshot{}, errors.New("transient_read_error")
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			serving := quota.NewServingRepository(&barrierQuotaRepository{loadFn: tc.loadFn})
			// Call 1: entry ctx.Err() -> nil
			// Call 2: post-repository.Load ctx.Err() -> nil
			// Call 3: re-check inside mu.Lock() -> context.DeadlineExceeded
			stepCtx := &stepErrContext{
				Context:    t.Context(),
				failAtCall: 3,
				err:        context.DeadlineExceeded,
			}
			if _, err := serving.Load(stepCtx); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("Load() err = %v, want context.DeadlineExceeded", err)
			}
			if serving.FallbackActive() {
				t.Fatal("canceled Load under lock latched fallback")
			}
			if counts := serving.ExecutionObservations().Counts; len(counts) != 0 {
				t.Fatalf("canceled Load under lock incremented unavailable: %#v", counts)
			}
		})
	}
}
