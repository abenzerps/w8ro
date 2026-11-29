package lifecycle

import (
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/abenzerps/w8ro/internal/fsperm"
	"github.com/abenzerps/w8ro/internal/localfs"
	w8runtime "github.com/abenzerps/w8ro/internal/runtime"
)

func (installer *Installer) Install(ctx context.Context) (result error) {
	if installer.UID == 0 {
		return failure("root_refused")
	}
	ctx, _ = fsperm.ForOperation(ctx, uint32(os.Geteuid())) //nolint:gosec // The supported OS effective UID is nonnegative and fits the native uint32 UID.
	if err := installer.admitInstall(ctx); err != nil {
		return err
	}
	runCandidate := installer.Run
	runInstalled := installer.Run
	if runCandidate == nil {
		runCandidate = runCandidateIdentity
		runInstalled = RunIdentity
	}
	if installer.Now == nil {
		installer.Now = time.Now
	}
	if installer.Wait == nil {
		installer.Wait = Wait
	}
	source, err := os.Open(installer.Source)
	if err != nil {
		return failure("candidate_invalid")
	}
	defer func() { _ = source.Close() }()
	bootstrap, err := installer.admitInstallSource(ctx, source)
	if err != nil {
		return err
	}
	lease, err := Acquire(ctx, installer.Home)
	if err != nil {
		return err
	}
	defer func() {
		if err := lease.Close(); result == nil && err != nil {
			result = filesystemFailure(err)
		}
	}()
	engine := installer.replacement()
	if _, err := engine.Recover(ctx, lease); err != nil {
		return err
	}
	if err := lease.Cleanup(ctx, installer.Now(), bootstrap); err != nil {
		return filesystemFailure(err)
	}
	stage, err := lease.CreateStage(ctx, source)
	if err != nil {
		return filesystemFailure(err)
	}
	defer func() {
		if _, exists, err := lease.ReadTransaction(context.WithoutCancel(ctx)); err != nil || exists {
			return
		}
		if err := lease.RemoveStage(context.WithoutCancel(ctx), stage); result == nil && err != nil {
			result = filesystemFailure(err)
		}
	}()
	identity, err := installer.inspectInstallStage(ctx, lease, stage, source, bootstrap, runCandidate)
	if err != nil {
		return err
	}
	installed, validMetadata, err := lease.OpenInstalled(ctx)
	if err != nil {
		return filesystemFailure(err)
	}
	if installed != nil {
		defer func() { _ = installed.Close() }()
	}
	same, from, err := installer.inspectInstalledForInstall(ctx, installed, validMetadata, stage, identity, runInstalled)
	if err != nil {
		return err
	}
	if err := installer.Admission(ctx); err != nil {
		return installAdmissionFailure(ctx, err)
	}
	prior, health, err := installer.preflightService(ctx)
	if err != nil {
		return err
	}
	replaced := installed != nil && !same
	if replaced {
		from.Prior = prior
		if err := engine.Replace(ctx, lease, stage, from, identity); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		prior, health, err = installer.preflightService(ctx)
		if err != nil {
			return &Error{Code: "service_failed", Cause: err}
		}
	} else if installed == nil || !validMetadata {
		if err := lease.Publish(ctx, stage, installed); err != nil {
			return filesystemFailure(err)
		}
	}
	if err := lease.VerifyInstalled(ctx, stage.SHA256); err != nil {
		return filesystemFailure(err)
	}
	if same {
		installer.emit("done", "Binary already up to date at ~/.local/bin/w8ro")
	} else if !replaced {
		installer.emit("done", "Installed binary to ~/.local/bin/w8ro")
	}
	return installer.finishInstall(ctx, lease, stage.SHA256, prior, health)
}

func (installer *Installer) admitInstall(ctx context.Context) error {
	if err := localfs.CheckLifecycle(ctx, installer.Home, 0); err != nil {
		return filesystemFailure(err)
	}
	if installer.PlatformAdmission == nil {
		return failure("unsupported_platform")
	}
	if err := installer.PlatformAdmission(ctx); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var typed *Error
		if errors.As(err, &typed) {
			return err
		}
		return failure("unsupported_platform")
	}
	if installer.Service == nil || installer.Admission == nil || installer.Probe == nil || !validIdentity(installer.Candidate) {
		return failure("candidate_invalid")
	}
	return nil
}

func (installer *Installer) admitInstallSource(ctx context.Context, source *os.File) (string, error) {
	info, err := source.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return "", failure("candidate_invalid")
	}
	if err := localfs.CheckLifecycle(ctx, installer.Home, info.Size()); err != nil {
		return "", filesystemFailure(err)
	}
	resolvedHome, err := localfs.ResolveLifecycleHome(ctx, installer.Home)
	if err != nil {
		return "", filesystemFailure(err)
	}
	matchesHome := func(dir string) bool {
		return dir == installer.Home || dir == resolvedHome
	}
	bootstrap := ""
	parent := filepath.Dir(installer.Source)
	if matchesHome(filepath.Dir(parent)) && strings.HasPrefix(filepath.Base(parent), ".w8ro-install.") {
		bootstrap = filepath.Base(parent)
	}
	if installer.FromBootstrap {
		if !matchesHome(filepath.Dir(parent)) || filepath.Base(installer.Source) != "w8ro" || !strings.HasPrefix(filepath.Base(parent), ".w8ro-install.") {
			return "", failure("candidate_invalid")
		}
		bootstrap = filepath.Base(parent)
	}
	return bootstrap, nil
}

