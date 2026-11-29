package opencode

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCommitCandidatePostRenameCancellationPreservesSuccess(t *testing.T) {
	testCommitPostRenameCancellation(t, false)
}

func TestCommitCandidatePostRenameCancellationPreservesVerificationFailure(t *testing.T) {
	testCommitPostRenameCancellation(t, true)
}

func testCommitPostRenameCancellation(t *testing.T, drift bool) {
	t.Helper()
	port, _, _ := fixture(t)
	path := writeFixture(t, port, "opencode.jsonc", `{}`, 0o600)
	doc, source, err := port.readSource(context.Background())
	doc.clear()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	called := false
	candidate := []byte(`{"outside":"SENTINEL_CANDIDATE"}`)
	err = port.commitCandidateAfterRename(ctx, source, candidate, func() {
		called = true
		if string(readFixture(t, path)) != string(candidate) {
			t.Fatal("hook did not run after real rename")
		}
		cancel()
		if drift {
			writeFixture(t, port, "opencode.jsonc", `{"outside":"SENTINEL_DRIFT"}`, 0o600)
		}
	})
	if drift {
		assertCode(t, err, "opencode_apply_verification_failed")
	} else if err != nil {
		t.Fatal(err)
	}
	if !called || ctx.Err() != context.Canceled {
		t.Fatal("rename cancellation was not observed")
	}
	assertNoCommitTemp(t, port.directory)
}

// The event closes Done synchronously; Err models an expired caller deadline
// without a timer, sleep, or dependency on scheduler speed.
type deadlineOnCancelContext struct{ context.Context }

func (ctx deadlineOnCancelContext) Err() error {
	if ctx.Context.Err() != nil {
		return context.DeadlineExceeded
	}
	return nil
}

func TestCommitCandidatePreRenameCancellationIsUnavailable(t *testing.T) {
	for _, deadline := range []bool{false, true} {
		for _, stage := range []string{"before_commit", "before_rename", "during_source_read"} {
			name := stage + "/cancel"
			if deadline {
				name = stage + "/deadline"
			}
			t.Run(name, func(t *testing.T) {
				port, _, _ := fixture(t)
				path := writeFixture(t, port, "opencode.jsonc", `{}`, 0o600)
				doc, source, err := port.readSource(context.Background())
				doc.clear()
				if err != nil {
					t.Fatal(err)
				}
				before, err := os.Stat(path)
				if err != nil {
					t.Fatal(err)
				}
				base, cancel := context.WithCancel(context.Background())
				defer cancel()
				var ctx context.Context = base
				if deadline {
					ctx = deadlineOnCancelContext{base}
				}
				switch stage {
				case "before_commit":
					port.beforeCommit = cancel
				case "before_rename":
					port.beforeRename = cancel
				case "during_source_read":
					port.directoryLstat = func(path string) (os.FileInfo, error) {
						cancel()
						return os.Lstat(path)
					}
				}
				err = port.commitCandidate(ctx, source, []byte(`{"outside":true}`))
				assertCode(t, err, "opencode_apply_unavailable")
				after, statErr := os.Stat(path)
				if statErr != nil || !os.SameFile(before, after) || string(readFixture(t, path)) != `{}` {
					t.Fatal("cancellation changed target identity or bytes")
				}
				assertNoCommitTemp(t, port.directory)
			})
		}
	}
}

func TestCheckSourceDriftRemainsStale(t *testing.T) {
	for _, replace := range []bool{false, true} {
		port, _, _ := fixture(t)
		path := writeFixture(t, port, "opencode.jsonc", `{}`, 0o600)
		doc, source, err := port.readSource(context.Background())
		doc.clear()
		if err != nil {
			t.Fatal(err)
		}
		if replace {
			temp := filepath.Join(port.directory, "replacement")
			if err := os.WriteFile(temp, []byte(`{}`), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(temp, path); err != nil {
				t.Fatal(err)
			}
		} else {
			writeFixture(t, port, "opencode.jsonc", `{"drift":true}`, 0o600)
		}
		assertCode(t, port.checkSource(context.Background(), source), "opencode_apply_stale")
	}
}

func assertNoCommitTemp(t *testing.T, directory string) {
	t.Helper()
	entries, err := os.ReadDir(directory)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".w8ro-") {
			t.Fatal("commit temporary file leaked")
		}
	}
}
