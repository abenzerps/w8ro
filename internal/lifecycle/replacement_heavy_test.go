//go:build heavy

package lifecycle

import (
	"bufio"
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	w8runtime "github.com/abenzerps/w8ro/internal/runtime"
)

func TestReplacementCrashRecovery(t *testing.T) { replacementCrashRecovery(t, false) }
func TestRollbackCrashRecovery(t *testing.T)    { replacementCrashRecovery(t, true) }

func replacementCrashRecovery(t *testing.T, rollback bool) {
	testName := "TestReplacementCrashRecovery"
	if rollback {
		testName = "TestRollbackCrashRecovery"
	}
	if home := os.Getenv("W8RO_TRANSACTION_CHILD"); home != "" {
		f := transactionFixtureAt(t, home, "darwin/arm64", w8runtime.StatusInstalledLoadedRunning, false)
		f.service.statePath = filepath.Join(home, "manager")
		raw, err := os.ReadFile(f.service.statePath)
		if err != nil {
			t.Fatal(err)
		}
		f.service.status.Lifecycle = w8runtime.LifecycleStatus(raw)
		if os.Getenv("W8RO_TRANSACTION_RECOVER") == "1" {
			f.badTo = os.Getenv("W8RO_TRANSACTION_BAD") == "1"
			f.badFrom = os.Getenv("W8RO_TRANSACTION_BAD_FROM") == "1"
			if rollback {
				f.badFrom, f.badTo = f.badTo, false
			}
			if !rollback && f.badFrom {
				f.engine.Probe = func(context.Context) Health { return Health{Valid: true} }
			}
			_, err := f.engine.Recover(context.Background(), f.lease)
			code := ErrorCode(err)
			if code != "" && code != "rolled_back" && !(os.Getenv("W8RO_TRANSACTION_BAD_FROM") == "1" && code == "rollback_failed") {
				t.Fatal(err)
			}
			if code == "" {
				if err := f.lease.Cleanup(context.Background(), f.now, ""); err != nil {
					t.Fatal(err)
				}
			}
			return
		}
		source, err := os.Open(f.path("source"))
		if err != nil {
			t.Fatal(err)
		}
		defer source.Close()
		if rollback {
			f.stage, err = f.lease.CreateRollbackStage(context.Background(), digestForTest(executableSentinel("C")))
		} else {
			f.stage, err = f.lease.CreateStage(context.Background(), source)
		}
		if err != nil {
			t.Fatal(err)
		}
		from, _, err := f.lease.OpenInstalled(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		defer from.Close()
		digest, err := installedDigest(context.Background(), from)
		if err != nil {
			t.Fatal(err)
		}
		f.from = ReplacementFrom{Identity: Identity{"v1.0.0", "B"}, SHA256: digest, File: from, Prior: w8runtime.StatusReport{Lifecycle: w8runtime.StatusInstalledLoadedRunning}, Legacy: os.Getenv("W8RO_TRANSACTION_LEGACY") == "1"}
		f.badTo = os.Getenv("W8RO_TRANSACTION_BAD") == "1"
		if rollback {
			f.from.Identity = Identity{"v1.1.0", "C"}
			f.badFrom, f.badTo = f.badTo, false
		}
		f.engine.checkpoint = func(point string) error {
			if point == os.Getenv("W8RO_TRANSACTION_POINT") {
				fmt.Fprintln(os.Stdout, "checkpoint")
				select {}
			}
			return nil
		}
		to := Identity{"v1.1.0", "C"}
		if rollback {
			to = Identity{"v1.0.0", "B"}
		}
		if err := f.engine.Replace(context.Background(), f.lease, f.stage, f.from, to); err != nil {
			t.Fatal(err)
		}
		t.Fatal("checkpoint not reached")
	}
	cases := []struct {
		name, point          string
		bad, legacy, badFrom bool
		w, p                 string
		j                    bool
	}{
		{"update_after_previous_copy", "after_previous_copy", false, false, false, "B", "A", false},
		{"update_after_record", "after_record", false, false, false, "B", "A", false},
		{"update_after_stop", "after_stop", false, false, false, "B", "A", false},
		{"update_after_publish_healthy", "after_publish", false, false, false, "C", "B", false},
		{"update_after_publish_unhealthy", "after_publish", true, false, false, "B", "A", false},
		{"update_after_commit_unlink", "after_commit_unlink", false, false, false, "C", "B", false},
		{"update_during_previous_copy", "during_previous_copy", false, false, false, "B", "A", false},
		{"update_after_rollback_publish", "after_rollback_publish", true, false, false, "B", "A", false},
		{"legacy_after_rollback_publish", "after_rollback_publish", true, true, false, "B", "A", false},
		{"legacy_recovery_service_failure", "after_rollback_publish", true, true, true, "B", "A", true},
	}
	if rollback {
		cases = []struct {
			name, point          string
			bad, legacy, badFrom bool
			w, p                 string
			j                    bool
		}{
			{"after_previous_copy", "after_previous_copy", false, false, false, "C", "B", false},
			{"after_publish_healthy", "after_publish", false, false, false, "B", "C", false},
			{"after_publish_unhealthy", "after_publish", true, false, false, "C", "B", false},
			{"after_commit_unlink", "after_commit_unlink", false, false, false, "B", "C", false},
			{"during_previous_copy", "during_previous_copy", false, false, false, "C", "B", false},
		}
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newTransactionFixture(t, "darwin/arm64", w8runtime.StatusInstalledLoadedRunning)
			if rollback {
				if err := f.lease.RemoveStage(context.Background(), f.stage); err != nil {
					t.Fatal(err)
				}
				for name, value := range map[string]string{"w8ro": "C", ".w8ro.previous": "B", "source": "B"} {
					mode := os.FileMode(0700)
					if name == ".w8ro.previous" {
						mode = 0600
					}
					if err := os.WriteFile(f.path(name), executableSentinel(value), mode); err != nil {
						t.Fatal(err)
					}
				}
			}
			if err := f.lease.Close(); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(f.home, "manager"), []byte(w8runtime.StatusInstalledLoadedRunning), 0600); err != nil {
				t.Fatal(err)
			}
			env := append(os.Environ(), "HOME="+f.home, "W8RO_TRANSACTION_CHILD="+f.home, "W8RO_TRANSACTION_POINT="+c.point, fmt.Sprint("W8RO_TRANSACTION_BAD=", boolNumber(c.bad)), fmt.Sprint("W8RO_TRANSACTION_LEGACY=", boolNumber(c.legacy)))
			ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
			defer cancel()
			command := exec.CommandContext(ctx, os.Args[0], "-test.run=^"+testName+"$", "-test.timeout=110s")
			command.Env = env
			output, err := command.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			var stderr strings.Builder
			command.Stderr = &stderr
			if err := command.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() { _ = command.Process.Kill() }()
			ready := make(chan bool, 1)
			go func() {
				scan := bufio.NewScanner(output)
				for scan.Scan() {
					if scan.Text() == "checkpoint" {
						ready <- true
						return
					}
				}
				ready <- false
			}()
			select {
			case ok := <-ready:
				if !ok {
					_ = command.Wait()
					t.Fatal("no checkpoint", stderr.String())
				}
			case <-time.After(60 * time.Second):
				_ = command.Process.Kill()
				_ = command.Wait()
				t.Fatal("checkpoint guard", stderr.String())
			}
			if err := command.Process.Signal(syscall.SIGKILL); err != nil {
				t.Fatal(err)
			}
			if err := command.Wait(); err == nil {
				t.Fatal("child was not killed")
			}
			// Before recovery, a pending transaction must never have changed previous.
			if _, err := os.Stat(f.path(".w8ro.txn")); err == nil {
				raw, _ := os.ReadFile(f.path(".w8ro.previous"))
				previous := "A"
				if rollback {
					previous = "B"
				}
				if string(raw) != string(executableSentinel(previous)) {
					t.Fatal("previous changed during transaction")
				}
			}
			recovery := exec.CommandContext(ctx, os.Args[0], "-test.run=^"+testName+"$", "-test.timeout=110s")
			recovery.Env = append(env, "W8RO_TRANSACTION_RECOVER=1", fmt.Sprint("W8RO_TRANSACTION_BAD_FROM=", boolNumber(c.badFrom)))
			if output, err := recovery.CombinedOutput(); err != nil {
				t.Fatalf("recovery %v: %s", err, output)
			}
			f.assertDisk(t, c.w, c.p, c.j)
			if rollback {
				entries, _ := os.ReadDir(filepath.Dir(f.path("w8ro")))
				for _, e := range entries {
					if strings.HasPrefix(e.Name(), ".w8ro.stage.") {
						t.Fatal("stage residue", e.Name())
					}
				}
			}
			state, err := os.ReadFile(filepath.Join(f.home, "manager"))
			if err != nil {
				t.Fatal(err)
			}
			if c.badFrom {
				if string(state) != string(w8runtime.StatusInstalledLoadedRunning) {
					t.Fatal("failed recovery lost runtime")
				}
			} else if string(state) != string(w8runtime.StatusInstalledLoadedRunning) {
				t.Fatalf("prior running target not restored: %s", state)
			}
		})
	}
}
func boolNumber(v bool) int {
	if v {
		return 1
	}
	return 0
}

func digestForTest(raw []byte) [32]byte { return sha256.Sum256(raw) }
