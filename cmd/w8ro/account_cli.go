package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/signal"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
)

const (
	codeInvalidArguments     = "invalid_arguments"
	codeAccountUnavailable   = "account_unavailable"
	codeScopeUnavailable     = "scope_unavailable"
	codeReauthRequired       = "reauth_required"
	codeTransient            = "transient"
	codeClientUpdateRequired = "client_update_required"
	codeRuntimeUnavailable   = "runtime_unavailable"
)

const accountInteractiveTimeout = 5 * time.Minute

const (
	codeCompatibilityUpdateRequired    = "compatibility_update_required"
	compatibilityUpdateRequiredMessage = "w8ro needs a compatibility update. Try again later or update w8ro."
)

func isCompatibilityUpdateRequired(err error) bool {
	var failure app.ProviderLifecycleError
	return errors.As(err, &failure) && failure.Classification() == app.ProviderLifecycleCompatibilityUpdateRequired
}

type safeCommandError string

func (err safeCommandError) Error() string { return string(err) }

func commandError(code string) error { return safeCommandError(code) }

type accountAction uint8

const (
	accountActionAdd accountAction = iota + 1
	accountActionReauthenticate
	accountActionActivate
	accountActionList
	accountActionDelete
	accountActionEnable
	accountActionDisable
)

type accountInvocation struct {
	action     accountAction
	providerID accounts.ProviderID
	kind       accounts.AccountKind
	accountID  accounts.AccountID
	jsonOutput bool
}

func (invocation accountInvocation) needsOAuth() bool {
	return invocation.action == accountActionAdd || invocation.action == accountActionReauthenticate
}

type accountListJSON struct {
	SchemaVersion int                   `json:"schema_version"`
	Accounts      []accountListJSONFact `json:"accounts"`
}

type accountListJSONFact struct {
	AccountID      string `json:"account_id"`
	ProviderID     string `json:"provider_id"`
	AccountKind    string `json:"account_kind"`
	Enabled        bool   `json:"enabled"`
	DisplayLabel   string `json:"display_label"`
	Authentication string `json:"authentication"`
	Setup          string `json:"setup"`
}

type accountCommandService interface {
	Add(
		context.Context,
		accounts.ProviderID,
		app.AddAccountRequest,
	) (app.AccountLifecycleOutcome, error)
	Reauthenticate(
		context.Context,
		accounts.AccountID,
	) (app.AccountLifecycleOutcome, error)
	List(context.Context) ([]app.AccountFact, error)
	Readiness(context.Context) ([]app.AccountReadinessFact, error)
	Delete(context.Context, accounts.AccountID) error
	Enable(context.Context, accounts.AccountID) error
	Disable(context.Context, accounts.AccountID) error
	Activate(context.Context, accounts.AccountID) error
}

type accountServiceCleanup func()

type accountComposer interface {
	Compose(context.Context, accountInvocation, io.Reader, io.Writer) (accountCommandService, accountServiceCleanup, error)
}

func runAccountCommand(
	args []string,
	stdin io.Reader,
	stdout io.Writer,
	stderr io.Writer,
	composer accountComposer,
) int {
	return runAccountCommandBounded(
		args,
		stdin,
		stdout,
		stderr,
		composer,
		accountInteractiveTimeout,
	)
}

// runAccountCommandBounded carries the interactive bound explicitly so tests
// can prove the timeout path without waiting for the production value.
func runAccountCommandBounded(
	args []string,
	stdin io.Reader,
	stdout io.Writer,
	stderr io.Writer,
	composer accountComposer,
	interactiveTimeout time.Duration,
) int {
	if code, handled := commandHelp("account", args, stdout, stderr); handled {
		return code
	}

	if stdin == nil || stdout == nil || stderr == nil || composer == nil {
		return 1
	}
	invocation, err := parseAccountInvocation(args)
	if err != nil {
		return writeCommandUsage(stderr, "account", args)
	}
	needsOAuth := invocation.needsOAuth()
	ctx, release := accountCommandContext(needsOAuth, interactiveTimeout)
	defer release()
	service, cleanup, err := composer.Compose(ctx, invocation, stdin, stderr)
	if err != nil || service == nil {
		if cleanup != nil {
			cleanup()
		}
		return writeAccountCommandError(ctx, stderr, err, 1)
	}
	if cleanup != nil {
		defer cleanup()
	}
	return executeAccountInvocation(ctx, invocation, service, stdout, stderr)
}

