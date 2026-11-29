package lifecycle

import (
	"context"
	"github.com/abenzerps/w8ro/internal/localfs"
	w8runtime "github.com/abenzerps/w8ro/internal/runtime"
)

type RecoveryResult struct {
	Recovered         bool
	CommittedRollback bool
	ToVersion         string
}

// Recover is called by lifecycle commands only, before cleanup or new mutations.
func (engine *Replacement) Recover(ctx context.Context, lease *localfs.LifecycleLease) (RecoveryResult, error) {
	raw, exists, err := lease.ReadTransaction(ctx)
	if err != nil {
		return RecoveryResult{}, failure("recovery_required")
	}
	if !exists {
		return RecoveryResult{}, nil
	}
	record, err := decodeTransaction(raw, engine.Platform)
	if err != nil {
		return RecoveryResult{}, err
	}
	release := deferSignals(ctx)
	defer release()
	installed, valid, err := lease.OpenInstalled(ctx)
	if err != nil || installed == nil {
		return RecoveryResult{}, failure("rollback_failed")
	}
	defer func() { _ = installed.Close() }()
	digest, err := installedDigest(ctx, installed)
	if err != nil || !valid {
		return RecoveryResult{}, failure("rollback_failed")
	}
	wasRollback := lease.PreviousMatches(ctx, digestValue(record.To.SHA256))
	committedRollback := false
	switch digestText(digest) {
	case record.From.SHA256:
		if err := lease.DiscardPrevious(ctx); err != nil {
			return RecoveryResult{}, failure("rollback_failed")
		}
		if err := lease.RemoveRecordedStage(ctx, record.Stage); err != nil {
			return RecoveryResult{}, failure("rollback_failed")
		}
		if err := engine.restoreTarget(ctx, lease, record.Prior, record.From.binary(), record.From.Legacy); err != nil {
			return RecoveryResult{}, failure("rollback_failed")
		}
		if _, err := lease.RemoveTransaction(ctx); err != nil {
			return RecoveryResult{}, failure("rollback_failed")
		}
	case record.To.SHA256:
		if err := engine.restoreTarget(ctx, lease, record.Prior, record.To, false); err != nil {
			return RecoveryResult{}, engine.rollback(ctx, lease, record, ErrorCode(err) == "health_failed")
		}
		if err := engine.commit(ctx, lease); err != nil {
			return RecoveryResult{}, err
		}
		switch {
		case !record.From.Legacy && newer(record.From.Version, record.To.Version):
			committedRollback = true
		case !record.From.Legacy && newer(record.To.Version, record.From.Version):
			committedRollback = false
		default:
			committedRollback = wasRollback
		}
	default:
		return RecoveryResult{}, failure("rollback_failed")
	}
	status, err := engine.Service.Status(ctx)
	if err != nil {
		return RecoveryResult{Recovered: true, CommittedRollback: committedRollback, ToVersion: record.To.Version}, failure("service_failed")
	}
	file, _, err := lease.OpenInstalled(ctx)
	if err != nil || file == nil {
		return RecoveryResult{Recovered: true, CommittedRollback: committedRollback, ToVersion: record.To.Version}, failure("service_failed")
	}
	current, err := installedDigest(ctx, file)
	_ = file.Close()
	if err != nil {
		return RecoveryResult{Recovered: true, CommittedRollback: committedRollback, ToVersion: record.To.Version}, failure("service_failed")
	}
	version := record.To.Version
	if digestText(current) == record.From.SHA256 {
		version = record.From.Version
	}
	suffix := " is installed; background service is not installed"
	switch status.Lifecycle {
	case w8runtime.StatusInstalledLoadedRunning:
		suffix = " is installed and running"
	case w8runtime.StatusInstalledLoadedNotRunning:
		suffix = " is installed; background service is loaded"
	case w8runtime.StatusInstalledNotLoaded:
		suffix = " is installed; background service is not loaded"
	}
	engine.emit("done", "Recovered the interrupted update; "+version+suffix)
	return RecoveryResult{Recovered: true, CommittedRollback: committedRollback, ToVersion: version}, nil
}
