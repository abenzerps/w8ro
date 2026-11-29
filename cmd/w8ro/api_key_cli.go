package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strconv"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
)

const (
	codeAPIKeyUnavailable              = "api_key_unavailable" //nolint:gosec // This constant is an allowlisted public error code, not a credential.
	codeGenericAPIKeysCapacityExceeded = "generic_api_keys_capacity_exceeded"
)

type apiKeyAction uint8

const (
	apiKeyActionCreate apiKeyAction = iota + 1
	apiKeyActionList
	apiKeyActionDelete
)

type apiKeyInvocation struct {
	action     apiKeyAction
	name       accounts.DisplayLabel
	showKey    bool
	keyID      app.GenericAPIKeyID
	jsonOutput bool
}

type apiKeyListJSON struct {
	SchemaVersion int                  `json:"schema_version"`
	Keys          []apiKeyListJSONFact `json:"keys"`
}

type apiKeyListJSONFact struct {
	KeyID     string `json:"key_id"`
	Name      string `json:"name"`
	CreatedAt string `json:"created_at"`
}

type apiKeyComposer interface {
	Compose(ctx context.Context) (*app.APIKeyManagement, func(), error)
}

type productionAPIKeyComposer struct{}

func (productionAPIKeyComposer) Compose(ctx context.Context) (*app.APIKeyManagement, func(), error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, nil, commandError(codeAPIKeyUnavailable)
	}
	registry := composeProviderRegistry()
	if registry == nil {
		return nil, nil, commandError(codeAPIKeyUnavailable)
	}
	repository, err := composeStateRepository(home, registry)
	if err != nil || repository == nil {
		return nil, nil, commandError(codeAPIKeyUnavailable)
	}
	management, err := app.NewAPIKeyManagement(repository, time.Now, nil)
	if err != nil || management == nil {
		return nil, nil, commandError(codeAPIKeyUnavailable)
	}
	return management, nil, nil
}

func outputIsTerminal(output io.Writer) bool {
	if output == nil {
		return false
	}
	file, ok := output.(*os.File)
	if !ok || file == nil {
		return false
	}
	return isTerminalFile(file)
}

func parseAPIKeyInvocation(
	args []string,
	stdout io.Writer,
	isTerminal func(io.Writer) bool,
) (apiKeyInvocation, error) {
	if len(args) == 0 {
		return apiKeyInvocation{}, commandError(codeInvalidArguments)
	}
	switch args[0] {
	case "create":
		var name accounts.DisplayLabel
		nameSeen := false
		showKey := false
		showKeySeen := false

		for i := 1; i < len(args); i++ {
			arg := args[i]
			switch arg {
			case "--name":
				if nameSeen {
					return apiKeyInvocation{}, commandError(codeInvalidArguments)
				}
				i++
				if i >= len(args) {
					return apiKeyInvocation{}, commandError(codeInvalidArguments)
				}
				parsedName, err := accounts.ParseDisplayLabel(args[i])
				if err != nil {
					return apiKeyInvocation{}, commandError(codeInvalidArguments)
				}
				if app.ValidateAPIKeyCreateName(parsedName) != nil {
					return apiKeyInvocation{}, commandError(codeInvalidArguments)
				}
				name = parsedName
				nameSeen = true
			case "--show-key":
				if showKeySeen {
					return apiKeyInvocation{}, commandError(codeInvalidArguments)
				}
				showKey = true
				showKeySeen = true
			default:
				return apiKeyInvocation{}, commandError(codeInvalidArguments)
			}
		}
		if !nameSeen {
			return apiKeyInvocation{}, commandError(codeInvalidArguments)
		}
		terminalCheck := isTerminal
		if terminalCheck == nil {
			terminalCheck = outputIsTerminal
		}
		if !showKey && !terminalCheck(stdout) {
			return apiKeyInvocation{}, commandError(codeInvalidArguments)
		}
		return apiKeyInvocation{
			action:  apiKeyActionCreate,
			name:    name,
			showKey: showKey,
		}, nil

	case "list":
		jsonOutput := false
		jsonSeen := false
		for i := 1; i < len(args); i++ {
			arg := args[i]
			switch arg {
			case "--json":
				if jsonSeen {
					return apiKeyInvocation{}, commandError(codeInvalidArguments)
				}
				jsonOutput = true
				jsonSeen = true
			default:
				return apiKeyInvocation{}, commandError(codeInvalidArguments)
			}
		}
		return apiKeyInvocation{
			action:     apiKeyActionList,
			jsonOutput: jsonOutput,
		}, nil

	case "delete":
		if len(args) != 2 {
			return apiKeyInvocation{}, commandError(codeInvalidArguments)
		}
		keyID, err := app.ParseGenericAPIKeyID(args[1])
		if err != nil {
			return apiKeyInvocation{}, commandError(codeInvalidArguments)
		}
		return apiKeyInvocation{
			action: apiKeyActionDelete,
			keyID:  keyID,
		}, nil

	default:
		return apiKeyInvocation{}, commandError(codeInvalidArguments)
	}
}

