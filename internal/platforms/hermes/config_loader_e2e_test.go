//go:build hermes_e2e

package hermes

import (
	"archive/tar"
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
)

const hermes0222Revision = "d923a5eb487a17c0a68801bba9ef0f56c81040a8"

// This source/loader probe never invokes a Hermes launcher (which can repair
// its install). It exports tracked blobs and imports config.py directly using
// an explicitly supplied read-only Python runtime and dependency directory.
// Missing inputs with the opt-in tags are failures, never environment skips.
func TestHermes0222ConfigLoader(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Fatal("hermes_loader_sandbox_unavailable")
	}
	source := loaderInput(t, "W8RO_HERMES_SOURCE", true)
	python := loaderInput(t, "W8RO_HERMES_PYTHON", false)
	runtimeRoot := loaderInput(t, "W8RO_HERMES_PYTHON_ROOT", true)
	dependencies := loaderInput(t, "W8RO_HERMES_DEPENDENCIES", true)
	if !strings.HasPrefix(python, runtimeRoot+string(filepath.Separator)) {
		t.Fatal("hermes_loader_runtime_invalid")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	revision := exec.CommandContext(ctx, "git", "--no-replace-objects", "-C", source, "rev-parse", "HEAD")
	revision.Env = []string{"PATH=/usr/bin:/bin", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_OPTIONAL_LOCKS=0"}
	sha, err := revision.Output()
	if err != nil {
		t.Fatal("hermes_loader_source_unavailable")
	}
	if strings.TrimSpace(string(sha)) != hermes0222Revision {
		t.Fatal("hermes_loader_revision_mismatch")
	}
	task, err := os.MkdirTemp("/private/tmp", "w8ro-hermes0222-loader-")
	if err != nil {
		t.Fatal("hermes_loader_boundary_unavailable")
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(task); err != nil {
			t.Error("hermes_loader_cleanup_failed")
		}
		if _, err := os.Lstat(task); !os.IsNotExist(err) {
			t.Error("hermes_loader_cleanup_failed")
		} else {
			t.Logf("hermes_loader_cleanup_verified=true root_absent=true exact_path=%s", task)
		}
	})
	if err := os.Chmod(task, 0700); err != nil {
		t.Fatal("hermes_loader_boundary_unavailable")
	}
	exported := filepath.Join(task, "source")
	if err := os.Mkdir(exported, 0700); err != nil {
		t.Fatal(err)
	}
	archive := exec.CommandContext(ctx, "git", "--no-replace-objects", "-C", source, "archive", hermes0222Revision)
	archive.Env = revision.Env
	data, err := archive.Output()
	if err != nil {
		t.Fatal("hermes_loader_export_failed")
	}
	tr := tar.NewReader(bytes.NewReader(data))
	for {
		header, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal("hermes_loader_export_failed")
		}
		name := filepath.Clean(header.Name)
		if filepath.IsAbs(name) || name == ".." || strings.HasPrefix(name, "../") {
			t.Fatal("hermes_loader_export_invalid")
		}
		target := filepath.Join(exported, name)
		switch header.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0700); err != nil {
				t.Fatal(err)
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(target), 0700); err != nil {
				t.Fatal(err)
			}
			file, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
			if err != nil {
				t.Fatal(err)
			}
			_, writeErr := io.Copy(file, tr)
			closeErr := file.Close()
			if writeErr != nil || closeErr != nil {
				t.Fatal("hermes_loader_export_failed")
			}
		}
	}
	clear(data)
	template, err := os.ReadFile(filepath.Join(exported, "cli-config.yaml.example"))
	if err != nil || !bytes.Equal(template, hermes0222Template(t)) {
		t.Fatal("hermes_loader_fixture_mismatch")
	}
	// Deny-default: only exported source, disposable home, runtime/dependencies,
	// and system libraries are readable. No real HOME/config root is admitted.
	profile := `(version 1)
(deny default)
(import "system.sb")
(allow sysctl-read)
(allow process-exec (literal ` + strconv.Quote(python) + `))
(allow file-read* (subpath "/System") (subpath "/usr") (subpath "/Library") (subpath "/dev") (subpath "/private/var/db")
 (subpath ` + strconv.Quote(task) + `) (subpath ` + strconv.Quote(runtimeRoot) + `) (subpath ` + strconv.Quote(dependencies) + `))
(allow file-write* (subpath ` + strconv.Quote(task) + `) (literal "/dev/null"))
(deny network*)
`
	profilePath := filepath.Join(task, "offline.sb")
	if err := os.WriteFile(profilePath, []byte(profile), 0600); err != nil {
		t.Fatal(err)
	}
	runLoader := func(t *testing.T, home, path, probe, expected string, args ...string) {
		t.Helper()
		runHermesLoader(t, ctx, task, profilePath, python, exported, dependencies, home, path, probe, expected, args...)
	}
	for _, operation := range []string{"fresh_setup", "setup", "repair"} {
		for _, nl := range []string{"\n", "\r\n"} {
			name := operation
			if nl == "\r\n" {
				name += "_CRLF"
			}
			t.Run(name, func(t *testing.T) {
				home := filepath.Join(task, name)
				if err := os.Mkdir(home, 0700); err != nil {
					t.Fatal(err)
				}
				var path string
				if operation == "fresh_setup" {
					path = exerciseFreshTemplateSetup(t, home, nl)
				} else {
					path = exerciseTemplateReconcile(t, home, nl, operation == "repair")
				}
				runLoader(t, home, path, hermesLoaderProbe, "hermes_loader_ok provider=w8ro.com base_url=expected transport=chat_completions model=preserved provider_model=absent failed_config_read=false", canonicalBaseURL())
			})
		}
	}
	home := filepath.Join(task, "model_vision")
	if err := os.Mkdir(home, 0700); err != nil {
		t.Fatal(err)
	}
	path := modelSyncFixture(t, home, "config.yaml", "", "")
	raw := readModelSyncConfig(t, path)
	raw = bytes.Replace(raw, []byte("model:\n"), []byte("model:\n  provider: custom:w8ro.com\n"), 1)
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	snapshot := ModelSnapshot{Available: true, Models: []ModelDescriptor{
		{ID: "fixture/vision", ImageInput: true}, {ID: "fixture/text"},
	}}
	port, coordinator := modelSyncPort(t, home, &snapshot)
	status, err := port.SynchronizeModelList(ctx, coordinator)
	if err != nil || status != app.PlatformModelListCurrent {
		t.Fatalf("model sync status=%s err=%v", status, err)
	}
	t.Run("vision_overrides", func(t *testing.T) {
		runLoader(t, home, path, hermesVisionProbe, "hermes_vision_overrides_ok", "owned")
	})
	t.Run("cross_provider_vision_overrides", func(t *testing.T) {
		runLoader(t, home, path, hermesVisionProbe, "hermes_vision_overrides_ok", "cross")
	})
	t.Run("yaml11_implicit_model_keys", func(t *testing.T) {
		home := filepath.Join(task, "implicit_model_keys")
		if err := os.Mkdir(home, 0700); err != nil {
			t.Fatal(err)
		}
		ids := []string{"true", "false", "null", "123", "1.5", "077", "0xFF", "2026-01-02", "2026-01-02T03:04:05Z"}
		fixture := []string{"    models:", "      true: {}"}
		snapshot := ModelSnapshot{Available: true, Models: []ModelDescriptor{{ID: ids[0], ImageInput: true}}}
		for _, id := range ids[1:] {
			fixture = append(fixture, "      "+id+":", "        supports_vision: true")
			snapshot.Models = append(snapshot.Models, ModelDescriptor{ID: id, ImageInput: true})
		}
		path := modelSyncFixture(t, home, "config.yaml", strings.Join(fixture, "\n")+"\n", "")
		runLoader(t, home, path, hermesYAMLModelKeyProbe, "hermes_yaml11_model_keys_ok plain", "plain")
		port, coordinator := modelSyncPort(t, home, &snapshot)
		assertModelSyncState(t, port, coordinator, app.PlatformModelListPending)
		status, err := port.SynchronizeModelList(ctx, coordinator)
		if err != nil || status != app.PlatformModelListCurrent {
			t.Fatalf("model sync status=%s err=%v", status, err)
		}
		runLoader(t, home, path, hermesYAMLModelKeyProbe, "hermes_yaml11_model_keys_ok quoted", "quoted")
	})
}

