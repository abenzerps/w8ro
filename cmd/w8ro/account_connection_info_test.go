package main

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	"github.com/abenzerps/w8ro/internal/providers"
)

const wantPersonalConnectionInfoText = "About this connection\n\n" +
	"Using w8ro may violate your provider's terms and put your account at risk of suspension.\n\n" +
	"1. Sign in to Antigravity with your Google account.\n" +
	"2. Enter the authorization code or link here.\n" +
	"3. Credentials are stored on this computer and sent only to Google."

func accountInfoDescriptor(t *testing.T) app.ProviderDescriptor {
	t.Helper()
	registry := composeProviderRegistry()
	if registry == nil {
		t.Fatal("missing registry")
	}
	return registry.Descriptors()[0]
}

type accountInfoEffects struct {
	accountCLIFakeService
	statePath                                     string
	profiles, interactions, compositions, network int
}

func (effects *accountInfoEffects) RoundTrip(*http.Request) (*http.Response, error) {
	effects.network++
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("sentinel"))}, nil
}

func (effects *accountInfoEffects) Add(ctx context.Context, providerID accounts.ProviderID, request app.AddAccountRequest) (app.AccountLifecycleOutcome, error) {
	response, _ := effects.RoundTrip(nil)
	_ = response.Body.Close()
	_ = os.WriteFile(effects.statePath, []byte("sentinel changed"), 0o600)
	return effects.accountCLIFakeService.Add(ctx, providerID, request)
}

func (effects *accountInfoEffects) steps(t *testing.T, input io.Reader, output io.Writer, echo *terminalEchoFake) accountCompositionSteps {
	t.Helper()
	interaction := &terminalSetupInteraction{input: input, output: output, echo: echo}
	return accountCompositionSteps{
		inputIsTerminal:  func(io.Reader) bool { return true },
		hasBoundProfiles: func() bool { return true },
		buildInteraction: func(io.Reader, io.Writer) (*terminalSetupInteraction, error) {
			effects.interactions++
			return interaction, nil
		},
		resolveProfiles: func() (*providers.BoundProfiles, bool) {
			effects.profiles++
			return accountCLITestProfiles(t), true
		},
		composeService: func(context.Context, string, *providers.BoundProfiles, app.SetupInteraction) (accountCommandService, accountServiceCleanup, error) {
			effects.compositions++
			return effects, nil, nil
		},
	}
}