func runAPIKeyCommand(
	args []string,
	stdin io.Reader,
	stdout io.Writer,
	stderr io.Writer,
	composer apiKeyComposer,
) int {
	return runAPIKeyCommandWithTerminal(args, stdin, stdout, stderr, composer, outputIsTerminal)
}

func runAPIKeyCommandWithTerminal(
	args []string,
	stdin io.Reader,
	stdout io.Writer,
	stderr io.Writer,
	composer apiKeyComposer,
	isTerminal func(io.Writer) bool,
) int {
	if code, handled := commandHelp("api-key", args, stdout, stderr); handled {
		return code
	}

	if stdin == nil || stdout == nil || stderr == nil || composer == nil {
		writeAPIKeyStderr(stderr, "w8ro: "+codeAPIKeyUnavailable+"\n")
		return 1
	}

	invocation, err := parseAPIKeyInvocation(args, stdout, isTerminal)
	if err != nil {
		return writeCommandUsage(stderr, "api-key", args)
	}

	ctx := context.Background()
	management, cleanup, err := composer.Compose(ctx)
	if cleanup != nil {
		defer cleanup()
	}
	if err != nil || management == nil {
		writeAPIKeyStderr(stderr, "w8ro: "+normalizeAPIKeyError(err)+"\n")
		return 1
	}

	switch invocation.action {
	case apiKeyActionCreate:
		return executeCreate(ctx, management, invocation, stdout, stderr)
	case apiKeyActionList:
		return executeList(ctx, management, invocation, stdout, stderr)
	case apiKeyActionDelete:
		return executeDelete(ctx, management, invocation, stdout, stderr)
	default:
		return writeCommandUsage(stderr, "api-key", args)
	}
}

func executeCreate(
	ctx context.Context,
	management *app.APIKeyManagement,
	invocation apiKeyInvocation,
	stdout io.Writer,
	stderr io.Writer,
) int {
	result, err := management.Create(ctx, invocation.name)
	defer result.Dispose()

	if err != nil {
		var attemptErr *app.CreateAttemptError
		if errors.As(err, &attemptErr) && attemptErr.AttemptKeyID().String() != "" {
			writeAPIKeyStderr(stderr, "w8ro: api_key_create_failed: attempt_key_id="+attemptErr.AttemptKeyID().String()+"\n")
			return 1
		}
		safeCode := normalizeAPIKeyError(err)
		writeAPIKeyStderr(stderr, "w8ro: "+safeCode+"\n")
		return 1
	}

	keyIDStr := result.KeyID().String()
	delivered := false

	useErr := result.UseRawKey(func(rawKey []byte) error {
		prefix1 := []byte("key_id ")
		idBytes := []byte(keyIDStr)
		prefix2 := []byte("\napi_key ")
		newline := []byte("\n")

		totalLen := len(prefix1) + len(idBytes) + len(prefix2) + len(rawKey) + len(newline)
		outBuf := make([]byte, totalLen)
		defer clear(outBuf)

		n := copy(outBuf, prefix1)
		n += copy(outBuf[n:], idBytes)
		n += copy(outBuf[n:], prefix2)
		n += copy(outBuf[n:], rawKey)
		copy(outBuf[n:], newline)

		written, writeErr := stdout.Write(outBuf)
		if writeErr != nil || written != len(outBuf) {
			return errors.New("output_write_failed")
		}
		delivered = true
		return nil
	})

	if useErr != nil || !delivered {
		writeAPIKeyStderr(stderr, "w8ro: api_key_output_failed: attempt_key_id="+keyIDStr+"\n")
		return 1
	}
	return 0
}

