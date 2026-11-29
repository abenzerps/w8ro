package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/abenzerps/w8ro/internal/fsperm"
	"github.com/abenzerps/w8ro/internal/localfs"
)

// UninstallPlatform contains only safe descriptor names and inspection facts.
type UninstallPlatform struct {
	ID, Name                          string
	Connected, Misconfigured, Unknown bool
}

// Uninstaller owns one removal under the shared lifecycle lease.
type Uninstaller struct {
	Home, Platform                    string
	UID                               int
	Yes, KeepConnections, Interactive bool
	Purge, DataRemoved                bool
	PathEnvironment                   PathEnvironment
	PlatformAdmission                 func(context.Context) error
	Engine                            Replacement
	Platforms                         func(context.Context) ([]UninstallPlatform, error)
	Disconnect                        func(context.Context, string) error
	RemoveService                     func(context.Context) (bool, error)
	RemoveBoot                        func(context.Context, *localfs.LifecycleLease, func(Event))
	Confirm                           func(context.Context, string) (bool, error)
	ConfirmData                       func(context.Context, string) (bool, error)
	CheckData                         func(context.Context, string) error
	DataPresence                      func(context.Context, string) (bool, error)
	LockData                          func(context.Context, string) (*localfs.DataRemoval, error)
	Run                               func(context.Context, string, []string) ([]byte, int, error)
	Emit                              func(Event)
	BinaryGone, RecoveryError         bool
	DataAbsent, DataDeletionObserved  bool
	StoppedPlatform, BlockReason      string
	checkpoint                        func(string) error
}

func (remover *Uninstaller) emit(kind, text string) {
	if remover.Emit != nil {
		remover.Emit(Event{kind, text})
	}
}
func (remover *Uninstaller) point(name string) error {
	if remover.checkpoint != nil {
		return remover.checkpoint(name)
	}
	return nil
}

func (remover *Uninstaller) Uninstall(ctx context.Context) (result error) {
	remover.BinaryGone, remover.RecoveryError, remover.StoppedPlatform, remover.BlockReason = false, false, "", ""
	remover.DataRemoved = false
	remover.DataAbsent, remover.DataDeletionObserved = false, false
	purge := remover.Purge
	defer func() { remover.finishDataOutput(ctx, purge, result) }()
	if remover.UID == 0 {
		return failure("root_refused")
	}
	ctx, _ = fsperm.ForOperation(ctx, uint32(os.Geteuid())) //nolint:gosec // The supported OS effective UID is nonnegative and fits the native uint32 UID.
	if err := remover.admitUninstall(ctx); err != nil {
		return err
	}
	lease, err := Acquire(ctx, remover.Home)
	if err != nil {
		if ErrorCode(err) == "permission_denied" {
			return &Error{Code: "uninstall_blocked", Cause: err}
		}
		return err
	}
	defer func() {
		if err := lease.Close(); result == nil && err != nil {
			result = failure("permission_denied")
		}
	}()
	if err := remover.recoverUninstall(ctx, lease); err != nil {
		return err
	}
	plan, err := lease.PlanRemoval(ctx)
	if err != nil {
		return uninstallFilesystemFailure(err)
	}
	installed, valid, err := lease.OpenInstalled(ctx)
	if err != nil {
		return uninstallFilesystemFailure(err)
	}
	if installed != nil {
		defer func() { _ = installed.Close() }()
	}
	digest, err := remover.inspectUninstallBinary(ctx, installed, valid)
	if err != nil {
		return err
	}
	connected, err := remover.inspectUninstallPlatforms(ctx)
	if err != nil {
		return err
	}
	names := uninstallPlatformNames(connected)
	remover.observeData(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	remover.emitUninstallPlan(connected, names)
	disconnect, purge, err := remover.confirmUninstall(ctx, connected, names, purge)
	if err != nil {
		return err
	}
	if err := remover.disconnectUninstallPlatforms(ctx, connected, disconnect); err != nil {
		return err
	}
	if err := remover.removeUninstallService(ctx, lease); err != nil {
		return err
	}
	if purge {
		if err := remover.removeData(ctx); err != nil {
			return err
		}
	}
	if err := remover.removePath(ctx); err != nil {
		return err
	}
	if err := remover.removeInstallationFiles(ctx, plan); err != nil {
		return err
	}
	if err := remover.removeUninstallBinary(ctx, lease, plan, installed, digest); err != nil {
		return err
	}
	return remover.removeUninstallLock(ctx, plan)
}

func (remover *Uninstaller) admitUninstall(ctx context.Context) error {
	if err := localfs.CheckLifecycle(ctx, remover.Home, 0); err != nil {
		return uninstallFilesystemFailure(err)
	}
	if remover.PlatformAdmission == nil {
		return failure("unsupported_platform")
	}
	if err := remover.PlatformAdmission(ctx); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var known *Error
		if errors.As(err, &known) {
			return err
		}
		return failure("unsupported_platform")
	}
	if !remover.Yes && !remover.Interactive {
		remover.BlockReason = "terminal"
		return failure("uninstall_blocked")
	}
	if remover.RemoveService == nil {
		return failure("uninstall_blocked")
	}
	if !remover.KeepConnections && (remover.Platforms == nil || remover.Disconnect == nil) {
		remover.BlockReason = "platform_detection"
		return failure("uninstall_blocked")
	}
	return nil
}

