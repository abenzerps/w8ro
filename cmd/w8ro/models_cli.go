package main

import (
	"context"
	"encoding/json"
	"io"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf16"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
)

const (
	codeModelListUnavailable          = "model_list_unavailable"
	codeModelRefreshUnavailable       = "model_refresh_unavailable"
	codeModelRefreshOutcomeUncertain  = "model_refresh_outcome_uncertain"
	modelsRefreshCommandTimeout       = 40 * time.Second
	modelsRefreshShutdownTimeout      = 6 * time.Second
	modelsRefreshSucceededOutput      = "models_refreshed\n"
	modelsRefreshPartialSuccessOutput = "models_refreshed_partial\n"
)

type modelsInvocation struct {
	refresh         bool
	jsonOutput      bool
	targetAccountID *accounts.AccountID
}

type modelsCommandService interface {
	Execute(context.Context) (app.ModelReadResult, error)
}

type modelsRefreshCommandService interface {
	Refresh(context.Context, *accounts.AccountID) error
	RefreshOutcome(context.Context, *accounts.AccountID) app.ModelRefreshResult
}

type modelsRefreshCleanup func(context.Context) error

type modelsComposer interface {
	Compose(context.Context) (modelsCommandService, error)
	ComposeRefresh(
		context.Context,
	) (modelsRefreshCommandService, modelsRefreshCleanup, error)
}

type modelsListJSON struct {
	SchemaVersion                 int                 `json:"schema_version"`
	Models                        []modelsListJSONRow `json:"models"`
	ModelCatalogRefreshRequired   bool                `json:"model_catalog_refresh_required,omitempty"`
	CatalogVariantsOmitted        uint64              `json:"catalog_variants_omitted,omitempty"`
	ModelCatalogIdentityConflicts uint64              `json:"model_catalog_identity_conflicts,omitempty"`
}

type modelsListJSONRow struct {
	ProviderID               string          `json:"provider_id"`
	HostModelID              string          `json:"host_model_id"`
	ProviderModelID          string          `json:"provider_model_id"`
	UpstreamExecutionModelID string          `json:"upstream_execution_model_id"`
	FamilyID                 string          `json:"family_id"`
	DisplayName              json.RawMessage `json:"display_name,omitempty"`
	Capabilities             []string        `json:"capabilities"`
	ContextTokenLimit        *uint64         `json:"context_token_limit,omitempty"`
	OutputTokenLimit         *uint64         `json:"output_token_limit,omitempty"`
	Freshness                string          `json:"freshness"`
}

func runModelsCommand(
	args []string,
	stdout io.Writer,
	stderr io.Writer,
	composer modelsComposer,
) int {
	if code, handled := commandHelp("models", args, stdout, stderr); handled {
		return code
	}

	invocation, ok := parseModelsInvocation(args)
	if !ok {
		return writeCommandUsage(stderr, "models", args)
	}
	if stdout == nil || stderr == nil || composer == nil {
		return 1
	}
	if invocation.refresh {
		return runModelsRefresh(
			stdout,
			stderr,
			composer,
			invocation.targetAccountID,
		)
	}
	ctx := context.Background()
	service, err := composer.Compose(ctx)
	if err != nil || service == nil {
		return writeModelsError(stderr, codeModelListUnavailable, 1)
	}
	result, err := service.Execute(ctx)
	if err != nil {
		return writeModelsError(stderr, codeModelListUnavailable, 1)
	}
	var output []byte
	if invocation.jsonOutput {
		output, err = renderModelsJSON(result)
	} else {
		output, err = renderModelsText(result)
	}
	if err != nil {
		return writeModelsError(stderr, codeModelListUnavailable, 1)
	}
	written, err := stdout.Write(output)
	if err != nil || written != len(output) {
		return 1
	}
	return 0
}

