package openclaw

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/abenzerps/w8ro/internal/app"
)

func TestCommitCandidatePostRenameCancellationPreservesSuccess(t *testing.T) {
	testCommitPostRenameCancellation(t, false)
}

func TestCommitCandidatePostRenameCancellationPreservesVerificationFailure(t *testing.T) {
	testCommitPostRenameCancellation(t, true)
}

func testCommitPostRenameCancellation(t *testing.T, drift bool) {
	t.Helper()
	directory := t.TempDir()
	if err := os.Chmod(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(directory, configFileName)
	if err := os.WriteFile(path, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	port := mustTestPort(t, path, acceptingValidator{}).(*platformPort)
	raw, source, err := readSource(context.Background(), path)
	clear(raw)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	called := false
	candidate := []byte(`{"outside":"SENTINEL_CANDIDATE"}`)
	err = port.commitCandidateAfterRename(ctx, source, candidate, func() {
		called = true
		installed, err := os.ReadFile(path)
		if err != nil || string(installed) != string(candidate) {
			t.Fatal("hook did not run after real rename")
		}
		cancel()
		if drift {
			if err := os.WriteFile(path, []byte(`{"outside":"SENTINEL_DRIFT"}`), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	})
	if drift {
		assertPostCommitCode(t, err, "openclaw_apply_verification_failed")
	} else if err != nil {
		t.Fatal(err)
	}
	if !called || ctx.Err() != context.Canceled {
		t.Fatal("rename cancellation was not observed")
	}
	entries, err := os.ReadDir(directory)
	if err != nil || len(entries) != 1 || entries[0].Name() != configFileName {
		t.Fatal("commit left temporary residue")
	}
}

func TestConnectedCommittedSourceCancellationPreservesSuccess(t *testing.T) {
	testPublicationSourceCancellation(t, true, false)
}

func TestConnectedCommittedSourceCancellationPreservesReadFailure(t *testing.T) {
	testPublicationSourceCancellation(t, true, true)
}

func TestDisconnectedCommittedSourceCancellationPreservesSuccess(t *testing.T) {
	testPublicationSourceCancellation(t, false, false)
}

func TestDisconnectedCommittedSourceCancellationPreservesReadFailure(t *testing.T) {
	testPublicationSourceCancellation(t, false, true)
}

func testPublicationSourceCancellation(t *testing.T, connected, drift bool) {
	t.Helper()
	home, executable, _ := runtimeFixture(t)
	t.Setenv("PATH", filepath.Dir(executable)+":"+servicePATH)
	port, coordinator := runtimeTestPort(t, home)
	if !connected {
		runtimeConnect(t, port, coordinator)
	}
	raw, source, err := readSource(context.Background(), port.configPath)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(raw)
	var root *json5Node
	if source.presence == app.PlatformPresencePresent {
		root, err = parseJSON5(raw)
		if err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	committed, reachedRuntime := false, false
	hooks := applyHooks{
		afterCommit: func() {
			committed = true
			cancel()
			if drift {
				// A nonregular target makes the real readSource fail; cancellation
				// must not hide the failure or reach runtime publication.
				if err := os.Remove(port.configPath); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(port.configPath, 0o700); err != nil {
					t.Fatal(err)
				}
			}
		},
		beforeRuntime: func(got context.Context) {
			reachedRuntime = true
			if got != ctx || got.Err() != context.Canceled {
				t.Fatal("runtime stage did not retain the original canceled context")
			}
		},
	}
	if connected {
		_, err = port.applyConnectedWithHooks(ctx, source, raw, root, presentationSyncModels(), coordinator, false, hooks)
	} else {
		_, err = port.applyDisconnectedWithHooks(ctx, source, raw, root, coordinator, hooks)
	}
	assertPostCommitCode(t, err, "openclaw_apply_partial_mutation")
	if !committed || reachedRuntime == drift {
		t.Fatalf("commit=%t runtime=%t drift=%t; read-back boundary not proven", committed, reachedRuntime, drift)
	}
}

func assertPostCommitCode(t *testing.T, err error, want app.PlatformErrorCode) {
	t.Helper()
	var classified *app.PlatformError
	if !errors.As(err, &classified) || classified.Code() != want {
		t.Fatalf("error = %v, want %s", err, want)
	}
}