func runHermesLoader(t *testing.T, ctx context.Context, task, profilePath, python, exported, dependencies, home, path, probe, expected string, args ...string) {
	t.Helper()
	params := append([]string{"-f", profilePath, python, "-I", "-B", "-c", probe, exported, dependencies, home, path}, args...)
	command := exec.CommandContext(ctx, "/usr/bin/sandbox-exec", params...)
	command.Dir = task
	command.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + home, "HERMES_HOME=" + filepath.Dir(path), "TMPDIR=" + task, "NO_COLOR=1", "PYTHONDONTWRITEBYTECODE=1"}
	output := newTestBoundedBuffer(4096)
	defer output.Dispose()
	command.Stdout = output
	command.Stderr = output
	if err := command.Run(); err != nil || output.overflow || output.String() != expected+"\n" {
		t.Fatal("hermes_loader_validation_failed")
	}
	t.Log(expected)
}

func loaderInput(t *testing.T, name string, directory bool) string {
	t.Helper()
	value := os.Getenv(name)
	if value == "" || !filepath.IsAbs(value) {
		t.Fatalf("hermes_loader_input_missing: %s", name)
	}
	resolved, err := filepath.EvalSymlinks(value)
	if err != nil {
		t.Fatalf("hermes_loader_input_unavailable: %s", name)
	}
	info, err := os.Stat(resolved)
	if err != nil || info.IsDir() != directory {
		t.Fatalf("hermes_loader_input_invalid: %s", name)
	}
	if !directory && info.Mode().Perm()&0111 == 0 {
		t.Fatal("hermes_loader_runtime_invalid")
	}
	return resolved
}

