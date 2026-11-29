package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/abenzerps/w8ro/internal/fsperm"
	"github.com/abenzerps/w8ro/internal/lifecycle"
	w8runtime "github.com/abenzerps/w8ro/internal/runtime"
)

func TestUnsafePermissionText(t *testing.T) {
	home := "/home/tester"
	for _, tt := range []struct {
		path string
		want bool
	}{
		{home, true}, {home + "/.config", true}, {home + "/.bashrc", true},
		{"/home/tester2/.config", false}, {"/elsewhere/.config", false}, {home + "/../test", false},
		{home + "/bad\nname", false}, {home + "/bad\x7fname", false}, {home + "/$(id)", false}, {"relative", false},
	} {
		t.Run(fmt.Sprintf("%q", tt.path), func(t *testing.T) {
			text, ok := unsafePermissionText(home, fmt.Errorf("wrapped: %w", &fsperm.Violation{Path: tt.path}))
			if ok != tt.want {
				t.Fatalf("result %q %v want %v", text, ok, tt.want)
			}
			if ok {
				display := "~" + strings.TrimPrefix(tt.path, home)
				want := display + " is writable by group or others. Run 'chmod go-w " + display + "' and try again. (permission_denied)"
				if text != want {
					t.Fatalf("text %q", text)
				}
			}
		})
	}
	if _, ok := unsafePermissionText(home, fmt.Errorf("ordinary")); ok {
		t.Fatal("ordinary error reclassified")
	}
}

func TestNamedACLPermissionTextKeepsSafePathAndDistinctFallback(t *testing.T) {
	const home = "/home/tester"
	const fallback = "A named user or group ACL entry prevents this operation. Review the ACL permissions, then retry. (permission_denied)"
	for _, path := range []string{home, home + "/.config", "", "relative", "/home/tester2/.config", home + "/../private", home + "/bad\nname", home + "/$(id)", home + "/bad space"} {
		t.Run(fmt.Sprintf("%q", path), func(t *testing.T) {
			cause := &fsperm.NamedACLViolation{Path: path}
			err := &lifecycle.Error{Code: "service_failed", Cause: fmt.Errorf("SENTINEL_PRIVATE: %w", cause)}
			want := fallback
			if path == home || path == home+"/.config" {
				want = "Named user or group ACL entries on ~" + strings.TrimPrefix(path, home) + " prevent this operation. Review the ACL permissions, then retry. (permission_denied)"
			}
			got, ok := namedACLPermissionText(home, err)
			if !ok || got != want || installFailureText(home, err) != want || !errors.Is(err, cause) {
				t.Fatalf("named ACL text=%q ok=%t", got, ok)
			}
			if text, ok := unsafePermissionText(home, err); ok || text != "" {
				t.Fatal("named ACL acquired a chmod instruction")
			}
			for _, invalidHome := range []string{"", "/", "/home/../home/tester", "/home/tester\n"} {
				if text, ok := namedACLPermissionText(invalidHome, err); !ok || text != fallback {
					t.Fatal("invalid HOME escaped safe fallback")
				}
			}
		})
	}
	for _, err := range []error{nil, errors.New("SENTINEL_PRIVATE"), context.Canceled, context.DeadlineExceeded, &fsperm.Violation{Path: home}, &fsperm.NamedACLViolation{Path: home, Scope: fsperm.ScopeAncestor}, (*fsperm.NamedACLViolation)(nil)} {
		if _, ok := namedACLPermissionText(home, err); ok {
			t.Fatalf("unrelated cause became a named ACL rejection: %T", err)
		}
	}
}

func TestNamedACLServiceStatusUsesSafeErrorWithoutMutation(t *testing.T) {
	home := serviceLockTestHome(t)
	t.Setenv("HOME", home)
	for _, test := range []struct {
		name  string
		cause error
		want  string
	}{
		{"named", &fsperm.NamedACLViolation{Path: filepath.Join(home, ".config")}, "Named user or group ACL entries on ~/.config prevent this operation. Review the ACL permissions, then retry. (permission_denied)"},
		{"pathless", &fsperm.NamedACLViolation{}, "A named user or group ACL entry prevents this operation. Review the ACL permissions, then retry. (permission_denied)"},
		{"mode", &fsperm.Violation{Path: filepath.Join(home, ".config")}, "~/.config is writable by group or others. Run 'chmod go-w ~/.config' and try again. (permission_denied)"},
		{"unknown", errors.New("SENTINEL_PRIVATE"), "runtime_unavailable"},
		{"cancel", context.Canceled, "runtime_unavailable"},
		{"deadline", context.DeadlineExceeded, "runtime_unavailable"},
	} {
		t.Run(test.name, func(t *testing.T) {
			service := &serviceCLIFakeService{err: test.cause}
			composer := &serviceCLIFakeComposer{service: service}
			before, err := os.ReadDir(home)
			if err != nil {
				t.Fatal(err)
			}
			var out, stderr bytes.Buffer
			exit := runServiceCommand([]string{"status"}, &out, &stderr, composer)
			after, err := os.ReadDir(home)
			if err != nil || len(after) != len(before) || exit != 1 || out.Len() != 0 || stderr.String() != "w8ro: "+test.want+"\n" || composer.calls != 1 || service.calls != 1 || service.action != serviceActionStatus {
				t.Fatalf("status exit=%d out=%q error=%q calls=%d/%d", exit, out.String(), stderr.String(), composer.calls, service.calls)
			}
		})
	}
}

