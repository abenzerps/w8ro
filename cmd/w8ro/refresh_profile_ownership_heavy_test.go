//go:build heavy

package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/abenzerps/w8ro/internal/providers"
)

// The tracked data-only build is unbound. A subprocess overlay supplies only a
// test resolver, leaving both production refresh paths under test unchanged.
// One extra heavy build covers profile ownership without mutable production hooks.
func TestRefreshCompositionProfileOwnership(t *testing.T) {
	if os.Getenv("W8RO_TEST_REFRESH_PROFILE_OVERLAY") != "1" {
		_, current, _, ok := runtime.Caller(0)
		if !ok {
			t.Fatal("missing test source")
		}
		path := filepath.Join(filepath.Dir(current), "provider_composition.go")
		source, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		original := "return providers.ResolveProfiles(boundProviderProfiles())"
		if strings.Count(string(source), original) != 1 {
			t.Fatal("profile resolver seam changed")
		}
		dir := t.TempDir()
		replacement := filepath.Join(dir, "provider_composition.go")
		if err := os.WriteFile(replacement, []byte(strings.Replace(string(source), original, "return refreshCompositionTestResolve()", 1)), 0600); err != nil {
			t.Fatal(err)
		}
		overlay, err := json.Marshal(map[string]any{"Replace": map[string]string{path: replacement}})
		if err != nil {
			t.Fatal(err)
		}
		overlayPath := filepath.Join(dir, "overlay.json")
		if err := os.WriteFile(overlayPath, overlay, 0600); err != nil {
			t.Fatal(err)
		}
		cmd := exec.CommandContext(t.Context(), "go", "test", "-count=1", "-tags", "heavy", "-overlay", overlayPath, "-run", "^TestRefreshCompositionProfileOwnership$", ".")
		cmd.Dir = filepath.Dir(current)
		cmd.Env = append(os.Environ(), "W8RO_TEST_REFRESH_PROFILE_OVERLAY=1")
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("profile ownership subprocess: %v\n%s", err, output)
		}
		return
	}
	for _, composer := range []string{"models", "quota"} {
		for _, result := range []string{"nil-context", "canceled", "missing-home", "unbound", "absent-with-profile", "invalid", "compose-error", "success"} {
			t.Run(composer+"/"+result, func(t *testing.T) {
				home := t.TempDir()
				if err := os.Chmod(home, 0700); err != nil {
					t.Fatal(err)
				}
				t.Setenv("HOME", home)
				var profile *providers.BoundProfiles
				if result != "unbound" {
					profile = gatewayHarnessProfiles(t)
					defer profile.Dispose()
				}
				if result == "invalid" {
					profile.Dispose()
				}
				calls := 0
				refreshCompositionTestResolve = func() (*providers.BoundProfiles, bool) {
					calls++
					return profile, result != "unbound" && result != "absent-with-profile"
				}
				ctx := context.Background()
				switch result {
				case "nil-context":
					ctx = nil
				case "canceled":
					c, cancel := context.WithCancel(ctx)
					cancel()
					ctx = c
				case "missing-home":
					t.Setenv("HOME", "")
				case "compose-error":
					t.Setenv("HOME", "relative")
				}
				var cleanup func(context.Context) error
				var err error
				var servicePresent bool
				wantErr := errModelsComposition
				if composer == "models" {
					service, release, e := (productionModelsComposer{}).ComposeRefresh(ctx)
					cleanup, err, servicePresent = release, e, service != nil
				} else {
					service, release, e := (productionQuotaComposer{}).ComposeRefresh(ctx)
					cleanup, err, servicePresent = release, e, service != nil
					wantErr = errQuotaComposition
				}
				if result == "success" {
					if err != nil || !servicePresent || cleanup == nil {
						t.Fatal("missing runtime or cleanup", err)
					}
					if err := cleanup(t.Context()); err != nil {
						t.Fatal(err)
					}
					if err := cleanup(t.Context()); err != nil {
						t.Fatal(err)
					}
				} else if !errors.Is(err, wantErr) || servicePresent || cleanup != nil {
					t.Fatalf("service=%t cleanup=%t err=%v", servicePresent, cleanup != nil, err)
				}
				beforeResolver := result == "nil-context" || result == "canceled" || result == "missing-home"
				wantCalls := 1
				if beforeResolver {
					wantCalls = 0
				}
				if calls != wantCalls {
					t.Fatalf("resolver calls=%d want=%d", calls, wantCalls)
				}
				if profile != nil && !beforeResolver && profile.Validate() == nil {
					t.Fatal("resolved profile survived return")
				}
				if profile != nil && beforeResolver && profile.Validate() != nil {
					t.Fatal("profile touched before resolution")
				}
			})
		}
	}
}

// This variable is read only by the isolated overlay process, whose subtests run
// sequentially. It is never installed in a production build.
var refreshCompositionTestResolve func() (*providers.BoundProfiles, bool)