func runModelsRefresh(
	stdout io.Writer,
	stderr io.Writer,
	composer modelsComposer,
	targetAccountID *accounts.AccountID,
) int {
	ctx, cancel := context.WithTimeout(
		context.Background(),
		modelsRefreshCommandTimeout,
	)
	defer cancel()
	service, cleanup, err := composer.ComposeRefresh(ctx)
	if err != nil || service == nil {
		if service != nil && cleanup == nil {
			return writeModelsError(stderr, codeModelRefreshOutcomeUncertain, 1)
		}
		cleanupErr := error(nil)
		if cleanup != nil {
			cleanupErr = runModelsRefreshCleanup(ctx, cleanup)
		}
		if cleanupErr != nil {
			return writeModelsError(stderr, codeModelRefreshOutcomeUncertain, 1)
		}
		if isBuildProfilesUnbound(err) {
			return writeBuildProfilesUnboundError(stderr, codeModelRefreshUnavailable, 1)
		}
		return writeModelsError(stderr, codeModelRefreshUnavailable, 1)
	}
	result := service.RefreshOutcome(ctx, targetAccountID)
	cleanupErr := runModelsRefreshCleanup(ctx, cleanup)
	if cleanupErr != nil || result.Validate() != nil {
		return writeModelsError(stderr, codeModelRefreshOutcomeUncertain, 1)
	}

	var output string
	switch result.Outcome() {
	case app.ModelRefreshOutcomeCompatibilityUpdateRequired:
		return writeAccountError(stderr, codeCompatibilityUpdateRequired, 1)
	case app.ModelRefreshOutcomeRefreshed:
		output = modelsRefreshSucceededOutput
	case app.ModelRefreshOutcomePartial:
		if targetAccountID != nil {
			return writeModelsError(stderr, codeModelRefreshOutcomeUncertain, 1)
		}
		output = modelsRefreshPartialSuccessOutput
	case app.ModelRefreshOutcomeUnavailable:
		return writeModelsError(stderr, codeModelRefreshUnavailable, 1)
	case app.ModelRefreshOutcomeUncertain:
		return writeModelsError(stderr, codeModelRefreshOutcomeUncertain, 1)
	default:
		return writeModelsError(stderr, codeModelRefreshOutcomeUncertain, 1)
	}
	written, err := io.WriteString(stdout, output)
	if err != nil || written != len(output) {
		return 1
	}
	return 0
}

func runModelsRefreshCleanup(
	commandContext context.Context,
	cleanup modelsRefreshCleanup,
) error {
	if cleanup == nil {
		return errModelsComposition
	}
	deadline := time.Now().Add(modelsRefreshShutdownTimeout)
	if commandDeadline, present := commandContext.Deadline(); present &&
		commandDeadline.Before(deadline) {
		deadline = commandDeadline
	}
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()
	return cleanup(ctx)
}

func parseModelsInvocation(args []string) (modelsInvocation, bool) {
	if len(args) == 1 && args[0] == "list" {
		return modelsInvocation{}, true
	}
	if len(args) == 2 && args[0] == "list" && args[1] == "--json" {
		return modelsInvocation{jsonOutput: true}, true
	}
	if len(args) == 1 && args[0] == "refresh" {
		return modelsInvocation{refresh: true}, true
	}
	if len(args) == 3 && args[0] == "refresh" && args[1] == "--account" {
		accountID, err := accounts.ParseAccountID(args[2])
		if err != nil {
			return modelsInvocation{}, false
		}
		return modelsInvocation{
			refresh:         true,
			targetAccountID: &accountID,
		}, true
	}
	return modelsInvocation{}, false
}

