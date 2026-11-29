//go:build heavy && (darwin || linux)

package main

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/abenzerps/w8ro/internal/app"
)

// Executed by TestSetupTerminalInteractionInRealPTY, including its timeout and
// signal cases for inherited, reopened-slave and controlling-terminal input.
func runConnectionInfoPTYChild(t *testing.T, ctx context.Context, input *os.File, interaction *terminalSetupInteraction, mode string) {
	t.Helper()
	descriptor := accountInfoDescriptor(t)
	invocation := accountInvocation{action: accountActionAdd, providerID: descriptor.ProviderID, kind: descriptor.AccountKinds[0].Kind}
	if mode == "info-unbound" {
		// This path exercises the production command. Its output and exit status
		// are observed by the parent; fixture-service counters do not apply.
		home, err := os.UserHomeDir()
		if err != nil || home != os.Getenv("W8RO_TEST_SETUP_PTY_HOME") {
			t.Fatal("unbound HOME is not the test-owned temporary directory")
		}
		code := runAccountCommand([]string{"add", invocation.providerID.String(), "--kind", invocation.kind.String()},
			input, os.Stdout, os.Stdout, productionAccountComposer{})
		if code != 1 {
			t.Fatal("unbound command did not return exit 1")
		}
		return
	}
	path := filepath.Join(t.TempDir(), "state.json")
	before := []byte("sentinel PTY state\n")
	if err := os.WriteFile(path, before, 0o600); err != nil {
		t.Fatal(err)
	}
	effects := &accountInfoEffects{statePath: path, accountCLIFakeService: accountCLIFakeService{account: accountCLIAccount(t, "account-info")}}
	steps := effects.steps(t, input, os.Stdout, &terminalEchoFake{})
	steps.inputIsTerminal = interactiveInputIsTerminal
	steps.buildInteraction = func(_ io.Reader, _ io.Writer) (*terminalSetupInteraction, error) {
		effects.interactions++
		return interaction, nil
	}
	deadline, _ := ctx.Deadline()
	service, cleanup, err := composeAccountInvocation(steps, []app.ProviderDescriptor{descriptor}, ctx, invocation, input, os.Stdout)
	if cleanup != nil {
		defer cleanup()
	}
	code := 0
	if err != nil {
		code = writeAccountError(os.Stdout, normalizeAccountCommandError(err), 1)
	} else {
		code = executeAccountInvocation(ctx, invocation, service, os.Stdout, os.Stdout)
	}
	if after, _ := ctx.Deadline(); after != deadline {
		t.Fatal("approval reset the execution deadline")
	}
	approved := mode == "info-y" || mode == "info-yes" || mode == "info-empty"
	if approved {
		if code != 0 || effects.compositions != 1 || effects.network != 1 || len(effects.calls) != 1 {
			t.Fatal("approved PTY question did not reach Add")
		}
		return
	}
	after, readErr := os.ReadFile(path)
	if code != 1 || effects.profiles != 0 || effects.compositions != 0 || effects.network != 0 || len(effects.calls) != 0 || readErr != nil || !bytes.Equal(before, after) {
		t.Fatal("refused/interrupted PTY question had session, network or state effects")
	}
	if mode != "info-n" && mode != "info-no" && ctx.Err() == nil {
		t.Fatal("interrupted PTY question did not consume cancellation")
	}
}
