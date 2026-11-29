package openclaw

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/abenzerps/w8ro/internal/app"
)

const servicePATH = "/usr/bin:/bin:/usr/sbin:/sbin"

func TestRuntimeHomebrewGroupWriteAdmission(t *testing.T) {
	home, executable, _ := runtimeFixture(t)
	for _, path := range []string{filepath.Dir(executable), executable} {
		if err := os.Chmod(path, 0o775); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := admitExecutable(context.Background(), executable, home); err != nil {
		t.Fatal("current-owned Homebrew-style 0775 runtime rejected")
	}
	for _, path := range []string{filepath.Dir(executable), executable} {
		if err := os.Chmod(path, 0o777); err != nil {
			t.Fatal(err)
		}
		if _, err := admitExecutable(context.Background(), executable, home); err == nil {
			t.Fatal("other-write admitted")
		}
		if err := os.Chmod(path, 0o775); err != nil {
			t.Fatal(err)
		}
	}
	if runtimeOwnerAllowed(501, 502) || !runtimeOwnerAllowed(501, 501) || !runtimeOwnerAllowed(0, 501) {
		t.Fatal("foreign owner admission")
	}
}

func runtimeFixture(t *testing.T) (home, executable, interpreter string) {
	t.Helper()
	// localfs intentionally rejects world-writable ancestors. Allocate only a
	// fresh test-owned child of HOME; never touch the real canonical state root.
	parent, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	home, err = os.MkdirTemp(parent, ".w8ro-runtime-fixture-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(home); err != nil {
			t.Error(err)
		}
	})
	bin := filepath.Join(home, "bin")
	if err := os.Mkdir(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	interpreter = filepath.Join(bin, "w8ro-fixture-node")
	if err := os.Symlink("/bin/sh", interpreter); err != nil {
		t.Fatal(err)
	}
	executable = filepath.Join(bin, "openclaw")
	if err := os.WriteFile(executable, []byte("#!/usr/bin/env w8ro-fixture-node\nprintf '{\"valid\":true}\\n'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	return
}

func runtimeTestPort(t *testing.T, home string) (*platformPort, *testCoordinator) {
	t.Helper()
	path := filepath.Join(home, "openclaw", "openclaw.json")
	if err := os.Mkdir(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	port := mustTestPortWithResolver(t, path, acceptingValidator{}, staticTestResolver{snapshot: ModelSnapshot{Available: true, Models: presentationSyncModels()}}).(*platformPort)
	var err error
	port.runtime, err = newRuntimeStore(home)
	if err != nil {
		t.Fatal(err)
	}
	return port, newTestCoordinator(t)
}

func runtimeConnect(t *testing.T, port *platformPort, coordinator *testCoordinator) {
	t.Helper()
	inspected, err := port.InspectModelList(context.Background(), coordinator)
	if err != nil {
		t.Fatal(err)
	}
	planned, err := port.Plan(inspected, app.PlatformDesiredConnected)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = port.Apply(context.Background(), planned, coordinator); err != nil {
		t.Fatal(err)
	}
}

func TestRuntimeValidatorInExactServiceEnvironment(t *testing.T) {
	home, executable, interpreter := runtimeFixture(t)
	t.Setenv("PATH", filepath.Dir(executable)+":"+servicePATH)
	binding, err := resolveRuntime(context.Background(), home)
	if err != nil || binding.Executable != executable || binding.Interpreter != interpreter {
		t.Fatal("PATH resolution failed")
	}
	env := []string{"HOME=" + home, "PATH=" + servicePATH, "LC_ALL=C"}
	t.Setenv("PATH", servicePATH)
	if _, err := exec.LookPath("openclaw"); err == nil {
		t.Fatal("service PATH unexpectedly found openclaw")
	}
	// A unique fixture interpreter name keeps this proof independent of any
	// system Node installation. It is a native shell binary, not a Node dependency.
	command := exec.Command(executable, "config", "validate", "--json")
	command.Env = env
	if err := command.Run(); err == nil {
		t.Fatal("env shebang unexpectedly found its interpreter in system PATH")
	}
	validator := registeredValidator{binding: binding, tempBase: home, home: home, baseEnv: env}
	if err := validator.Validate(context.Background(), []byte("{}")); err != nil {
		t.Fatal(err)
	}
	store, err := newRuntimeStore(home)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.mutate(context.Background(), func() error { return nil }, &binding); err != nil {
		t.Fatal(err)
	}
	loaded, err := store.load(context.Background())
	if err != nil || loaded != binding {
		t.Fatal("service could not load its binding")
	}
	if err := (registeredValidator{binding: loaded, tempBase: home, home: home, baseEnv: env}).Validate(context.Background(), []byte("{}")); err != nil {
		t.Fatal(err)
	}
}

func TestRuntimeShebangShapesAndSymlinkSpelling(t *testing.T) {
	home, executable, interpreter := runtimeFixture(t)
	t.Setenv("PATH", filepath.Dir(executable)+":"+servicePATH)
	for _, kind := range []string{"env", "absolute", "binary"} {
		t.Run(kind, func(t *testing.T) {
			var data []byte
			switch kind {
			case "env":
				data = []byte("#!/usr/bin/env w8ro-fixture-node\nprintf x\n")
			case "absolute":
				data = []byte("#!" + interpreter + "\nprintf x\n")
			case "binary":
				var err error
				data, err = os.ReadFile(interpreter)
				if err != nil {
					t.Fatal(err)
				}
			}
			real := filepath.Join(home, "release-"+kind)
			if err := os.WriteFile(real, data, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(executable); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(real, executable); err != nil {
				t.Fatal(err)
			}
			binding, err := resolveRuntime(context.Background(), home)
			if err != nil || binding.Executable != executable {
				t.Fatal("symlink spelling lost or rejected")
			}
			if (binding.Interpreter == "") != (kind == "binary") {
				t.Fatal("incorrect interpreter binding")
			}
		})
	}
	for _, header := range []string{"#!/usr/bin/env -S node --flag\n", "#!/usr/bin/env A=B node\n", "#!/bin/sh -e\n", "#!/usr/bin/env\n", "#!relative\n", "#!" + strings.Repeat("x", 4096), "plain text\n"} {
		if _, _, err := interpreterFor([]byte(header)); err == nil {
			t.Fatal("unsupported shebang accepted")
		}
	}
}

func TestRuntimeRecordStrictCodec(t *testing.T) {
	valid := []byte(`{"schema_version":1,"executable":"/safe/openclaw","interpreter":""}`)
	if _, err := decodeRuntime(valid); err != nil {
		t.Fatal(err)
	}
	for _, raw := range [][]byte{nil, []byte("null"), append(bytes.Clone(valid), []byte(" {}")...), []byte(`{"schema_version":1,"executable":"/safe/openclaw","interpreter":null}`), []byte(`{"schema_version":1,"executable":"/safe/openclaw","interpreter":"","interpreter":""}`), []byte(`{"schema_version":2,"executable":"/safe/openclaw","interpreter":""}`), []byte(`{"schema_version":1,"executable":"relative","interpreter":""}`), []byte(`{"schema_version":1,"executable":"/safe/openclaw","interpreter":"","extra":1}`), bytes.Repeat([]byte(" "), maxRuntimeBytes+1)} {
		if _, err := decodeRuntime(raw); err == nil {
			t.Fatal("invalid runtime record accepted")
		}
	}
}

func TestRuntimeRepairRemoveAndUnavailableNeverWriteConfig(t *testing.T) {
	for _, fault := range []string{"missing", "corrupt", "mode", "symlink", "missing-executable", "unsafe-executable", "missing-interpreter", "unsafe-parent", "changed-shebang"} {
		t.Run(fault, func(t *testing.T) {
			home, executable, interpreter := runtimeFixture(t)
			t.Setenv("PATH", filepath.Dir(executable)+":"+servicePATH)
			port, coordinator := runtimeTestPort(t, home)
			runtimeConnect(t, port, coordinator)
			path := filepath.Join(home, ".w8ro", RuntimeFileName)
			binding, err := port.runtime.load(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			switch fault {
			case "missing":
				err = os.Remove(path)
			case "corrupt":
				err = os.WriteFile(path, []byte("{broken"), 0o600)
			case "mode":
				err = os.Chmod(path, 0o644)
			case "symlink":
				err = os.Remove(path)
				if err == nil {
					err = os.Symlink(executable, path)
				}
			case "missing-executable":
				err = os.Remove(executable)
			case "unsafe-executable":
				err = os.Chmod(executable, 0o777)
			case "missing-interpreter":
				err = os.Remove(interpreter)
			case "unsafe-parent":
				err = os.Chmod(filepath.Dir(executable), 0o777)
			case "changed-shebang":
				err = os.WriteFile(executable, []byte("#!/bin/sh\nprintf '{\"valid\":true}\\n'\n"), 0o700)
			}
			if err != nil {
				t.Fatal(err)
			}
			before, err := os.ReadFile(port.configPath)
			if err != nil {
				t.Fatal(err)
			}
			info, _ := os.Stat(port.configPath)
			for range 2 {
				view, err := port.InspectModelList(context.Background(), coordinator)
				if err != nil || view.View().ModelList != app.PlatformModelListActionRequired || view.View().ModelListReason != "openclaw_cli_unavailable" {
					t.Fatal("runtime problem not actionable")
				}
				status, err := port.SynchronizeModelList(context.Background(), coordinator)
				if status != app.PlatformModelListActionRequired || err == nil || err.Error() != "openclaw_cli_unavailable" {
					t.Fatal("runtime problem did not stop sync")
				}
			}
			after, _ := os.ReadFile(port.configPath)
			afterInfo, _ := os.Stat(port.configPath)
			if !bytes.Equal(before, after) || !info.ModTime().Equal(afterInfo.ModTime()) || !os.SameFile(info, afterInfo) {
				t.Fatal("blocked sync wrote config")
			}
			// Restore only test-owned nodes before explicit repair.
			if fault == "symlink" {
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			}
			if fault == "mode" {
				if err := os.Chmod(path, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if fault == "missing-executable" || fault == "changed-shebang" {
				if err := os.WriteFile(executable, []byte("#!/usr/bin/env w8ro-fixture-node\nprintf '{\"valid\":true}\\n'\n"), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			if fault == "unsafe-executable" {
				if err := os.Chmod(executable, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			if fault == "missing-interpreter" {
				if err := os.Symlink("/bin/sh", interpreter); err != nil {
					t.Fatal(err)
				}
			}
			if fault == "unsafe-parent" {
				if err := os.Chmod(filepath.Dir(executable), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			runtimeConnect(t, port, coordinator)
			if loaded, err := port.runtime.load(context.Background()); err != nil || loaded != binding {
				t.Fatal("repair did not refresh binding")
			}
			inspected, err := port.InspectModelList(context.Background(), coordinator)
			if err != nil {
				t.Fatal(err)
			}
			planned, err := port.Plan(inspected, app.PlatformDesiredDisconnected)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := port.Apply(context.Background(), planned, coordinator); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("remove retained runtime record")
			}
		})
	}
}

func TestRuntimePublicationFailureIsActionRequiredUntilRepair(t *testing.T) {
	home, executable, _ := runtimeFixture(t)
	t.Setenv("PATH", filepath.Dir(executable)+":"+servicePATH)
	port, coordinator := runtimeTestPort(t, home)
	// After config mutation, poison only the record target to simulate a failed
	// publication. The previous valid record was invalidated before mutation.
	runtimeConnect(t, port, coordinator)
	base := port.resolver.(staticTestResolver).snapshot
	base.Models = append(base.Models, ModelDescriptor{ID: "new", Name: "New"})
	port.resolver = staticTestResolver{snapshot: base}
	coordinatorAfter := &publicationFailureCoordinator{testCoordinator: coordinator, path: filepath.Join(home, ".w8ro", RuntimeFileName)}
	inspected, err := port.InspectModelList(context.Background(), coordinator)
	if err != nil {
		t.Fatal(err)
	}
	planned, err := port.Plan(inspected, app.PlatformDesiredConnected)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := port.Apply(context.Background(), planned, coordinatorAfter); err == nil || err.Error() != "openclaw_apply_partial_mutation" {
		t.Fatal("partial publication reported success")
	}
	before, _ := os.ReadFile(port.configPath)
	if !bytes.Contains(before, []byte(`"id":"new"`)) {
		t.Fatal("fixture did not reach config commit")
	}
	if status, err := port.SynchronizeModelList(context.Background(), coordinator); status != app.PlatformModelListActionRequired || err == nil {
		t.Fatal("partial publication did not block next cycle")
	}
	after, _ := os.ReadFile(port.configPath)
	if !bytes.Equal(before, after) {
		t.Fatal("partial follow-up wrote config")
	}
	if err := os.Remove(coordinatorAfter.path); err != nil {
		t.Fatal(err)
	}
	runtimeConnect(t, port, coordinator)
	if _, err := port.runtime.load(context.Background()); err != nil {
		t.Fatal("repair did not recover publication")
	}
}

type publicationFailureCoordinator struct {
	*testCoordinator
	path string
}

func (c *publicationFailureCoordinator) WithGatewayKey(ctx context.Context, id string, validate func(*app.PlatformGatewayKey) error, generate func() (*app.PlatformGatewayKey, error), apply func(*app.PlatformGatewayKey, app.PlatformCredentialAction) error) (app.PlatformCredentialAction, error) {
	action, err := c.testCoordinator.WithGatewayKey(ctx, id, validate, generate, apply)
	if err == nil {
		err = os.Mkdir(c.path, 0o700)
	}
	return action, err
}

func TestRuntimeRecordCanonicalJSON(t *testing.T) {
	b := runtimeBinding{1, "/safe/openclaw", "/safe/node"}
	raw, err := json.MarshalIndent(b, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := decodeRuntime(append(raw, '\n')); err != nil {
		t.Fatal(err)
	}
}

func resolveRuntime(ctx context.Context, home string) (runtimeBinding, error) {
	bindings, err := runtimeBindingCandidates(ctx, home)
	if err != nil {
		return runtimeBinding{}, err
	}
	return bindings[0], nil
}

func TestNativeBinaryMagicMatchesActiveGOOS(t *testing.T) {
	for _, tc := range []struct {
		name   string
		goos   string
		header []byte
		want   bool
	}{
		{"linux_elf", "linux", []byte{0x7f, 'E', 'L', 'F', 0x02}, true},
		{"linux_rejects_macho64", "linux", []byte{0xcf, 0xfa, 0xed, 0xfe, 0x00, 0x00, 0x00, 0x01}, false},
		{"linux_rejects_fat_macho", "linux", []byte{0xca, 0xfe, 0xba, 0xbe, 0x00, 0x00, 0x00, 0x02}, false},
		{"darwin_macho64_le", "darwin", []byte{0xcf, 0xfa, 0xed, 0xfe}, true},
		{"darwin_macho32_le", "darwin", []byte{0xce, 0xfa, 0xed, 0xfe}, true},
		{"darwin_macho64_be", "darwin", []byte{0xfe, 0xed, 0xfa, 0xcf}, true},
		{"darwin_macho32_be", "darwin", []byte{0xfe, 0xed, 0xfa, 0xce}, true},
		{"darwin_fat_macho_2_arches", "darwin", []byte{0xca, 0xfe, 0xba, 0xbe, 0x00, 0x00, 0x00, 0x02}, true},
		{"darwin_fat_macho64_32_arches", "darwin", []byte{0xca, 0xfe, 0xba, 0xbf, 0x00, 0x00, 0x00, 0x20}, true},
		{"darwin_rejects_java_class_52", "darwin", []byte{0xca, 0xfe, 0xba, 0xbe, 0x00, 0x00, 0x00, 0x34}, false},
		{"darwin_rejects_java_class_45", "darwin", []byte{0xca, 0xfe, 0xba, 0xbe, 0x00, 0x00, 0x00, 0x2d}, false},
		{"darwin_rejects_fat_zero_arches", "darwin", []byte{0xca, 0xfe, 0xba, 0xbe, 0x00, 0x00, 0x00, 0x00}, false},
		{"darwin_rejects_fat_33_arches", "darwin", []byte{0xca, 0xfe, 0xba, 0xbe, 0x00, 0x00, 0x00, 0x21}, false},
		{"darwin_rejects_truncated_fat", "darwin", []byte{0xca, 0xfe, 0xba, 0xbe}, false},
		{"darwin_rejects_elf", "darwin", []byte{0x7f, 'E', 'L', 'F', 0x02}, false},
		{"other_os_rejected", "freebsd", []byte{0x7f, 'E', 'L', 'F'}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := nativeBinaryMagicForGOOS(tc.goos, tc.header); got != tc.want {
				t.Fatalf("nativeBinaryMagicForGOOS(%q, %x) = %v, want %v", tc.goos, tc.header, got, tc.want)
			}
		})
	}
}
