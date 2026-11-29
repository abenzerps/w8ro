package app

import (
	"context"
	"encoding/json"
	"io"
	"strings"

	"github.com/abenzerps/w8ro/internal/version"
)

// CommandHelp accepts only a closed public command path. Internal entry points
// and platform/provider composition never participate in help rendering.
func CommandHelp(path string) string {
	switch path {
	case "":
		return `w8ro

Usage:
  w8ro <command> [arguments]

Commands:
  install   Install or repair the current binary and background service
  update    Check for or install a verified product update
  uninstall Remove w8ro and optionally delete accounts and settings
  setup     Set up accounts, platforms, and the service
  account   Manage accounts
  api-key   Manage API keys
  models    Manage the model catalog
  quota     Inspect and refresh quota
  gateway   Run and inspect the gateway
  platform  Manage platform connections
  service   Manage the service
  doctor    Check the system, local state and updates
  version   Show version
  help      Show help

Flags:
  -h, --help     Show help
      --version  Show version

Run 'w8ro <command> --help' for details.
`
	case "install":
		return `w8ro install

Usage:
  w8ro install [--no-launch]

Flags:
      --no-launch  Do not open the TUI after installation
  -h, --help       Show help
`
	case "uninstall":
		return `w8ro uninstall

Usage:
  w8ro uninstall [--yes] [--keep-connections] [--purge]

Flags:
      --yes               Use default answers without prompting
      --keep-connections  Keep platform connections
      --purge             Also delete accounts and settings in ~/.w8ro
  -h, --help              Show help for uninstall
`
	case "update":
		return `w8ro update

Usage:
  w8ro update [--check | --rollback | --background-check=<on|off>]

Flags:
      --check                      Check for updates without changing any files
      --rollback                   Restore the previous installed version
      --background-check=<on|off>  Enable or disable background update checks
  -h, --help                       Show help for update
`
	case "account":
		return `w8ro account

Usage:
  w8ro account <action> [arguments]

Actions:
  add      Add a Google Gemini personal account
  reauth   Reauthenticate an account
  enable   Enable an account
  disable  Disable an account
  delete   Delete a local account
  prefer   Prefer an account for the running gateway
  list     List accounts

Flags:
  -h, --help  Show help

Run 'w8ro account <action> --help' for details.
`
	case "account add":
		return `w8ro account add

Usage:
  w8ro account add google-gemini --kind personal

Flags:
      --kind personal  Use a personal account
  -h, --help           Show help
`
	case "account reauth":
		return `w8ro account reauth

Usage:
  w8ro account reauth <account-id>

Flags:
  -h, --help  Show help
`
	case "account enable":
		return `w8ro account enable

Usage:
  w8ro account enable <account-id>

Flags:
  -h, --help  Show help
`
	case "account disable":
		return `w8ro account disable

Usage:
  w8ro account disable <account-id>

Flags:
  -h, --help  Show help
`
	case "account delete":
		return `w8ro account delete

Usage:
  w8ro account delete <account-id>

Flags:
  -h, --help  Show help
`
	case "account prefer":
		return `w8ro account prefer

Usage:
  w8ro account prefer <account-id>

Flags:
  -h, --help  Show help
`
	case "account list":
		return `w8ro account list

Usage:
  w8ro account list [--json]

Flags:
      --json  Output JSON
  -h, --help  Show help
`
	case "api-key":
		return `w8ro api-key

Usage:
  w8ro api-key <action> [arguments]

Actions:
  create  Create an API key
  list    List API keys
  delete  Delete an API key

Flags:
  -h, --help  Show help

Run 'w8ro api-key <action> --help' for details.
`
	case "api-key create":
		return `w8ro api-key create

Usage:
  w8ro api-key create --name <name> [--show-key]

Flags:
      --name <name>  Set the API key name
      --show-key     Allow key output to non-terminal stdout
  -h, --help         Show help

Names must not start with '-'.
`
	case "api-key list":
		return `w8ro api-key list

Usage:
  w8ro api-key list [--json]

Flags:
      --json  Output JSON
  -h, --help  Show help
`
	case "api-key delete":
		return `w8ro api-key delete

Usage:
  w8ro api-key delete <key-id>

Flags:
  -h, --help  Show help
`
	case "models":
		return `w8ro models

Usage:
  w8ro models <action> [arguments]

Actions:
  list     List catalog models
  refresh  Refresh the model catalog

Flags:
  -h, --help  Show help

Run 'w8ro models <action> --help' for details.
`
	case "models list":
		return `w8ro models list

Usage:
  w8ro models list [--json]

Flags:
      --json  Output JSON
  -h, --help  Show help
`
	case "models refresh":
		return `w8ro models refresh

Usage:
  w8ro models refresh [--account <account-id>]

Flags:
      --account <account-id>  Refresh only this account
  -h, --help                  Show help
`
	case "quota":
		return `w8ro quota

Usage:
  w8ro quota <action> [arguments]

Actions:
  show     Show cached quota
  refresh  Refresh account quota

Flags:
  -h, --help  Show help

Run 'w8ro quota <action> --help' for details.
`
	case "quota show":
		return `w8ro quota show

Usage:
  w8ro quota show [--json]

Flags:
      --json  Output JSON
  -h, --help  Show help
`
	case "quota refresh":
		return `w8ro quota refresh

Usage:
  w8ro quota refresh

Flags:
  -h, --help  Show help
`
	case "gateway":
		return `w8ro gateway

Usage:
  w8ro gateway <action> [arguments]

Actions:
  serve   Run the gateway in the foreground
  status  Show gateway status

Flags:
  -h, --help  Show help

Run 'w8ro gateway <action> --help' for details.
`
	case "gateway serve":
		return `w8ro gateway serve

Usage:
  w8ro gateway serve

Flags:
  -h, --help  Show help
`
	case "gateway status":
		return `w8ro gateway status

Usage:
  w8ro gateway status [--json]

Flags:
      --json  Output JSON
  -h, --help  Show help
`
	case "platform":
		return `w8ro platform

Usage:
  w8ro platform <action> hermes|openclaw|opencode

Actions:
  inspect  Inspect a platform connection
  setup    Connect a platform
  status   Show platform connection status
  repair   Repair a platform connection
  remove   Disconnect a platform

Flags:
  -h, --help  Show help

Run 'w8ro platform <action> --help' for details.
`
	case "platform inspect":
		return `w8ro platform inspect

Usage:
  w8ro platform inspect hermes|openclaw|opencode

Flags:
  -h, --help  Show help
`
	case "platform setup":
		return `w8ro platform setup

Usage:
  w8ro platform setup hermes|openclaw|opencode

Flags:
  -h, --help  Show help
`
	case "platform status":
		return `w8ro platform status

Usage:
  w8ro platform status hermes|openclaw|opencode [--json]

Flags:
      --json  Output JSON
  -h, --help  Show help
`
	case "platform repair":
		return `w8ro platform repair

Usage:
  w8ro platform repair hermes|openclaw|opencode

Flags:
  -h, --help  Show help
`
	case "platform remove":
		return `w8ro platform remove

Usage:
  w8ro platform remove hermes|openclaw|opencode

Flags:
  -h, --help  Show help
`
	case "service":
		return `w8ro service

Usage:
  w8ro service <action>

Actions:
  install    Install the managed service
  start      Start the managed service
  stop       Stop the managed service
  restart    Restart the managed service
  status     Show managed service status
  uninstall  Uninstall the managed service

Flags:
  -h, --help  Show help

Run 'w8ro service <action> --help' for details.
`
	case "service install":
		return `w8ro service install

Usage:
  w8ro service install

Flags:
  -h, --help  Show help
`
	case "service start":
		return `w8ro service start

Usage:
  w8ro service start

Flags:
  -h, --help  Show help
`
	case "service stop":
		return `w8ro service stop

Usage:
  w8ro service stop

Flags:
  -h, --help  Show help
`
	case "service restart":
		return `w8ro service restart

Usage:
  w8ro service restart

Flags:
  -h, --help  Show help
`
	case "service status":
		return `w8ro service status

Usage:
  w8ro service status

Flags:
  -h, --help  Show help
`
	case "service uninstall":
		return `w8ro service uninstall

Usage:
  w8ro service uninstall

Flags:
  -h, --help  Show help
`
	case "setup":
		return `w8ro setup

Usage:
  w8ro setup

Flags:
  -h, --help  Show help
`
	case "doctor":
		return `w8ro doctor

Usage:
  w8ro doctor [--json]

Flags:
      --json  Output JSON
  -h, --help  Show help
`
	case "version":
		return `w8ro version

Usage:
  w8ro version [--json]

Flags:
      --json  Output JSON
  -h, --help  Show help
`
	case "help":
		return `w8ro help

Usage:
  w8ro help [<command> [<action>]]

Flags:
  -h, --help  Show help
`
	default:
		return ""
	}
}