const hermesLoaderProbe = `
import os, sys, pathlib
source, dependencies, home, config_path, expected_url = sys.argv[1:]
sys.path[:0] = [source, dependencies]
assert os.environ['HOME'] == home
assert os.environ['HERMES_HOME'] == str(pathlib.Path(config_path).parent)
from hermes_cli import config
from hermes_cli.config_read_errors import FailedConfigRead
raw = config.read_user_config_raw()
loaded = config.load_config()
assert not isinstance(loaded, FailedConfigRead)
assert not config._CONFIG_PARSE_FAILURES
assert raw['providers']['w8ro.com']['api'] == expected_url
assert raw['providers']['w8ro.com']['transport'] == 'chat_completions'
assert raw['providers']['w8ro.com']['api_key'] == 'SENTINEL_APPLY_KEY_0123456789'
assert raw['model']['default'] == 'anthropic/claude-opus-4.6'
normalized = config._normalize_custom_provider_entry(loaded['providers']['w8ro.com'], provider_key='w8ro.com')
assert normalized is not None
assert normalized['name'] == 'w8ro.com'
assert normalized['base_url'] == expected_url
assert normalized['api_mode'] == 'chat_completions'
assert 'model' not in normalized
assert loaded['model']['default'] == raw['model']['default']
assert config.get_config_path() == pathlib.Path(config_path)
print('hermes_loader_ok provider=w8ro.com base_url=expected transport=chat_completions model=preserved provider_model=absent failed_config_read=false')
`

const hermesVisionProbe = `
import os, sys, pathlib
source, dependencies, home, config_path, mode = sys.argv[1:]
sys.path[:0] = [source, dependencies]
assert os.environ['HOME'] == home
assert os.environ['HERMES_HOME'] == str(pathlib.Path(config_path).parent)
from hermes_cli import config
from hermes_cli.config_read_errors import FailedConfigRead
from agent.image_routing import _supports_vision_override
loaded = config.load_config()
assert not isinstance(loaded, FailedConfigRead)
assert not config._CONFIG_PARSE_FAILURES
assert loaded['model']['default'] == 'external/model'
assert loaded['model']['provider'] == 'custom:w8ro.com'
raw = config.read_user_config_raw()
models = raw['providers']['w8ro.com']['models']
assert list(models) == ['fixture/vision', 'fixture/text']
assert models['fixture/vision']['supports_vision'] is True
assert models['fixture/text']['supports_vision'] is False
assert mode in ('owned', 'cross')
provider, requested = ('custom', 'custom:w8ro.com') if mode == 'owned' else ('openrouter', 'openrouter')
for model, expected in [('fixture/vision', True), ('fixture/text', False), ('fixture/absent', None)]:
    assert _supports_vision_override(loaded, provider, model, requested_provider=requested) is expected
print('hermes_vision_overrides_ok')
`

const hermesYAMLModelKeyProbe = `
import datetime, sys
source, dependencies, home, config_path, mode = sys.argv[1:]
sys.path[:0] = [source, dependencies]
from hermes_cli import config
from hermes_cli.config_read_errors import FailedConfigRead
from agent.image_routing import _supports_vision_override
loaded = config.load_config()
assert not isinstance(loaded, FailedConfigRead)
assert not config._CONFIG_PARSE_FAILURES
models = config.read_user_config_raw()['providers']['w8ro.com']['models']
ids = ['true', 'false', 'null', '123', '1.5', '077', '0xFF', '2026-01-02', '2026-01-02T03:04:05Z']
if mode == 'plain':
    assert [type(key) for key in models] == [bool, bool, type(None), int, float, int, int, datetime.date, datetime.datetime]
    assert all(model not in models for model in ids)
    expected = None
else:
    assert mode == 'quoted'
    assert list(models) == ids
    expected = True
for model in ids:
    assert _supports_vision_override(loaded, 'custom', model, requested_provider='custom:w8ro.com') is expected
print('hermes_yaml11_model_keys_ok', mode)
`
