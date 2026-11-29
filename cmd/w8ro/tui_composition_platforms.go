package main

import (
	"context"
	"strings"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/tui"
)

type tuiPlatformEntry interface {
	PlatformID() string
	DisplayName() string
	ReadPlatformStatus(context.Context) (tui.PlatformRow, error)
}

type tuiPlatformActionEntry interface {
	tuiPlatformEntry
	PlatformID() string
	InspectPlatformAction(
		context.Context,
	) (tui.PlatformActionInspection, tui.PlatformActionOutcome)
	PlanPlatformAction(
		context.Context,
		tui.PlatformActionInspection,
		tui.PlatformAction,
	) (tui.PlatformActionPlan, tui.PlatformActionOutcome)
	ApplyPlatformAction(
		context.Context,
		tui.PlatformActionPlan,
	) tui.PlatformActionOutcome
}

type tuiPlatformsAdapter struct {
	entries []tuiPlatformEntry
}

func (adapter tuiPlatformsAdapter) ReadPlatforms(
	ctx context.Context,
) ([]tui.PlatformRow, error) {
	if ctx == nil || ctx.Err() != nil || len(adapter.entries) == 0 {
		return nil, errTUIFactUnavailable
	}
	rows := make([]tui.PlatformRow, 0, len(adapter.entries))
	for _, entry := range adapter.entries {
		if entry == nil {
			continue
		}
		row, err := entry.ReadPlatformStatus(ctx)
		if err != nil {
			row = tui.PlatformRow{
				PlatformID:  entry.PlatformID(),
				DisplayName: entry.DisplayName(),
				Inspection:  tui.PlatformInspectionUnavailable,
			}
		}
		rows = append(rows, row)
	}
	return rows, nil
}

func (adapter tuiPlatformsAdapter) InspectPlatformAction(
	ctx context.Context,
	platformID string,
) (tui.PlatformActionInspection, tui.PlatformActionOutcome) {
	entry := adapter.platformActionEntry(platformID)
	if entry == nil {
		return nil, tui.PlatformActionUnavailable
	}
	return entry.InspectPlatformAction(ctx)
}

func (adapter tuiPlatformsAdapter) PlanPlatformAction(
	ctx context.Context,
	inspection tui.PlatformActionInspection,
	action tui.PlatformAction,
) (tui.PlatformActionPlan, tui.PlatformActionOutcome) {
	owned, ok := inspection.(*tuiRegisteredPlatformInspection)
	if !ok || owned == nil || owned.entry == nil {
		return nil, tui.PlatformActionUnavailable
	}
	entry := adapter.platformActionEntry(owned.entry.PlatformID())
	if entry == nil || entry != owned.entry {
		return nil, tui.PlatformActionUnavailable
	}
	return entry.PlanPlatformAction(ctx, inspection, action)
}

func (adapter tuiPlatformsAdapter) ApplyPlatformAction(
	ctx context.Context,
	plan tui.PlatformActionPlan,
) tui.PlatformActionOutcome {
	owned, ok := plan.(*tuiRegisteredPlatformPlan)
	if !ok || owned == nil || owned.entry == nil {
		return tui.PlatformActionUnavailable
	}
	entry := adapter.platformActionEntry(owned.entry.PlatformID())
	if entry == nil || entry != owned.entry {
		return tui.PlatformActionUnavailable
	}
	return entry.ApplyPlatformAction(ctx, plan)
}

func (adapter tuiPlatformsAdapter) platformActionEntry(
	platformID string,
) tuiPlatformActionEntry {
	if !validTUIPlatformID(platformID) {
		return nil
	}
	for _, candidate := range adapter.entries {
		entry, ok := candidate.(tuiPlatformActionEntry)
		if ok && entry != nil && entry.PlatformID() == platformID {
			return entry
		}
	}
	return nil
}

func validTUIPlatformID(platformID string) bool {
	return strings.TrimSpace(platformID) == platformID && platformID != ""
}

type tuiRegisteredPlatformSource interface {
	Descriptor() app.PlatformDescriptor
	Inspect(context.Context) (app.PlatformInspection, error)
	Plan(app.PlatformInspection, app.PlatformDesiredState) (app.PlatformPlan, error)
	Apply(context.Context, app.PlatformPlan) (app.PlatformApplyResult, error)
}

type tuiRegisteredPlatformEntry struct {
	source tuiRegisteredPlatformSource
}

