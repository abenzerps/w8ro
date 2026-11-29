//go:build !darwin && !linux

package main

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/tui"
)

func TestDefaultTUIBrowserOpenerUnsupportedMarksSetupSessionFallback(t *testing.T) {
	const fullURL = "https://accounts.google.com/o/oauth2/v2/auth?" +
		"access_type=offline&" +
		"client_id=123456789012-sentinelclient0123456789abcdef.apps.googleusercontent.com&" +
		"code_challenge=SENTINEL_PKCE_CHALLENGE_0123456789abcdef012&" +
		"code_challenge_method=S256&" +
		"prompt=consent&" +
		"redirect_uri=https%3A%2F%2Fantigravity.google%2Foauth-callback&" +
		"response_type=code&" +
		"scope=openid+https%3A%2F%2Fwww.googleapis.com%2Fauth%2Fcloud-platform+" +
		"https%3A%2F%2Fwww.googleapis.com%2Fauth%2Fuserinfo.email+" +
		"https%3A%2F%2Fwww.googleapis.com%2Fauth%2Fuserinfo.profile+" +
		"https%3A%2F%2Fwww.googleapis.com%2Fauth%2Fcclog+" +
		"https%3A%2F%2Fwww.googleapis.com%2Fauth%2Fexperimentsandconfigs&" +
		"state=SENTINEL_STATE_VALUE_0123456789abcdef012345"

	if err := defaultTUIBrowserOpener(context.Background(), fullURL); !errors.Is(err, errTUIBrowserUnsupported) {
		t.Fatalf("defaultTUIBrowserOpener err = %v, want %v", err, errTUIBrowserUnsupported)
	}
	if wait, err := startDefaultTUIBrowser(context.Background(), fullURL); wait != nil || !errors.Is(err, errTUIBrowserUnsupported) {
		t.Fatalf("startDefaultTUIBrowser = (%v, %v), want (nil, %v)", wait != nil, err, errTUIBrowserUnsupported)
	}

	adapter := tuiAccountSetupAdapter{
		available:     true,
		browserOpener: defaultTUIBrowserOpener,
		compose: func(_ context.Context, interaction app.SetupInteraction) (
			accountCommandService,
			accountServiceCleanup,
			error,
		) {
			service := &tuiSetupAccountServiceStub{
				accountCLIFakeService: &accountCLIFakeService{
					account: accountCLIAccount(t, "account-linux-browser"),
				},
				interaction:   interaction,
				presentations: []string{fullURL},
			}
			return service, func() {}, nil
		},
	}

	session := adapter.StartAccountSetup(tui.AccountSetupRequest{
		ProviderID: "google-gemini",
		Kind:       "personal",
	})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	presentation := session.NextAccountSetupEvent(ctx)
	if presentation.Kind != tui.AccountSetupPresentation ||
		!presentation.BrowserAutoOpenFailed ||
		presentation.Text != fullURL {
		t.Fatalf("presentation event = %#v, want full URL with BrowserAutoOpenFailed=true", presentation)
	}

	inputEvent := session.NextAccountSetupEvent(ctx)
	if inputEvent.Kind != tui.AccountSetupInput || !inputEvent.BrowserAutoOpenFailed {
		t.Fatalf("input event = %#v, want BrowserAutoOpenFailed=true", inputEvent)
	}

	session.SubmitAccountSetupInput([]byte("SENTINEL_INPUT"))
	finished := session.NextAccountSetupEvent(ctx)
	if finished.Kind != tui.AccountSetupFinished || finished.Outcome != tui.AccountSetupSucceeded {
		t.Fatalf("finished event = %#v, want succeeded", finished)
	}
	if outcome := session.JoinAccountSetup(ctx); outcome != tui.AccountSetupSucceeded {
		t.Fatalf("joined outcome = %d, want succeeded", outcome)
	}
}
