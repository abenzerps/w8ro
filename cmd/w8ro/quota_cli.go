package main

import (
	"context"
	"encoding/json"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/models"
)

const (
	codeQuotaUnavailable        = "quota_unavailable"
	quotaRefreshCommandTimeout  = 40 * time.Second
	quotaRefreshShutdownTimeout = 6 * time.Second
)

type quotaInvocation struct {
	refresh    bool
	jsonOutput bool
}

type quotaCommandService interface {
	Execute(context.Context) ([]app.QuotaPresentationRow, error)
}

type quotaRefreshCommandService interface {
	Refresh(context.Context) (quotaRefreshResult, error)
}

type quotaRefreshResult struct {
	succeeded int
	failed    int
}

func (result quotaRefreshResult) valid() bool {
	return result.succeeded >= 0 && result.failed >= 0
}

type quotaRefreshCleanup func(context.Context) error

type quotaComposer interface {
	Compose(context.Context) (quotaCommandService, error)
	ComposeRefresh(
		context.Context,
	) (quotaRefreshCommandService, quotaRefreshCleanup, error)
}

type quotaListJSON struct {
	SchemaVersion int                `json:"schema_version"`
	Quotas        []quotaListJSONRow `json:"quotas"`
}

type quotaListJSONRow struct {
	ProviderID      string  `json:"provider_id"`
	AccountID       string  `json:"account_id"`
	AccountLabel    string  `json:"account_label"`
	BucketID        string  `json:"bucket_id"`
	Window          *string `json:"window,omitempty"`
	GroupLabel      *string `json:"group_label,omitempty"`
	GroupOrdinal    *uint16 `json:"group_ordinal,omitempty"`
	RemainingMicros *int64  `json:"remaining_micros,omitempty"`
	ResetAt         *string `json:"reset_at,omitempty"`
	Freshness       string  `json:"freshness"`
	CapturedAt      string  `json:"captured_at"`
}

func runQuotaCommand(
	args []string,
	stdout io.Writer,
	stderr io.Writer,
	composer quotaComposer,
) int {
	if code, handled := commandHelp("quota", args, stdout, stderr); handled {
		return code
	}

	invocation, ok := parseQuotaInvocation(args)
	if !ok {
		return writeCommandUsage(stderr, "quota", args)
	}
	if stdout == nil || stderr == nil || composer == nil {
		return 1
	}
	if invocation.refresh {
		return runQuotaRefresh(stdout, stderr, composer)
	}
	ctx := context.Background()
	service, err := composer.Compose(ctx)
	if err != nil || service == nil {
		return writeQuotaError(stderr, codeQuotaUnavailable, 1)
	}
	rows, err := service.Execute(ctx)
	if err != nil {
		return writeQuotaError(stderr, codeQuotaUnavailable, 1)
	}
	var output []byte
	if invocation.jsonOutput {
		output, err = renderQuotaJSON(rows)
	} else {
		output, err = renderQuotaText(rows)
	}
	if err != nil {
		return writeQuotaError(stderr, codeQuotaUnavailable, 1)
	}
	written, err := stdout.Write(output)
	if err != nil || written != len(output) {
		return 1
	}
	return 0
}

func runQuotaRefresh(
	stdout io.Writer,
	stderr io.Writer,
	composer quotaComposer,
) int {
	ctx, cancel := context.WithTimeout(context.Background(), quotaRefreshCommandTimeout)
	defer cancel()
	service, cleanup, err := composer.ComposeRefresh(ctx)
	if err != nil || service == nil {
		cleanupErr := error(nil)
		if cleanup != nil {
			cleanupErr = runQuotaRefreshCleanup(ctx, cleanup)
		}
		if cleanupErr == nil && service == nil && isBuildProfilesUnbound(err) {
			return writeBuildProfilesUnboundError(stderr, codeQuotaUnavailable, 1)
		}
		return writeQuotaError(stderr, codeQuotaUnavailable, 1)
	}
	result, refreshErr := service.Refresh(ctx)
	cleanupErr := runQuotaRefreshCleanup(ctx, cleanup)
	if cleanupErr == nil && isCompatibilityUpdateRequired(refreshErr) {
		return writeAccountError(stderr, codeCompatibilityUpdateRequired, 1)
	}
	if refreshErr != nil || cleanupErr != nil || !result.valid() ||
		(result.succeeded == 0 && result.failed > 0) {
		return writeQuotaError(stderr, codeQuotaUnavailable, 1)
	}
	output := "quota_refreshed\n"
	if result.succeeded > 0 && result.failed > 0 {
		output = "quota_refreshed_partial\n"
	}
	written, err := io.WriteString(stdout, output)
	if err != nil || written != len(output) {
		return 1
	}
	return 0
}