func commandGroup(path string) bool {
	switch path {
	case "account", "api-key", "models", "quota", "gateway", "platform", "service":
		return true
	}
	return false
}

func deepestCommand(args []string) string {
	if len(args) == 0 {
		return ""
	}
	first := args[0]
	if first == "--version" {
		return "version"
	}
	if CommandHelp(first) == "" {
		return ""
	}
	if commandGroup(first) && len(args) > 1 && CommandHelp(first+" "+args[1]) != "" {
		return first + " " + args[1]
	}
	return first
}

// WriteUsageError never includes an unrecognized token or user value.
func WriteUsageError(args []string, stderr io.Writer) int {
	path := deepestCommand(args)
	command := "w8ro"
	if path != "" {
		command += " " + path
	}
	return write(stderr, "w8ro: invalid_arguments\nRun '"+command+" --help' for usage.\n", 2)
}

const unknownCommandText = "w8ro: unknown_command\nRun 'w8ro help' for usage.\n"
const doctorOutputFailedText = "w8ro: doctor_output_failed\n"
const versionOutputFailedText = "w8ro: version_output_failed\n"

// HandleHelp resolves only exact help positions and group-only calls. It must
// run before any composer, including the state inspector used by doctor.
func HandleHelp(args []string, stdout, stderr io.Writer) (int, bool) {
	if len(args) == 0 {
		return write(stdout, CommandHelp(""), 0), true
	}
	if args[0] == "help" {
		target := args[1:]
		if len(target) == 0 {
			return write(stdout, CommandHelp(""), 0), true
		}
		if target[0] == "-h" || target[0] == "--help" {
			if len(target) == 1 {
				return write(stdout, CommandHelp("help"), 0), true
			}
			return WriteUsageError(args[:1], stderr), true
		}
		if CommandHelp(target[0]) == "" {
			return write(stderr, unknownCommandText, 2), true
		}
		path := deepestCommand(target)
		if len(target) == 1 || len(target) == 2 && strings.Contains(path, " ") {
			return write(stdout, CommandHelp(path), 0), true
		}
		return WriteUsageError(target, stderr), true
	}
	if args[0] == "-h" || args[0] == "--help" {
		if len(args) == 1 {
			return write(stdout, CommandHelp(""), 0), true
		}
		return WriteUsageError(nil, stderr), true
	}
	if args[0] == "--version" {
		return 0, false
	}
	path := deepestCommand(args)
	if path == "" {
		return 0, false
	}
	n := len(strings.Fields(path))
	if len(args) == n+1 && (args[n] == "-h" || args[n] == "--help") {
		return write(stdout, CommandHelp(path), 0), true
	}
	if commandGroup(path) && len(args) == 1 {
		return write(stdout, CommandHelp(path), 0), true
	}
	if len(args) == 2 && args[0] == "api-key" && args[1] == "help" {
		return write(stdout, CommandHelp("api-key"), 0), true
	}
	return 0, false
}

