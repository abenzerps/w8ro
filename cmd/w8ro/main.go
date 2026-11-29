//go:build !bootstraptest

package main

import (
	"io"
	"os"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/config"
	"github.com/abenzerps/w8ro/internal/localfs"
	"github.com/abenzerps/w8ro/internal/providers"
	"github.com/abenzerps/w8ro/internal/state"
)

const tuiUnavailableText = "w8ro: tui_unavailable\n"

type tuiRunFunc func(io.Reader, io.Writer) error

func main() {
	args := os.Args[1:]
	os.Exit(runEntry(args, os.Geteuid(), os.Stdout, os.Stderr,
		func() bool { return isTerminalPair(os.Stdin, os.Stdout) },
		installOutputSnapshot, func() int { return runCommand(args) }))
}

func runCommand(args []string) int {
	if len(args) != 0 || !isTerminalPair(os.Stdin, os.Stdout) {
		if code, handled := app.HandleHelp(args, os.Stdout, os.Stderr); handled {
			return code
		}
	}
	if code, claimed := dispatchInternalHelper(args, os.Stdout, os.Stderr); claimed {
		return code
	}
	if len(args) > 0 {
		switch args[0] {
		case "uninstall":
			return runUninstallCommand(args[1:], os.Stdin, os.Stdout, os.Stderr, productionUninstallComposition())
		case "update":
			return runUpdateCommand(args[1:], os.Stdout, os.Stderr, productionUpdateComposition())
		case "install":
			return runInstallCommand(args[1:], os.Stdin, os.Stdout, os.Stderr, productionInstallComposition())
		case "setup":
			return runSetupCommand(args[1:], os.Stdin, os.Stdout, os.Stderr, productionSetupComposer{})
		case "account":
			return runAccountCommand(args[1:], os.Stdin, os.Stdout, os.Stderr, productionAccountComposer{})
		case "api-key":
			return runAPIKeyCommand(args[1:], os.Stdin, os.Stdout, os.Stderr, productionAPIKeyComposer{})
		case "quota":
			return runQuotaCommand(args[1:], os.Stdout, os.Stderr, productionQuotaComposer{})
		case "models":
			return runModelsCommand(args[1:], os.Stdout, os.Stderr, productionModelsComposer{})
		case "gateway":
			return runGatewayCLICommand(args[1:], os.Stdout, os.Stderr, productionGatewayComposer{})
		case "platform":
			return runPlatformCommand(args[1:], os.Stdout, os.Stderr, productionPlatformComposer{})
		case "service":
			return runServiceCommand(args[1:], os.Stdout, os.Stderr, productionServiceComposer{})
		}
	}
	if len(args) == 0 && isTerminalPair(os.Stdin, os.Stdout) {
		return runTUI(os.Stdin, os.Stdout, os.Stderr, runProductionTUI)
	}
	var inspector app.StateInspector
	if len(args) > 0 && args[0] == "doctor" && (len(args) == 1 || len(args) == 2 && args[1] == "--json") {
		inspector = composeDoctorInspector()
	}
	return app.Run(args, os.Stdout, os.Stderr, inspector)
}

func runTUI(input io.Reader, output, stderr io.Writer, run tuiRunFunc) int {
	if input == nil || output == nil || stderr == nil || run == nil {
		writeTUIUnavailable(stderr)
		return 1
	}
	if err := run(input, output); err != nil {
		writeTUIUnavailable(stderr)
		return 1
	}
	return 0
}

func writeTUIUnavailable(stderr io.Writer) {
	if stderr != nil {
		_, _ = io.WriteString(stderr, tuiUnavailableText)
	}
}

func composeStateInspector() app.StateInspector {
	registry := composeProviderRegistry()
	if registry == nil {
		return nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	paths, err := config.PathsForHome(home)
	if err != nil {
		return nil
	}
	target, err := localfs.NewEntryName(config.StateFileName)
	if err != nil {
		return nil
	}
	lock, err := localfs.NewEntryName(config.MutationLockFileName)
	if err != nil {
		return nil
	}
	filesystem, err := localfs.NewScopedEntry(paths.Root, target, lock)
	if err != nil {
		return nil
	}
	inspector, err := state.NewInspector(filesystem, registry)
	if err != nil {
		return nil
	}
	return inspector
}

func composeProviderRegistry() *app.ProviderRegistry {
	registrations, err := providers.Registrations()
	if err != nil {
		return nil
	}
	return validatedProviderRegistry(registrations)
}

func validatedProviderRegistry(registrations []app.ProviderRegistration) *app.ProviderRegistry {
	registry, err := app.NewProviderRegistry(registrations)
	if err != nil {
		return nil
	}
	return registry
}

func commandHelp(group string, args []string, stdout, stderr io.Writer) (int, bool) {
	return app.HandleHelp(append([]string{group}, args...), stdout, stderr)
}
func writeCommandUsage(stderr io.Writer, group string, args []string) int {
	return app.WriteUsageError(append([]string{group}, args...), stderr)
}