func TestAccountConnectionAnswersAndNoEffectsBeforeApproval(t *testing.T) {
	for _, test := range []struct {
		input                string
		approved, terminated bool
	}{
		{"", false, false}, {"\n", true, true}, {"y\n", true, true}, {"Y\n", true, true},
		{"yes\n", true, true}, {"YES\n", true, true}, {" y \n", true, true}, {" Yes \n", true, true},
		{"n\n", false, true}, {"N\n", false, true}, {"no\n", false, true}, {"No\n", false, true},
		{"x\n", false, true}, {"yess\n", false, true}, {strings.Repeat("x", 33) + "\n", false, false}, {"y", false, false},
		{strings.Repeat(" ", 29) + "yes\n", true, true}, {strings.Repeat(" ", 30) + "yes\n", false, false},
		{"yes\r\n", true, true}, {"y\re\rs\n", false, true}, {strings.Repeat("\r", 33) + "\n", false, false},
	} {
		t.Run(strconv.Quote(test.input), func(t *testing.T) {
			descriptor := accountInfoDescriptor(t)
			// A different provider/kind proves the path consumes values rather than IDs.
			descriptor.ProviderID, _ = accounts.ParseProviderID("sentinel")
			descriptor.AccountKinds[0].Kind, _ = accounts.ParseAccountKind("sentinel")
			invocation := accountInvocation{action: accountActionAdd, providerID: descriptor.ProviderID, kind: descriptor.AccountKinds[0].Kind}
			path := filepath.Join(t.TempDir(), "state.json")
			before := []byte("sentinel original bytes\n")
			if err := os.WriteFile(path, before, 0o600); err != nil {
				t.Fatal(err)
			}
			effects := &accountInfoEffects{statePath: path, accountCLIFakeService: accountCLIFakeService{account: accountCLIAccount(t, "account-info")}}
			var stdout, stderr bytes.Buffer
			echo := &terminalEchoFake{}
			input := strings.NewReader(test.input)
			service, cleanup, err := composeAccountInvocation(effects.steps(t, input, &stderr, echo), []app.ProviderDescriptor{descriptor}, context.Background(), invocation, input, &stderr)
			if cleanup != nil {
				defer cleanup()
			}
			code := 0
			if err != nil {
				code = writeAccountError(&stderr, normalizeAccountCommandError(err), 1)
			} else {
				code = executeAccountInvocation(context.Background(), invocation, service, &stdout, &stderr)
			}
			prefix := wantPersonalConnectionInfoText + "\n\nContinue? [Y/n] "
			if !test.terminated {
				prefix += "\n"
			}
			if echo.disableCalls != 0 || echo.restoreCalls != 0 {
				t.Fatal("ordinary confirmation changed terminal echo")
			}
			if test.approved {
				if code != 0 || stderr.String() != prefix || effects.compositions != 1 || effects.network != 1 || len(effects.calls) != 1 || effects.calls[0] != "add:sentinel" {
					t.Fatalf("approval = %d stderr=%q effects=%+v", code, stderr.String(), effects)
				}
			} else {
				after, readErr := os.ReadFile(path)
				if code != 1 || stdout.Len() != 0 || stderr.String() != prefix+"w8ro: account_unavailable\n" || effects.profiles != 0 || effects.compositions != 0 || len(effects.calls) != 0 || effects.network != 0 || readErr != nil || !bytes.Equal(before, after) {
					t.Fatalf("refusal = %d stdout=%q stderr=%q profiles=%d compose=%d Add=%v network=%d state=%q err=%v", code, stdout.String(), stderr.String(), effects.profiles, effects.compositions, effects.calls, effects.network, after, readErr)
				}
			}
		})
	}
}

func TestConnectionInfoAbsentProducesNoCLIOrSetupBytes(t *testing.T) {
	descriptor := accountInfoDescriptor(t)
	descriptor.ProviderID, _ = accounts.ParseProviderID("sentinel")
	descriptor.AccountKinds[0].Kind, _ = accounts.ParseAccountKind("sentinel")
	descriptor.AccountKinds[0].ConnectionInfo = app.ConnectionInfo{}
	invocation := accountInvocation{action: accountActionAdd, providerID: descriptor.ProviderID, kind: descriptor.AccountKinds[0].Kind}
	var output bytes.Buffer
	effects := &accountInfoEffects{}
	echo := &terminalEchoFake{}
	service, _, err := composeAccountInvocation(effects.steps(t, strings.NewReader(""), &output, echo), []app.ProviderDescriptor{descriptor}, context.Background(), invocation, nil, &output)
	if err != nil || service != effects || output.Len() != 0 || echo.disableCalls != 0 || effects.interactions != 1 || effects.compositions != 1 {
		t.Fatalf("absent CLI = %q/%v", output.String(), err)
	}
	interaction := &setupCLIFakeInteraction{output: &output}
	if err := presentSetupConnectionInfo(context.Background(), interaction, []app.ProviderDescriptor{descriptor}, invocation.providerID, invocation.kind); err != nil || output.Len() != 0 || len(interaction.modes) != 0 {
		t.Fatalf("absent setup = %q/%v", output.String(), err)
	}
	wrongKind, _ := accounts.ParseAccountKind("missing")
	if _, err := providerConnectionInfo([]app.ProviderDescriptor{descriptor}, invocation.providerID, wrongKind); err == nil {
		t.Fatal("information lookup ignored requested kind")
	}
	wrongProvider, _ := accounts.ParseProviderID("missing")
	if _, err := providerConnectionInfo([]app.ProviderDescriptor{descriptor}, wrongProvider, invocation.kind); err == nil {
		t.Fatal("information lookup ignored requested provider")
	}
}