func TestNamedACLInstallPreflightKeepsCauseAndDoesNotPublish(t *testing.T) {
	c := installCommandFixture(t)
	service := c.installer.Service.(*installCommandFakeService)
	cause := &fsperm.NamedACLViolation{Path: filepath.Join(c.installer.Home, ".config")}
	c.installer.Service = permissionFailService{service, fmt.Errorf("SENTINEL_PRIVATE: %w", cause)}
	var out, stderr bytes.Buffer
	exit := runInstallCommand([]string{"--no-launch"}, strings.NewReader(""), &out, &stderr, c)
	want := "Named user or group ACL entries on ~/.config prevent this operation. Review the ACL permissions, then retry. (permission_denied)"
	if exit != 1 || !strings.Contains(out.String(), want) || strings.Contains(out.String(), "service_failed") || strings.Contains(out.String(), "SENTINEL_PRIVATE") || service.calls != 0 {
		t.Fatalf("install exit=%d out=%q error=%q service calls=%d", exit, out.String(), stderr.String(), service.calls)
	}
	if _, err := os.Stat(filepath.Join(c.installer.Home, ".local", "bin", "w8ro")); !os.IsNotExist(err) {
		t.Fatalf("preflight published binary: %v", err)
	}
	for _, code := range []string{"service_failed", "foreign_gateway", "candidate_invalid"} {
		err := &lifecycle.Error{Code: code, Cause: errors.New("SENTINEL_PRIVATE")}
		if got := installFailureText(c.installer.Home, err); got != installErrorText(code) {
			t.Fatalf("real failure %s became a policy rejection: %q", code, got)
		}
	}
}

func TestPermissionErrorCommandSurfaces(t *testing.T) {
	home := serviceLockTestHome(t)
	t.Setenv("HOME", home)
	cause := &fsperm.Violation{Path: filepath.Join(home, ".config")}
	err := &lifecycle.Error{Code: "service_failed", Cause: cause}
	text, _ := unsafePermissionText(home, err)
	if got := installFailureText(home, err); got != text {
		t.Fatalf("install: %q", got)
	}
	for _, name := range []string{"service", "setup", "platform"} {
		t.Run(name, func(t *testing.T) {
			var out bytes.Buffer
			exit := 0
			want := "w8ro: " + text + "\n"
			switch name {
			case "service":
				exit = writeServiceError(&out, err)
			case "setup":
				exit = writeSetupServiceError(&out, err)
			case "platform":
				exit = writePlatformError(&out, "opencode", "OpenCode", platformActionRepair, err)
				want = text + "\n"
			}
			if exit != 1 || out.String() != want {
				t.Fatalf("%d %q want %q", exit, out.String(), want)
			}
		})
	}
	c := uninstallCommandFixture(t)
	t.Setenv("HOME", c.remover.Home)
	c.remover.RemoveService = func(context.Context) (bool, error) {
		return false, &fsperm.Violation{Path: filepath.Join(c.remover.Home, ".config")}
	}
	var out, stderr bytes.Buffer
	if code := runUninstallCommand([]string{"--yes", "--keep-connections"}, strings.NewReader(""), &out, &stderr, c); code != 1 || !strings.Contains(out.String(), text) {
		t.Fatalf("uninstall %d %q %q", code, out.String(), stderr.String())
	}
}

type permissionFailService struct {
	*installCommandFakeService
	cause error
}

func (s permissionFailService) Status(context.Context) (w8runtime.StatusReport, error) {
	return w8runtime.StatusReport{}, s.cause
}
func TestInstallPermissionCauseSurvivesPreflight(t *testing.T) {
	c := installCommandFixture(t)
	c.installer.Service = permissionFailService{c.installer.Service.(*installCommandFakeService), &fsperm.Violation{Path: filepath.Join(c.installer.Home, ".config")}}
	var out, stderr bytes.Buffer
	code := runInstallCommand([]string{"--no-launch"}, strings.NewReader(""), &out, &stderr, c)
	want, _ := unsafePermissionText(c.installer.Home, &fsperm.Violation{Path: filepath.Join(c.installer.Home, ".config")})
	if code != 1 || !strings.Contains(out.String(), want) {
		t.Fatalf("install %d %q %q", code, out.String(), stderr.String())
	}
}

func TestServicePermissionPathBeforeComposition(t *testing.T) {
	if runtime.GOOS != "linux" {
		return
	}
	home := serviceLockTestHome(t)
	t.Setenv("HOME", home)
	path := filepath.Join(home, ".local")
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0777); err != nil {
		t.Fatal(err)
	}
	composer := &serviceCLIFakeComposer{service: &serviceCLIFakeService{}}
	var out, stderr bytes.Buffer
	code := runServiceCommand([]string{"start"}, &out, &stderr, composer)
	want := "w8ro: ~/.local is writable by group or others. Run 'chmod go-w ~/.local' and try again. (permission_denied)\n"
	if code != 1 || stderr.String() != want || composer.calls != 0 {
		t.Fatalf("%d %q compose=%d", code, stderr.String(), composer.calls)
	}
}

func TestUninstallPermissionMessageUsesCompositionHome(t *testing.T) {
	c := uninstallCommandFixture(t)
	t.Setenv("HOME", serviceLockTestHome(t))
	c.remover.RemoveService = func(context.Context) (bool, error) {
		return false, &fsperm.Violation{Path: filepath.Join(c.remover.Home, ".config")}
	}
	var out, stderr bytes.Buffer
	code := runUninstallCommand([]string{"--yes", "--keep-connections"}, strings.NewReader(""), &out, &stderr, c)
	if code != 1 || !strings.Contains(out.String(), "~/.config is writable by group or others. Run 'chmod go-w ~/.config' and try again. (permission_denied)") {
		t.Fatalf("%d %q %q", code, out.String(), stderr.String())
	}
}