// accountCommandContext bounds the interactive add/reauth lifecycle and
// cancels it on SIGINT or SIGTERM. The same context owns the whole production
// composition chain, so a stalled composition is interrupted as well.
// Non-interactive invocations keep the unbounded background context.
func accountCommandContext(
	interactive bool,
	timeout time.Duration,
) (context.Context, func()) {
	if !interactive {
		return context.Background(), func() {}
	}
	signalled, stopSignals := signal.NotifyContext(
		context.Background(),
		os.Interrupt,
		syscall.SIGTERM,
	)
	bounded, cancel := context.WithTimeout(signalled, timeout)
	return bounded, func() {
		cancel()
		stopSignals()
	}
}

func executeAccountInvocation(
	ctx context.Context,
	invocation accountInvocation,
	service accountCommandService,
	stdout io.Writer,
	stderr io.Writer,
) int {
	switch invocation.action {
	case accountActionAdd:
		request, err := app.NewAddAccountRequest(invocation.kind)
		if err != nil {
			return writeCommandUsage(stderr, "account", []string{"add"})
		}
		outcome, err := service.Add(ctx, invocation.providerID, request)
		if writeAccountReadiness(stdout, outcome) != 0 {
			return 1
		}
		if err != nil {
			return writeAccountCommandError(ctx, stderr, err, 1)
		}
		return 0
	case accountActionReauthenticate:
		outcome, err := service.Reauthenticate(ctx, invocation.accountID)
		if writeAccountReadiness(stdout, outcome) != 0 {
			return 1
		}
		if err != nil {
			return writeAccountCommandError(ctx, stderr, err, 1)
		}
		return 0
	case accountActionActivate:
		if err := service.Activate(ctx, invocation.accountID); err != nil {
			return writeAccountError(stderr, normalizeAccountCommandError(err), 1)
		}
		return writeAccountSuccess(stdout, "account_preferred", invocation.accountID)
	case accountActionDelete:
		if err := service.Delete(ctx, invocation.accountID); err != nil {
			return writeAccountError(stderr, normalizeAccountCommandError(err), 1)
		}
		return writeAccountSuccess(stdout, "account_deleted", invocation.accountID)
	case accountActionEnable:
		if err := service.Enable(ctx, invocation.accountID); err != nil {
			return writeAccountError(stderr, normalizeAccountCommandError(err), 1)
		}
		return writeAccountSuccess(stdout, "account_enabled", invocation.accountID)
	case accountActionDisable:
		if err := service.Disable(ctx, invocation.accountID); err != nil {
			return writeAccountError(stderr, normalizeAccountCommandError(err), 1)
		}
		return writeAccountSuccess(stdout, "account_disabled", invocation.accountID)
	case accountActionList:
		facts, err := service.List(ctx)
		if err != nil {
			return writeAccountError(stderr, normalizeAccountCommandError(err), 1)
		}
		readinessFacts, err := service.Readiness(ctx)
		if err != nil {
			return writeAccountError(stderr, normalizeAccountCommandError(err), 1)
		}
		entries, ok := mergeAccountReadiness(facts, readinessFacts)
		if !ok {
			return writeAccountError(stderr, codeAccountUnavailable, 1)
		}
		sort.Slice(entries, func(left, right int) bool {
			return entries[left].AccountID.String() < entries[right].AccountID.String()
		})
		if invocation.jsonOutput {
			return writeAccountListJSON(stdout, entries)
		}
		return writeAccountListText(stdout, entries)
	default:
		return writeCommandUsage(stderr, "account", nil)
	}
}

