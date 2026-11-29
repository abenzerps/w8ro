// Package update applies authenticated product channels using the local lifecycle engine.
package update

import (
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/abenzerps/w8ro/internal/lifecycle"
	"github.com/abenzerps/w8ro/internal/localfs"
	"github.com/abenzerps/w8ro/internal/productchannel"
	w8runtime "github.com/abenzerps/w8ro/internal/runtime"
	"github.com/abenzerps/w8ro/internal/version"
)

// Channel follows the embedded release, including after an rc-to-stable update.
func Channel() string {
	if strings.Contains(version.Product(), "-") {
		return "rc"
	}
	return "stable"
}

type Error struct {
	Code  string
	cause error
}

func (err *Error) Error() string { return err.Code }
func (err *Error) Unwrap() error { return err.cause }
func failure(code string) error  { return &Error{Code: code} }

func ErrorCode(err error) string {
	if err == nil {
		return ""
	}
	if code, ok := lifecycle.InstallAdmissionCode(err); ok {
		return code
	}
	var typed *Error
	if errors.As(err, &typed) {
		return typed.Code
	}
	if errors.Is(err, context.Canceled) {
		return "interrupted"
	}
	return lifecycle.ErrorCode(err)
}

func channelFailure(rejected productchannel.Rejection) error {
	if rejected == productchannel.ClockSkew {
		return failure("clock_skew")
	}
	return failure("channel_" + string(rejected))
}

func filesystemFailure(err error) error {
	if errors.Is(err, context.Canceled) {
		return err
	}
	if errors.Is(err, syscall.ENOSPC) {
		return failure("disk_full")
	}
	return &Error{Code: "permission_denied", cause: err}
}

// Updater's ports are explicit composition inputs, never environment overrides.
type Updater struct {
	Home, Version, Platform string
	UID                     int
	PlatformAdmission       func(context.Context) error
	Admission               func(context.Context) error
	Engine                  lifecycle.Replacement
	Do                      func(*http.Request) (*http.Response, error)
	Now                     func() time.Time
	Run                     func(context.Context, string, []string) ([]byte, int, error)
	Emit                    func(lifecycle.Event)
	Versions                func(string, string)
	Progress                func(int64, int64)
}

func (updater *Updater) emit(kind, text string) {
	if updater.Emit != nil {
		updater.Emit(lifecycle.Event{Kind: kind, Text: text})
	}
}

