package main

import (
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
	"github.com/abenzerps/w8ro/internal/localfs"
	"github.com/abenzerps/w8ro/internal/state"
)

type barrierRealRepo struct {
	real           app.StateRepository
	loadBarrier    *sync.WaitGroup
	commitAttempts atomic.Int64
	onCommitEnter  func()
	pauseCommit    chan struct{}
}

func (b *barrierRealRepo) Load(ctx context.Context) (app.StateSnapshot, error) {
	snap, err := b.real.Load(ctx)
	if b.loadBarrier != nil {
		b.loadBarrier.Done()
		b.loadBarrier.Wait()
	}
	return snap, err
}

func (b *barrierRealRepo) Commit(ctx context.Context, req app.CommitRequest) (app.CommitResult, error) {
	if b.onCommitEnter != nil {
		b.onCommitEnter()
	}
	if b.pauseCommit != nil {
		<-b.pauseCommit
	}
	b.commitAttempts.Add(1)
	return b.real.Commit(ctx, req)
}

func createRealRepository(t *testing.T) (*state.Repository, string) {
	t.Helper()
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	temporary, err := os.MkdirTemp(home, ".w8ro-real-cas-test-")
	if err != nil {
		t.Fatal(err)
	}
	absolute, err := filepath.Abs(temporary)
	if err != nil {
		_ = os.RemoveAll(temporary)
		t.Fatal(err)
	}
	if err := os.Chmod(absolute, 0o700); err != nil {
		_ = os.RemoveAll(absolute)
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.Chmod(absolute, 0o700)
		_ = os.RemoveAll(absolute)
	})
	stateRoot := filepath.Join(absolute, "state-root")
	if err := os.MkdirAll(stateRoot, 0o700); err != nil {
		t.Fatal(err)
	}

	target, _ := localfs.NewEntryName("state.json")
	lock, _ := localfs.NewEntryName("state.lock")
	scoped, err := localfs.NewScopedEntry(stateRoot, target, lock)
	if err != nil {
		t.Fatal(err)
	}

	testCodec := &v2PresTestCodec{}
	testResolver := &v2PresTestResolver{codec: testCodec}
	repo, err := state.NewRepository(scoped, testResolver)
	if err != nil {
		t.Fatal(err)
	}
	return repo, stateRoot
}

type testSentinelEntropy struct {
	mu      sync.Mutex
	counter byte
}

func newTestSentinelEntropy(seed byte) *testSentinelEntropy {
	return &testSentinelEntropy{counter: seed}
}

func (s *testSentinelEntropy) Read(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range p {
		p[i] = s.counter
		s.counter++
	}
	return len(p), nil
}

