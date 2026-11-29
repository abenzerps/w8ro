package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/abenzerps/w8ro/internal/lifecycle"
	"github.com/abenzerps/w8ro/internal/tui"
)

func TestUpdateModeSelectionContextAndLeaseOwnership(t *testing.T) {
	for _, mode := range []string{"update", "check", "rollback"} {
		t.Run(mode, func(t *testing.T) {
			c := rollbackCLI(t, "nothing")
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			contexts, stops, admissions, identities, requests := 0, 0, 0, 0, 0
			c.context = func() (context.Context, func()) {
				contexts++
				return ctx, func() { stops++; cancel() }
			}
			c.updater.PlatformAdmission = func(got context.Context) error {
				admissions++
				if got != ctx {
					t.Fatal("updater did not receive the signal context unchanged")
				}
				return nil
			}
			identify := c.updater.Run
			c.updater.Run = func(got context.Context, path string, args []string) ([]byte, int, error) {
				identities++
				lease, err := lifecycle.Acquire(t.Context(), c.updater.Home)
				if mode == "check" {
					if err != nil {
						t.Fatal("check acquired a mutation lease", err)
					}
					if err := lease.Close(); err != nil {
						t.Fatal(err)
					}
				} else {
					if lease != nil {
						_ = lease.Close()
					}
					if lifecycle.ErrorCode(err) != "busy" {
						t.Fatal("mutation ran outside lifecycle lease", err)
					}
				}
				return identify(got, path, args)
			}
			c.updater.Do = func(request *http.Request) (*http.Response, error) {
				requests++
				if mode == "rollback" {
					t.Fatal("rollback contacted the channel")
				}
				if request.Context().Err() != nil {
					t.Fatal("request outlived signal context")
				}
				return nil, errors.New("SENTINEL_OFFLINE_CHANNEL")
			}
			var args []string
			if mode != "update" {
				args = []string{"--" + mode}
			}
			var out, stderr bytes.Buffer
			code := runUpdateCommand(args, &out, &stderr, c)
			want := "w8ro update: error: Could not check for updates. Check your connection and retry. (channel_unavailable)\n"
			if mode == "check" {
				want = "w8ro update check: error: Could not check for updates. Check your connection and retry. (channel_unavailable)\n"
			}
			wantRequests := 1
			if mode == "rollback" {
				wantRequests = 0
				want = "w8ro rollback: error: Nothing to roll back. Run 'w8ro update' to get a newer version. (nothing_to_rollback)\n"
			}
			if code != 1 || out.String() != want || stderr.Len() != 0 || contexts != 1 || stops != 1 || admissions != 1 || identities != 1 || requests != wantRequests {
				t.Fatalf("%d/%q/%q contexts=%d stops=%d admissions=%d identities=%d requests=%d", code, out.String(), stderr.String(), contexts, stops, admissions, identities, requests)
			}
			lease, err := lifecycle.Acquire(t.Context(), c.updater.Home)
			if err != nil {
				t.Fatal("command leaked lifecycle lease", err)
			}
			if err := lease.Close(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestUpdateLifecycleErrorsKeepExactPresentation(t *testing.T) {
	for _, test := range []struct {
		name string
		err  error
		want string
		exit int
	}{
		{"replacement restored", &lifecycle.Error{Code: "rolled_back", Version: "v1.4.2"}, "error: Replacement failed; v1.4.2 restored. Retry later. (rolled_back)\n", 1},
		{"health restored", &lifecycle.Error{Code: "rolled_back", Version: "v1.4.2", HealthFailure: true}, "error: Health check failed; v1.4.2 restored. Retry later. (rolled_back)\n", 1},
		{"interrupted", &lifecycle.Error{Code: "interrupted"}, "warning: Interrupted; run 'w8ro update' again to finish.\n", 130},
		{"not installed", &lifecycle.Error{Code: "not_installed"}, "error: w8ro is not installed in ~/.local/bin. Run 'w8ro install'. (not_installed)\nw8ro update: next: run 'w8ro install' to install this binary.\n", 1},
		{"recovery", &lifecycle.Error{Code: "recovery_required"}, "error: Interrupted update needs a reinstall. (recovery_required)\nw8ro update: Run: rm ~/.local/bin/.w8ro.txn ~/.local/bin/w8ro\nw8ro update: Then: curl -fsSL https://w8ro.com/install.sh | sh\n", 1},
		{"rollback failed", &lifecycle.Error{Code: "rollback_failed"}, "error: Could not restore the interrupted update. Reinstall w8ro. (rollback_failed)\nw8ro update: Run: rm ~/.local/bin/.w8ro.txn ~/.local/bin/w8ro\nw8ro update: Then: curl -fsSL https://w8ro.com/install.sh | sh\n", 1},
		{"invalid installed", &lifecycle.Error{Code: "installed_invalid"}, "error: The installed file is not a recognized w8ro. Reinstall w8ro. (installed_invalid)\nw8ro update: Run: rm ~/.local/bin/.w8ro.txn ~/.local/bin/w8ro\nw8ro update: Then: curl -fsSL https://w8ro.com/install.sh | sh\n", 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := updateCommandFixture(t)
			c.updater.Version = "v1.4.2"
			c.updater.PlatformAdmission = func(context.Context) error { return test.err }
			var out, stderr bytes.Buffer
			if code := runUpdateCommand(nil, &out, &stderr, c); code != test.exit || out.String() != "w8ro update: "+test.want || stderr.Len() != 0 {
				t.Fatalf("%d/%q/%q", code, out.String(), stderr.String())
			}
		})
	}
}

func TestUpdateCancelledSignalContextOverridesDevelopmentNoop(t *testing.T) {
	c := updateCommandFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	c.context = func() (context.Context, func()) { return ctx, func() {} }
	var out, stderr bytes.Buffer
	code := runUpdateCommand(nil, &out, &stderr, c)
	const want = "w8ro update: This is a development build; updates are disabled.\nw8ro update: warning: Interrupted; run 'w8ro update' again to finish.\n"
	if code != 130 || out.String() != want || stderr.Len() != 0 {
		t.Fatalf("%d/%q/%q", code, out.String(), stderr.String())
	}
}

func TestUpdateBackgroundSettingStopsSignalsWithoutInlineView(t *testing.T) {
	for _, flag := range []string{"--background-check=on", "--background-check=off"} {
		t.Run(flag, func(t *testing.T) {
			c := updateCommandFixture(t)
			c.snapshot = func(io.Writer) tui.OutputSnapshot { t.Fatal("setting opened inline view"); return tui.OutputSnapshot{} }
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			contexts, stops := 0, 0
			c.context = func() (context.Context, func()) {
				contexts++
				return ctx, func() { stops++; cancel() }
			}
			var out, stderr bytes.Buffer
			code := runUpdateCommand([]string{flag}, &out, &stderr, c)
			want := "Background update checks disabled.\n"
			if strings.HasSuffix(flag, "=on") {
				want = "Background update checks enabled.\n"
			}
			if code != 0 || out.String() != want || stderr.Len() != 0 || contexts != 1 || stops != 1 || ctx.Err() != context.Canceled {
				t.Fatalf("%d/%q/%q contexts=%d stops=%d", code, out.String(), stderr.String(), contexts, stops)
			}
		})
	}
}