func (updater *Updater) Update(ctx context.Context, check bool) (result error) {
	if done, err := updater.admit(ctx, check); done || err != nil {
		return err
	}
	if check {
		return updater.check(ctx)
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
	if _, err := updater.recover(ctx, lease); err != nil {
		return err
	}
	engine := &updater.Engine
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
	channel, decision, err := updater.decide(ctx, identity, digest)
	if err != nil {
		return err
	}
	if decision.Status != productchannel.Available {
		updater.presentDecision(identity, channel, decision, false)
		if decision.Status == productchannel.DevelopmentBuild {
			return nil
		}
		return updater.saveWithNow(ctx, channel, updater.Now)
	}
	if updater.Versions != nil {
		updater.Versions(identity.Version, channel.Version())
	}
	updater.warnings(identity, channel, decision)
	artifact, ok := channel.Artifact(strings.ReplaceAll(updater.Platform, "/", "-"))
	if !ok {
		return failure("unsupported_platform")
	}
	if err := localfs.CheckLifecycle(ctx, updater.Home, artifact.Size); err != nil {
		return filesystemFailure(err)
	}
	updater.emit("download", "Downloading "+channel.Version())
	stage, err := updater.download(ctx, lease, artifact)
	if err != nil {
		updater.kept(ctx, identity.Version)
		return err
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
	updater.emit("downloaded", "Downloaded "+channel.Version()+" ("+updater.Platform+") · SHA-256 verified")
	candidate, err := updater.candidate(ctx, lease, stage, channel.Version())
	if err != nil {
		return err
	}
	// Recheck after acquisition; post-commit save reuses this verified timestamp
	// so a replacement crossing channel expiry does not fail after committing.
	floor, err := ReadFloor(ctx, updater.Home, Channel())
	if err != nil {
		return err
	}
	verifiedAt := updater.Now()
	if _, rejected := productchannel.Verify(channel.Canonical(), Channel(), floor, verifiedAt, productchannel.PinnedKeys()); rejected != "" {
		return channelFailure(rejected)
	}
	if err := updater.Admission(ctx); err != nil {
		return lifecycle.AdmissionFailure(ctx, err)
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
	// Commit is irreversible; finish metadata even with a deferred signal.
	if err := updater.saveWithNow(context.WithoutCancel(ctx), channel, func() time.Time { return verifiedAt }); err != nil {
		return err
	}
	return updater.finish(ctx, from, candidate, false)
}

func (updater *Updater) measure(ctx context.Context, file *os.File) (lifecycle.Identity, bool, [32]byte, error) {
	identity, legacy, err := lifecycle.InspectInstalled(ctx, filepath.Join(updater.Home, ".local", "bin", "w8ro"), updater.Run)
	if err != nil {
		if ctx.Err() != nil {
			return identity, legacy, [32]byte{}, ctx.Err()
		}
		return identity, legacy, [32]byte{}, failure("installed_invalid")
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return identity, legacy, [32]byte{}, filesystemFailure(err)
	}
	hash := sha256.New()
	if _, err := io.Copy(hash, &contextReader{ctx: ctx, source: file}); err != nil {
		return identity, legacy, [32]byte{}, filesystemFailure(err)
	}
	var digest [32]byte
	copy(digest[:], hash.Sum(nil))
	return identity, legacy, digest, nil
}

type contextReader struct {
	ctx    context.Context
	source io.Reader
}

func (reader *contextReader) Read(p []byte) (int, error) {
	if err := reader.ctx.Err(); err != nil {
		return 0, err
	}
	return reader.source.Read(p)
}

func (updater *Updater) check(ctx context.Context) error {
	file, valid, raw, pending, err := localfs.ReadInstalled(ctx, updater.Home)
	if file != nil {
		defer func() { _ = file.Close() }()
	}
	if pending {
		return updater.pendingUpdate(ctx, raw, err)
	}
	if err != nil {
		return filesystemFailure(err)
	}
	if file == nil {
		return failure("not_installed")
	}
	if !valid {
		return failure("installed_invalid")
	}
	identity, _, digest, err := updater.measure(ctx, file)
	if err != nil {
		return err
	}
	current, _, raw, pending, err := localfs.ReadInstalled(ctx, updater.Home)
	if current != nil {
		defer func() { _ = current.Close() }()
	}
	if pending {
		return updater.pendingUpdate(ctx, raw, err)
	}
	if err != nil || current == nil {
		return failure("permission_denied")
	}
	before, err := file.Stat()
	if err != nil {
		return filesystemFailure(err)
	}
	after, err := current.Stat()
	if err != nil || !os.SameFile(before, after) {
		return failure("permission_denied")
	}
	channel, decision, err := updater.decide(ctx, identity, digest)
	if err != nil {
		return err
	}
	updater.presentDecision(identity, channel, decision, true)
	return nil
}

func (updater *Updater) pendingUpdate(ctx context.Context, raw []byte, readErr error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if readErr != nil || lifecycle.ValidateUpdateTransaction(raw, updater.Platform) != nil {
		return failure("recovery_required")
	}
	return failure("update_pending")
}

func (updater *Updater) decide(ctx context.Context, identity lifecycle.Identity, digest [32]byte) (productchannel.Verified, productchannel.Decision, error) {
	if identity.Version == version.DevelopmentVersion {
		return productchannel.Verified{}, productchannel.Decision{Status: productchannel.DevelopmentBuild}, nil
	}
	channel, _, err := updater.readChannel(ctx)
	if err != nil {
		return channel, productchannel.Decision{}, err
	}
	decision, err := productchannel.Decide(identity.Version, digest, strings.ReplaceAll(updater.Platform, "/", "-"), channel)
	if err != nil {
		return channel, decision, failure("channel_invalid")
	}
	return channel, decision, nil
}

func (updater *Updater) saveWithNow(ctx context.Context, channel productchannel.Verified, now func() time.Time) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	return SaveChannel(ctx, updater.Home, Channel(), channel, now)
}

func (updater *Updater) candidate(ctx context.Context, lease *localfs.LifecycleLease, stage *localfs.LifecycleStage, expected string) (lifecycle.Identity, error) {
	file, err := lease.StageFile(ctx, stage)
	if err != nil {
		return lifecycle.Identity{}, filesystemFailure(err)
	}
	err = lifecycle.CheckPlatform(file, updater.Platform)
	_ = file.Close()
	if err != nil {
		return lifecycle.Identity{}, err
	}
	identity, err := lifecycle.InspectCandidate(ctx, filepath.Join(updater.Home, ".local", "bin", stage.Name), updater.Run)
	if err != nil || identity.Version != expected {
		if ctx.Err() != nil {
			return identity, ctx.Err()
		}
		return identity, failure("candidate_invalid")
	}
	return identity, nil
}

func (updater *Updater) download(ctx context.Context, lease *localfs.LifecycleLease, artifact productchannel.Artifact) (*localfs.LifecycleStage, error) {
	downloadCtx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	response, err := updater.response(downloadCtx, artifact.URL, "download_failed")
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}
	defer func() { _ = response.Body.Close() }()
	if response.ContentLength >= 0 && response.ContentLength != artifact.Size {
		return nil, failure("download_failed")
	}
	progress, finish := watchDownload(cancel)
	defer finish()
	reader := &downloadReader{reader: response.Body, progress: progress, emit: func(done int64) {
		if updater.Progress != nil {
			updater.Progress(done, artifact.Size)
		}
	}}
	stage, err := lease.CreateDownloadedStage(downloadCtx, reader, artifact.Size, artifact.SHA256)
	if err == nil {
		return stage, nil
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return nil, classifyDownloadError(err)
}

type downloadErrorInspection struct {
	checksumMismatch bool
	hasFilesystem    bool
	diskFull         bool
}

func classifyDownloadError(err error) error {
	info := inspectDownloadError(err)
	if info.checksumMismatch {
		return failure("checksum_mismatch")
	}
	if info.hasFilesystem {
		if info.diskFull {
			return failure("disk_full")
		}
		return &Error{Code: "permission_denied", cause: err}
	}
	return failure("download_failed")
}

func inspectDownloadError(err error) downloadErrorInspection {
	if err == nil {
		return downloadErrorInspection{}
	}
	if err == localfs.ErrDownloadChecksum { //nolint:errorlint // Recursive traversal visits each unwrapped node without panicking on typed-nil pointers.
		return downloadErrorInspection{checksumMismatch: true}
	}
	switch typed := err.(type) { //nolint:errorlint // Recursive traversal inspects each node so CodeCanceled, downloadSourceError, and typed-nil pointers are handled safely.
	case *downloadSourceError:
		return downloadErrorInspection{}
	case *localfs.Error:
		if typed == nil {
			return downloadErrorInspection{}
		}
		inner := inspectDownloadError(typed.Unwrap())
		if typed.Code() != localfs.CodeCanceled {
			inner.hasFilesystem = true
		}
		return inner
	case *os.PathError:
		if typed == nil {
			return downloadErrorInspection{}
		}
		inner := inspectDownloadError(typed.Unwrap())
		inner.hasFilesystem = true
		return inner
	case *os.SyscallError:
		if typed == nil {
			return downloadErrorInspection{}
		}
		return inspectDownloadError(typed.Unwrap())
	case syscall.Errno:
		return downloadErrorInspection{
			hasFilesystem: true,
			diskFull:      typed == syscall.ENOSPC,
		}
	}
	if multi, ok := err.(interface{ Unwrap() []error }); ok {
		var combined downloadErrorInspection
		for _, child := range multi.Unwrap() {
			childInfo := inspectDownloadError(child)
			combined.checksumMismatch = combined.checksumMismatch || childInfo.checksumMismatch
			combined.hasFilesystem = combined.hasFilesystem || childInfo.hasFilesystem
			combined.diskFull = combined.diskFull || childInfo.diskFull
		}
		return combined
	}
	if single, ok := err.(interface{ Unwrap() error }); ok {
		return inspectDownloadError(single.Unwrap())
	}
	return downloadErrorInspection{}
}

func (updater *Updater) presentDecision(identity lifecycle.Identity, channel productchannel.Verified, decision productchannel.Decision, check bool) {
	if updater.Versions != nil {
		updater.Versions(identity.Version, "")
	}
	switch decision.Status {
	case productchannel.DevelopmentBuild:
		updater.emit("done", "This is a development build; updates are disabled.")
	case productchannel.Available:
		updater.emit("warning", "Update available: "+identity.Version+" → "+channel.Version())
		updater.warnings(identity, channel, decision)
		if check {
			updater.emit("next", "run 'w8ro update' to upgrade.")
		}
	default:
		updater.emit("done", "Up to date (latest: "+channel.Version()+")")
		updater.warnings(identity, channel, decision)
		updater.emit("next", "nothing to do.")
	}
}

func (updater *Updater) warnings(identity lifecycle.Identity, channel productchannel.Verified, decision productchannel.Decision) {
	if decision.BelowMinimum {
		updater.emit("warning", identity.Version+" is below the minimum supported version "+channel.MinimumVersion())
	}
	for _, notice := range channel.Notices() {
		updater.emit("warning", notice)
	}
	if notes := channel.NotesURL(); notes != "" {
		runes := []rune(notes)
		if len(runes) > 200 {
			runes = runes[:200]
		}
		updater.emit("detail", "Release notes: "+string(runes))
	}
}

func (updater *Updater) kept(ctx context.Context, installed string) {
	text := "Kept " + installed
	if updater.Engine.Service != nil {
		status, err := updater.Engine.Service.Status(ctx)
		if err == nil && status.Lifecycle == w8runtime.StatusInstalledLoadedRunning {
			text += " and left the background service running"
		}
	}
	updater.emit("kept", text)
}

func (updater *Updater) admit(ctx context.Context, check bool) (bool, error) {
	if updater.Version == version.DevelopmentVersion {
		updater.emit("done", "This is a development build; updates are disabled.")
		return true, nil
	}
	if updater.UID == 0 {
		return false, failure("root_refused")
	}
	if updater.Now == nil {
		updater.Now = time.Now
	}
	if updater.PlatformAdmission == nil {
		return false, failure("unsupported_platform")
	}
	if err := updater.PlatformAdmission(ctx); err != nil {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		var known *lifecycle.Error
		if errors.As(err, &known) {
			return false, err
		}
		return false, failure("unsupported_platform")
	}
	installed, valid, raw, pending, err := localfs.ReadInstalled(ctx, updater.Home)
	if installed != nil {
		_ = installed.Close()
	}
	if err != nil {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		if pending {
			return false, failure("recovery_required")
		}
		return false, filesystemFailure(err)
	}
	if pending && check {
		return false, updater.pendingUpdate(ctx, raw, nil)
	}
	if installed == nil && !pending {
		return false, failure("not_installed")
	}
	if installed != nil && !valid && !pending {
		return false, failure("installed_invalid")
	}
	return false, nil
}

type recoveryOutcome struct {
	result                        lifecycle.RecoveryResult
	orphanedCommitMatchedPrevious bool
}

func (updater *Updater) recover(ctx context.Context, lease *localfs.LifecycleLease) (recoveryOutcome, error) {
	engine := &updater.Engine
	engine.Home, engine.Platform, engine.Now, engine.Emit = updater.Home, updater.Platform, updater.Now, updater.Emit
	if engine.Wait == nil {
		engine.Wait = lifecycle.Wait
	}
	if engine.Service == nil || engine.Probe == nil || updater.Admission == nil {
		return recoveryOutcome{}, failure("candidate_invalid")
	}
	recoverCtx, recoverCancel := context.WithTimeout(ctx, 120*time.Second)
	rec, err := engine.Recover(recoverCtx, lease)
	recoverCancel()
	if err != nil {
		return recoveryOutcome{result: rec}, err
	}
	orphanedMatched := !rec.Recovered && lease.OrphanedCommitMatchesPrevious(ctx)
	if err := lease.Cleanup(ctx, updater.Now(), ""); err != nil {
		return recoveryOutcome{result: rec, orphanedCommitMatchedPrevious: orphanedMatched}, filesystemFailure(err)
	}
	return recoveryOutcome{result: rec, orphanedCommitMatchedPrevious: orphanedMatched}, nil
}

func (updater *Updater) finish(ctx context.Context, from lifecycle.ReplacementFrom, candidate lifecycle.Identity, rollback bool) error {
	statusCtx, statusCancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer statusCancel()
	status, err := updater.Engine.Service.Status(statusCtx)
	if err != nil {
		return failure("service_failed")
	}
	if status.Lifecycle == w8runtime.StatusInstalledLoadedRunning {
		label := "w8ro.service"
		if updater.Platform == "darwin/arm64" {
			label = "com.w8ro.gateway"
		}
		verb := "Background service running"
		if from.Prior.Lifecycle == w8runtime.StatusInstalledLoadedRunning {
			verb = "Restarted background service"
		}
		updater.emit("done", verb+" ("+label+")")
		updater.emit("done", "Health check passed (version "+candidate.Version+", serving)")
	} else if rollback {
		text := "Background service is not installed"
		switch status.Lifecycle {
		case w8runtime.StatusInstalledLoadedNotRunning:
			text = "Background service is loaded"
		case w8runtime.StatusInstalledNotLoaded:
			text = "Background service is not loaded"
		}
		updater.emit("done", text)
	}
	updater.emit("next", "nothing to do.")
	return nil
}