type tuiUnavailableRegisteredPlatformEntry struct {
	descriptor app.PlatformDescriptor
}

func (entry *tuiUnavailableRegisteredPlatformEntry) PlatformID() string {
	if entry == nil || !validTUIPlatformDescriptor(entry.descriptor) {
		return ""
	}
	return entry.descriptor.ID
}

func (entry *tuiUnavailableRegisteredPlatformEntry) DisplayName() string {
	if entry == nil || !validTUIPlatformDescriptor(entry.descriptor) {
		return ""
	}
	return entry.descriptor.DisplayName
}

func (entry *tuiUnavailableRegisteredPlatformEntry) ReadPlatformStatus(
	ctx context.Context,
) (tui.PlatformRow, error) {
	if entry == nil || !validTUIPlatformDescriptor(entry.descriptor) ||
		ctx == nil || ctx.Err() != nil {
		return tui.PlatformRow{}, errTUIFactUnavailable
	}
	return tui.PlatformRow{
		PlatformID:  entry.descriptor.ID,
		DisplayName: entry.descriptor.DisplayName,
		Inspection:  tui.PlatformInspectionUnavailable,
	}, nil
}

type tuiRegisteredPlatformInspection struct {
	entry     *tuiRegisteredPlatformEntry
	inspected app.PlatformInspection
	row       tui.PlatformRow
}

func (inspection *tuiRegisteredPlatformInspection) PlatformInspectionRow() tui.PlatformRow {
	if inspection == nil {
		return tui.PlatformRow{}
	}
	return inspection.row
}

type tuiRegisteredPlatformPlan struct {
	entry   *tuiRegisteredPlatformEntry
	plan    app.PlatformPlan
	summary tui.PlatformPlanSummary
}

func (plan *tuiRegisteredPlatformPlan) PlatformPlanSummary() tui.PlatformPlanSummary {
	if plan == nil {
		return tui.PlatformPlanSummary{}
	}
	return plan.summary
}

func (entry *tuiRegisteredPlatformEntry) PlatformID() string {
	if entry == nil || entry.source == nil {
		return ""
	}
	descriptor := entry.source.Descriptor()
	if !validTUIPlatformDescriptor(descriptor) {
		return ""
	}
	return descriptor.ID
}

func (entry *tuiRegisteredPlatformEntry) DisplayName() string {
	if entry == nil || entry.source == nil {
		return ""
	}
	descriptor := entry.source.Descriptor()
	if !validTUIPlatformDescriptor(descriptor) {
		return ""
	}
	return descriptor.DisplayName
}

func (entry *tuiRegisteredPlatformEntry) ReadPlatformStatus(
	ctx context.Context,
) (tui.PlatformRow, error) {
	if entry == nil || entry.source == nil || ctx == nil || ctx.Err() != nil {
		return tui.PlatformRow{}, errTUIFactUnavailable
	}
	descriptor := entry.source.Descriptor()
	if !validTUIPlatformDescriptor(descriptor) {
		return tui.PlatformRow{}, errTUIFactUnavailable
	}
	row := tui.PlatformRow{PlatformID: descriptor.ID, DisplayName: descriptor.DisplayName}
	inspected, err := entry.source.Inspect(ctx)
	if err != nil {
		row.Inspection = tui.PlatformInspectionUnavailable
		return row, nil //nolint:nilerr // Inspection failure is represented by the unavailable row for the TUI.
	}
	return tuiRegisteredPlatformRow(descriptor, inspected)
}

func (entry *tuiRegisteredPlatformEntry) InspectPlatformAction(
	ctx context.Context,
) (tui.PlatformActionInspection, tui.PlatformActionOutcome) {
	if entry == nil || entry.source == nil || ctx == nil || ctx.Err() != nil {
		return nil, tui.PlatformActionUnavailable
	}
	descriptor := entry.source.Descriptor()
	if !validTUIPlatformDescriptor(descriptor) {
		return nil, tui.PlatformActionUnavailable
	}
	inspected, err := entry.source.Inspect(ctx)
	if err != nil {
		return nil, tuiRegisteredPlatformErrorOutcome(err)
	}
	row, err := tuiRegisteredPlatformRow(descriptor, inspected)
	if err != nil {
		return nil, tui.PlatformActionUnavailable
	}
	return &tuiRegisteredPlatformInspection{entry: entry, inspected: inspected, row: row},
		tui.PlatformActionReady
}

