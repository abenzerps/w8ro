package lifecycle

import (
	"context"
	"os"
	"time"

	"github.com/abenzerps/w8ro/internal/localfs"
	w8runtime "github.com/abenzerps/w8ro/internal/runtime"
)

// Replacement owns one local binary transaction under a caller-owned lease.
// Candidate acquisition and post-commit install convergence belong to callers.
type Replacement struct {
	Home, Platform string
	Service        Service
	Load           func(context.Context) (w8runtime.StatusReport, error)
	Probe          func(context.Context) Health
	Now            func() time.Time
	Wait           func(context.Context, time.Duration) error
	Emit           func(Event)
	OnCommitted    func()
	checkpoint     func(string) error
}

type ReplacementFrom struct {
	Identity Identity
	SHA256   [32]byte
	Legacy   bool
	Prior    w8runtime.StatusReport
	File     *os.File
}

func (installer *Installer) replacement() *Replacement {
	return &Replacement{Home: installer.Home, Platform: installer.Platform, Service: installer.Service, Load: installer.Load, Probe: installer.Probe, Now: installer.Now, Wait: installer.Wait, Emit: installer.Emit, checkpoint: installer.checkpoint}
}
func (engine *Replacement) point(name string) error {
	if engine.checkpoint != nil {
		return engine.checkpoint(name)
	}
	return nil
}
func (engine *Replacement) emit(kind, text string) {
	if engine.Emit != nil {
		engine.Emit(Event{kind, text})
	}
}
func (engine *Replacement) now() time.Time {
	if engine.Now != nil {
		return engine.Now()
	}
	return time.Now()
}
func (engine *Replacement) wait(ctx context.Context, duration time.Duration) error {
	if engine.Wait != nil {
		return engine.Wait(ctx, duration)
	}
	return Wait(ctx, duration)
}

func (engine *Replacement) Replace(ctx context.Context, lease *localfs.LifecycleLease, stage *localfs.LifecycleStage, from ReplacementFrom, to Identity) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	release := deferSignals(ctx)
	defer release()
	record := transaction{Schema: 1, Prior: transactionPrior{from.Prior.Lifecycle, from.Prior.Enablement}, From: installedRecord{digestText(from.SHA256), from.Identity.Version, from.Identity.Revision, from.Legacy}, To: binaryRecord{digestText(stage.SHA256), to.Version, to.Revision}, Stage: stage.Name, StartedAt: engine.now().UTC().Format(time.RFC3339Nano)}
	if _, err := decodeTransaction(encodeTransaction(record), engine.Platform); err != nil {
		return failure("candidate_invalid")
	}
	if err := lease.PreparePrevious(ctx, from.File, from.SHA256, engine.checkpoint); err != nil {
		return filesystemFailure(err)
	}
	if err := engine.point("after_previous_copy"); err != nil {
		return filesystemFailure(err)
	}
	published, err := lease.WriteTransaction(ctx, encodeTransaction(record))
	if err != nil {
		if published {
			return failure("rollback_failed")
		}
		return filesystemFailure(err)
	}
	if err := engine.point("after_record"); err != nil {
		return engine.abortBeforePublish(ctx, lease, record)
	}
	if err := engine.stopAndVerify(ctx, record.Prior, record.From.binary(), record.From.Legacy); err != nil {
		return engine.abortBeforePublish(ctx, lease, record)
	}
	if err := engine.point("after_stop"); err != nil {
		return engine.abortBeforePublish(ctx, lease, record)
	}
	if err := lease.Publish(ctx, stage, from.File); err != nil {
		return engine.rollback(ctx, lease, record, false)
	}
	if err := engine.point("after_publish"); err != nil {
		return engine.rollback(ctx, lease, record, false)
	}
	if err := engine.restoreTarget(ctx, lease, record.Prior, record.To, false); err != nil {
		return engine.rollback(ctx, lease, record, ErrorCode(err) == "health_failed")
	}
	return engine.commit(ctx, lease)
}

func (engine *Replacement) commit(ctx context.Context, lease *localfs.LifecycleLease) error {
	removed, err := lease.RemoveTransaction(ctx)
	if removed {
		if engine.OnCommitted != nil {
			engine.OnCommitted()
		}
		engine.emit("done", "Replaced binary at ~/.local/bin/w8ro")
	}
	if err != nil {
		return filesystemFailure(err)
	}
	if !removed {
		return failure("rollback_failed")
	}
	if err := engine.point("after_commit_unlink"); err != nil {
		return filesystemFailure(err)
	}
	if err := lease.FinishPrevious(ctx); err != nil {
		return filesystemFailure(err)
	}
	return nil
}

