package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/abenzerps/w8ro/internal/localfs"
	w8runtime "github.com/abenzerps/w8ro/internal/runtime"
)

func (remover *Uninstaller) removeData(ctx context.Context) (result error) {
	lockCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	lock := remover.LockData
	if lock == nil {
		lock = localfs.LockUninstallData
	}
	plan, err := lock(lockCtx, remover.Home)
	cancel()
	if err != nil {
		return remover.uninstallDataFailure(err)
	}
	defer func() {
		if err := plan.Close(); result == nil && err != nil {
			remover.BlockReason = "data_io"
			result = failure("uninstall_blocked")
		}
	}()
	if err := remover.proveRuntimeStopped(ctx); err != nil {
		return err
	}
	remover.BlockReason = "data_io"
	for index := 0; plan.Remaining() > 0; index++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		release := deferSignals(ctx)
		err := plan.RemoveNext(ctx)
		release()
		if err != nil {
			return remover.uninstallDataFailure(err)
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := remover.point(fmt.Sprintf("data:%d", index)); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	release := deferSignals(ctx)
	gone, err := plan.Finish(ctx)
	remover.DataRemoved = gone
	remover.DataDeletionObserved = gone && plan.RootPresent()
	release()
	if remover.DataDeletionObserved {
		remover.emit("done", "Removed accounts and settings in ~/.w8ro")
		remover.emit("warning", "Deleting local data does not revoke Google's authorization.")
	}
	if err != nil {
		return remover.uninstallDataFailure(err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	remover.BlockReason = ""
	return remover.point("data:root")
}

func (remover *Uninstaller) observeData(ctx context.Context) {
	remover.DataAbsent = false
	bounded, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	observe := remover.DataPresence
	if observe == nil {
		observe = localfs.UninstallDataPresent
	}
	present, err := observe(bounded, remover.Home)
	remover.DataAbsent = err == nil && bounded.Err() == nil && !present
}

func (remover *Uninstaller) finishDataOutput(ctx context.Context, purge bool, result error) {
	if !remover.BinaryGone || (result != nil && !errors.Is(result, context.Canceled)) {
		return
	}
	// This final observation is output-only, including signals arriving during it.
	remover.observeData(context.WithoutCancel(ctx))
	if result == nil && ctx.Err() == nil && !purge && !remover.DataAbsent {
		remover.emit("done", "Kept accounts and settings in ~/.w8ro")
	}
}

func (remover *Uninstaller) uninstallDataFailure(err error) error {
	if errors.Is(err, context.Canceled) {
		return err
	}
	var local *localfs.Error
	if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &local) && local.Code() == localfs.CodeLockBusy) {
		remover.BlockReason = ""
		return failure("busy")
	}
	remover.BlockReason = "data_io"
	if errors.As(err, &local) {
		switch local.Code() {
		case localfs.CodeTargetUnsafe, localfs.CodeRootUnsafe, localfs.CodeLockUnsafe:
			remover.BlockReason = "data_foreign"
		}
	}
	return failure("uninstall_blocked")
}

func (remover *Uninstaller) proveRuntimeStopped(ctx context.Context) error {
	remover.BlockReason = "data_runtime"
	if remover.Engine.Service == nil || remover.Engine.Probe == nil {
		return failure("uninstall_blocked")
	}
	bounded, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	wait := remover.Engine.Wait
	if wait == nil {
		wait = Wait
	}
	for {
		first, err := remover.Engine.Service.Status(bounded)
		if err != nil || first.Lifecycle != w8runtime.StatusNotInstalled {
			break
		}
		health := remover.Engine.Probe(bounded)
		if health.Refused {
			final, finalErr := remover.Engine.Service.Status(bounded)
			if finalErr == nil && final.Lifecycle == w8runtime.StatusNotInstalled && bounded.Err() == nil {
				return nil
			}
			break
		}
		if health.Valid && health.Stopping {
			if err := wait(bounded, 250*time.Millisecond); err != nil {
				break
			}
			continue
		}
		break
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return failure("uninstall_blocked")
}