func runQuotaRefreshCleanup(
	commandContext context.Context,
	cleanup quotaRefreshCleanup,
) error {
	if cleanup == nil {
		return errQuotaComposition
	}
	deadline := time.Now().Add(quotaRefreshShutdownTimeout)
	if commandDeadline, present := commandContext.Deadline(); present &&
		commandDeadline.Before(deadline) {
		deadline = commandDeadline
	}
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()
	return cleanup(ctx)
}

func parseQuotaInvocation(args []string) (quotaInvocation, bool) {
	if len(args) == 1 && args[0] == "show" {
		return quotaInvocation{}, true
	}
	if len(args) == 1 && args[0] == "refresh" {
		return quotaInvocation{refresh: true}, true
	}
	if len(args) == 2 && args[0] == "show" && args[1] == "--json" {
		return quotaInvocation{jsonOutput: true}, true
	}
	return quotaInvocation{}, false
}

func renderQuotaText(rows []app.QuotaPresentationRow) ([]byte, error) {
	if len(rows) == 0 {
		return []byte("quota_empty\n"), nil
	}
	var output strings.Builder
	for _, row := range rows {
		if err := row.Validate(); err != nil {
			return nil, err
		}
		output.WriteString("quota ")
		output.WriteString(row.ProviderID.String())
		output.WriteByte(' ')
		output.WriteString(row.AccountID.String())
		output.WriteByte(' ')
		output.WriteString(row.BucketID.String())
		output.WriteString(" account_label=")
		output.WriteString(strconv.Quote(row.AccountLabel.String()))
		if row.Window != nil {
			output.WriteString(" window=")
			output.WriteString(strconv.Quote(row.Window.String()))
		}
		if row.GroupLabel != nil {
			output.WriteString(" group_label=")
			output.WriteString(strconv.Quote(row.GroupLabel.String()))
		}
		if row.GroupOrdinal != nil {
			output.WriteString(" group_ordinal=")
			output.WriteString(strconv.FormatUint(uint64(*row.GroupOrdinal), 10))
		}
		if row.RemainingMicros != nil {
			output.WriteString(" remaining_micros=")
			output.WriteString(strconv.FormatInt(*row.RemainingMicros, 10))
		}
		if row.ResetAt != nil {
			output.WriteString(" reset_at=")
			output.WriteString(row.ResetAt.String())
		}
		if row.Freshness == models.FreshnessStale {
			output.WriteString(" freshness=stale captured_at=")
			output.WriteString(row.CapturedAt.String())
		}
		output.WriteByte('\n')
	}
	return []byte(output.String()), nil
}

func renderQuotaJSON(rows []app.QuotaPresentationRow) ([]byte, error) {
	output := quotaListJSON{
		SchemaVersion: 3,
		Quotas:        make([]quotaListJSONRow, 0, len(rows)),
	}
	for _, row := range rows {
		if err := row.Validate(); err != nil {
			return nil, err
		}
		encoded := quotaListJSONRow{
			ProviderID:   row.ProviderID.String(),
			AccountID:    row.AccountID.String(),
			AccountLabel: row.AccountLabel.String(),
			BucketID:     row.BucketID.String(),
			Freshness:    string(row.Freshness),
			CapturedAt:   row.CapturedAt.String(),
		}
		if row.Window != nil {
			value := row.Window.String()
			encoded.Window = &value
		}
		if row.GroupLabel != nil {
			value := row.GroupLabel.String()
			encoded.GroupLabel = &value
		}
		if row.GroupOrdinal != nil {
			value := *row.GroupOrdinal
			encoded.GroupOrdinal = &value
		}
		if row.RemainingMicros != nil {
			value := *row.RemainingMicros
			encoded.RemainingMicros = &value
		}
		if row.ResetAt != nil {
			value := row.ResetAt.String()
			encoded.ResetAt = &value
		}
		output.Quotas = append(output.Quotas, encoded)
	}
	encoded, err := json.MarshalIndent(output, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(encoded, '\n'), nil
}

func writeQuotaError(writer io.Writer, code string, exitCode int) int {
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
