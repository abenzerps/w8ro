package localfs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"strings"

	"golang.org/x/sys/unix"
)

const transactionName = ".w8ro.txn"
const previousName = ".w8ro.previous"
const previousNewName = ".w8ro.previous.new"
const transactionLimit = 16 << 10

// openTransactionFile admits only the lifecycle's fixed private-file namespace.
func (lease *LifecycleLease) openTransactionFile(ctx context.Context, name string) (*os.File, error) {
	if name != transactionName && name != previousName && name != previousNewName && !transactionTemporary(name) && !lifecycleLingerName(name) {
		return nil, localError(CodeInvalidArgument, nil)
	}
	if err := lease.validate(ctx); err != nil {
		return nil, err
	}
	meta, absent, err := metadataAt(ctx, lease.binFD(), name)
	if err != nil || absent {
		return nil, err
	}
	mode := meta.mode & 07777
	if !isOwnedSingleRegular(meta) || (mode != 0600 && (name != previousNewName || mode != 0700)) {
		return nil, localError(CodeTargetUnsafe, nil)
	}
	fd, err := openAt(ctx, lease.binFD(), name, openFileFlags)
	if err != nil {
		return nil, err
	}
	opened, err := metadataForFD(ctx, fd)
	if err != nil || !sameMetadata(meta, opened) || lifecycleACL(ctx, fd, false) != nil {
		closeDescriptor(fd)
		return nil, localError(CodeRaced, err)
	}
	return os.NewFile(uintptr(fd), name), nil
}

func (lease *LifecycleLease) sealTransactionFile(ctx context.Context, file *os.File, name string) error {
	if err := lease.validate(ctx); err != nil {
		return err
	}
	opened, err := metadataForFD(ctx, int(file.Fd()))
	current, absent, pathErr := metadataAt(ctx, lease.binFD(), name)
	if err != nil || pathErr != nil || absent || !sameMetadata(opened, current) || !isOwnedSingleRegular(opened) || (opened.mode&07777 != 0600 && (name != previousNewName || opened.mode&07777 != 0700)) || lifecycleACL(ctx, int(file.Fd()), false) != nil {
		return localError(CodeRaced, errors.Join(err, pathErr))
	}
	return nil
}

// ReadTransaction performs no cleanup, including on invalid or unreadable input.
func (lease *LifecycleLease) ReadTransaction(ctx context.Context) ([]byte, bool, error) {
	file, err := lease.openTransactionFile(ctx, transactionName)
	if err != nil || file == nil {
		return nil, false, err
	}
	defer func() { _ = file.Close() }()
	raw, err := io.ReadAll(io.LimitReader(lifecycleReader{ctx, file}, transactionLimit+1))
	if err != nil {
		return nil, true, err
	}
	if len(raw) > transactionLimit {
		return nil, true, localError(CodeTooLarge, nil)
	}
	if err := lease.sealTransactionFile(ctx, file, transactionName); err != nil {
		return nil, true, err
	}
	return raw, true, nil
}

// WriteTransaction returns whether rename published the record, even if sync fails.
func (lease *LifecycleLease) WriteTransaction(ctx context.Context, raw []byte) (bool, error) {
	return lease.writePrivateLifecycleFile(ctx, transactionName, raw)
}

func (lease *LifecycleLease) writePrivateLifecycleFile(ctx context.Context, target string, raw []byte) (bool, error) {
	return lease.writePrivateLifecycleFileWithSync(ctx, target, raw, syncLifecycleDescriptor)
}