func (engine *Replacement) rollback(ctx context.Context, lease *localfs.LifecycleLease, record transaction, healthFailure bool) error {
	// Cancellation/deadline cannot leave rollback half-finished without a bounded attempt.
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 120*time.Second)
	defer cancel()
	if err := lease.VerifyPrevious(cleanup, digestValue(record.From.SHA256)); err != nil {
		return failure("rollback_failed")
	}
	if err := engine.stopAndVerify(cleanup, record.Prior, record.To, false); err != nil {
		return failure("rollback_failed")
	}
	if err := lease.RestorePrevious(cleanup, digestValue(record.From.SHA256)); err != nil {
		return failure("rollback_failed")
	}
	if err := engine.point("after_rollback_publish"); err != nil {
		return failure("rollback_failed")
	}
	if err := engine.restoreTarget(cleanup, lease, record.Prior, record.From.binary(), record.From.Legacy); err != nil {
		return failure("rollback_failed")
	}
	if _, err := lease.RemoveTransaction(cleanup); err != nil {
		return failure("rollback_failed")
	}
	return &Error{Code: "rolled_back", Version: record.From.Version, HealthFailure: healthFailure}
}

// abortBeforePublish handles failures strictly before lease.Publish, where the
// installed executable has not been replaced yet. It verifies w8ro == From via
// restoreTarget before discarding .w8ro.previous.new and removing .w8ro.txn.
func (engine *Replacement) abortBeforePublish(ctx context.Context, lease *localfs.LifecycleLease, record transaction) error {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 120*time.Second)
	defer cancel()
	if err := engine.restoreTarget(cleanup, lease, record.Prior, record.From.binary(), record.From.Legacy); err != nil {
		return failure("rollback_failed")
	}
	if err := lease.DiscardPrevious(cleanup); err != nil {
		return failure("rollback_failed")
	}
	if _, err := lease.RemoveTransaction(cleanup); err != nil {
		return failure("rollback_failed")
	}
	return &Error{Code: "rolled_back", Version: record.From.Version}
}

