package localfs

import (
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"os"
)

// ReadInstalled opens only the canonical executable and detects pending recovery.
// It never creates directories, takes a lock, or cleans up lifecycle files.
// The caller owns the returned descriptor, including when recovery is pending.
// Raw transaction bytes are bounded and sealed, but require lifecycle decoding.
func ReadInstalled(ctx context.Context, home string) (file *os.File, valid bool, raw []byte, pending bool, err error) {
	lease, err := openLifecycle(ctx, home, false)
	if err != nil {
		return nil, false, nil, false, err
	}
	defer func() { _ = lease.Close() }()
	// An absent .local or bin leaves the read-only chain incomplete.
	if lease.homeIndex < 0 || len(lease.chain) != lease.homeIndex+3 {
		return nil, false, nil, false, nil
	}
	raw, pending, err = lease.ReadTransaction(ctx)
	if err != nil {
		return nil, false, nil, true, err
	}
	file, valid, err = lease.OpenInstalled(ctx)
	return file, valid, raw, pending, err
}

// ErrDownloadSize means the response did not match the signed byte count.
var ErrDownloadSize = errors.New("download size mismatch")

// ErrDownloadChecksum means exact-sized downloaded bytes failed authentication.
var ErrDownloadChecksum = errors.New("download checksum mismatch")

// CreateDownloadedStage copies bounded network bytes into a private stage and
// authenticates them before making the stage executable. No partial stage escapes.
func (lease *LifecycleLease) CreateDownloadedStage(ctx context.Context, source io.Reader, size int64, digest [32]byte) (_ *LifecycleStage, result error) {
	if source == nil || size < 1 || size > 128<<20 {
		return nil, localError(CodeInvalidArgument, nil)
	}
	if err := lease.validate(ctx); err != nil {
		return nil, err
	}
	if err := lease.checkCapacity(size); err != nil {
		return nil, err
	}
	stage, file, err := lease.openNewStage(ctx)
	if err != nil {
		return nil, err
	}
	defer func() {
		_ = file.Close()
		if result != nil {
			if removeErr := lease.RemoveStage(context.WithoutCancel(ctx), stage); removeErr != nil {
				result = errors.Join(result, removeErr)
			}
		}
	}()
	hash := sha256.New()
	written, err := io.Copy(io.MultiWriter(file, hash), io.LimitReader(lifecycleReader{ctx, source}, size+1))
	if err != nil {
		return nil, err
	}
	if written != size {
		return nil, ErrDownloadSize
	}
	if !equalDigest(digest, hash.Sum(nil)) {
		return nil, ErrDownloadChecksum
	}
	stage.Size, stage.SHA256 = size, digest
	if err := lease.sealStage(ctx, stage, file, true); err != nil {
		return nil, err
	}
	return stage, nil
}

// CreateRollbackStage copies only the admitted private previous file. A nil
// stage means the copy is absent or identical to the installed executable.
// The previous inode, mode and contents are never modified.
func (lease *LifecycleLease) CreateRollbackStage(ctx context.Context, installedDigest [32]byte) (_ *LifecycleStage, result error) {
	file, err := lease.openTransactionFile(ctx, previousName)
	if err != nil || file == nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	if err := lease.sealTransactionFile(ctx, file, previousName); err != nil {
		return nil, err
	}
	hash := sha256.New()
	if _, err := io.Copy(hash, lifecycleReader{ctx, file}); err != nil {
		return nil, err
	}
	var digest [32]byte
	copy(digest[:], hash.Sum(nil))
	if err := lease.sealTransactionFile(ctx, file, previousName); err != nil {
		return nil, err
	}
	if digest == installedDigest {
		return nil, nil
	}
	stage, err := lease.CreateStage(ctx, file)
	if err != nil {
		return nil, err
	}
	defer func() {
		if result != nil {
			result = errors.Join(result, lease.RemoveStage(context.WithoutCancel(ctx), stage))
		}
	}()
	if err := lease.sealTransactionFile(ctx, file, previousName); err != nil {
		return nil, err
	}
	if stage.SHA256 != digest {
		return nil, localError(CodeRaced, nil)
	}
	return stage, nil
}