func parseAccountInvocation(args []string) (accountInvocation, error) {
	if len(args) == 1 && args[0] == "list" {
		return accountInvocation{action: accountActionList}, nil
	}
	if len(args) == 2 && args[0] == "list" && args[1] == "--json" {
		return accountInvocation{action: accountActionList, jsonOutput: true}, nil
	}
	if len(args) == 2 {
		accountID, err := accounts.ParseAccountID(args[1])
		if err != nil {
			return accountInvocation{}, commandError(codeInvalidArguments)
		}
		switch args[0] {
		case "reauth":
			return accountInvocation{action: accountActionReauthenticate, accountID: accountID}, nil
		case "prefer":
			return accountInvocation{action: accountActionActivate, accountID: accountID}, nil
		case "delete":
			return accountInvocation{action: accountActionDelete, accountID: accountID}, nil
		case "enable":
			return accountInvocation{action: accountActionEnable, accountID: accountID}, nil
		case "disable":
			return accountInvocation{action: accountActionDisable, accountID: accountID}, nil
		default:
			return accountInvocation{}, commandError(codeInvalidArguments)
		}
	}
	if len(args) != 4 {
		return accountInvocation{}, commandError(codeInvalidArguments)
	}
	if args[0] != "add" || args[2] != "--kind" {
		return accountInvocation{}, commandError(codeInvalidArguments)
	}
	providerID, providerErr := accounts.ParseProviderID(args[1])
	if providerErr != nil {
		return accountInvocation{}, commandError(codeInvalidArguments)
	}
	kind, err := accounts.ParseAccountKind(args[3])
	if err != nil || !catalogProviderKindMember(providerID, kind) {
		return accountInvocation{}, commandError(codeInvalidArguments)
	}
	return accountInvocation{
		action: accountActionAdd, providerID: providerID, kind: kind,
	}, nil
}

func normalizeAccountCommandError(err error) string {
	if err == nil {
		return codeAccountUnavailable
	}
	switch err.Error() {
	case codeAccountUnavailable,
		codeScopeUnavailable,
		codeReauthRequired,
		codeClientUpdateRequired,
		codeCompatibilityUpdateRequired,
		codeTransient,
		codeRuntimeUnavailable:
		return err.Error()
	}
	var lifecycle app.ProviderLifecycleError
	if errors.As(err, &lifecycle) {
		switch lifecycle.Classification() {
		case app.ProviderLifecycleCompatibilityUpdateRequired:
			return codeCompatibilityUpdateRequired
		case app.ProviderLifecycleScopeUnavailable:
			return codeScopeUnavailable
		case app.ProviderLifecycleReauthRequired:
			return codeReauthRequired
		case app.ProviderLifecycleClientUpdateRequired:
			return codeClientUpdateRequired
		case app.ProviderLifecycleTransient:
			return codeTransient
		}
	}
	return codeAccountUnavailable
}

func writeAccountSuccess(writer io.Writer, action string, accountID accounts.AccountID) int {
	return writeAccountText(writer, action+" "+accountID.String()+"\n", 0)
}

func accountReadinessLines(outcome app.AccountLifecycleOutcome) []string {
	accountID, present := outcome.AccountID()
	if !present {
		return nil
	}
	lines := make([]string, 0, 4)
	for _, fact := range outcome.Outcomes() {
		if fact == app.AccountCompatibilityUpdateRequired {
			lines = append(lines, codeCompatibilityUpdateRequired+": "+compatibilityUpdateRequiredMessage)
			continue
		}
		lines = append(lines, fact.String()+" "+accountID.String())
	}
	if terminal, ok := outcome.Terminal(); ok &&
		(terminal == app.AccountCatalogRefreshNeeded ||
			terminal == app.AccountModelsNotReady) {
		lines = append(
			lines,
			`retry_models command="w8ro models refresh --account `+accountID.String()+`"`,
		)
	}
	return lines
}

func writeAccountReadiness(
	writer io.Writer,
	outcome app.AccountLifecycleOutcome,
) int {
	for _, line := range accountReadinessLines(outcome) {
		if code := writeAccountText(writer, line+"\n", 0); code != 0 {
			return code
		}
	}
	return 0
}

func accountListEmptyMessage() string {
	targets, err := resolveSetupAccountTargets()
	if err != nil {
		return "No accounts.\n"
	}
	return formatAccountListEmptyMessage(targets)
}