func renderModelsText(result app.ModelReadResult) ([]byte, error) {
	if len(result.Rows) == 0 && result.OmittedVariants == 0 &&
		!result.ModelCatalogRefreshRequired &&
		result.ModelCatalogIdentityConflicts == 0 {
		return []byte("models_empty\n"), nil
	}
	var output strings.Builder
	for _, row := range result.Rows {
		if err := row.Validate(); err != nil {
			return nil, err
		}
		output.WriteString("model ")
		output.WriteString(row.ProviderID.String())
		output.WriteByte(' ')
		output.WriteString(row.HostModelID.String())
		output.WriteByte(' ')
		output.WriteString(row.ProviderModelID.String())
		output.WriteByte(' ')
		output.WriteString(row.UpstreamExecutionModelID.String())
		output.WriteByte(' ')
		output.WriteString(row.FamilyID.String())
		if row.DisplayName != nil {
			output.WriteString(" display_name=")
			output.Write(quoteModelDisplayName(*row.DisplayName))
		}
		output.WriteString(" capabilities=")
		for index, capability := range row.Capabilities {
			if index > 0 {
				output.WriteByte(',')
			}
			output.WriteString(string(capability))
		}
		if row.ContextTokenLimit != nil {
			output.WriteString(" context_token_limit=")
			output.WriteString(strconv.FormatUint(*row.ContextTokenLimit, 10))
		}
		if row.OutputTokenLimit != nil {
			output.WriteString(" output_token_limit=")
			output.WriteString(strconv.FormatUint(*row.OutputTokenLimit, 10))
		}
		output.WriteString(" freshness=")
		output.WriteString(string(row.Freshness))
		output.WriteByte('\n')
	}
	if result.ModelCatalogRefreshRequired {
		output.WriteString("model_catalog_refresh_required retry=\"w8ro models refresh\"\n")
	}
	if result.OmittedVariants > 0 {
		output.WriteString("catalog_variants_omitted ")
		output.WriteString(strconv.FormatUint(result.OmittedVariants, 10))
		output.WriteString(" retry=\"w8ro models refresh\"\n")
	}
	if result.ModelCatalogIdentityConflicts > 0 {
		output.WriteString("model_catalog_identity_conflicts ")
		output.WriteString(strconv.FormatUint(
			result.ModelCatalogIdentityConflicts,
			10,
		))
		output.WriteByte('\n')
	}
	return []byte(output.String()), nil
}

func renderModelsJSON(result app.ModelReadResult) ([]byte, error) {
	output := modelsListJSON{
		SchemaVersion:                 1,
		Models:                        make([]modelsListJSONRow, 0, len(result.Rows)),
		ModelCatalogRefreshRequired:   result.ModelCatalogRefreshRequired,
		CatalogVariantsOmitted:        result.OmittedVariants,
		ModelCatalogIdentityConflicts: result.ModelCatalogIdentityConflicts,
	}
	for _, row := range result.Rows {
		if err := row.Validate(); err != nil {
			return nil, err
		}
		encoded := modelsListJSONRow{
			ProviderID:               row.ProviderID.String(),
			HostModelID:              row.HostModelID.String(),
			ProviderModelID:          row.ProviderModelID.String(),
			UpstreamExecutionModelID: row.UpstreamExecutionModelID.String(),
			FamilyID:                 row.FamilyID.String(),
			Capabilities:             make([]string, len(row.Capabilities)),
			Freshness:                string(row.Freshness),
		}
		for index, capability := range row.Capabilities {
			encoded.Capabilities[index] = string(capability)
		}
		if row.DisplayName != nil {
			encoded.DisplayName = quoteModelDisplayName(*row.DisplayName)
		}
		if row.ContextTokenLimit != nil {
			value := *row.ContextTokenLimit
			encoded.ContextTokenLimit = &value
		}
		if row.OutputTokenLimit != nil {
			value := *row.OutputTokenLimit
			encoded.OutputTokenLimit = &value
		}
		output.Models = append(output.Models, encoded)
	}
	encoded, err := json.MarshalIndent(output, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(encoded, '\n'), nil
}

func writeModelsError(writer io.Writer, code string, exitCode int) int {
	if writer == nil {
		return 1
	}
	value := "w8ro: " + code + "\n"
	written, err := io.WriteString(writer, value)
	if err != nil || written != len(value) {
		return 1
	}
	return exitCode
}

func quoteModelDisplayName(value string) []byte {
	var output strings.Builder
	output.WriteByte('"')
	for _, character := range value {
		switch {
		case !unicode.IsPrint(character) || character == '<' || character == '>' || character == '&':
			if character > 0xffff {
				high, low := utf16.EncodeRune(character)
				writeModelUnicodeEscape(&output, high)
				writeModelUnicodeEscape(&output, low)
			} else {
				writeModelUnicodeEscape(&output, character)
			}
		case character == '"' || character == '\\':
			output.WriteByte('\\')
			output.WriteRune(character)
		default:
			output.WriteRune(character)
		}
	}
	output.WriteByte('"')
	return []byte(output.String())
}

func writeModelUnicodeEscape(output *strings.Builder, character rune) {
	const digits = "0123456789abcdef"
	output.WriteString(`\u`)
	for shift := 12; shift >= 0; shift -= 4 {
		output.WriteByte(digits[(character>>shift)&0xf])
	}
}
