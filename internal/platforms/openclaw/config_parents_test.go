package openclaw

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/abenzerps/w8ro/internal/app"
)

func TestUnsafeConfigParentsRejectBeforeRuntimeAndCredentials(t *testing.T) {
	for _, present := range []bool{false, true} {
		for _, desired := range []app.PlatformDesiredState{app.PlatformDesiredConnected, app.PlatformDesiredDisconnected} {
			name := string(desired) + "_absent"
			if present {
				name = string(desired) + "_present"
			}
			t.Run(name, func(t *testing.T) {
				parent := t.TempDir()
				directory := filepath.Join(parent, "config")
				if err := os.Mkdir(directory, 0700); err != nil {
					t.Fatal(err)
				}
				path := filepath.Join(directory, "openclaw.json")
				if present {
					if err := os.WriteFile(path, []byte("{}\n"), 0600); err != nil {
						t.Fatal(err)
					}
				}
				validator := &syncValidator{}
				port := mustTestPort(t, path, validator).(*platformPort)
				coord := newTestCoordinator(t)
				key := coord.key
				entropy := bytes.NewReader(bytes.Repeat([]byte{1}, 128))
				port.entropy = entropy
				inspected, err := port.Inspect(context.Background())
				if err != nil {
					t.Fatal(err)
				}
				planned, err := port.Plan(inspected, desired)
				if err != nil {
					t.Fatal(err)
				}
				// A malformed runtime store would panic if reached; initial rejection must precede it.
				port.runtime = &runtimeStore{}
				if err := os.Chmod(parent, 0777); err != nil {
					t.Fatal(err)
				}
				before := snapshotTestTree(t, parent)
				check := func(err error) {
					t.Helper()
					var e *app.PlatformError
					if !errors.As(err, &e) || e.Code() != "openclaw_directory_unsafe" {
						t.Fatalf("error=%v", err)
					}
				}
				_, err = port.Inspect(context.Background())
				check(err)
				health, err := port.InspectModelList(context.Background(), coord)
				if err != nil || health.View().ConnectionIssue != app.PlatformIssueConfigUnsafe {
					t.Fatalf("unsafe inspection=%v %v", health, err)
				}
				_, err = port.SynchronizeModelList(context.Background(), coord)
				check(err)
				_, err = port.Apply(context.Background(), planned, coord)
				check(err)
				registry, err := app.NewPlatformRegistry([]app.PlatformRegistration{{Descriptor: port.Descriptor(), Factory: func() (app.PlatformPort, error) { return port, nil }}})
				if err != nil {
					t.Fatal(err)
				}
				service, err := app.NewPlatformService(registry, coord)
				if err != nil {
					t.Fatal(err)
				}
				_, err = service.Reconcile(context.Background(), PlatformID, desired)
				check(err)
				if coord.withCalls != 0 || coord.removeCalls != 0 || coord.callbackCalls != 0 || coord.key != key || validator.calls != 0 || entropy.Len() != 128 {
					t.Fatal("unsafe parent reached mutation pipeline")
				}
				if !bytes.Equal(before, snapshotTestTree(t, parent)) {
					t.Fatal("unsafe parent mutated tree")
				}
			})
		}
	}
}

