package main

import (
	"context"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/tui"
)

type tuiQuotaSource interface {
	Execute(context.Context) ([]app.QuotaPresentationRow, error)
}

type tuiQuotaAdapter struct {
	source        tuiQuotaSource
	providerNames map[string]string
}

func (adapter tuiQuotaAdapter) ReadQuotaStatus(
	ctx context.Context,
) ([]tui.QuotaRow, error) {
	if adapter.source == nil || ctx == nil || ctx.Err() != nil {
		return nil, errTUIFactUnavailable
	}
	rows, err := adapter.source.Execute(ctx)
	if err != nil {
		return nil, errTUIFactUnavailable
	}
	presented := make([]tui.QuotaRow, 0, len(rows))
	for _, row := range rows {
		if err := row.Validate(); err != nil {
			return nil, errTUIFactUnavailable
		}
		resetAt := ""
		if row.ResetAt != nil {
			resetAt = row.ResetAt.String()
		}
		var remainingMicros *int64
		if row.RemainingMicros != nil {
			remaining := *row.RemainingMicros
			remainingMicros = &remaining
		}
		var groupOrdinal *uint16
		if row.GroupOrdinal != nil {
			ordinal := *row.GroupOrdinal
			groupOrdinal = &ordinal
		}
		window := ""
		if row.Window != nil {
			window = row.Window.String()
		}
		groupLabel := ""
		if row.GroupLabel != nil {
			groupLabel = row.GroupLabel.String()
		}
		bucketLabel := ""
		if row.BucketLabel != nil {
			bucketLabel = row.BucketLabel.String()
		}
		presented = append(presented, tui.QuotaRow{
			ProviderID:          row.ProviderID.String(),
			ProviderDisplayName: tuiProviderName(adapter.providerNames, row.ProviderID.String()),
			AccountID:           row.AccountID.String(),
			AccountLabel:        row.AccountLabel.String(),
			BucketID:            row.BucketID.String(),
			Window:              window,
			GroupLabel:          groupLabel,
			GroupOrdinal:        groupOrdinal,
			BucketLabel:         bucketLabel,
			RemainingMicros:     remainingMicros,
			ResetAt:             resetAt,
			Freshness:           string(row.Freshness),
			CapturedAt:          row.CapturedAt.String(),
		})
	}
	return presented, nil
}

type unavailableTUIQuota struct{}

func (unavailableTUIQuota) ReadQuotaStatus(
	context.Context,
) ([]tui.QuotaRow, error) {
	return nil, errTUIFactUnavailable
}

type tuiModelsSource interface {
	Execute(context.Context) (app.ModelReadResult, error)
}

type tuiModelsAdapter struct {
	source        tuiModelsSource
	providerNames map[string]string
}

func (adapter tuiModelsAdapter) ReadModels(
	ctx context.Context,
) (tui.ModelsReadResult, error) {
	if adapter.source == nil || ctx == nil || ctx.Err() != nil {
		return tui.ModelsReadResult{}, errTUIFactUnavailable
	}
	result, err := adapter.source.Execute(ctx)
	if err != nil {
		return tui.ModelsReadResult{}, errTUIFactUnavailable
	}
	presented := make([]tui.ModelRow, 0, len(result.Rows))
	skippedRows := 0
	for _, row := range result.Rows {
		if err := row.Validate(); err != nil {
			skippedRows++
			continue
		}
		displayName := ""
		if row.DisplayName != nil {
			displayName = *row.DisplayName
		}
		capabilities := make([]string, len(row.Capabilities))
		for index, capability := range row.Capabilities {
			capabilities[index] = string(capability)
		}
		presented = append(presented, tui.ModelRow{
			ProviderID:               row.ProviderID.String(),
			ProviderDisplayName:      tuiProviderName(adapter.providerNames, row.ProviderID.String()),
			HostModelID:              row.HostModelID.String(),
			ProviderModelID:          row.ProviderModelID.String(),
			UpstreamExecutionModelID: row.UpstreamExecutionModelID.String(),
			FamilyID:                 row.FamilyID.String(),
			DisplayName:              displayName,
			Capabilities:             capabilities,
			ContextTokenLimit:        copyUint64(row.ContextTokenLimit),
			OutputTokenLimit:         copyUint64(row.OutputTokenLimit),
			Freshness:                string(row.Freshness),
		})
	}
	return tui.ModelsReadResult{
		Rows:                          presented,
		SkippedRows:                   skippedRows,
		CatalogVariantsOmitted:        result.OmittedVariants,
		ModelCatalogIdentityConflicts: result.ModelCatalogIdentityConflicts,
		ModelCatalogRefreshRequired:   result.ModelCatalogRefreshRequired,
	}, nil
}