func (lease *LifecycleLease) writePrivateLifecycleFileWithSync(ctx context.Context, target string, raw []byte, sync func(int) error) (bool, error) {
	if len(raw) == 0 || len(raw) > transactionLimit {
		return false, localError(CodeInvalidArgument, nil)
	}
	if err := lease.validate(ctx); err != nil {
		return false, err
	}
	if _, absent, err := metadataAt(ctx, lease.binFD(), target); err != nil || !absent {
		return false, localError(CodeTargetUnsafe, err)
	}
	ops := newMutationOperationsWithSync(sync)
	var random [16]byte
	if err := ops.random(random[:]); err != nil {
		return false, err
	}
	name := "." + transactionName + ".tmp-" + hex.EncodeToString(random[:])
	fd, err := openAtMode(ctx, lease.binFD(), name, temporaryOpenFlags, 0600)
	if err != nil {
		return false, err
	}
	file := os.NewFile(uintptr(fd), name)
	defer func() { _ = file.Close() }()
	if err := unix.Fchmod(fd, 0600); err != nil {
		return false, err
	}
	// A failed write intentionally leaves an admitted temp for the next no-record cleanup.
	if err := lease.sealTransactionFile(ctx, file, name); err != nil {
		return false, err
	}
	if err := writeFull(ctx, ops.write, fd, raw); err != nil {
		return false, err
	}
	if err := ops.sync(fd); err != nil {
		return false, err
	}
	if err := lease.sealTransactionFile(ctx, file, name); err != nil {
		return false, err
	}
	if _, absent, err := metadataAt(ctx, lease.binFD(), target); err != nil || !absent {
		return false, localError(CodeRaced, err)
	}
	if err := ops.rename(lease.binFD(), name, lease.binFD(), target); err != nil {
		// An interrupted rename can have completed; bind the observed inode before deciding.
		if errors.Is(err, unix.EINTR) && lease.sealTransactionFile(context.WithoutCancel(ctx), file, target) == nil {
			return true, ops.sync(lease.binFD())
		}
		return false, err
	}
	return true, ops.sync(lease.binFD())
}

func (lease *LifecycleLease) removeTransactionFile(ctx context.Context, name string) (bool, error) {
	file, err := lease.openTransactionFile(ctx, name)
	if err != nil || file == nil {
		return false, err
	}
	defer func() { _ = file.Close() }()
	if err := lease.sealTransactionFile(ctx, file, name); err != nil {
		return false, err
	}
	if err := unix.Unlinkat(lease.binFD(), name, 0); err != nil {
		if !errors.Is(err, unix.EINTR) {
			return false, err
		}
		_, absent, inspectErr := metadataAt(context.WithoutCancel(ctx), lease.binFD(), name)
		if inspectErr != nil || !absent {
			return false, localError(CodeDurability, errors.Join(err, inspectErr))
		}
	}
	return true, syncLifecycleDescriptor(lease.binFD())
}

// RemoveTransaction is the commit boundary: removed remains true on sync failure.
func (lease *LifecycleLease) RemoveTransaction(ctx context.Context) (bool, error) {
	return lease.removeTransactionFile(ctx, transactionName)
}

// PreparePrevious publishes a complete private byte copy without touching previous.
func (lease *LifecycleLease) PreparePrevious(ctx context.Context, source *os.File, digest [32]byte, checkpoint func(string) error) error {
	stage, err := lease.createStage(ctx, source, false, checkpoint)
	if err != nil {
		return err
	}
	if stage.SHA256 != digest {
		return localError(CodeRaced, nil)
	}
	if err := lease.checkStage(ctx, stage); err != nil {
		return err
	}
	if _, absent, err := metadataAt(ctx, lease.binFD(), previousNewName); err != nil || !absent {
		return localError(CodeTargetUnsafe, err)
	}
	if err := unix.Renameat(lease.binFD(), stage.Name, lease.binFD(), previousNewName); err != nil {
		return err
	}
	return syncLifecycleDescriptor(lease.binFD())
}

func transactionDigest(ctx context.Context, file *os.File) ([32]byte, error) {
	hash := sha256.New()
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return [32]byte{}, err
	}
	if _, err := io.Copy(hash, lifecycleReader{ctx, file}); err != nil {
		return [32]byte{}, err
	}
	var result [32]byte
	copy(result[:], hash.Sum(nil))
	return result, nil
}

