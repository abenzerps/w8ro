package main

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/tui"
)

func TestOpenCodeErrorsUseGenericCLIAndTUIOutcomesWithoutHomeGuidance(t *testing.T) {
	for _, test := range []struct {
		code     string
		outcome  tui.PlatformActionOutcome
		fallback bool
	}{
		{"opencode_unavailable", tui.PlatformActionUnavailable, true},
		{"opencode_inspect_invalid", tui.PlatformActionInvalid, false},
		{"opencode_inspect_too_large", tui.PlatformActionTooLarge, false},
		{"opencode_inspect_unavailable", tui.PlatformActionUnavailable, false},
		{"opencode_plan_invalid", tui.PlatformActionInvalid, false},
		{"opencode_apply_invalid", tui.PlatformActionInvalid, false},
		{"opencode_apply_stale", tui.PlatformActionStale, false},
		{"opencode_apply_unavailable", tui.PlatformActionUnavailable, false},
		{"opencode_apply_uncertain", tui.PlatformActionUncertain, false},
		{"opencode_apply_verification_failed", tui.PlatformActionVerificationFailed, false},
		{"opencode_model_sync_blocked", tui.PlatformActionUnavailable, true},
		{"opencode_model_sync_unavailable", tui.PlatformActionUnavailable, true},
	} {
		t.Run(test.code, func(t *testing.T) {
			err, createErr := app.NewPlatformError(app.PlatformErrorCode(test.code), errors.New("SENTINEL_PRIVATE_KEY"))
			if createErr != nil {
				t.Fatal(createErr)
			}
			for _, action := range []string{"inspect", "status", "setup", "repair", "remove"} {
				service := &platformCLIFakeService{inspectErr: err, reconcileErr: err}
				composer := &platformCLIFakeComposer{id: "opencode", service: service}
				var stdout, stderr bytes.Buffer
				code := runPlatformCommand([]string{action, "opencode"}, &stdout, &stderr, composer)
				want := test.code
				if test.fallback {
					want = "opencode_apply_unavailable"
					if action == "inspect" || action == "status" {
						want = "opencode_inspect_unavailable"
					}
				}
				if code != 1 || stdout.Len() != 0 || stderr.String() != "w8ro: "+want+"\n" {
					t.Fatalf("%s error=%d/%q/%q", action, code, stdout.String(), stderr.String())
				}
				if strings.Contains(stderr.String(), "mode 0700") || strings.Contains(stderr.String(), "SENTINEL_PRIVATE_KEY") {
					t.Fatal("unsafe guidance or secret exposed")
				}
			}
			// These outcomes are rendered by the existing common TUI messages:
			// too large / rejected as invalid / stale / verification failed /
			// uncertain / unavailable. HomeUnsafe is never selected.
			if got := tuiRegisteredPlatformErrorOutcome(err); got != test.outcome || got == tui.PlatformActionHomeUnsafe {
				t.Fatalf("TUI outcome=%v want %v", got, test.outcome)
			}
		})
	}
}