func (remover *Uninstaller) recoverUninstall(ctx context.Context, lease *localfs.LifecycleLease) error {
	engine := remover.Engine
	engine.Home, engine.Platform, engine.Emit = remover.Home, remover.Platform, remover.Emit
	if engine.Now == nil {
		engine.Now = time.Now
	}
	if engine.Wait == nil {
		engine.Wait = Wait
	}
	if _, err := engine.Recover(ctx, lease); err != nil {
		remover.RecoveryError = true
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := remover.point("recovery"); err != nil {
		return err
	}
	return nil
}

func (remover *Uninstaller) inspectUninstallBinary(ctx context.Context, installed *os.File, valid bool) ([32]byte, error) {
	var digest [32]byte
	if installed != nil {
		if !valid || CheckPlatform(installed, remover.Platform) != nil {
			return digest, failure("installed_invalid")
		}
		var err error
		digest, err = installedDigest(ctx, installed)
		if err != nil {
			return digest, uninstallFilesystemFailure(err)
		}
		run := remover.Run
		if run == nil {
			run = RunIdentity
		}
		if _, _, err := inspectIdentity(ctx, filepath.Join(remover.Home, ".local/bin/w8ro"), true, run); err != nil {
			if ctx.Err() != nil {
				return digest, ctx.Err()
			}
			return digest, failure("installed_invalid")
		}
	}
	return digest, nil
}

func (remover *Uninstaller) inspectUninstallPlatforms(ctx context.Context) ([]UninstallPlatform, error) {
	var connected []UninstallPlatform
	if !remover.KeepConnections {
		platforms, err := remover.Platforms(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if errors.Is(err, context.Canceled) {
				return nil, err
			}
			remover.BlockReason = "platform_detection"
			return nil, failure("uninstall_blocked")
		}
		for _, platform := range platforms {
			if platform.Connected || platform.Misconfigured || platform.Unknown {
				connected = append(connected, platform)
			}
			if platform.Misconfigured {
				remover.emit("warning", platform.Name+" has a misconfigured w8ro connection.")
			}
			if platform.Unknown {
				remover.emit("warning", "Could not inspect "+platform.Name+"; disconnecting it may fail.")
			}
		}
	}
	return connected, nil
}

func (remover *Uninstaller) emitUninstallPlan(connected []UninstallPlatform, names string) {
	switch {
	case remover.KeepConnections:
		remover.emit("plan", "Platform connections will be kept.")
	case len(connected) == 0:
		remover.emit("plan", "No platform connections were found.")
	default:
		remover.emit("plan", "Will disconnect: "+names)
	}
	remover.emit("plan", "Will remove the background service, PATH entries, and ~/.local/bin/w8ro.")
	if !remover.DataAbsent && remover.Purge {
		remover.emit("plan", "Accounts and settings in ~/.w8ro will be deleted.")
	} else if !remover.DataAbsent && !remover.Yes {
		remover.emit("plan", "You will be asked whether to delete accounts and settings in ~/.w8ro.")
	} else if !remover.DataAbsent {
		remover.emit("plan", "Accounts and settings in ~/.w8ro will be kept.")
	}
}

func (remover *Uninstaller) confirmUninstall(ctx context.Context, connected []UninstallPlatform, names string, purge bool) (bool, bool, error) {
	disconnect := !remover.KeepConnections
	var err error
	if len(connected) > 0 && disconnect && !remover.Yes {
		if remover.Confirm == nil {
			remover.BlockReason = "confirmation"
			return disconnect, purge, failure("uninstall_blocked")
		}
		disconnect, err = remover.Confirm(ctx, "Disconnect "+names+" from w8ro? [Y/n] ")
		if ctx.Err() != nil {
			return disconnect, purge, ctx.Err()
		}
		if err != nil {
			remover.BlockReason = "confirmation"
			return disconnect, purge, failure("uninstall_blocked")
		}
	}
	if err := ctx.Err(); err != nil {
		return disconnect, purge, err
	}
	if !purge && !remover.Yes && !remover.DataAbsent {
		if remover.ConfirmData == nil {
			remover.BlockReason = "confirmation"
			return disconnect, purge, failure("uninstall_blocked")
		}
		purge, err = remover.ConfirmData(ctx, "Also delete your accounts and settings in ~/.w8ro? This cannot be undone. [y/N] ")
		if ctx.Err() != nil {
			return disconnect, purge, ctx.Err()
		}
		if err != nil {
			if errors.Is(err, context.Canceled) {
				return disconnect, purge, err
			}
			remover.BlockReason = "confirmation"
			return disconnect, purge, failure("uninstall_blocked")
		}
	}
	if purge {
		check := remover.CheckData
		if check == nil {
			check = localfs.CheckUninstallData
		}
		if err := check(ctx, remover.Home); err != nil {
			return disconnect, purge, remover.uninstallDataFailure(err)
		}
	}
	if err := remover.point("question"); err != nil {
		return disconnect, purge, err
	}
	return disconnect, purge, nil
}

func (remover *Uninstaller) disconnectUninstallPlatforms(ctx context.Context, connected []UninstallPlatform, disconnect bool) error {
	if !disconnect {
		remover.emit("done", "Kept platform connections")
	}
	if disconnect {
		for _, platform := range connected {
			if err := ctx.Err(); err != nil {
				return err
			}
			release := deferSignals(ctx)
			err := remover.Disconnect(ctx, platform.ID)
			release()
			if err != nil {
				remover.StoppedPlatform = platform.Name
				return &Error{Code: "uninstall_blocked", Cause: err}
			}
			remover.emit("done", "Disconnected "+platform.Name)
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := remover.point("platform:" + platform.ID); err != nil {
				return err
			}
		}
	}
	return nil
}

func (remover *Uninstaller) removeUninstallService(ctx context.Context, lease *localfs.LifecycleLease) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	release := deferSignals(ctx)
	removed, err := remover.RemoveService(ctx)
	release()
	if err != nil {
		return &Error{Code: "service_failed", Cause: err}
	}
	if removed {
		remover.emit("done", "Removed the background service")
	} else {
		remover.emit("done", "The background service was already removed")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := remover.point("service"); err != nil {
		return err
	}
	if remover.RemoveBoot != nil {
		release := deferSignals(ctx)
		remover.RemoveBoot(ctx, lease, remover.Emit)
		release()
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	return nil
}

func (remover *Uninstaller) removeInstallationFiles(ctx context.Context, plan *localfs.LifecycleRemoval) error {
	anyRemoved := false
	for index := 0; plan.Remaining() > 0; index++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		release := deferSignals(ctx)
		removed, err := plan.RemoveNext(ctx)
		release()
		if removed && !anyRemoved {
			anyRemoved = true
			remover.emit("done", "Removed local installation files")
		}
		if err != nil {
			return uninstallFilesystemFailure(err)
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := remover.point(fmt.Sprintf("file:%d", index)); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return nil
}

func (remover *Uninstaller) removeUninstallBinary(ctx context.Context, lease *localfs.LifecycleLease, plan *localfs.LifecycleRemoval, installed *os.File, digest [32]byte) error {
	release := deferSignals(ctx)
	removed := false
	var err error
	if installed != nil {
		err = lease.VerifyInstalled(ctx, digest)
	}
	if err == nil {
		removed, err = plan.RemoveBinary(ctx)
	}
	if err == nil || removed {
		remover.BinaryGone = true
	}
	release()
	if removed {
		remover.emit("done", "Removed ~/.local/bin/w8ro")
	} else if err == nil {
		remover.emit("done", "~/.local/bin/w8ro was already removed")
	}
	if err != nil {
		return uninstallFilesystemFailure(err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := remover.point("binary"); err != nil {
		return err
	}
	return nil
}

func (remover *Uninstaller) removeUninstallLock(ctx context.Context, plan *localfs.LifecycleRemoval) error {
	release := deferSignals(ctx)
	err := plan.RemoveLock(ctx)
	release()
	if err != nil {
		return uninstallFilesystemFailure(err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := remover.point("lock"); err != nil {
		return err
	}
	return nil
}

func uninstallFilesystemFailure(err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	var local *localfs.Error
	if errors.As(err, &local) {
		return &Error{Code: "uninstall_blocked", Cause: err}
	}
	return &Error{Code: "permission_denied", Cause: err}
}

func uninstallPlatformNames(platforms []UninstallPlatform) string {
	names := make([]string, len(platforms))
	for index := range platforms {
		names[index] = platforms[index].Name
	}
	if len(names) < 2 {
		return strings.Join(names, "")
	}
	return strings.Join(names[:len(names)-1], ", ") + " and " + names[len(names)-1]
}