func (entry *tuiRegisteredPlatformEntry) PlanPlatformAction(
	ctx context.Context,
	inspection tui.PlatformActionInspection,
	action tui.PlatformAction,
) (tui.PlatformActionPlan, tui.PlatformActionOutcome) {
	owned, ok := inspection.(*tuiRegisteredPlatformInspection)
	if entry == nil || entry.source == nil || ctx == nil ||
		ctx.Err() != nil || !ok || owned == nil || owned.entry != entry {
		return nil, tui.PlatformActionUnavailable
	}
	var desired app.PlatformDesiredState
	switch action {
	case tui.PlatformActionSetup, tui.PlatformActionRepair:
		desired = app.PlatformDesiredConnected
	case tui.PlatformActionRemove:
		desired = app.PlatformDesiredDisconnected
	default:
		return nil, tui.PlatformActionInvalid
	}
	plan, err := entry.source.Plan(owned.inspected, desired)
	if err != nil {
		return nil, tuiRegisteredPlatformErrorOutcome(err)
	}
	summary, ok := tuiRegisteredPlatformPlanSummary(plan)
	if !ok {
		return nil, tui.PlatformActionUnavailable
	}
	return &tuiRegisteredPlatformPlan{entry: entry, plan: plan, summary: summary},
		tui.PlatformActionReady
}

func (entry *tuiRegisteredPlatformEntry) ApplyPlatformAction(
	ctx context.Context,
	plan tui.PlatformActionPlan,
) tui.PlatformActionOutcome {
	owned, ok := plan.(*tuiRegisteredPlatformPlan)
	if entry == nil || entry.source == nil || ctx == nil ||
		ctx.Err() != nil || !ok || owned == nil || owned.entry != entry || owned.plan == nil {
		return tui.PlatformActionUnavailable
	}
	result, err := entry.source.Apply(ctx, owned.plan)
	if err != nil {
		return tuiRegisteredPlatformErrorOutcome(err)
	}
	if result.Validate() != nil {
		return tui.PlatformActionUnavailable
	}
	switch owned.plan.View().DesiredState {
	case app.PlatformDesiredConnected:
		if result.EndpointVisibility != app.PlatformEndpointVisible {
			return tui.PlatformActionUnavailable
		}
	case app.PlatformDesiredDisconnected:
		if result.EndpointVisibility != app.PlatformEndpointAbsent {
			return tui.PlatformActionUnavailable
		}
	default:
		return tui.PlatformActionUnavailable
	}
	switch result.Status {
	case app.PlatformApplyChanged:
		return tui.PlatformActionChanged
	case app.PlatformApplyNoOp:
		return tui.PlatformActionNoOp
	default:
		return tui.PlatformActionUnavailable
	}
}

func validTUIPlatformDescriptor(descriptor app.PlatformDescriptor) bool {
	return descriptor.Validate() == nil
}

func tuiRegisteredPlatformRow(
	descriptor app.PlatformDescriptor,
	inspected app.PlatformInspection,
) (tui.PlatformRow, error) {
	row := tui.PlatformRow{PlatformID: descriptor.ID, DisplayName: descriptor.DisplayName}
	if inspected == nil {
		return tui.PlatformRow{}, errTUIFactUnavailable
	}
	view := inspected.View()
	if view.Validate() != nil || view.PlatformID != descriptor.ID {
		return tui.PlatformRow{}, errTUIFactUnavailable
	}
	row.ConnectionIssue = string(view.ConnectionIssue)
	row.ConnectedActionReason = string(view.ConnectedActionReason)
	row.DisconnectedActionReason = string(view.DisconnectedActionReason)
	row.ModelList = string(view.ModelList)
	row.ModelListReason = string(view.ModelListReason)
	row.Inspection = tui.PlatformInspectionReady
	switch view.Presence {
	case app.PlatformPresenceAbsent:
		row.Presence = tui.PlatformPresenceAbsent
	case app.PlatformPresencePresent:
		row.Presence = tui.PlatformPresencePresent
	default:
		return tui.PlatformRow{}, errTUIFactUnavailable
	}
	switch view.EndpointVisibility {
	case app.PlatformEndpointAbsent:
		row.Endpoint = tui.PlatformEndpointAbsent
	case app.PlatformEndpointVisible:
		row.Endpoint = tui.PlatformEndpointVisible
	case app.PlatformEndpointMisconfigured:
		row.Endpoint = tui.PlatformEndpointMisconfigured
	default:
		return tui.PlatformRow{}, errTUIFactUnavailable
	}
	return row, nil
}

