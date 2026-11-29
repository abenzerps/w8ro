package localfs

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/config"
	"golang.org/x/sys/unix"
)

func dataFixture(t *testing.T) (string, string) {
	t.Helper()
	home := safeScratch(t)
	root := filepath.Join(home, config.StateDirName)
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	for _, name := range config.DataFileNames() {
		mustWrite(t, filepath.Join(root, name), 0600, []byte("SENTINEL_DATA"))
		mustWrite(t, filepath.Join(root, "."+name+".tmp-"+strings.Repeat("a", 32)), 0600, []byte("SENTINEL_TEMP"))
	}
	mustWrite(t, filepath.Join(root, config.MutationLockFileName), 0600, nil)
	return home, root
}

func dataLock(t *testing.T, home string) *DataRemoval {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	plan, err := LockUninstallData(ctx, home)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = plan.Close() })
	return plan
}

func TestUninstallDataOpenDoesNotScanWriterTemporary(t *testing.T) {
	home, root := dataFixture(t)
	writer, err := newScopedForTarget(t, root, "state.json").TryLock(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	// An exclusive writer can still be setting the mode of its newly created temp.
	temporary := filepath.Join(root, ".state.json.tmp-"+strings.Repeat("0", 32))
	if err := os.WriteFile(temporary, []byte("SENTINEL_WRITER_TEMP"), 0000); err != nil {
		t.Fatal(err)
	}
	plan, err := openUninstallData(context.Background(), home)
	if err != nil {
		t.Fatalf("opening the root scanned an active writer's namespace: %v", err)
	}
	if err := plan.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(temporary, 0600); err != nil {
		t.Fatal(err)
	}
}

func removeDataFixture(t *testing.T, home string) {
	t.Helper()
	plan := dataLock(t, home)
	for plan.Remaining() > 0 {
		if err := plan.RemoveNext(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if gone, err := plan.Finish(context.Background()); !gone || err != nil {
		t.Fatalf("finish: %v %v", gone, err)
	}
	if err := plan.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestUninstallDataInventoryAndAbsentRoot(t *testing.T) {
	home, root := dataFixture(t)
	before, _ := os.ReadDir(root)
	if err := CheckUninstallData(context.Background(), home); err != nil {
		t.Fatal(err)
	}
	after, _ := os.ReadDir(root)
	if !reflect.DeepEqual(before, after) {
		t.Fatal("preflight mutated root")
	}
	plan := dataLock(t, home)
	if got := plan.entries[len(plan.entries)-1].name; got != config.StateFileName {
		t.Fatal("state not last")
	}
	for plan.Remaining() > 0 {
		if err := plan.RemoveNext(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if gone, err := plan.Finish(context.Background()); !gone || err != nil {
		t.Fatal(gone, err)
	}
	_ = plan.Close()
	if err := CheckUninstallData(context.Background(), home); err != nil {
		t.Fatal(err)
	}
	removeDataFixture(t, home)
	if _, err := os.Lstat(root); !os.IsNotExist(err) {
		t.Fatal("missing root recreated")
	}
}

func TestUninstallDataPreflightRejectsForeignWithoutMutation(t *testing.T) {
	for _, kind := range []string{"name", "short-temp", "uppercase-temp", "lock-temp", "directory", "symlink", "hardlink", "fifo", "mode", "lock-content", "root-mode"} {
		t.Run(kind, func(t *testing.T) {
			home, root := dataFixture(t)
			path := filepath.Join(root, "state.json")
			switch kind {
			case "name":
				mustWrite(t, filepath.Join(root, "foreign"), 0600, []byte("SENTINEL_FOREIGN"))
			case "short-temp":
				mustWrite(t, filepath.Join(root, ".state.json.tmp-short"), 0600, nil)
			case "uppercase-temp":
				mustWrite(t, filepath.Join(root, ".state.json.tmp-"+strings.Repeat("B", 32)), 0600, nil)
			case "lock-temp":
				mustWrite(t, filepath.Join(root, ".mutation.lock.tmp-"+strings.Repeat("a", 32)), 0600, nil)
			case "directory":
				if err := os.Mkdir(filepath.Join(root, "catalog.json"+".dir"), 0700); err != nil {
					t.Fatal(err)
				}
			case "symlink", "hardlink", "fifo":
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				var err error
				if kind == "symlink" {
					err = os.Symlink("quota.json", path)
				}
				if kind == "hardlink" {
					err = os.Link(filepath.Join(root, "quota.json"), path)
				}
				if kind == "fifo" {
					err = unix.Mkfifo(path, 0600)
				}
				if err != nil {
					t.Fatal(err)
				}
			case "mode":
				if err := os.Chmod(path, 0644); err != nil {
					t.Fatal(err)
				}
			case "root-mode":
				if err := os.Chmod(root, 0755); err != nil {
					t.Fatal(err)
				}
			case "lock-content":
				mustWrite(t, filepath.Join(root, "mutation.lock"), 0600, []byte("SENTINEL_BAD_LOCK"))
			}
			before, _ := os.ReadDir(root)
			if err := CheckUninstallData(context.Background(), home); err == nil {
				t.Fatal("foreign input admitted")
			}
			after, _ := os.ReadDir(root)
			if !reflect.DeepEqual(before, after) {
				t.Fatal("preflight changed entries")
			}
		})
	}
}

func TestUninstallDataEntryBound(t *testing.T) {
	for _, count := range []int{256, 257} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			home := safeScratch(t)
			root := filepath.Join(home, ".w8ro")
			if err := os.Mkdir(root, 0700); err != nil {
				t.Fatal(err)
			}
			mustWrite(t, filepath.Join(root, "mutation.lock"), 0600, nil)
			for i := 0; i < count-1; i++ {
				mustWrite(t, filepath.Join(root, fmt.Sprintf(".state.json.tmp-%032x", i)), 0600, nil)
			}
			err := CheckUninstallData(context.Background(), home)
			if (err == nil) != (count == 256) {
				t.Fatalf("bound: %v", err)
			}
			if entries, err := os.ReadDir(root); err != nil || len(entries) != count {
				t.Fatal("preflight changed entries", err)
			}
		})
	}
}

func TestUninstallDataEveryStepResumes(t *testing.T) {
	t.Parallel()
	baseHome, _ := dataFixture(t)
	base := dataLock(t, baseHome)
	steps := (base.Remaining() + 2) * 3
	_ = base.Close()
	for stop := 0; stop < steps; stop++ {
		t.Run(fmt.Sprint(stop), func(t *testing.T) {
			t.Parallel()
			home, root := dataFixture(t)
			plan := dataLock(t, home)
			seen := 0
			plan.hook = func(string) error {
				current := seen
				seen++
				if current == stop {
					return errors.New("SENTINEL_FAULT")
				}
				return nil
			}
			var err error
			for plan.Remaining() > 0 && err == nil {
				err = plan.RemoveNext(context.Background())
			}
			if err == nil {
				_, err = plan.Finish(context.Background())
			}
			if err == nil {
				t.Fatal("fault not observed")
			}
			_ = plan.Close()
			removeDataFixture(t, home)
			if _, err := os.Lstat(root); !os.IsNotExist(err) {
				t.Fatal("resume left root")
			}
		})
	}
}

func TestUninstallDataCrashHelper(t *testing.T) {
	home := os.Getenv("W8RO_UNINSTALL_DATA_CRASH_HOME")
	if home == "" {
		return
	}
	var stop int
	if _, err := fmt.Sscan(os.Getenv("W8RO_UNINSTALL_DATA_CRASH_POINT"), &stop); err != nil {
		t.Fatal(err)
	}
	plan := dataLock(t, home)
	seen := 0
	plan.hook = func(string) error {
		if seen == stop {
			os.Exit(0)
		}
		seen++
		return nil
	}
	for plan.Remaining() > 0 {
		if err := plan.RemoveNext(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := plan.Finish(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Fatal("crash boundary not reached")
}

func TestUninstallDataCrashPrefixes(t *testing.T) {
	t.Parallel()
	home, _ := dataFixture(t)
	plan := dataLock(t, home)
	steps := (plan.Remaining() + 2) * 3
	_ = plan.Close()
	for stop := 0; stop < steps; stop++ {
		t.Run(fmt.Sprint(stop), func(t *testing.T) {
			t.Parallel()
			home, root := dataFixture(t)
			command := exec.Command(os.Args[0], "-test.run=^TestUninstallDataCrashHelper$")
			command.Env = append(os.Environ(), "W8RO_UNINSTALL_DATA_CRASH_HOME="+home, fmt.Sprintf("W8RO_UNINSTALL_DATA_CRASH_POINT=%d", stop))
			if out, err := command.CombinedOutput(); err != nil {
				t.Fatalf("child: %v %s", err, out)
			}
			removeDataFixture(t, home)
			if _, err := os.Lstat(root); !os.IsNotExist(err) {
				t.Fatal("crash prefix did not converge")
			}
		})
	}
}

func TestUninstallDataContentionAndNewLockBoundary(t *testing.T) {
	for _, kind := range []string{"temporary", "rename", "deadline"} {
		t.Run(kind, func(t *testing.T) {
			home, root := dataFixture(t)
			scoped := newScopedForTarget(t, root, "state.json")
			writer, err := scoped.TryLock(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			defer writer.Close()
			temporary := filepath.Join(root, ".state.json.tmp-"+strings.Repeat("0", 32))
			if kind != "deadline" {
				if err := os.WriteFile(temporary, []byte("SENTINEL_WRITER_TEMP"), 0000); err != nil {
					t.Fatal(err)
				}
			}
			before, err := os.ReadDir(root)
			if err != nil {
				t.Fatal(err)
			}
			clock := &dataDeadlineContext{Context: context.Background(), deadline: time.Now().Add(time.Second), done: make(chan struct{})}
			waits := 0
			plan, err := lockUninstallData(clock, home, func(ctx context.Context) error {
				waits++
				if waits != 1 {
					t.Fatal("writer release was not observed")
				}
				if kind == "deadline" {
					close(clock.done)
					return checkContext(ctx)
				}
				if err := os.Chmod(temporary, 0600); err != nil {
					t.Fatal(err)
				}
				if kind == "rename" {
					if err := os.Rename(temporary, filepath.Join(root, "state.json")); err != nil {
						t.Fatal(err)
					}
				}
				return writer.Close()
			})
			if waits != 1 {
				t.Fatalf("state lock was not awaited: %v", err)
			}
			if kind == "deadline" {
				if errorCode(err) != CodeLockBusy || !errors.Is(err, context.DeadlineExceeded) || plan != nil {
					t.Fatal("wrong deadline result", err)
				}
				after, err := os.ReadDir(root)
				if err != nil || !reflect.DeepEqual(before, after) {
					t.Fatal("busy wait changed entries")
				}
				return
			}
			if err != nil {
				t.Fatal("writer activity caused a false rejection", err)
			}
			defer plan.Close()
			if _, err := scoped.TryLock(context.Background()); errorCode(err) != CodeLockBusy {
				t.Fatal("purge failed to acquire writer's lock", err)
			}
		})
	}
	home, root := dataFixture(t)
	scoped := newScopedForTarget(t, root, "state.json")
	plan := dataLock(t, home)
	if _, err := scoped.TryLock(context.Background()); errorCode(err) != CodeLockBusy {
		t.Fatal("purge does not exclude writer", err)
	}
	for plan.Remaining() > 0 {
		if err := plan.RemoveNext(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	plan.hook = func(point string) error {
		if point == "after-sync" {
			mustWrite(t, filepath.Join(root, "mutation.lock"), 0600, nil)
		}
		return nil
	}
	if gone, err := plan.Finish(context.Background()); gone || err == nil {
		t.Fatal("new lock removed", gone, err)
	}
	if _, err := os.Lstat(filepath.Join(root, "mutation.lock")); err != nil {
		t.Fatal("new lock lost")
	}
	_ = plan.Close()
	removeDataFixture(t, home)
}

type dataDeadlineContext struct {
	context.Context
	deadline time.Time
	done     chan struct{}
}

func (ctx *dataDeadlineContext) Deadline() (time.Time, bool) { return ctx.deadline, true }
func (ctx *dataDeadlineContext) Done() <-chan struct{}       { return ctx.done }
func (ctx *dataDeadlineContext) Err() error {
	select {
	case <-ctx.done:
		return context.DeadlineExceeded
	default:
		return nil
	}
}

func TestUninstallDataPreflightCreatesOnlyMissingLock(t *testing.T) {
	home := safeScratch(t)
	root := filepath.Join(home, ".w8ro")
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	if err := CheckUninstallData(context.Background(), home); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(root)
	if err != nil || len(entries) != 1 || entries[0].Name() != "mutation.lock" {
		t.Fatal("unexpected preflight mutation", entries, err)
	}
	writer, err := newScopedForTarget(t, root, "state.json").TryLock(context.Background())
	if err != nil {
		t.Fatal("preflight retained the lock", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestUninstallDataRevalidatesTargetAndCancellation(t *testing.T) {
	for _, kind := range []string{"replace", "foreign", "cancel"} {
		t.Run(kind, func(t *testing.T) {
			home, root := dataFixture(t)
			plan := dataLock(t, home)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			switch kind {
			case "replace":
				path := filepath.Join(root, plan.entries[0].name)
				if err := os.Rename(path, filepath.Join(root, "foreign")); err != nil {
					t.Fatal(err)
				}
				mustWrite(t, path, 0600, []byte("SENTINEL_REPLACEMENT"))
			case "foreign":
				mustWrite(t, filepath.Join(root, "foreign"), 0600, nil)
			case "cancel":
				cancel()
			}
			if kind == "foreign" {
				for plan.Remaining() > 0 {
					if err := plan.RemoveNext(ctx); err != nil {
						t.Fatal(err)
					}
				}
				if gone, err := plan.Finish(ctx); gone || err == nil {
					t.Fatal("foreign entry removed")
				}
			} else if err := plan.RemoveNext(ctx); err == nil {
				t.Fatal("changed/canceled target removed")
			}
		})
	}
}

func TestUninstallDataAcceptsProductChannelCheckStamp(t *testing.T) {
	home := safeScratch(t)
	root := filepath.Join(home, config.StateDirName)
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(root, config.StateFileName), 0600, []byte("SENTINEL_STATE"))
	mustWrite(t, filepath.Join(root, config.MutationLockFileName), 0600, nil)
	stamp := filepath.Join(root, config.ChannelCheckFileName)
	mustWrite(t, stamp, 0600, []byte("{\n  \"schema\": 1,\n  \"channel\": \"stable\",\n  \"checked_at\": 1793577600\n}\n"))

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	plan, err := LockUninstallData(ctx, home)
	if err != nil {
		t.Fatalf("check stamp classified as foreign: %v", err)
	}
	names := make([]string, 0, len(plan.entries))
	for _, entry := range plan.entries {
		names = append(names, entry.name)
	}
	if !reflect.DeepEqual(names, []string{config.ChannelCheckFileName, config.StateFileName}) {
		t.Fatalf("entries = %v", names)
	}
	if err := plan.Close(); err != nil {
		t.Fatal(err)
	}

	// A genuinely foreign entry still blocks the same plan.
	mustWrite(t, filepath.Join(root, "foreign.sentinel"), 0600, nil)
	if _, err := LockUninstallData(ctx, home); errorCode(err) != CodeTargetUnsafe {
		t.Fatalf("foreign entry error = %v", err)
	}
}

func TestUninstallPresenceIsMetadataOnly(t *testing.T) {
	for _, kind := range []string{"absent", "empty", "opaque", "active-writer", "symlink", "unsafe-root", "canceled", "deadline"} {
		t.Run(kind, func(t *testing.T) {
			home := safeScratch(t)
			root := filepath.Join(home, config.StateDirName)
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			wantPresent, wantError := false, false
			switch kind {
			case "empty", "opaque", "active-writer", "unsafe-root":
				if err := os.Mkdir(root, 0700); err != nil {
					t.Fatal(err)
				}
				wantPresent = true
			case "symlink":
				if err := os.Symlink(home, root); err != nil {
					t.Fatal(err)
				}
				wantError = true
			case "canceled":
				cancel()
				wantError = true
			case "deadline":
				expired, stop := context.WithDeadline(context.Background(), time.Unix(0, 0))
				defer stop()
				ctx = expired
				wantError = true
			}
			if kind == "opaque" || kind == "active-writer" {
				// A scan would reject the foreign FIFO and unreadable state.
				if err := unix.Mkfifo(filepath.Join(root, "SENTINEL_FOREIGN_FIFO"), 0600); err != nil {
					t.Fatal(err)
				}
				mustWrite(t, filepath.Join(root, config.StateFileName), 0000, []byte("SENTINEL_UNREADABLE"))
			}
			if kind == "active-writer" {
				writer, err := newScopedForTarget(t, root, config.StateFileName).TryLock(ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer writer.Close()
			}
			if kind == "unsafe-root" {
				if err := os.Chmod(root, 0755); err != nil {
					t.Fatal(err)
				}
				wantError = true
			}
			present, err := UninstallDataPresent(ctx, home)
			if (err != nil) != wantError || (!wantError && present != wantPresent) {
				t.Fatalf("present=%v err=%v", present, err)
			}
			if kind != "active-writer" && kind != "symlink" {
				if _, err := os.Lstat(filepath.Join(root, config.MutationLockFileName)); !os.IsNotExist(err) {
					t.Fatal("presence created state lock", err)
				}
			}
			if kind == "absent" {
				if _, err := os.Lstat(root); !os.IsNotExist(err) {
					t.Fatal("presence created root", err)
				}
			}
		})
	}
}

func TestUninstallPresenceRevalidationAndDescriptorCleanup(t *testing.T) {
	for _, kind := range []string{"present", "absent", "appeared", "replaced", "io", "close-failure", "root-acl"} {
		t.Run(kind, func(t *testing.T) {
			home := safeScratch(t)
			root := filepath.Join(home, config.StateDirName)
			if kind != "absent" && kind != "appeared" {
				if err := os.Mkdir(root, 0700); err != nil {
					t.Fatal(err)
				}
			}
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			plan, err := openUninstallData(ctx, home)
			if err != nil {
				t.Fatal(err)
			}
			parentFD, rootFD := plan.parent, plan.root
			switch kind {
			case "appeared":
				if err := os.Mkdir(root, 0700); err != nil {
					t.Fatal(err)
				}
			case "replaced":
				if err := os.Rename(root, root+"-SENTINEL"); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(root, 0700); err != nil {
					t.Fatal(err)
				}
			case "io":
				if err := unix.Close(plan.parent); err != nil {
					t.Fatal(err)
				}
			case "close-failure":
				if err := unix.Close(plan.root); err != nil {
					t.Fatal(err)
				}
			case "root-acl":
				plan.scoped.acl = platformACLState{}
			}
			present, err := uninstallDataPresence(ctx, plan)
			wantError := kind != "present" && kind != "absent"
			if (err != nil) != wantError || (!wantError && present != (kind == "present")) {
				t.Fatalf("present=%v err=%v", present, err)
			}
			if plan.root != -1 || plan.parent != -1 {
				t.Fatal("presence retained descriptors")
			}
			for _, fd := range []int{parentFD, rootFD} {
				if fd >= 0 {
					if _, err := unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0); !errors.Is(err, unix.EBADF) {
						t.Fatal("descriptor still open", fd, err)
					}
				}
			}
		})
	}
}

func TestCheckUninstallDataWithWaitSeam(t *testing.T) {
	t.Run("nil-wait-uses-production-path", func(t *testing.T) {
		home, _ := dataFixture(t)
		if err := CheckUninstallDataWithWait(t.Context(), home, nil); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("injected-wait-handles-busy-deadline", func(t *testing.T) {
		home, root := dataFixture(t)
		writer, err := newScopedForTarget(t, root, "state.json").TryLock(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer writer.Close()
		waits := 0
		err = CheckUninstallDataWithWait(t.Context(), home, func(ctx context.Context) error {
			waits++
			if _, ok := ctx.Deadline(); !ok {
				t.Fatal("missing scan deadline")
			}
			return context.DeadlineExceeded
		})
		if waits != 1 || errorCode(err) != CodeLockBusy || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("waits=%d err=%v", waits, err)
		}
	})
}