func copyUint64(value *uint64) *uint64 {
	if value == nil {
		return nil
	}
	copied := *value
	return &copied
}

type unavailableTUIModels struct{}

func (unavailableTUIModels) ReadModels(
	context.Context,
) (tui.ModelsReadResult, error) {
	return tui.ModelsReadResult{}, errTUIFactUnavailable
}

type tuiBulkActionsAdapter struct {
	models           modelsComposer
	quota            quotaComposer
	refreshAvailable bool
	buildUnavailable bool
}

func (adapter tuiBulkActionsAdapter) BulkActionsBuildUnavailable() bool {
	return !adapter.refreshAvailable && adapter.buildUnavailable
}

func (adapter tuiBulkActionsAdapter) ExecuteBulkAction(
	ctx context.Context,
	kind tui.BulkActionKind,
) tui.BulkActionResult {
	unavailable := tui.BulkActionResult{
		Outcome:         tui.BulkActionUnavailable,
		CleanupVerified: true,
	}
	if ctx == nil || ctx.Err() != nil {
		return unavailable
	}
	if !adapter.refreshAvailable {
		if adapter.buildUnavailable {
			return tui.BulkActionResult{
				Outcome:         tui.BulkActionBuildUnavailable,
				CleanupVerified: true,
			}
		}
		return unavailable
	}
	switch kind {
	case tui.BulkActionRefreshModels:
		return adapter.executeModelsRefresh(ctx, unavailable)
	case tui.BulkActionRefreshQuota:
		return adapter.executeQuotaRefresh(ctx, unavailable)
	default:
		return unavailable
	}
}

func (adapter tuiBulkActionsAdapter) executeModelsRefresh(
	ctx context.Context,
	unavailable tui.BulkActionResult,
) tui.BulkActionResult {
	if adapter.models == nil {
		return unavailable
	}
	service, cleanup, err := adapter.models.ComposeRefresh(ctx)
	if err != nil || service == nil || cleanup == nil {
		if service == nil && cleanup == nil && isBuildProfilesUnbound(err) {
			return tui.BulkActionResult{
				Outcome:         tui.BulkActionBuildUnavailable,
				CleanupVerified: true,
			}
		}
		cleanupVerified := false
		if cleanup != nil {
			cleanupVerified = runModelsRefreshCleanup(ctx, cleanup) == nil
		}
		if !cleanupVerified {
			return tui.BulkActionResult{
				Outcome:         tui.BulkActionUncertain,
				CleanupVerified: false,
			}
		}
		if isBuildProfilesUnbound(err) {
			return tui.BulkActionResult{
				Outcome:         tui.BulkActionBuildUnavailable,
				CleanupVerified: true,
			}
		}
		return unavailable
	}
	result := service.RefreshOutcome(ctx, nil)
	cleanupVerified := runModelsRefreshCleanup(ctx, cleanup) == nil
	if result.Validate() != nil {
		return tui.BulkActionResult{
			Outcome:         tui.BulkActionUncertain,
			CleanupVerified: cleanupVerified,
		}
	}
	if !cleanupVerified {
		return tui.BulkActionResult{
			Outcome:         tui.BulkActionUncertain,
			CleanupVerified: false,
		}
	}
	outcome := tui.BulkActionUncertain
	switch result.Outcome() {
	case app.ModelRefreshOutcomeCompatibilityUpdateRequired:
		outcome = tui.BulkActionCompatibilityUpdateRequired
	case app.ModelRefreshOutcomeRefreshed:
		outcome = tui.BulkActionRefreshed
	case app.ModelRefreshOutcomePartial:
		outcome = tui.BulkActionPartial
	case app.ModelRefreshOutcomeUnavailable:
		outcome = tui.BulkActionUnavailable
	case app.ModelRefreshOutcomeUncertain:
		outcome = tui.BulkActionUncertain
	}
	return tui.BulkActionResult{
		Outcome:         outcome,
		CleanupVerified: true,
	}
}

