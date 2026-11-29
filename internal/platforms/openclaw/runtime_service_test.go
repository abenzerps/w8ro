package openclaw

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/abenzerps/w8ro/internal/app"
)

func runtimeFallbackFixture(t *testing.T) (string, string, string, string) {
	t.Helper()
	home, executable, initial := runtimeFixture(t)
	t.Setenv("HOME", home)
	supportedDir := filepath.Join(home, "supported-runtime")
	if err := os.Mkdir(supportedDir, 0o700); err != nil {
		t.Fatal(err)
	}
	supported := filepath.Join(supportedDir, "w8ro-fixture-node")
	if err := os.Symlink("/bin/sh", supported); err != nil {
		t.Fatal(err)
	}
	// Model runtime admission and re-execution without an installed Node or
	// OpenClaw. The old interpreter can only succeed through PATH fallback.
	launcher := fmt.Sprintf(`#!/usr/bin/env w8ro-fixture-node
supported=%q
if [ "${PATH%%%%:*}" != "$supported" ]; then
    case ":$PATH:" in
        *":$supported:"*) PATH="$supported:$PATH" exec "$supported/w8ro-fixture-node" "$0" "$@" ;;
        *) exit 73 ;;
    esac
fi
[ "$1 $2 $3" = "config validate --json" ] || exit 74
printf '{"valid":true}\n'
`, supportedDir)
	if err := os.WriteFile(executable, []byte(launcher), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", filepath.Dir(executable)+":"+supportedDir+":"+servicePATH)
	return home, executable, initial, supported
}

func TestRuntimeRegistrationSurvivesLauncherFallback(t *testing.T) {
	home, _, initial, supported := runtimeFallbackFixture(t)
	port, coordinator := runtimeTestPort(t, home)
	runtimeConnect(t, port, coordinator)
	binding, err := port.runtime.load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(port.configPath)
	if err != nil {
		t.Fatal(err)
	}
	root, _ := parseJSON5(before)
	owned, _, _ := ownedMember(root)
	prefix, suffix := bytes.Clone(before[:owned.value.start]), bytes.Clone(before[owned.value.end:])
	snapshot := port.resolver.(staticTestResolver).snapshot
	snapshot.Models = append(snapshot.Models, ModelDescriptor{ID: "sentinel-new", Name: "Sentinel New"})
	port.resolver = staticTestResolver{snapshot: snapshot}
	key := coordinator.key
	t.Setenv("PATH", servicePATH)
	status, err := port.SynchronizeModelList(context.Background(), coordinator)
	if err != nil || status != app.PlatformModelListCurrent {
		t.Fatalf("automatic synchronization after interactive registration: models=%s error=%v; want current", status, err)
	}
	if binding.Interpreter != supported || binding.Interpreter == initial {
		t.Fatal("registration did not select the service-usable interpreter")
	}
	after, err := os.ReadFile(port.configPath)
	if err != nil || !bytes.HasPrefix(after, prefix) || !bytes.HasSuffix(after, suffix) || coordinator.key != key {
		t.Fatal("synchronization changed foreign config or rotated the key")
	}
	// The existing automatic no-op path must not launch the validator.
	if err := os.WriteFile(binding.Executable, []byte("#!/usr/bin/env w8ro-fixture-node\nexit 73\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if status, err := port.SynchronizeModelList(context.Background(), coordinator); err != nil || status != app.PlatformModelListCurrent {
		t.Fatal("automatic current list invoked validation")
	}
}

func TestRuntimeFailedRepairInvalidatesRegistrationAndPreservesConfig(t *testing.T) {
	for _, changed := range []bool{false, true} {
		t.Run(fmt.Sprint(changed), func(t *testing.T) {
			home, executable, _, _ := runtimeFallbackFixture(t)
			port, coordinator := runtimeTestPort(t, home)
			runtimeConnect(t, port, coordinator)
			before, err := os.ReadFile(port.configPath)
			if err != nil {
				t.Fatal(err)
			}
			if changed {
				snapshot := port.resolver.(staticTestResolver).snapshot
				snapshot.Models = append(snapshot.Models, ModelDescriptor{ID: "sentinel-new", Name: "Sentinel New"})
				port.resolver = staticTestResolver{snapshot: snapshot}
			}
			if err := os.WriteFile(executable, []byte("#!/usr/bin/env w8ro-fixture-node\nexit 73\n"), 0o700); err != nil {
				t.Fatal(err)
			}
			inspected, err := port.InspectModelList(context.Background(), coordinator)
			if err != nil {
				t.Fatal(err)
			}
			plan, err := port.Plan(inspected, app.PlatformDesiredConnected)
			if err != nil {
				t.Fatal(err)
			}
			_, err = port.Apply(context.Background(), plan, coordinator)
			var typed *app.PlatformError
			if !errors.As(err, &typed) || typed.Code() != "openclaw_validation_unavailable" {
				t.Fatalf("repair failure = %v", err)
			}
			if _, err := port.runtime.load(context.Background()); err == nil {
				t.Fatal("failed repair left a valid old registration")
			}
			after, err := os.ReadFile(port.configPath)
			if err != nil || !bytes.Equal(before, after) {
				t.Fatal("failed repair changed the target")
			}
		})
	}
}

func TestRuntimeMissingInteractiveCommandInvalidatesExistingRegistration(t *testing.T) {
	home, executable, _ := runtimeFixture(t)
	t.Setenv("PATH", filepath.Dir(executable)+":"+servicePATH)
	port, coordinator := runtimeTestPort(t, home)
	runtimeConnect(t, port, coordinator)
	before, _ := os.ReadFile(port.configPath)
	t.Setenv("PATH", servicePATH)
	inspected, err := port.InspectModelList(context.Background(), coordinator)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := port.Plan(inspected, app.PlatformDesiredConnected)
	if err != nil {
		t.Fatal(err)
	}
	_, err = port.Apply(context.Background(), plan, coordinator)
	var typed *app.PlatformError
	if !errors.As(err, &typed) || typed.Code() != "openclaw_cli_unavailable" {
		t.Fatalf("repair=%v", err)
	}
	if _, err := port.runtime.load(context.Background()); err == nil {
		t.Fatal("missing command retained old usable registration")
	}
	after, _ := os.ReadFile(port.configPath)
	if !bytes.Equal(before, after) {
		t.Fatal("missing command changed config")
	}
}

func TestRuntimePATHDirectoryTrailingSlashPreservesAdmission(t *testing.T) {
	home, executable, initial := runtimeFixture(t)
	if err := os.Remove(initial); err != nil {
		t.Fatal(err)
	}
	directory := filepath.Join(home, "runtime")
	if err := os.Mkdir(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	interpreter := filepath.Join(directory, "w8ro-fixture-node")
	if err := os.Symlink("/bin/sh", interpreter); err != nil {
		t.Fatal(err)
	}
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	relative, err := filepath.Rel(cwd, directory)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, path string
		accept     bool
	}{
		{"canonical", directory, true},
		{"trailing-slash", directory + "/", true},
		{"trailing-slashes", directory + "///", true},
		{"dotdot", filepath.Dir(executable) + "/../runtime", false},
		{"dotdot-trailing-slash", filepath.Dir(executable) + "/../runtime/", false},
		{"relative", relative, false},
		{"relative-trailing-slash", relative + "/", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("PATH", filepath.Dir(executable)+":"+tc.path)
			bindings, err := runtimeBindingCandidates(context.Background(), home)
			if tc.accept {
				if err != nil || len(bindings) != 1 || bindings[0].Executable != executable || bindings[0].Interpreter != interpreter {
					t.Fatalf("usable directory rejected: bindings=%+v error=%v", bindings, err)
				}
			} else if err == nil || len(bindings) != 0 {
				t.Fatal("unsafe or relative spelling admitted")
			}
		})
	}
}
