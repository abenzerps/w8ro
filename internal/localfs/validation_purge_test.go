package localfs

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
)

func validationOrphan(t *testing.T, root string) string {
	t.Helper()
	path := filepath.Join(root, validationDirectoryPrefix+strings.Repeat("a", 32))
	mustMkdir(t, path, 0700)
	mustWrite(t, filepath.Join(path, "openclaw.json"), 0600, []byte("SENTINEL_CONFIG_KEY"))
	mustMkdir(t, filepath.Join(path, "state"), 0700)
	mustWrite(t, filepath.Join(path, "state", "sentinel"), 0600, []byte("SENTINEL_STATE_KEY"))
	return path
}

func TestUninstallDataPurgesValidationWorkspaceBeforeCanonicalState(t *testing.T) {
	home, root := dataFixture(t)
	workspace := validationOrphan(t, root)
	plan := dataLock(t, home)
	if plan.entries[len(plan.entries)-1].name != "state.json" {
		t.Fatal("canonical state not last")
	}
	for plan.Remaining() > 0 {
		entry := plan.entries[plan.index]
		if entry.name == "state.json" {
			if _, err := os.Lstat(workspace); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("workspace outlived canonical state")
			}
		}
		if err := plan.RemoveNext(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if gone, err := plan.Finish(context.Background()); !gone || err != nil {
		t.Fatal(gone, err)
	}
	if _, err := os.Lstat(root); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("root retained")
	}
}

func TestUninstallDataLiveValidationWorkspaceUsesBoundedBusyPath(t *testing.T) {
	home, root := dataFixture(t)
	scoped := newScopedForTarget(t, root, "state.json")
	workspace, err := scoped.CreateValidationDirectory(context.Background(), []byte("SENTINEL_ACTIVE"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := workspace.Close(context.Background()); err != nil {
			t.Error(err)
		}
	}()
	before, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	waits := 0
	_, err = lockUninstallData(ctx, home, func(context.Context) error {
		waits++
		// A retry must release the canonical lease while the validator retains
		// its private lease, so its Close can complete independently.
		lease, err := scoped.TryLock(context.Background())
		if err != nil {
			t.Fatal("canonical lock retained across busy wait", err)
		}
		if err := lease.Close(); err != nil {
			t.Fatal(err)
		}
		return context.DeadlineExceeded
	})
	if errorCode(err) != CodeLockBusy || waits != 1 {
		t.Fatal("workspace did not use busy retry", err)
	}
	after, err := os.ReadDir(root)
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatal("busy scan mutated root")
	}
	if data, err := os.ReadFile(filepath.Join(workspace.Path(), "openclaw.json")); err != nil || string(data) != "SENTINEL_ACTIVE" {
		t.Fatal("live candidate changed")
	}
}

func TestUninstallDataUnsafeValidationWorkspaceRejectsBeforeRemoval(t *testing.T) {
	for _, kind := range []string{"symlink", "wide", "depth", "count", "prefix", "late-foreign"} {
		t.Run(kind, func(t *testing.T) {
			home, root := dataFixture(t)
			workspace := validationOrphan(t, root)
			switch kind {
			case "symlink":
				if err := os.Symlink(filepath.Join(root, "state.json"), filepath.Join(workspace, "state", "link")); err != nil {
					t.Fatal(err)
				}
			case "wide":
				if err := os.Chmod(filepath.Join(workspace, "openclaw.json"), 0644); err != nil {
					t.Fatal(err)
				}
			case "depth":
				path := workspace
				for range 9 {
					path = filepath.Join(path, "nested")
					mustMkdir(t, path, 0700)
				}
			case "count":
				for i := range 256 {
					mustWrite(t, filepath.Join(workspace, "entry-"+strconv.Itoa(i)), 0600, nil)
				}
			case "prefix":
				if err := os.Rename(workspace, filepath.Join(root, validationDirectoryPrefix+strings.Repeat("B", 32))); err != nil {
					t.Fatal(err)
				}
			case "late-foreign":
				mustWrite(t, filepath.Join(root, "zz-foreign"), 0600, []byte("SENTINEL_FOREIGN"))
			}
			before, err := os.ReadDir(root)
			if err != nil {
				t.Fatal(err)
			}
			if err := CheckUninstallData(context.Background(), home); errorCode(err) != CodeTargetUnsafe {
				t.Fatalf("unsafe classification %v", err)
			}
			after, err := os.ReadDir(root)
			if err != nil || !reflect.DeepEqual(before, after) {
				t.Fatal("unsafe scan changed root")
			}
			if data, err := os.ReadFile(filepath.Join(root, "state.json")); err != nil || string(data) != "SENTINEL_DATA" {
				t.Fatal("unsafe scan removed state")
			}
		})
	}
}