func tuiRegisteredPlatformPlanSummary(
	plan app.PlatformPlan,
) (tui.PlatformPlanSummary, bool) {
	if plan == nil {
		return tui.PlatformPlanSummary{}, false
	}
	view := plan.View()
	if view.Validate() != nil {
		return tui.PlatformPlanSummary{}, false
	}
	summary := tui.PlatformPlanSummary{MakeConfigPrivate: view.MakeConfigPrivate}
	switch view.DesiredState {
	case app.PlatformDesiredConnected:
		if view.EndpointOperation != app.PlatformEndpointEnsure ||
			view.CredentialIntent != app.PlatformCredentialEnsurePresent ||
			view.Disposition != app.PlatformPlanReconcileRequired {
			return tui.PlatformPlanSummary{}, false
		}
		summary.Disposition = tui.PlatformPlanChangeRequired
		summary.Endpoint = tui.PlatformEndpointEnsure
		summary.Credential = tui.PlatformCredentialEnsure
	case app.PlatformDesiredDisconnected:
		if view.EndpointOperation != app.PlatformEndpointRemove ||
			view.CredentialIntent != app.PlatformCredentialRemoveWithEndpoint {
			return tui.PlatformPlanSummary{}, false
		}
		summary.Endpoint = tui.PlatformEndpointRemove
		summary.Credential = tui.PlatformCredentialRemove
		switch view.Disposition {
		case app.PlatformPlanReconcileRequired:
			summary.Disposition = tui.PlatformPlanChangeRequired
		case app.PlatformPlanNoOp:
			summary.Disposition = tui.PlatformPlanNoChange
		default:
			return tui.PlatformPlanSummary{}, false
		}
	default:
		return tui.PlatformPlanSummary{}, false
	}
	return summary, true
}

func tuiRegisteredPlatformErrorOutcome(err error) tui.PlatformActionOutcome {
	class, _, ok := classifyPlatformError(err)
	if !ok {
		return tui.PlatformActionUnavailable
	}
	switch class {
	case platformErrorClassInspectInvalid,
		platformErrorClassPlanInvalid,
		platformErrorClassApplyInvalid:
		return tui.PlatformActionInvalid
	case platformErrorClassInspectTooLarge:
		return tui.PlatformActionTooLarge
	case platformErrorClassApplyStale:
		return tui.PlatformActionStale
	case platformErrorClassInspectUnsupported,
		platformErrorClassApplyUnsupported:
		return tui.PlatformActionUnsupported
	case platformErrorClassApplyVerificationFailed:
		return tui.PlatformActionVerificationFailed
	case platformErrorClassApplyUncertain:
		return tui.PlatformActionUncertain
	case platformErrorClassApplyPartialMutation:
		return tui.PlatformActionPartialMutation
	case platformErrorClassHomeMissing:
		return tui.PlatformActionHomeMissing
	case platformErrorClassHomeUnsafe:
		return tui.PlatformActionHomeUnsafe
	case platformErrorClassValidationUnavailable:
		return tui.PlatformActionValidationUnavailable
	case platformErrorClassInspectUnavailable,
		platformErrorClassApplyUnavailable:
		return tui.PlatformActionUnavailable
	default:
		return tui.PlatformActionUnavailable
	}
}

type unavailableTUIPlatforms struct{}

func (unavailableTUIPlatforms) ReadPlatforms(
	context.Context,
) ([]tui.PlatformRow, error) {
	return nil, errTUIFactUnavailable
}

type unavailableTUIPlatformActions struct{}

func (unavailableTUIPlatformActions) InspectPlatformAction(
	context.Context,
	string,
) (tui.PlatformActionInspection, tui.PlatformActionOutcome) {
	return nil, tui.PlatformActionUnavailable
}

func (unavailableTUIPlatformActions) PlanPlatformAction(
	context.Context,
	tui.PlatformActionInspection,
	tui.PlatformAction,
) (tui.PlatformActionPlan, tui.PlatformActionOutcome) {
	return nil, tui.PlatformActionUnavailable
}

func (unavailableTUIPlatformActions) ApplyPlatformAction(
	context.Context,
	tui.PlatformActionPlan,
) tui.PlatformActionOutcome {
	return tui.PlatformActionUnavailable
}