func formatAccountListEmptyMessage(targets []setupAccountTarget) string {
	if len(targets) == 0 {
		return "No accounts.\n"
	}
	if len(targets) == 1 {
		target := targets[0]
		return "No accounts. Run 'w8ro account add " +
			target.ProviderID.String() + " --kind " + target.Kind.String() +
			"' to add one.\n"
	}
	commands := make([]string, len(targets))
	for index, target := range targets {
		commands[index] = "'w8ro account add " +
			target.ProviderID.String() + " --kind " + target.Kind.String() + "'"
	}
	return "No accounts. Run one of: " + strings.Join(commands, ", ") + ".\n"
}

func writeAccountListText(writer io.Writer, entries []accountListEntry) int {
	if len(entries) == 0 {
		return writeAccountText(writer, accountListEmptyMessage(), 0)
	}
	var out strings.Builder
	for index, entry := range entries {
		if index > 0 {
			out.WriteByte('\n')
		}
		if entry.DisplayLabel != "" {
			out.WriteString(entry.DisplayLabel)
			out.WriteString(" (")
			out.WriteString(entry.ProviderID.String())
			out.WriteString(", ")
			out.WriteString(entry.Kind.String())
			out.WriteString(")\n")
		} else {
			out.WriteString(entry.ProviderID.String())
			out.WriteString(" (")
			out.WriteString(entry.Kind.String())
			out.WriteString(")\n")
		}
		out.WriteString("  ID: ")
		out.WriteString(entry.AccountID.String())
		out.WriteString("\n  Status: ")
		if entry.Enabled {
			out.WriteString("enabled")
		} else {
			out.WriteString("disabled")
		}
		out.WriteString(", sign-in: ")
		out.WriteString(accountListReadinessText(entry.Authentication == app.AccountAuthenticationReady))
		out.WriteString(", setup: ")
		out.WriteString(accountListReadinessText(entry.Setup == app.AccountSetupReady))
		out.WriteByte('\n')
		if entry.Enabled &&
			(entry.Authentication == app.AccountAuthenticationActionRequired ||
				entry.Setup == app.AccountSetupActionRequired) {
			out.WriteString("  Next: w8ro account reauth ")
			out.WriteString(entry.AccountID.String())
			out.WriteByte('\n')
		}
	}
	return writeAccountText(writer, out.String(), 0)
}

func accountListReadinessText(ready bool) string {
	if ready {
		return "ready"
	}
	return "action required"
}

func writeAccountListJSON(writer io.Writer, entries []accountListEntry) int {
	output := accountListJSON{
		SchemaVersion: 1,
		Accounts:      make([]accountListJSONFact, 0, len(entries)),
	}
	for _, entry := range entries {
		output.Accounts = append(output.Accounts, accountListJSONFact{
			AccountID:      entry.AccountID.String(),
			ProviderID:     entry.ProviderID.String(),
			AccountKind:    entry.Kind.String(),
			Enabled:        entry.Enabled,
			DisplayLabel:   entry.DisplayLabel,
			Authentication: string(entry.Authentication),
			Setup:          string(entry.Setup),
		})
	}
	encoded, err := json.MarshalIndent(output, "", "  ")
	if err != nil {
		return 1
	}
	encoded = append(encoded, '\n')
	written, err := writer.Write(encoded)
	if err != nil || written != len(encoded) {
		return 1
	}
	return 0
}

func writeAccountCommandError(ctx context.Context, writer io.Writer, err error, exitCode int) int {
	if (ctx == nil || ctx.Err() == nil) && isBuildProfilesUnbound(err) {
		return writeBuildProfilesUnboundError(writer, codeAccountUnavailable, exitCode)
	}
	return writeAccountError(writer, normalizeAccountCommandError(err), exitCode)
}

func writeAccountError(writer io.Writer, code string, exitCode int) int {
	if code == codeCompatibilityUpdateRequired {
		return writeAccountText(writer, "w8ro: "+code+": "+compatibilityUpdateRequiredMessage+"\n", exitCode)
	}
	if code == codeClientUpdateRequired {
		return writeAccountText(writer, "w8ro: client_update_required: This build can no longer authorize accounts. Update w8ro.\n", exitCode)
	}
	return writeAccountText(writer, "w8ro: "+code+"\n", exitCode)
}

func writeAccountText(writer io.Writer, value string, exitCode int) int {
	written, err := io.WriteString(writer, value)
	if err != nil || written != len(value) {
		return 1
	}
	return exitCode
}