func TestValidationResidueVanishingOrReplacementBetweenListAndOpen(t *testing.T) {
	for _, point := range []string{"list", "open"} {
		for _, purge := range []bool{false, true} {
			for _, replace := range []bool{false, true} {
				t.Run(point+"/"+map[bool]string{false: "validate", true: "purge"}[purge]+map[bool]string{false: "/vanish", true: "/replace"}[replace], func(t *testing.T) {
					home, root := dataFixture(t)
					scoped := newScopedForTarget(t, root, "state.json")
					var plan *DataRemoval
					if purge {
						plan = dataLock(t, home)
						scoped = plan.scoped
					}
					workspace := validationOrphan(t, root)
					outside := filepath.Join(home, "outside")
					mustMkdir(t, outside, 0700)
					mustWrite(t, filepath.Join(outside, "sentinel"), 0600, []byte("SENTINEL_OUTSIDE"))
					injected := false
					change := func() {
						injected = true
						if err := os.RemoveAll(workspace); err != nil {
							t.Fatal(err)
						}
						if replace {
							if err := os.Symlink(outside, workspace); err != nil {
								t.Fatal(err)
							}
						}
					}
					if point == "list" {
						scoped.inspection.directoryNames = func(ctx context.Context, fd int) ([]string, error) {
							names, err := directoryNames(ctx, fd)
							if err == nil && !injected {
								change()
							}
							return names, err
						}
					} else {
						open := scoped.inspection.openAt
						scoped.inspection.openAt = func(fd int, name string, flags int) (int, error) {
							if name == filepath.Base(workspace) && !injected {
								change()
							}
							return open(fd, name, flags)
						}
					}
					if purge {
						err := plan.scan(context.Background())
						if (err != nil) != replace {
							t.Fatalf("purge residue result %v", err)
						}
						if replace && errorCode(err) != CodeTargetUnsafe {
							t.Fatal("replacement not unsafe", err)
						}
					} else {
						directory, err := scoped.CreateValidationDirectory(context.Background(), []byte("SENTINEL_NEW"))
						if (err != nil) != replace {
							t.Fatalf("validation residue result %v", err)
						}
						if err == nil {
							if err := directory.Close(context.Background()); err != nil {
								t.Fatal(err)
							}
						}
					}
					if !injected {
						t.Fatal("listing injection was not reached")
					}
					if data, err := os.ReadFile(filepath.Join(outside, "sentinel")); err != nil || string(data) != "SENTINEL_OUTSIDE" {
						t.Fatal("outside target changed")
					}
				})
			}
		}
	}
}

func TestUninstallValidationWorkspaceEveryUnlinkBoundaryResumes(t *testing.T) {
	for stop := range 15 {
		t.Run(strconv.Itoa(stop), func(t *testing.T) {
			home := safeScratch(t)
			root := filepath.Join(home, ".w8ro")
			mustMkdir(t, root, 0700)
			mustWrite(t, filepath.Join(root, "state.json"), 0600, []byte("SENTINEL_DATA"))
			validationOrphan(t, root)
			plan := dataLock(t, home)
			seen := 0
			plan.hook = func(string) error {
				current := seen
				seen++
				if current == stop {
					return errors.New("SENTINEL_STOP")
				}
				return nil
			}
			var err error
			for plan.Remaining() > 0 && err == nil {
				err = plan.RemoveNext(context.Background())
			}
			if err == nil {
				t.Fatal("unlink fault not observed")
			}
			if err := plan.Close(); err != nil {
				t.Fatal(err)
			}
			removeDataFixture(t, home)
		})
	}
}

func TestValidationResidueLiveDirectoryMetadataMayChangeBeforeOpen(t *testing.T) {
	scoped, _ := newTestScope(t, safeScratch(t))
	active, err := scoped.CreateValidationDirectory(context.Background(), []byte("SENTINEL_ACTIVE"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := active.Close(context.Background()); err != nil {
			t.Error(err)
		}
	}()
	injected := false
	open := scoped.inspection.openAt
	scoped.inspection.openAt = func(fd int, name string, flags int) (int, error) {
		if name == filepath.Base(active.Path()) && !injected {
			injected = true
			// Model the live owner's Close removing an empty child while its
			// lease still protects the remaining candidate.
			if err := os.Remove(filepath.Join(active.Path(), "state")); err != nil {
				t.Fatal(err)
			}
		}
		return open(fd, name, flags)
	}
	next, err := scoped.CreateValidationDirectory(context.Background(), []byte("SENTINEL_NEXT"))
	if err != nil {
		t.Fatal("live directory metadata race rejected validation", err)
	}
	if err := next.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !injected {
		t.Fatal("open injection not reached")
	}
	if data, err := os.ReadFile(filepath.Join(active.Path(), "openclaw.json")); err != nil || string(data) != "SENTINEL_ACTIVE" {
		t.Fatal("live candidate removed")
	}
}