func (adapter tuiBulkActionsAdapter) executeQuotaRefresh(
	ctx context.Context,
	unavailable tui.BulkActionResult,
) tui.BulkActionResult {
	if adapter.quota == nil {
		return unavailable
	}
	service, cleanup, err := adapter.quota.ComposeRefresh(ctx)
	if err != nil || service == nil || cleanup == nil {
		if service == nil && cleanup == nil && isBuildProfilesUnbound(err) {
			return tui.BulkActionResult{
				Outcome:         tui.BulkActionBuildUnavailable,
				CleanupVerified: true,
			}
		}
		cleanupVerified := false
		if cleanup != nil {
			cleanupVerified = runQuotaRefreshCleanup(ctx, cleanup) == nil
		}
		if !cleanupVerified {
			return tui.BulkActionResult{
				Outcome:         tui.BulkActionUncertain,
				CleanupVerified: false,
			}
		}
		if isBuildProfilesUnbound(err) {
			return tui.BulkActionResult{
				Outcome:         tui.BulkActionBuildUnavailable,
				CleanupVerified: true,
			}
		}
		return unavailable
	}
	result, refreshErr := service.Refresh(ctx)
	cleanupVerified := runQuotaRefreshCleanup(ctx, cleanup) == nil
	if !cleanupVerified {
		return tui.BulkActionResult{
			Outcome:         tui.BulkActionUncertain,
			CleanupVerified: false,
		}
	}
	if refreshErr != nil {
		if isCompatibilityUpdateRequired(refreshErr) {
			return tui.BulkActionResult{Outcome: tui.BulkActionCompatibilityUpdateRequired, CleanupVerified: true}
		}
		return unavailable
	}
	if !result.valid() {
		return tui.BulkActionResult{
			Outcome:         tui.BulkActionUncertain,
			CleanupVerified: true,
		}
	}
	outcome := tui.BulkActionRefreshed
	switch {
	case result.succeeded > 0 && result.failed > 0:
		outcome = tui.BulkActionPartial
	case result.succeeded == 0 && result.failed > 0:
		outcome = tui.BulkActionUnavailable
	}
	return tui.BulkActionResult{
		Outcome:         outcome,
		CleanupVerified: true,
	}
}

type unavailableTUIBulkActions struct {
	buildUnavailable bool
}

func (adapter unavailableTUIBulkActions) BulkActionsBuildUnavailable() bool {
	return adapter.buildUnavailable
}

func (adapter unavailableTUIBulkActions) ExecuteBulkAction(
	context.Context,
	tui.BulkActionKind,
) tui.BulkActionResult {
	if adapter.buildUnavailable {
		return tui.BulkActionResult{
			Outcome:         tui.BulkActionBuildUnavailable,
			CleanupVerified: true,
		}
	}
	return tui.BulkActionResult{
		Outcome:         tui.BulkActionUnavailable,
		CleanupVerified: true,
	}
}

var _ tui.BulkActionAvailability = tuiBulkActionsAdapter{}
var _ tui.BulkActionAvailability = unavailableTUIBulkActions{}