// PreviousMatches reports whether the existing .w8ro.previous file is a valid
// private transaction copy whose SHA-256 equals expected. Read-only and
// fail-closed: missing, symlink, bad mode, ACL, race or digest mismatch return false.
func (lease *LifecycleLease) PreviousMatches(ctx context.Context, expected [32]byte) bool {
	file, err := lease.openTransactionFile(ctx, previousName)
	if err != nil || file == nil {
		return false
	}
	defer func() { _ = file.Close() }()
	digest, err := transactionDigest(ctx, file)
	if err != nil || digest != expected {
		return false
	}
	return lease.sealTransactionFile(ctx, file, previousName) == nil
}

// OrphanedCommitMatchesPrevious reports whether there is no transaction record,
// .w8ro.previous.new is a valid pending copy differing from the installed binary,
// and .w8ro.previous currently matches the installed binary. Read-only and fail-closed.
func (lease *LifecycleLease) OrphanedCommitMatchesPrevious(ctx context.Context) bool {
	if _, absent, err := metadataAt(ctx, lease.binFD(), transactionName); err != nil || !absent {
		return false
	}
	prevNew, err := lease.openTransactionFile(ctx, previousNewName)
	if err != nil || prevNew == nil {
		return false
	}
	defer func() { _ = prevNew.Close() }()
	installed, valid, err := lease.OpenInstalled(ctx)
	if err != nil || installed == nil || !valid {
		if installed != nil {
			_ = installed.Close()
		}
		return false
	}
	defer func() { _ = installed.Close() }()
	prevNewDigest, err := transactionDigest(ctx, prevNew)
	if err != nil || lease.sealTransactionFile(ctx, prevNew, previousNewName) != nil {
		return false
	}
	installedDigest, err := transactionDigest(ctx, installed)
	if err != nil || lease.VerifyInstalled(ctx, installedDigest) != nil {
		return false
	}
	if prevNewDigest == installedDigest {
		return false
	}
	return lease.PreviousMatches(ctx, installedDigest)
}

// VerifyPrevious admits the rollback source without changing anything.
func (lease *LifecycleLease) VerifyPrevious(ctx context.Context, expected [32]byte) error {
	file, err := lease.openVerifiedPrevious(ctx, expected)
	if file != nil {
		_ = file.Close()
	}
	return err
}

func (lease *LifecycleLease) openVerifiedPrevious(ctx context.Context, expected [32]byte) (*os.File, error) {
	file, err := lease.openTransactionFile(ctx, previousNewName)
	if err != nil {
		return nil, err
	}
	if file == nil {
		return nil, localError(CodeTargetUnsafe, nil)
	}
	digest, err := transactionDigest(ctx, file)
	if err == nil && digest != expected {
		err = localError(CodeRaced, nil)
	}
	if err == nil {
		err = lease.sealTransactionFile(ctx, file, previousNewName)
	}
	if err != nil {
		_ = file.Close()
		return nil, err
	}
	return file, nil
}

// RestorePrevious atomically replaces the executable; no in-place executable write occurs.
func (lease *LifecycleLease) RestorePrevious(ctx context.Context, expected [32]byte) error {
	file, err := lease.openVerifiedPrevious(ctx, expected)
	if err != nil {
		return err
	}
	if file == nil {
		return localError(CodeTargetUnsafe, nil)
	}
	defer func() { _ = file.Close() }()
	if err := unix.Fchmod(int(file.Fd()), 0700); err != nil {
		return err
	}
	if err := syncLifecycleDescriptor(int(file.Fd())); err != nil {
		return err
	}
	if err := lease.sealTransactionFile(ctx, file, previousNewName); err != nil {
		return err
	}
	current, _, err := lease.OpenInstalled(ctx)
	if err != nil {
		return err
	}
	if current == nil {
		return localError(CodeTargetUnsafe, nil)
	}
	defer func() { _ = current.Close() }()
	if err := unix.Renameat(lease.binFD(), previousNewName, lease.binFD(), "w8ro"); err != nil {
		return err
	}
	return syncLifecycleDescriptor(lease.binFD())
}