func Run(args []string, stdout, stderr io.Writer, inspector StateInspector, descriptors ...PlatformDescriptor) int {
	if stdout == nil || stderr == nil {
		return 1
	}
	if code, handled := HandleHelp(args, stdout, stderr); handled {
		return code
	}
	switch args[0] {
	case "doctor":
		if len(args) == 1 {
			return runDoctor(stdout, stderr, inspector, false)
		}
		if len(args) == 2 && args[1] == "--json" {
			return runDoctor(stdout, stderr, inspector, true)
		}
		return WriteUsageError(args, stderr)
	case "version", "--version":
		jsonOutput := false
		if args[0] == "version" {
			if len(args) == 2 && args[1] == "--json" {
				jsonOutput = true
			} else if len(args) != 1 {
				return WriteUsageError(args, stderr)
			}
		} else if len(args) != 1 {
			return WriteUsageError(args, stderr)
		}
		if jsonOutput {
			output, err := renderVersionJSON()
			if err != nil {
				return write(stderr, versionOutputFailedText, 1)
			}
			return write(stdout, string(output), 0)
		}
		return write(stdout, "w8ro "+version.Product()+"\nrevision "+version.Revision()+"\n", 0)
	default:
		if deepestCommand(args) != "" {
			return WriteUsageError(args, stderr)
		}
		return write(stderr, unknownCommandText, 2)
	}
}

// versionJSON is the exact machine-readable shape of w8ro version --json.
type versionJSON struct {
	SchemaVersion int    `json:"schema_version"`
	Version       string `json:"version"`
	Revision      string `json:"revision"`
}

func renderVersionJSON() ([]byte, error) {
	encoded, err := json.MarshalIndent(versionJSON{
		SchemaVersion: 1,
		Version:       version.Product(),
		Revision:      version.Revision(),
	}, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(encoded, '\n'), nil
}

func runDoctor(stdout, stderr io.Writer, inspector StateInspector, jsonOutput bool) int {
	doctor, err := NewDoctor(inspector)
	var report DoctorReport
	if err != nil {
		inspection, constructionErr := NewStateInspection([]StateReason{StateReasonIOUnavailable})
		if constructionErr == nil {
			report, constructionErr = newDoctorReport(inspection)
		}
		err = constructionErr
	} else {
		report, err = doctor.Report(context.Background())
	}
	if err != nil {
		return write(stderr, doctorOutputFailedText, 1)
	}

	var output []byte
	if jsonOutput {
		output, err = renderDoctorJSON(report)
	} else {
		output, err = renderDoctorHuman(report)
	}
	if err != nil {
		return write(stderr, doctorOutputFailedText, 1)
	}
	written, err := stdout.Write(output)
	if err != nil || written != len(output) {
		return 1
	}
	return report.ExitCode()
}

func write(writer io.Writer, text string, successCode int) int {
	if writer == nil {
		return 1
	}
	written, err := io.WriteString(writer, text)
	if err != nil || written != len(text) {
		return 1
	}
	return successCode
}