func (installer *Installer) inspectInstallStage(ctx context.Context, lease *localfs.LifecycleLease, stage *localfs.LifecycleStage, source *os.File, bootstrap string, run func(context.Context, string, []string) ([]byte, int, error)) (Identity, error) {
	if installer.FromBootstrap {
		if err := lease.RemoveBootstrap(ctx, bootstrap, source); err != nil {
			return Identity{}, failure("candidate_invalid")
		}
	}
	file, err := lease.StageFile(ctx, stage)
	if err != nil {
		return Identity{}, failure("candidate_invalid")
	}
	err = CheckPlatform(file, installer.Platform)
	_ = file.Close()
	if err != nil {
		return Identity{}, err
	}
	stagePath := filepath.Join(installer.Home, ".local", "bin", stage.Name)
	identity, err := inspectCandidateIdentity(ctx, stagePath, run)
	if err != nil || identity != installer.Candidate {
		if ctx.Err() != nil {
			return Identity{}, ctx.Err()
		}
		return Identity{}, failure("candidate_invalid")
	}
	return identity, nil
}

func (installer *Installer) inspectInstalledForInstall(ctx context.Context, installed *os.File, validMetadata bool, stage *localfs.LifecycleStage, identity Identity, run func(context.Context, string, []string) ([]byte, int, error)) (bool, ReplacementFrom, error) {
	same := false
	var from ReplacementFrom
	if installed != nil {
		digest, err := installedDigest(ctx, installed)
		if err != nil {
			if ctx.Err() != nil {
				return same, from, ctx.Err()
			}
			return same, from, failure("installed_invalid")
		}
		from.SHA256 = digest
		from.File = installed
		same = digest == stage.SHA256
		if !same {
			prior, legacy, err := inspectIdentity(ctx, filepath.Join(installer.Home, ".local", "bin", "w8ro"), true, run)
			if ctx.Err() != nil {
				return same, from, ctx.Err()
			}
			if err != nil {
				return same, from, failure("installed_invalid")
			}
			if !legacy && newer(prior.Version, identity.Version) {
				installer.emit("warning", prior.Version+" is already installed; nothing changed.")
				return same, from, failure("newer_installed")
			}
			if !validMetadata {
				return same, from, failure("installed_invalid")
			}
			from.Identity, from.Legacy = prior, legacy
		}
	}
	return same, from, nil
}

func (installer *Installer) finishInstall(ctx context.Context, lease *localfs.LifecycleLease, digest [32]byte, prior w8runtime.StatusReport, health Health) error {
	installer.preparePath(ctx)
	installer.prepareBoot(ctx, lease)
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := installer.converge(ctx, prior, health); err != nil {
		if errors.Is(ctx.Err(), context.Canceled) {
			return ctx.Err()
		}
		return &Error{Code: "service_failed", Cause: err}
	}
	if err := lease.VerifyInstalled(ctx, digest); err != nil {
		return filesystemFailure(err)
	}
	return nil
}

// AdmissionFailure classifies a pre-replacement admission error into the closed
// public admission error set while preserving the underlying cause for errors.Is/As.
func AdmissionFailure(ctx context.Context, err error) error {
	return installAdmissionFailure(ctx, err)
}

func installAdmissionFailure(ctx context.Context, err error) error {
	if errors.Is(ctx.Err(), context.Canceled) {
		return ctx.Err()
	}
	code := "candidate_invalid"
	var known *Error
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		code = "runtime_uncertain"
	case errors.As(err, &known) && known != nil:
		switch known.Code {
		case "profile_unavailable", "unsupported_state", "runtime_unavailable", "runtime_uncertain":
			code = known.Code
		}
	case errors.Is(err, context.DeadlineExceeded):
		code = "runtime_uncertain"
	}
	return &installAdmissionError{code: code, cause: err}
}

func (installer *Installer) prepareBoot(ctx context.Context, lease *localfs.LifecycleLease) {
	if ctx.Err() == nil && installer.PrepareBoot != nil {
		release := deferSignals(ctx)
		installer.PrepareBoot(ctx, lease, installer.Emit)
		release()
	}
}

func filesystemFailure(err error) error {
	if errors.Is(err, context.Canceled) {
		return err
	}
	if errors.Is(err, syscall.ENOSPC) {
		return failure("disk_full")
	}
	return &Error{Code: "permission_denied", Cause: err}
}

func installedDigest(ctx context.Context, file *os.File) ([32]byte, error) {
	hash := sha256.New()
	buffer := make([]byte, 32<<10)
	for {
		if err := ctx.Err(); err != nil {
			return [32]byte{}, err
		}
		n, err := file.Read(buffer)
		if n > 0 {
			_, _ = hash.Write(buffer[:n])
		}
		if err == io.EOF {
			var digest [32]byte
			copy(digest[:], hash.Sum(nil))
			return digest, nil
		}
		if err != nil {
			return [32]byte{}, err
		}
	}
}
