package opencode

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/abenzerps/w8ro/internal/app"
)

func TestApplyInitialReadCancellationIsUnavailable(t *testing.T) {
	testPreCommitReadCancellation(t, false)
}

func TestModelSyncPreCommitReadCancellationIsUnavailable(t *testing.T) {
	testPreCommitReadCancellation(t, true)
}

func testPreCommitReadCancellation(t *testing.T, synchronize bool) {
	t.Helper()
	for _, deadline := range []bool{false, true} {
		for _, boundary := range []string{"during_read", "after_read"} {
			name := boundary + "/cancel"
			if deadline {
				name = boundary + "/deadline"
			}
			t.Run(name, func(t *testing.T) {
				port, resolver, coordinator := fixture(t)
				path := writeFixture(t, port, "opencode.jsonc", foreignConfig, 0o600)
				if synchronize {
					reconcile(t, port, coordinator, app.PlatformDesiredConnected)
					resolver.snapshot.Models = []ModelDescriptor{{ID: "SENTINEL_NEW_MODEL", Name: "New"}}
				}
				planned := desiredPlan(t, port, app.PlatformDesiredConnected)
				original := readFixture(t, path)
				before, err := os.Stat(path)
				if err != nil {
					t.Fatal(err)
				}
				key := coordinator.key
				coordinator.calls = 0
				entropy := bytes.NewReader(bytes.Repeat([]byte{1}, 128))
				port.entropy = entropy
				commitCalls, renameCalls, directoryReads := 0, 0, 0
				port.beforeCommit = func() { commitCalls++ }
				port.beforeRename = func() { renameCalls++ }
				parent, cancel := context.WithCancel(context.Background())
				defer cancel()
				var ctx context.Context = parent
				if deadline {
					ctx = deadlineOnCancelContext{parent}
				}
				cancelAt := 1
				if boundary == "after_read" {
					cancelAt = 2 // readSource's final directory check returns successfully.
				}
				install := func() {
					port.directoryLstat = func(current string) (os.FileInfo, error) {
						info, err := os.Lstat(current)
						if current == port.directory {
							directoryReads++
							if directoryReads == cancelAt {
								cancel()
							}
						}
						return info, err
					}
				}
				wantCredentialCalls := 0
				if synchronize {
					// InspectModelList has already read both snapshots when it
					// asks the coordinator to inspect the existing key. Arm the
					// seam here so cancellation hits SynchronizeModelList's read.
					coordinator.beforeApply = install
					wantCredentialCalls = 1
					status, syncErr := port.SynchronizeModelList(ctx, coordinator)
					err = syncErr
					if status != app.PlatformModelListPending {
						t.Fatalf("sync status = %s, want pending", status)
					}
				} else {
					install()
					_, err = port.Apply(ctx, planned, coordinator)
				}
				assertCode(t, err, "opencode_apply_unavailable")
				if directoryReads != cancelAt || ctx.Err() == nil {
					t.Fatal("cancellation missed the requested read boundary")
				}
				if coordinator.calls != wantCredentialCalls || coordinator.key != key || entropy.Len() != 128 || commitCalls != 0 || renameCalls != 0 {
					t.Fatal("canceled read reached mutation or credential generation")
				}
				assertPreCommitTargetUnchanged(t, port, path, before, original)
			})
		}
	}
}

func TestApplyAlreadyCanceledContextRemainsInvalid(t *testing.T) {
	for _, deadline := range []bool{false, true} {
		port, _, coordinator := fixture(t)
		planned := desiredPlan(t, port, app.PlatformDesiredConnected)
		parent, cancel := context.WithCancel(context.Background())
		cancel()
		var ctx context.Context = parent
		if deadline {
			ctx = deadlineOnCancelContext{parent}
		}
		port.directoryLstat = func(string) (os.FileInfo, error) {
			t.Fatal("invalid input reached source read")
			return nil, nil
		}
		_, err := port.Apply(ctx, planned, coordinator)
		assertCode(t, err, "opencode_apply_invalid")
		if coordinator.calls != 0 {
			t.Fatal("invalid input reached coordinator")
		}
	}
}

func TestApplyInitialReadFailureRemainsStale(t *testing.T) {
	port, _, coordinator := fixture(t)
	path := writeFixture(t, port, "opencode.jsonc", foreignConfig, 0o600)
	planned := desiredPlan(t, port, app.PlatformDesiredConnected)
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	port.directoryLstat = func(string) (os.FileInfo, error) {
		return nil, errors.New("SENTINEL_READ_FAILURE")
	}
	_, err = port.Apply(context.Background(), planned, coordinator)
	assertCode(t, err, "opencode_apply_stale")
	if coordinator.calls != 0 {
		t.Fatal("failed source read reached coordinator")
	}
	assertPreCommitTargetUnchanged(t, port, path, before, []byte(foreignConfig))
}

func TestModelSyncPreCommitReadDriftAndFailureRemainStale(t *testing.T) {
	for _, readFailure := range []bool{false, true} {
		port, resolver, coordinator := fixture(t)
		reconcile(t, port, coordinator, app.PlatformDesiredConnected)
		path := filepath.Join(port.directory, "opencode.jsonc")
		original := readFixture(t, path)
		want := original
		resolver.snapshot.Models = []ModelDescriptor{{ID: "SENTINEL_NEW_MODEL", Name: "New"}}
		coordinator.calls = 0
		key := coordinator.key
		injected, committed := false, false
		port.beforeCommit = func() { committed = true }
		coordinator.beforeApply = func() {
			port.directoryLstat = func(current string) (os.FileInfo, error) {
				if current == port.directory && !injected {
					injected = true
					if readFailure {
						return nil, errors.New("SENTINEL_READ_FAILURE")
					}
					want = append(bytes.Clone(original), ' ')
					if err := os.WriteFile(path, want, 0o600); err != nil {
						t.Fatal(err)
					}
				}
				return os.Lstat(current)
			}
		}
		status, err := port.SynchronizeModelList(context.Background(), coordinator)
		assertCode(t, err, "opencode_apply_stale")
		if status != app.PlatformModelListPending || !injected || committed || coordinator.calls != 1 || coordinator.key != key || !bytes.Equal(readFixture(t, path), want) {
			t.Fatal("live-context drift/read failure changed classification or mutated config")
		}
		assertNoCommitTemp(t, port.directory)
	}
}

func assertPreCommitTargetUnchanged(t *testing.T, port *platformPort, path string, before os.FileInfo, original []byte) {
	t.Helper()
	after, err := os.Stat(path)
	if err != nil || !os.SameFile(before, after) || before.Mode() != after.Mode() || !before.ModTime().Equal(after.ModTime()) || !bytes.Equal(readFixture(t, path), original) {
		t.Fatal("pre-commit failure changed target bytes, identity or metadata")
	}
	assertNoCommitTemp(t, port.directory)
}