func (engine *Replacement) stopAndVerify(ctx context.Context, prior transactionPrior, expected binaryRecord, legacy bool) error {
	status, err := engine.Service.Status(ctx)
	if err != nil {
		return err
	}
	stopIssued := false
	if status.Lifecycle == w8runtime.StatusInstalledLoadedRunning || (engine.Platform == "darwin/arm64" && status.Lifecycle == w8runtime.StatusInstalledLoadedNotRunning) {
		if _, err := engine.Service.Stop(ctx); err != nil {
			return err
		}
		stopIssued = true
	}
	matchesStoppingIdentity := func(health Health) bool {
		if legacy || !health.Valid || !health.Stopping {
			return false
		}
		if expected.Version != "" && expected.Revision != "" {
			return health.Identity == expected.identity()
		}
		return true
	}
	var stoppingDeadline time.Time
	stoppingTurns := 0
	for {
		status, health, timedOut, err := engine.probeStopTurn(ctx, prior, stoppingDeadline)
		if err != nil {
			return err
		}
		stopped := status.Lifecycle != w8runtime.StatusInstalledLoadedRunning
		if engine.Platform == "darwin/arm64" {
			stopped = status.Lifecycle == w8runtime.StatusInstalledNotLoaded || status.Lifecycle == w8runtime.StatusNotInstalled
		}
		if stopped && health.Refused {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if timedOut {
			return failure("foreign_gateway")
		}
		if !health.Refused && (!health.Valid || (stopped && !(stopIssued && matchesStoppingIdentity(health)))) {
			return failure("foreign_gateway")
		}
		step := 250 * time.Millisecond
		if stopIssued && stopped && matchesStoppingIdentity(health) {
			if stoppingDeadline.IsZero() {
				stoppingDeadline = engine.now().Add(15 * time.Second)
			}
			remaining := stoppingDeadline.Sub(engine.now())
			if stoppingTurns >= 60 || remaining <= 0 {
				return failure("foreign_gateway")
			}
			stoppingTurns++
			if remaining < step {
				step = remaining
			}
		}
		if err := engine.wait(ctx, step); err != nil {
			return err
		}
	}
}

func (engine *Replacement) probeStopTurn(
	ctx context.Context,
	prior transactionPrior,
	stoppingDeadline time.Time,
) (w8runtime.StatusReport, Health, bool, error) {
	callCtx := ctx
	var turnCancel context.CancelFunc
	if !stoppingDeadline.IsZero() {
		remaining := stoppingDeadline.Sub(engine.now())
		if remaining <= 0 {
			return w8runtime.StatusReport{}, Health{}, false, failure("foreign_gateway")
		}
		callCtx, turnCancel = context.WithTimeout(ctx, remaining)
		defer turnCancel()
	}
	status, err := engine.Service.Status(callCtx)
	if err != nil {
		if turnCancel != nil && ctx.Err() == nil && callCtx.Err() != nil {
			return w8runtime.StatusReport{}, Health{}, false, failure("foreign_gateway")
		}
		return w8runtime.StatusReport{}, Health{}, false, err
	}
	if engine.Platform == "linux/amd64" && status.Enablement != prior.Enablement {
		return w8runtime.StatusReport{}, Health{}, false, failure("service_failed")
	}
	health := engine.Probe(callCtx)
	timedOut := turnCancel != nil && ctx.Err() == nil && callCtx.Err() != nil
	return status, health, timedOut, nil
}

func (engine *Replacement) restoreTarget(ctx context.Context, lease *localfs.LifecycleLease, prior transactionPrior, binary binaryRecord, legacy bool) error {
	if err := lease.VerifyInstalled(ctx, digestValue(binary.SHA256)); err != nil {
		return err
	}
	status, err := engine.Service.Status(ctx)
	if err != nil {
		return err
	}
	if engine.Platform == "linux/amd64" && status.Enablement != prior.Enablement {
		return failure("service_failed")
	}
	runningRequired := prior.Lifecycle == w8runtime.StatusInstalledLoadedRunning
	loadedAllowed := engine.Platform == "darwin/arm64" && prior.Lifecycle == w8runtime.StatusInstalledLoadedNotRunning
	if runningRequired {
		if err := engine.Service.AdmitBinary(ctx); err != nil {
			return err
		}
		if _, err := engine.Service.Start(ctx); err != nil {
			return err
		}
	} else if loadedAllowed {
		if engine.Load == nil {
			return failure("service_failed")
		}
		deadline := engine.now().Add(5 * time.Second)
		loadCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		_, loadErr := engine.Load(loadCtx)
		cancel()
		if loadErr != nil {
			return loadErr
		}
		for {
			if err := ctx.Err(); err != nil {
				return err
			}
			status, err = engine.Service.Status(ctx)
			if err != nil {
				return err
			}
			if status.Lifecycle == w8runtime.StatusInstalledLoadedRunning {
				return engine.verifyRunning(ctx, lease, prior, binary, legacy)
			}
			if status.Lifecycle != w8runtime.StatusInstalledLoadedNotRunning {
				return failure("service_failed")
			}
			health := engine.Probe(ctx)
			if err := ctx.Err(); err != nil {
				return err
			}
			if !health.Refused {
				return failure("service_failed")
			}
			if !engine.now().Before(deadline) {
				engine.emit("warning", "Background service loaded but not running. Run 'w8ro service status'.")
				return nil
			}
			if err := engine.wait(ctx, 250*time.Millisecond); err != nil {
				return err
			}
		}
	}
	status, err = engine.Service.Status(ctx)
	if err != nil {
		return err
	}
	if runningRequired || status.Lifecycle == w8runtime.StatusInstalledLoadedRunning {
		return engine.verifyRunning(ctx, lease, prior, binary, legacy)
	}
	if engine.Platform == "linux/amd64" && status.Enablement != prior.Enablement {
		return failure("service_failed")
	}
	if prior.Lifecycle == w8runtime.StatusNotInstalled && status.Lifecycle != w8runtime.StatusNotInstalled {
		return failure("service_failed")
	}
	if engine.Platform == "darwin/arm64" && prior.Lifecycle == w8runtime.StatusInstalledNotLoaded && status.Lifecycle != w8runtime.StatusInstalledNotLoaded {
		return failure("service_failed")
	}
	return ctx.Err()
}

func (engine *Replacement) verifyRunning(ctx context.Context, lease *localfs.LifecycleLease, prior transactionPrior, binary binaryRecord, legacy bool) error {
	// Start's already-running path performs Linux's MainPID/NRestarts stability check.
	if engine.Platform == "linux/amd64" {
		if _, err := engine.Service.Start(ctx); err != nil {
			return err
		}
	}
	for sample := 0; sample < 2; sample++ {
		for {
			status, err := engine.Service.Status(ctx)
			if err != nil {
				return err
			}
			if status.Lifecycle != w8runtime.StatusInstalledLoadedRunning || (engine.Platform == "linux/amd64" && status.Enablement != prior.Enablement) {
				return failure("service_failed")
			}
			health := engine.Probe(ctx)
			if health.Valid && health.Ready && health.Serving {
				if !legacy && health.Identity != binary.identity() {
					return failure("health_failed")
				}
				break
			}
			if !health.Refused && (!health.Valid || !health.Starting) {
				return failure("health_failed")
			}
			if err := engine.wait(ctx, 250*time.Millisecond); err != nil {
				return err
			}
		}
		if err := lease.VerifyInstalled(ctx, digestValue(binary.SHA256)); err != nil {
			return err
		}
		if sample == 0 && engine.Platform == "darwin/arm64" {
			if err := engine.wait(ctx, time.Second); err != nil {
				return err
			}
		}
	}
	return ctx.Err()
}