func TestAccountConnectionNonTTYBytesUnchanged(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := runAccountCommand([]string{"add", "google-gemini", "--kind", "personal"}, strings.NewReader("y\n"), &stdout, &stderr, productionAccountComposer{})
	if code != 1 || stdout.Len() != 0 || !bytes.Equal(stderr.Bytes(), []byte("w8ro: account_unavailable\n")) {
		t.Fatalf("non-TTY = %d/%q/%q", code, stdout.Bytes(), stderr.Bytes())
	}
}

func TestTerminalAuthorizationAndSetupApprovalStillRejectEmptyInput(t *testing.T) {
	var output bytes.Buffer
	echo := &terminalEchoFake{}
	interaction := &terminalSetupInteraction{input: strings.NewReader("\n"), output: &output, echo: echo}
	input, err := interaction.ReadInput(context.Background(), setupInputRequest(t, app.SetupInputNoEcho))
	if err == nil || input != nil || echo.disableCalls != 1 || echo.restoreCalls != 1 {
		t.Fatal("authorization accepted empty input or failed restore")
	}
	interaction.input = strings.NewReader("\n")
	if confirmSetup(context.Background(), interaction, "Type yes") {
		t.Fatal("setup accepted empty approval")
	}
}

func TestSetupConnectionInfoSameTextAndSingleApproval(t *testing.T) {
	descriptor := accountInfoDescriptor(t)
	if got := descriptor.AccountKinds[0].ConnectionInfo.Text(); got != wantPersonalConnectionInfoText {
		t.Fatalf("connection info text = %q, want %q", got, wantPersonalConnectionInfoText)
	}
	var stdout, stderr bytes.Buffer
	interaction := &setupCLIFakeInteraction{output: &stdout, responses: [][]byte{[]byte("no")}}
	service := &setupCLIFakeService{accountReadiness: []bool{false}}
	code := executeSetup(context.Background(), service, interaction, true, &stdout, &stderr)
	want := "setup account action_required\nGoogle account setup is required.\n" + wantPersonalConnectionInfoText + "\nContinue with Google account setup? Type yes to continue.\nsetup incomplete\n"
	if code != 1 || stdout.String() != want || stderr.String() != "w8ro: setup_unavailable\n" || len(interaction.modes) != 1 || service.addCalls != 0 {
		t.Fatalf("setup = %d/%q/%q", code, stdout.String(), stderr.String())
	}
}