func executeList(
	ctx context.Context,
	management *app.APIKeyManagement,
	invocation apiKeyInvocation,
	stdout io.Writer,
	stderr io.Writer,
) int {
	facts, err := management.List(ctx)
	if err != nil {
		writeAPIKeyStderr(stderr, "w8ro: "+normalizeAPIKeyError(err)+"\n")
		return 1
	}

	if invocation.jsonOutput {
		jsonFacts := make([]apiKeyListJSONFact, 0, len(facts))
		for _, f := range facts {
			jsonFacts = append(jsonFacts, apiKeyListJSONFact{
				KeyID:     f.KeyID.String(),
				Name:      f.Name.String(),
				CreatedAt: f.CreatedAt.String(),
			})
		}
		doc := apiKeyListJSON{
			SchemaVersion: 1,
			Keys:          jsonFacts,
		}
		data, marshalErr := json.MarshalIndent(doc, "", "  ")
		if marshalErr != nil {
			writeAPIKeyStderr(stderr, "w8ro: "+codeAPIKeyUnavailable+"\n")
			return 1
		}
		data = append(data, '\n')
		n, writeErr := stdout.Write(data)
		if writeErr != nil || n != len(data) {
			writeAPIKeyStderr(stderr, "w8ro: "+codeAPIKeyUnavailable+"\n")
			return 1
		}
		return 0
	}

	if len(facts) == 0 {
		out := []byte("api_keys_empty\n")
		n, writeErr := stdout.Write(out)
		if writeErr != nil || n != len(out) {
			writeAPIKeyStderr(stderr, "w8ro: "+codeAPIKeyUnavailable+"\n")
			return 1
		}
		return 0
	}

	for _, f := range facts {
		line := "api_key " + f.KeyID.String() + " name=" + strconv.Quote(f.Name.String()) + " created_at=" + f.CreatedAt.String() + "\n"
		lineBytes := []byte(line)
		n, writeErr := stdout.Write(lineBytes)
		if writeErr != nil || n != len(lineBytes) {
			writeAPIKeyStderr(stderr, "w8ro: "+codeAPIKeyUnavailable+"\n")
			return 1
		}
	}
	return 0
}

func executeDelete(
	ctx context.Context,
	management *app.APIKeyManagement,
	invocation apiKeyInvocation,
	stdout io.Writer,
	stderr io.Writer,
) int {
	_, err := management.Delete(ctx, invocation.keyID)
	if err != nil {
		writeAPIKeyStderr(stderr, "w8ro: "+normalizeAPIKeyError(err)+"\n")
		return 1
	}
	out := []byte("api_key_deleted " + invocation.keyID.String() + "\n")
	n, writeErr := stdout.Write(out)
	if writeErr != nil || n != len(out) {
		writeAPIKeyStderr(stderr, "w8ro: "+codeAPIKeyUnavailable+"\n")
		return 1
	}
	return 0
}

func normalizeAPIKeyError(err error) string {
	if err == nil {
		return codeAPIKeyUnavailable
	}
	if errors.Is(err, app.ErrKeyCapacityExceeded) {
		return codeGenericAPIKeysCapacityExceeded
	}
	return codeAPIKeyUnavailable
}

func writeAPIKeyStderr(stderr io.Writer, message string) {
	if stderr != nil {
		_, _ = io.WriteString(stderr, message)
	}
}