// DiscardPrevious removes only the operation's copy, never the committed previous.
func (lease *LifecycleLease) DiscardPrevious(ctx context.Context) error {
	_, err := lease.removeTransactionFile(ctx, previousNewName)
	return err
}

// RemoveRecordedStage rejects arbitrary names from a transaction before any unlink.
func (lease *LifecycleLease) RemoveRecordedStage(ctx context.Context, name string) error {
	if !LifecycleStageName(name) {
		return localError(CodeInvalidArgument, nil)
	}
	meta, absent, err := metadataAt(ctx, lease.binFD(), name)
	if err != nil || absent {
		return err
	}
	if !isOwnedSingleRegular(meta) || (meta.mode&07777 != 0600 && meta.mode&07777 != 0700) {
		return localError(CodeTargetUnsafe, nil)
	}
	fd, err := openAt(ctx, lease.binFD(), name, openFileFlags)
	if err != nil {
		return err
	}
	defer closeDescriptor(fd)
	opened, err := metadataForFD(ctx, fd)
	if err != nil || !sameMetadata(meta, opened) || lifecycleACL(ctx, fd, false) != nil {
		return localError(CodeRaced, err)
	}
	return lease.RemoveStage(ctx, &LifecycleStage{Name: name, metadata: meta})
}

// FinishPrevious is legal only after journal removal. It also completes orphaned commits.
func (lease *LifecycleLease) FinishPrevious(ctx context.Context) error {
	if _, absent, err := metadataAt(ctx, lease.binFD(), transactionName); err != nil || !absent {
		return localError(CodeTargetUnsafe, err)
	}
	file, err := lease.openTransactionFile(ctx, previousNewName)
	if err != nil || file == nil {
		return err
	}
	defer func() { _ = file.Close() }()
	installed, valid, err := lease.OpenInstalled(ctx)
	if err != nil {
		return err
	}
	if installed == nil || !valid {
		if installed != nil {
			_ = installed.Close()
		}
		return localError(CodeTargetUnsafe, nil)
	}
	defer func() { _ = installed.Close() }()
	left, err := transactionDigest(ctx, file)
	if err != nil {
		return err
	}
	right, err := transactionDigest(ctx, installed)
	if err != nil {
		return err
	}
	if err := lease.VerifyInstalled(ctx, right); err != nil {
		return err
	}
	if left == right {
		return lease.DiscardPrevious(ctx)
	}
	previous, err := lease.openTransactionFile(ctx, previousName)
	if err != nil {
		return err
	}
	if previous != nil {
		defer func() { _ = previous.Close() }()
	}
	if err := unix.Fchmod(int(file.Fd()), 0600); err != nil {
		return err
	}
	if err := syncLifecycleDescriptor(int(file.Fd())); err != nil {
		return err
	}
	if err := lease.sealTransactionFile(ctx, file, previousNewName); err != nil {
		return err
	}
	if err := unix.Renameat(lease.binFD(), previousNewName, lease.binFD(), previousName); err != nil {
		return err
	}
	return syncLifecycleDescriptor(lease.binFD())
}

func LifecycleStageName(name string) bool {
	return strings.HasPrefix(name, ".w8ro.stage.") && lifecycleHex(strings.TrimPrefix(name, ".w8ro.stage."))
}
func lifecycleHex(value string) bool {
	if len(value) != 32 {
		return false
	}
	for _, c := range value {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}
func transactionTemporary(name string) bool {
	return strings.HasPrefix(name, "..w8ro.txn.tmp-") && lifecycleHex(strings.TrimPrefix(name, "..w8ro.txn.tmp-"))
}

func (lease *LifecycleLease) cleanupTransactionTemporaries(ctx context.Context) error {
	match := func(name string) (bool, error) {
		return transactionTemporary(name), nil
	}
	names, err := readLifecycleDirectoryNames(ctx, lease.binFD(), match, maxOwnedLifecycleArtifacts)
	if err != nil {
		return err
	}
	for _, name := range names {
		if _, err := lease.removeTransactionFile(ctx, name); err != nil {
			return err
		}
	}
	return nil
}