func TestAccountConnectionUnboundBuildAndExactStderr(t *testing.T) {
	descriptor := accountInfoDescriptor(t)
	invocation := accountInvocation{action: accountActionAdd, providerID: descriptor.ProviderID, kind: descriptor.AccountKinds[0].Kind}
	wantGuidance := "w8ro: account_unavailable: " + buildProfilesUnboundGuidance + "\n"

	t.Run("early_reject_before_connection_info", func(t *testing.T) {
		var stderr bytes.Buffer
		effects := &accountInfoEffects{}
		steps := effects.steps(t, strings.NewReader("yes\n"), &stderr, &terminalEchoFake{})
		steps.hasBoundProfiles = func() bool { return false }
		steps.resolveProfiles = func() (*providers.BoundProfiles, bool) {
			effects.profiles++
			return nil, false
		}
		service, _, err := composeAccountInvocation(steps, []app.ProviderDescriptor{descriptor}, context.Background(), invocation, nil, &stderr)
		code := writeAccountCommandError(context.Background(), &stderr, err, 1)
		if code != 1 || !isBuildProfilesUnbound(err) || service != nil ||
			stderr.String() != wantGuidance || effects.interactions != 0 ||
			effects.profiles != 0 || effects.compositions != 0 {
			t.Fatalf("early unbound = %d/%v/%q interactions=%d profiles=%d compositions=%d",
				code, err, stderr.String(), effects.interactions, effects.profiles, effects.compositions)
		}
	})

	t.Run("cancelled_during_has_bound_profiles_emits_bare_error", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		var stderr bytes.Buffer
		effects := &accountInfoEffects{}
		steps := effects.steps(t, strings.NewReader("yes\n"), &stderr, &terminalEchoFake{})
		steps.hasBoundProfiles = func() bool {
			cancel()
			return false
		}
		service, _, err := composeAccountInvocation(steps, []app.ProviderDescriptor{descriptor}, ctx, invocation, nil, &stderr)
		code := writeAccountCommandError(ctx, &stderr, err, 1)
		if code != 1 || err == nil || isBuildProfilesUnbound(err) || service != nil ||
			stderr.String() != "w8ro: account_unavailable\n" || effects.interactions != 0 ||
			effects.profiles != 0 || effects.compositions != 0 {
			t.Fatalf("cancelled hasBoundProfiles = %d/%v/%q interactions=%d profiles=%d",
				code, err, stderr.String(), effects.interactions, effects.profiles)
		}
	})

	t.Run("nil_has_bound_profiles_fails_closed_without_guidance", func(t *testing.T) {
		var stderr bytes.Buffer
		effects := &accountInfoEffects{}
		steps := effects.steps(t, strings.NewReader("yes\n"), &stderr, &terminalEchoFake{})
		steps.hasBoundProfiles = nil
		service, _, err := composeAccountInvocation(steps, []app.ProviderDescriptor{descriptor}, context.Background(), invocation, nil, &stderr)
		code := writeAccountCommandError(context.Background(), &stderr, err, 1)
		if code != 1 || err == nil || isBuildProfilesUnbound(err) || service != nil ||
			stderr.String() != "w8ro: account_unavailable\n" || effects.interactions != 0 ||
			effects.profiles != 0 || effects.compositions != 0 {
			t.Fatalf("nil checker = %d/%v/%q interactions=%d profiles=%d",
				code, err, stderr.String(), effects.interactions, effects.profiles)
		}
	})

	for _, answer := range []string{"yes\n", "no\n", "x\n", ""} {
		t.Run("defensive_resolve/"+strconv.Quote(answer), func(t *testing.T) {
			var stderr bytes.Buffer
			effects := &accountInfoEffects{}
			steps := effects.steps(t, strings.NewReader(answer), &stderr, &terminalEchoFake{})
			steps.resolveProfiles = func() (*providers.BoundProfiles, bool) {
				effects.profiles++
				return nil, false
			}
			service, _, err := composeAccountInvocation(steps, []app.ProviderDescriptor{descriptor}, context.Background(), invocation, nil, &stderr)
			code := writeAccountCommandError(context.Background(), &stderr, err, 1)
			wantProfiles := 0
			wantSuffix := "w8ro: account_unavailable\n"
			if answer == "yes\n" {
				wantProfiles = 1
				wantSuffix = wantGuidance
			}
			want := wantPersonalConnectionInfoText + "\n\nContinue? [Y/n] "
			if answer == "" {
				want += "\n"
			}
			want += wantSuffix
			if code != 1 || err == nil || service != nil || stderr.String() != want || effects.profiles != wantProfiles || effects.compositions != 0 {
				t.Fatalf("unbound = %d/%q profiles=%d", code, stderr.String(), effects.profiles)
			}
		})
	}
}

func TestAccountConnectionApprovalKeepsExecutionBound(t *testing.T) {
	descriptor := accountInfoDescriptor(t)
	invocation := accountInvocation{action: accountActionAdd, providerID: descriptor.ProviderID, kind: descriptor.AccountKinds[0].Kind}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	deadline, _ := ctx.Deadline()
	effects := &accountInfoEffects{}
	steps := effects.steps(t, strings.NewReader("y\n"), io.Discard, &terminalEchoFake{})
	steps.composeService = func(received context.Context, _ string, _ *providers.BoundProfiles, _ app.SetupInteraction) (accountCommandService, accountServiceCleanup, error) {
		got, present := received.Deadline()
		if !present || !got.Equal(deadline) || received != ctx {
			t.Fatal("approval replaced the bounded execution context")
		}
		effects.compositions++
		return effects, nil, nil
	}
	service, _, err := composeAccountInvocation(steps, []app.ProviderDescriptor{descriptor}, ctx, invocation, nil, io.Discard)
	if err != nil || service != effects || effects.compositions != 1 {
		t.Fatalf("continuation = %v", err)
	}
}