func TestAPIKeyManagement_RealRepositoryCASRaces(t *testing.T) {
	t.Parallel()
	fixtureClock := func() time.Time {
		return time.Date(2026, 7, 27, 10, 0, 0, 0, time.UTC)
	}

	t.Run("absent state concurrent Create on real disk repository", func(t *testing.T) {
		realRepo, _ := createRealRepository(t)
		var loadBarrier sync.WaitGroup
		loadBarrier.Add(2)
		barrierRepo := &barrierRealRepo{
			real:        realRepo,
			loadBarrier: &loadBarrier,
		}

		m, err := app.NewAPIKeyManagement(barrierRepo, fixtureClock, newTestSentinelEntropy(0x10))
		if err != nil {
			t.Fatal(err)
		}

		nameA, _ := accounts.ParseDisplayLabel("absent-key-a")
		nameB, _ := accounts.ParseDisplayLabel("absent-key-b")

		var wg sync.WaitGroup
		var resA, resB app.APIKeyCreationResult
		var errA, errB error

		ctxA, cancelA := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancelA()
		ctxB, cancelB := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancelB()

		wg.Add(2)
		go func() {
			defer wg.Done()
			resA, errA = m.Create(ctxA, nameA)
		}()
		go func() {
			defer wg.Done()
			resB, errB = m.Create(ctxB, nameB)
		}()
		wg.Wait()

		succeeded := 0
		failed := 0
		var winningKeyID app.GenericAPIKeyID

		hasRawKey := func(res app.APIKeyCreationResult) bool {
			present := false
			err := res.UseRawKey(func(raw []byte) error {
				present = len(raw) > 0
				return nil
			})
			return err == nil && present
		}

		if errA == nil && hasRawKey(resA) {
			succeeded++
			winningKeyID = resA.KeyID()
			resA.Dispose()
		} else if errA != nil {
			failed++
			if err := resA.UseRawKey(func([]byte) error { return nil }); !errors.Is(err, app.ErrResultDisposed) {
				t.Fatalf("expected disposed raw key on loser A, got err=%v", err)
			}
			if resA.KeyID().String() != "" {
				t.Fatalf("expected empty KeyID on loser A, got %s", resA.KeyID().String())
			}
			var att *app.CreateAttemptError
			if !errors.As(errA, &att) || att.AttemptKeyID().String() == "" {
				t.Fatalf("expected loser errA to carry AttemptKeyID: %v", errA)
			}
			var stateErr *state.Error
			if !errors.As(errA, &stateErr) || stateErr.Code() != state.CodeStateStaleRevision {
				t.Fatalf("expected exact state_stale_revision error code on loser A, got %v", errA)
			}
		}

		if errB == nil && hasRawKey(resB) {
			succeeded++
			winningKeyID = resB.KeyID()
			resB.Dispose()
		} else if errB != nil {
			failed++
			if err := resB.UseRawKey(func([]byte) error { return nil }); !errors.Is(err, app.ErrResultDisposed) {
				t.Fatalf("expected disposed raw key on loser B, got err=%v", err)
			}
			if resB.KeyID().String() != "" {
				t.Fatalf("expected empty KeyID on loser B, got %s", resB.KeyID().String())
			}
			var att *app.CreateAttemptError
			if !errors.As(errB, &att) || att.AttemptKeyID().String() == "" {
				t.Fatalf("expected loser errB to carry AttemptKeyID: %v", errB)
			}
			var stateErr *state.Error
			if !errors.As(errB, &stateErr) || stateErr.Code() != state.CodeStateStaleRevision {
				t.Fatalf("expected exact state_stale_revision error code on loser B, got %v", errB)
			}
		}

		if succeeded != 1 || failed != 1 {
			t.Fatalf("expected exactly 1 success and 1 failure: succeeded=%d, failed=%d, errA=%v, errB=%v", succeeded, failed, errA, errB)
		}
		if barrierRepo.commitAttempts.Load() != 2 {
			t.Fatalf("expected exactly 2 commit attempts (no automatic retry), got %d", barrierRepo.commitAttempts.Load())
		}

		// Verify disk state integrity
		diskSnap, err := realRepo.Load(context.Background())
		if err != nil || diskSnap.Validate() != nil {
			t.Fatalf("disk snapshot corrupted or invalid: %v", err)
		}
		defer diskSnap.Dispose()
		if diskSnap.SchemaVersion != 2 {
			t.Fatalf("expected schema version 2 on disk, got %d", diskSnap.SchemaVersion)
		}
		if len(diskSnap.GenericAPIKeys) != 1 {
			t.Fatalf("expected exactly 1 generic key on disk, got %d", len(diskSnap.GenericAPIKeys))
		}
		if diskSnap.GenericAPIKeys[0].ID != winningKeyID {
			t.Fatalf("disk key ID %v did not match winning key ID %v", diskSnap.GenericAPIKeys[0].ID, winningKeyID)
		}
	})

	t.Run("v1 state concurrent Create on real disk repository", func(t *testing.T) {
		realRepo, _ := createRealRepository(t)

		// Seed initial v1 state with a platform key
		platformID, _ := app.ParsePlatformID("platform-seed")
		generation, _ := accounts.NewGeneration(1)
		platformKey, _ := app.NewPlatformGatewayKey([]byte("platform_seed_key_16b"))
		defer platformKey.Dispose()
		seedCtx, seedCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer seedCancel()
		seedResult, err := realRepo.Commit(seedCtx, app.CommitRequest{
			ExpectedRevision: 0,
			PlatformCredentials: []app.PlatformCredential{
				{PlatformID: platformID, Generation: generation, GatewayKey: platformKey},
			},
			PlatformGenerationPreconditions: []app.PlatformGenerationPrecondition{
				{PlatformID: platformID, ExpectedPresence: false},
			},
		})
		if err != nil || !seedResult.Changed {
			t.Fatalf("failed to seed initial v1 state: %v", err)
		}
		defer seedResult.Snapshot.Dispose()

		var loadBarrier sync.WaitGroup
		loadBarrier.Add(2)
		barrierRepo := &barrierRealRepo{
			real:        realRepo,
			loadBarrier: &loadBarrier,
		}

		m, err := app.NewAPIKeyManagement(barrierRepo, fixtureClock, newTestSentinelEntropy(0x20))
		if err != nil {
			t.Fatal(err)
		}

		nameA, _ := accounts.ParseDisplayLabel("v1-key-a")
		nameB, _ := accounts.ParseDisplayLabel("v1-key-b")

		var wg sync.WaitGroup
		var resA, resB app.APIKeyCreationResult
		var errA, errB error

		ctxA, cancelA := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancelA()
		ctxB, cancelB := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancelB()

		wg.Add(2)
		go func() {
			defer wg.Done()
			resA, errA = m.Create(ctxA, nameA)
		}()
		go func() {
			defer wg.Done()
			resB, errB = m.Create(ctxB, nameB)
		}()
		wg.Wait()

		succeeded := 0
		failed := 0
		var winningKeyID app.GenericAPIKeyID

		hasRawKey := func(res app.APIKeyCreationResult) bool {
			present := false
			err := res.UseRawKey(func(raw []byte) error {
				present = len(raw) > 0
				return nil
			})
			return err == nil && present
		}

		if errA == nil && hasRawKey(resA) {
			succeeded++
			winningKeyID = resA.KeyID()
			resA.Dispose()
		} else if errA != nil {
			failed++
			if err := resA.UseRawKey(func([]byte) error { return nil }); !errors.Is(err, app.ErrResultDisposed) {
				t.Fatalf("expected disposed raw key on loser A, got err=%v", err)
			}
			if resA.KeyID().String() != "" {
				t.Fatalf("expected empty KeyID on loser A, got %s", resA.KeyID().String())
			}
			var att *app.CreateAttemptError
			if !errors.As(errA, &att) || att.AttemptKeyID().String() == "" {
				t.Fatalf("expected loser errA to carry AttemptKeyID: %v", errA)
			}
			var stateErr *state.Error
			if !errors.As(errA, &stateErr) || stateErr.Code() != state.CodeStateStaleRevision {
				t.Fatalf("expected exact state_stale_revision error code on loser A, got %v", errA)
			}
		}

		if errB == nil && hasRawKey(resB) {
			succeeded++
			winningKeyID = resB.KeyID()
			resB.Dispose()
		} else if errB != nil {
			failed++
			if err := resB.UseRawKey(func([]byte) error { return nil }); !errors.Is(err, app.ErrResultDisposed) {
				t.Fatalf("expected disposed raw key on loser B, got err=%v", err)
			}
			if resB.KeyID().String() != "" {
				t.Fatalf("expected empty KeyID on loser B, got %s", resB.KeyID().String())
			}
			var att *app.CreateAttemptError
			if !errors.As(errB, &att) || att.AttemptKeyID().String() == "" {
				t.Fatalf("expected loser errB to carry AttemptKeyID: %v", errB)
			}
			var stateErr *state.Error
			if !errors.As(errB, &stateErr) || stateErr.Code() != state.CodeStateStaleRevision {
				t.Fatalf("expected exact state_stale_revision error code on loser B, got %v", errB)
			}
		}

		if succeeded != 1 || failed != 1 {
			t.Fatalf("expected exactly 1 success and 1 failure: succeeded=%d, failed=%d, errA=%v, errB=%v", succeeded, failed, errA, errB)
		}
		if barrierRepo.commitAttempts.Load() != 2 {
			t.Fatalf("expected exactly 2 commit attempts (no automatic retry), got %d", barrierRepo.commitAttempts.Load())
		}

		// Verify disk state integrity: schema 2, 1 generic key, preserved platform credential
		diskSnap, err := realRepo.Load(context.Background())
		if err != nil || diskSnap.Validate() != nil {
			t.Fatalf("disk snapshot corrupted or invalid: %v", err)
		}
		defer diskSnap.Dispose()
		if diskSnap.SchemaVersion != 2 {
			t.Fatalf("expected schema version 2 on disk, got %d", diskSnap.SchemaVersion)
		}
		if len(diskSnap.GenericAPIKeys) != 1 || diskSnap.GenericAPIKeys[0].ID != winningKeyID {
			t.Fatalf("unexpected generic keys on disk: %+v", diskSnap.GenericAPIKeys)
		}
		if len(diskSnap.PlatformCredentials) != 1 || diskSnap.PlatformCredentials[0].PlatformID != platformID {
			t.Fatalf("platform credential lost or corrupted on disk: %+v", diskSnap.PlatformCredentials)
		}
	})

	t.Run("concurrent platform mutation vs Create race on real disk repository", func(t *testing.T) {
		realRepo, _ := createRealRepository(t)

		// Seed initial state (revision 1)
		platformID1, _ := app.ParsePlatformID("platform-hermes")
		gen1, _ := accounts.NewGeneration(1)
		key1, _ := app.NewPlatformGatewayKey([]byte("platform_hermes_key_16b"))
		defer key1.Dispose()
		initCtx, initCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer initCancel()
		initResult, err := realRepo.Commit(initCtx, app.CommitRequest{
			ExpectedRevision: 0,
			PlatformCredentials: []app.PlatformCredential{
				{PlatformID: platformID1, Generation: gen1, GatewayKey: key1},
			},
			PlatformGenerationPreconditions: []app.PlatformGenerationPrecondition{
				{PlatformID: platformID1, ExpectedPresence: false},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer initResult.Snapshot.Dispose()

		commitEntered := make(chan struct{})
		pauseCommit := make(chan struct{})
		var enterOnce sync.Once

		barrierRepo := &barrierRealRepo{
			real: realRepo,
			onCommitEnter: func() {
				enterOnce.Do(func() { close(commitEntered) })
			},
			pauseCommit: pauseCommit,
		}

		m, err := app.NewAPIKeyManagement(barrierRepo, fixtureClock, newTestSentinelEntropy(0x30))
		if err != nil {
			t.Fatal(err)
		}

		name, _ := accounts.ParseDisplayLabel("create-vs-platform-key")
		var createRes app.APIKeyCreationResult
		var createErr error
		var createWg sync.WaitGroup
		createCtx, createCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer createCancel()

		createWg.Add(1)
		go func() {
			defer createWg.Done()
			createRes, createErr = m.Create(createCtx, name)
		}()

		// Wait until Create has loaded revision 1, generated its key, and entered Commit
		<-commitEntered

		// While Create is paused at Commit entry, concurrent platform mutation commits to real repo, advancing to revision 2
		platformID2, _ := app.ParsePlatformID("platform-openclaw")
		gen2, _ := accounts.NewGeneration(1)
		key2, _ := app.NewPlatformGatewayKey([]byte("platform_openclaw_key_16b"))
		defer key2.Dispose()
		mutCtx, mutCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer mutCancel()
		mutResult, err := realRepo.Commit(mutCtx, app.CommitRequest{
			ExpectedRevision: 1,
			PlatformCredentials: []app.PlatformCredential{
				{PlatformID: platformID1, Generation: gen1, GatewayKey: key1},
				{PlatformID: platformID2, Generation: gen2, GatewayKey: key2},
			},
			PlatformGenerationPreconditions: []app.PlatformGenerationPrecondition{
				{PlatformID: platformID2, ExpectedPresence: false},
			},
		})
		if err != nil || !mutResult.Changed {
			t.Fatalf("platform mutation failed: %v", err)
		}
		defer mutResult.Snapshot.Dispose()

		// Now unpause Create so its Commit executes with ExpectedRevision 1 (which must fail CAS conflict)
		close(pauseCommit)
		createWg.Wait()

		if createErr == nil {
			createRes.Dispose()
			t.Fatal("expected Create to fail CAS conflict against concurrent platform mutation")
		}
		if err := createRes.UseRawKey(func([]byte) error { return nil }); !errors.Is(err, app.ErrResultDisposed) {
			t.Fatalf("raw key must not be delivered on CAS conflict: err=%v", err)
		}
		if createRes.KeyID().String() != "" {
			t.Fatal("key ID must not be delivered on CAS conflict")
		}
		var att *app.CreateAttemptError
		if !errors.As(createErr, &att) || att.AttemptKeyID().String() == "" {
			t.Fatalf("expected CreateAttemptError carrying AttemptKeyID on CAS conflict: %v", createErr)
		}
		var stateErr *state.Error
		if !errors.As(createErr, &stateErr) || stateErr.Code() != state.CodeStateStaleRevision {
			t.Fatalf("expected exact state_stale_revision on CAS conflict, got %v", createErr)
		}

		// Verify disk state: platform mutation preserved, zero generic keys added
		diskSnap, err := realRepo.Load(context.Background())
		if err != nil || diskSnap.Validate() != nil {
			t.Fatalf("disk snapshot invalid: %v", err)
		}
		defer diskSnap.Dispose()
		if len(diskSnap.PlatformCredentials) != 2 {
			t.Fatalf("expected 2 platform credentials on disk, got %d", len(diskSnap.PlatformCredentials))
		}
		if len(diskSnap.GenericAPIKeys) != 0 {
			t.Fatalf("expected 0 generic keys on disk after lost CAS race, got %d", len(diskSnap.GenericAPIKeys))
		}
	})

	t.Run("real repository commit cancellation fails closed with exact state_lock_canceled", func(t *testing.T) {
		realRepo, _ := createRealRepository(t)

		pauseCommit := make(chan struct{})
		commitEntered := make(chan struct{})
		var enterOnce sync.Once
		barrierRepo := &barrierRealRepo{
			real: realRepo,
			onCommitEnter: func() {
				enterOnce.Do(func() { close(commitEntered) })
			},
			pauseCommit: pauseCommit,
		}

		m, err := app.NewAPIKeyManagement(barrierRepo, fixtureClock, newTestSentinelEntropy(0x40))
		if err != nil {
			t.Fatal(err)
		}

		name, _ := accounts.ParseDisplayLabel("canceled-commit-key")
		var createRes app.APIKeyCreationResult
		var createErr error
		var createWg sync.WaitGroup

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		createWg.Add(1)
		go func() {
			defer createWg.Done()
			createRes, createErr = m.Create(ctx, name)
		}()

		<-commitEntered
		cancel()
		close(pauseCommit)
		createWg.Wait()

		if createErr == nil {
			createRes.Dispose()
			t.Fatal("expected Create to fail on canceled commit")
		}
		if err := createRes.UseRawKey(func([]byte) error { return nil }); !errors.Is(err, app.ErrResultDisposed) {
			t.Fatalf("raw key delivered on commit cancellation: err=%v", err)
		}
		if createRes.KeyID().String() != "" {
			t.Fatal("key ID delivered on commit cancellation")
		}
		var att *app.CreateAttemptError
		if !errors.As(createErr, &att) || att.AttemptKeyID().String() == "" {
			t.Fatalf("expected CreateAttemptError carrying AttemptKeyID on canceled commit: %v", createErr)
		}
		var stateErr *state.Error
		if !errors.As(createErr, &stateErr) || stateErr.Code() != state.CodeStateLockCanceled {
			t.Fatalf("expected exact state_lock_canceled on canceled commit, got %v", createErr)
		}

		// Verify zero generic keys committed on disk
		diskSnap, err := realRepo.Load(context.Background())
		if err != nil || diskSnap.Validate() != nil {
			t.Fatalf("disk snapshot invalid: %v", err)
		}
		defer diskSnap.Dispose()
		if len(diskSnap.GenericAPIKeys) != 0 {
			t.Fatalf("expected 0 generic keys on disk after canceled commit, got %d", len(diskSnap.GenericAPIKeys))
		}
	})
}
