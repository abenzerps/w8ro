package main

import (
	"context"
	"errors"
	"os"
	"runtime"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/tui"
	"github.com/abenzerps/w8ro/internal/update"
	"github.com/abenzerps/w8ro/internal/version"
)

var errDoctorUpdateUnavailable = errors.New("doctor_update_unavailable")

// doctorUpdateInspector reports update availability from the last good channel
// without using the network. The installed version is attributed only when the
// running executable is the canonical installed file.
type doctorUpdateInspector struct {
	home       string
	executable func() (string, error)
	now        func() time.Time
	product    func() string
}

func newDoctorUpdateInspectorForHome(home string) (doctorUpdateInspector, bool) {
	if home == "" {
		resolved, err := os.UserHomeDir()
		if err != nil || resolved == "" {
			return doctorUpdateInspector{}, false
		}
		home = resolved
	}
	return doctorUpdateInspector{home: home, executable: os.Executable, now: time.Now, product: version.Product}, true
}

// readNotice derives the offline notice shared by `doctor` and the TUI header.
// The bool reports whether the installed identity could be evaluated at all.
func (inspector doctorUpdateInspector) readNotice(ctx context.Context) (update.Notice, bool) {
	if ctx == nil || ctx.Err() != nil || inspector.home == "" || inspector.executable == nil {
		return update.Notice{}, false
	}
	product := version.Product
	if inspector.product != nil {
		product = inspector.product
	}
	if product() == version.DevelopmentVersion {
		return update.Notice{}, true
	}
	executable, err := inspector.executable()
	if err != nil || executable == "" {
		return update.Notice{}, true
	}
	digest, ok := update.InstalledDigest(ctx, inspector.home, executable)
	if !ok {
		return update.Notice{}, true
	}
	now := inspector.now
	if now == nil {
		now = time.Now
	}
	return update.ReadNotice(
		ctx,
		inspector.home,
		update.Channel(),
		runtime.GOOS+"/"+runtime.GOARCH,
		product(),
		digest,
		now,
	), true
}

func (inspector doctorUpdateInspector) InspectUpdate(ctx context.Context) (app.UpdateInspection, error) {
	notice, ok := inspector.readNotice(ctx)
	if !ok {
		return app.UpdateInspection{}, errDoctorUpdateUnavailable
	}
	status := app.UpdateStatusUnknown
	switch notice.Status {
	case update.NoticeAvailable:
		status = app.UpdateStatusAvailable
	case update.NoticeUpToDate:
		status = app.UpdateStatusUpToDate
	}
	background := app.BackgroundUpdateChecksEnabled
	enabled, err := update.ReadBackgroundChecks(ctx, inspector.home)
	switch update.ErrorCode(err) {
	case "":
		if !enabled {
			background = app.BackgroundUpdateChecksDisabled
		}
	case "update_settings_invalid":
		background = app.BackgroundUpdateChecksInvalid
	case "permission_denied":
		background = app.BackgroundUpdateChecksUnsafe
	default:
		background = app.BackgroundUpdateChecksUnavailable
	}
	return app.NewUpdateInspection(status, background)
}

// ReadUpdateNotice exposes the same notification to the TUI header without
// reporting a version for unknown or up-to-date channels.
func (inspector doctorUpdateInspector) ReadUpdateNotice(ctx context.Context) (string, bool) {
	notice, ok := inspector.readNotice(ctx)
	if !ok || notice.Status != update.NoticeAvailable {
		return "", false
	}
	return notice.Version, true
}

// composeTUIUpdateNotice gives the TUI header the doctor identity rule.
func composeTUIUpdateNotice(home string) tui.UpdateNoticeReader {
	inspector, ok := newDoctorUpdateInspectorForHome(home)
	if !ok {
		return nil
	}
	return inspector
}

type doctorStateInspector struct {
	app.StateInspector
	update doctorUpdateInspector
	linger func(context.Context) bool
}

func (inspector doctorStateInspector) ServiceLingerDisabled(ctx context.Context) bool {
	return inspector.linger != nil && inspector.linger(ctx)
}

func (inspector doctorStateInspector) InspectUpdate(ctx context.Context) (app.UpdateInspection, error) {
	return inspector.update.InspectUpdate(ctx)
}

// composeDoctorInspector adds the offline update capability to the state
// inspector used by `w8ro doctor`.
func composeDoctorInspector() app.StateInspector {
	return composeDoctorInspectorForHome("")
}

// composeDoctorInspectorForHome composes the same capability for a resolved
// home so callers that already own the root do not resolve it again.
func composeDoctorInspectorForHome(home string) app.StateInspector {
	state := composeStateInspector()
	updateInspector, ok := newDoctorUpdateInspectorForHome(home)
	if state == nil || !ok {
		return state
	}
	return doctorStateInspector{StateInspector: state, update: updateInspector, linger: platformDoctorLinger(updateInspector.home)}
}