func TestOpenClawConfigParentsAllowGroupWriteAndSymlinks(t *testing.T) {
	parent := t.TempDir()
	directory := filepath.Join(parent, "config")
	if err := os.Mkdir(directory, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(parent, 0775); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(parent, "link")
	if err := os.Symlink(".", link); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(link, "config", "openclaw.json")
	port := mustTestPort(t, path, acceptingValidator{})
	coord := newTestCoordinator(t)
	inspected, err := port.Inspect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	planned, err := port.Plan(inspected, app.PlatformDesiredConnected)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = port.Apply(context.Background(), planned, coord); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(directory, 0755); err != nil {
		t.Fatal(err)
	}
	if err := validatePrivateDirectory(directory); err == nil {
		t.Fatal("unsafe target accepted")
	}
}

func TestOpenClawRechecksConfigParentsAfterValidation(t *testing.T) {
	parent := t.TempDir()
	directory := filepath.Join(parent, "config")
	if err := os.Mkdir(directory, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(directory, "openclaw.json")
	if err := os.WriteFile(path, []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	validator := &syncValidator{during: func() {
		if err := os.Chmod(parent, 0777); err != nil {
			t.Fatal(err)
		}
	}}
	port := mustTestPort(t, path, validator)
	coord := newTestCoordinator(t)
	inspected, err := port.Inspect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	planned, err := port.Plan(inspected, app.PlatformDesiredConnected)
	if err != nil {
		t.Fatal(err)
	}
	_, err = port.Apply(context.Background(), planned, coord)
	var typed *app.PlatformError
	if !errors.As(err, &typed) || typed.Code() != "openclaw_apply_stale" {
		t.Fatal("unsafe drift not rejected", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil || string(raw) != "{}\n" {
		t.Fatal("target changed")
	}
	entries, err := os.ReadDir(directory)
	if err != nil || len(entries) != 1 {
		t.Fatal("temp created through unsafe parent")
	}
}

type directoryOwnerInfo struct {
	os.FileInfo
	stat syscall.Stat_t
}

func (i directoryOwnerInfo) Sys() any { return &i.stat }

func TestAbsentConfigDirectoryRejectsParentBeforeMutation(t *testing.T) {
	for _, kind := range []string{"symlink", "root_owner", "unsafe_ancestor", "deleted_target"} {
		t.Run(kind, func(t *testing.T) {
			parent := t.TempDir()
			directory := filepath.Join(parent, "absent")
			if kind == "symlink" || kind == "deleted_target" {
				alias := filepath.Join(t.TempDir(), "link")
				if err := os.Symlink(parent, alias); err != nil {
					t.Fatal(err)
				}
				directory = filepath.Join(alias, "absent")
			}
			if kind == "deleted_target" {
				if err := os.Mkdir(directory, 0700); err != nil {
					t.Fatal(err)
				}
			}
			validator := &syncValidator{}
			port := mustTestPort(t, filepath.Join(directory, "openclaw.json"), validator).(*platformPort)
			inspected, err := port.Inspect(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			planned, err := port.Plan(inspected, app.PlatformDesiredConnected)
			if err != nil {
				t.Fatal(err)
			}
			port.runtime = &runtimeStore{} // Must not be reached by directory admission failure.
			if kind == "root_owner" {
				port.parentLstat = func(path string) (os.FileInfo, error) {
					info, err := os.Lstat(path)
					if err != nil {
						return nil, err
					}
					stat := *info.Sys().(*syscall.Stat_t)
					stat.Uid = uint32(os.Geteuid()) + 1
					if kind == "root_owner" && os.Geteuid() != 0 {
						stat.Uid = 0
					}
					return directoryOwnerInfo{FileInfo: info, stat: stat}, nil
				}
			}
			if kind == "unsafe_ancestor" {
				if err := os.Chmod(parent, 0777); err != nil {
					t.Fatal(err)
				}
			}
			if kind == "deleted_target" {
				if err := os.Remove(directory); err != nil {
					t.Fatal(err)
				}
			}
			coord := newTestCoordinator(t)
			key := coord.key
			entropy := bytes.NewReader(bytes.Repeat([]byte{1}, 128))
			port.entropy = entropy
			_, err = port.Apply(context.Background(), planned, coord)
			var typed *app.PlatformError
			want := app.PlatformErrorCode("openclaw_apply_unavailable")
			if kind == "unsafe_ancestor" {
				want = "openclaw_directory_unsafe"
			}
			if kind == "deleted_target" {
				want = "openclaw_apply_stale"
			}
			if !errors.As(err, &typed) || typed.Code() != want {
				t.Fatal("wrong admission failure", err)
			}
			if coord.withCalls != 0 || coord.removeCalls != 0 || coord.callbackCalls != 0 || coord.key != key || validator.calls != 0 || entropy.Len() != 128 {
				t.Fatal("directory rejection reached downstream mutation")
			}
			if _, err := os.Lstat(directory); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("directory was created", err)
			}
		})
	}
}
