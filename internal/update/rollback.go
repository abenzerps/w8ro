package update

import (
	"context"
	"path/filepath"
	"time"

	"github.com/abenzerps/w8ro/internal/lifecycle"
	"github.com/abenzerps/w8ro/internal/semver"
	"github.com/abenzerps/w8ro/internal/version"
)

// Rollback swaps the installed executable with its previous local copy. It
// deliberately has no channel, network or persistent update-floor operations.
func (updater *Updater) Rollback(ctx context.Context) (result error) {
	if done, err := updater.admit(ctx, false); done || err != nil {
		return err
	}
	lease, err := lifecycle.Acquire(ctx, updater.Home)
	if err != nil {
		return err
	}
	defer func() {
		if err := lease.Close(); result == nil && err != nil {
			result = filesystemFailure(err)
		}
	}()
	rec, err := updater.recover(ctx, lease)
	if err != nil {
		return err
	}
	if rec.result.Recovered && rec.result.CommittedRollback {
		if updater.Versions != nil {
			updater.Versions(rec.result.ToVersion, "")
		}
		updater.emit("next", "nothing to do.")
		return nil
	}
	file, valid, err := lease.OpenInstalled(ctx)
	if err != nil {
		return filesystemFailure(err)
	}
	if file == nil {
		return failure("not_installed")
	}
	defer func() { _ = file.Close() }()
	if !valid {
		return failure("installed_invalid")
	}
	identity, legacy, digest, err := updater.measure(ctx, file)
	if err != nil {
		return err
	}
	if err := lease.VerifyInstalled(ctx, digest); err != nil {
		return filesystemFailure(err)
	}
	if updater.Versions != nil {
		updater.Versions(identity.Version, "")
	}
	if identity.Version == version.DevelopmentVersion {
		updater.emit("done", "This is a development build; updates are disabled.")
		return nil
	}
	stage, err := lease.CreateRollbackStage(ctx, digest)
	if err != nil {
		return filesystemFailure(err)
	}
	if stage == nil {
		return failure("nothing_to_rollback")
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if _, pending, err := lease.ReadTransaction(cleanup); pending || err != nil {
			return
		}
		if err := lease.RemoveStage(cleanup, stage); result == nil && err != nil {
			result = filesystemFailure(err)
		}
	}()
	sealed, err := lease.StageFile(ctx, stage)
	if err != nil {
		return filesystemFailure(err)
	}
	err = lifecycle.CheckPlatform(sealed, updater.Platform)
	_ = sealed.Close()
	if err != nil {
		return err
	}
	candidate, previousLegacy, err := lifecycle.InspectRollbackCandidate(ctx, filepath.Join(updater.Home, ".local", "bin", stage.Name), updater.Run)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return failure("candidate_invalid")
	}
	if previousLegacy {
		return failure("rollback_legacy")
	}
	if rec.orphanedCommitMatchedPrevious && (legacy || versionAtMost(identity.Version, candidate.Version)) {
		if updater.Versions != nil {
			updater.Versions(identity.Version, "")
		}
		updater.emit("next", "nothing to do.")
		return nil
	}
	if updater.Versions != nil {
		updater.Versions(identity.Version, candidate.Version)
	}
	if err := updater.Admission(ctx); err != nil {
		return lifecycle.AdmissionFailure(ctx, err)
	}
	engine := updater.Engine
	baseOnCommitted := engine.OnCommitted
	restoredEmitted := false
	engine.OnCommitted = func() {
		if !restoredEmitted {
			restoredEmitted = true
			if engine.Emit != nil {
				engine.Emit(lifecycle.Event{Kind: "done", Text: "Restored " + candidate.Version + " from the previous copy"})
			}
		}
		if baseOnCommitted != nil {
			baseOnCommitted()
		}
	}
	from, err := engine.Preflight(ctx)
	if err != nil {
		return err
	}
	from.File, from.Identity, from.Legacy, from.SHA256 = file, identity, legacy, digest
	if err := ctx.Err(); err != nil {
		return err
	}
	release := lifecycle.DeferSignals(ctx)
	defer release()
	replaceCtx, cancel := context.WithTimeout(ctx, 120*time.Second)
	err = engine.Replace(replaceCtx, lease, stage, from, candidate)
	cancel()
	if err != nil {
		return err
	}
	return updater.finish(ctx, from, candidate, true)
}

func versionAtMost(installed, candidate string) bool {
	a, errA := semver.Parse(installed)
	b, errB := semver.Parse(candidate)
	if errA != nil || errB != nil {
		return false
	}
	return semver.Compare(a, b) <= 0
}
