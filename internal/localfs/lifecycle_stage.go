package localfs

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// LifecycleStage is a sealed, executable copy owned by its directory lease.
type LifecycleStage struct {
	Name       string
	SHA256     [32]byte
	Size       int64
	metadata   fileMetadata
	executable bool
}

type lifecycleReader struct {
	context.Context
	io.Reader
}

func (reader lifecycleReader) Read(buf []byte) (int, error) {
	if err := reader.Err(); err != nil {
		return 0, err
	}
	return reader.Reader.Read(buf)
}

const (
	lifecycleDirReadChunk      = 32
	maxOwnedLifecycleArtifacts = 256
	maxLifecycleTreeDepth      = 16
	maxLifecycleTreeEntries    = 256
)

func classifyLifecycleACLError(code Code, err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return localError(CodeCanceled, err)
	}
	return localError(code, err)
}

func (lease *LifecycleLease) openNewStage(ctx context.Context) (*LifecycleStage, *os.File, error) {
	return lease.openNewStageWithACL(ctx, lifecycleACL)
}

func (lease *LifecycleLease) openNewStageWithACL(ctx context.Context, checkACL func(context.Context, int, bool) error) (*LifecycleStage, *os.File, error) {
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return nil, nil, err
	}
	name := ".w8ro.stage." + hex.EncodeToString(random[:])
	fd, err := openAtMode(ctx, lease.binFD(), name, unix.O_RDWR|unix.O_CREAT|unix.O_EXCL|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, nil, err
	}
	file := os.NewFile(uintptr(fd), name)
	stage := &LifecycleStage{Name: name}
	meta, metaErr := metadataForFD(context.WithoutCancel(ctx), fd)
	if metaErr != nil {
		_ = file.Close()
		return nil, nil, localError(CodeTemporaryUnsafe, metaErr)
	}
	stage.metadata = meta
	if !isOwnedSingleRegular(meta) || meta.mode&0o7777 != 0o600 {
		_ = file.Close()
		return nil, nil, errors.Join(localError(CodeTemporaryUnsafe, nil), lease.RemoveStage(context.WithoutCancel(ctx), stage))
	}
	if aclErr := checkACL(ctx, fd, false); aclErr != nil {
		_ = file.Close()
		return nil, nil, errors.Join(classifyLifecycleACLError(CodeTemporaryUnsafe, aclErr), lease.RemoveStage(context.WithoutCancel(ctx), stage))
	}
	return stage, file, nil
}

func (lease *LifecycleLease) sealStage(ctx context.Context, stage *LifecycleStage, file *os.File, executable bool) error {
	return lease.sealStageWithACL(ctx, stage, file, executable, lifecycleACL)
}

func (lease *LifecycleLease) sealStageWithACL(ctx context.Context, stage *LifecycleStage, file *os.File, executable bool, checkACL func(context.Context, int, bool) error) error {
	defer func() { _ = file.Close() }()
	fd := int(file.Fd())
	if err := syncLifecycleDescriptor(fd); err != nil {
		return err
	}
	meta, err := metadataForFD(context.WithoutCancel(ctx), fd)
	if err != nil {
		return err
	}
	if !sameIdentity(meta, stage.metadata) || !isOwnedSingleRegular(meta) || meta.mode&0o7777 != 0o600 {
		return localError(CodeRaced, nil)
	}
	stage.metadata = meta
	if err := file.Close(); err != nil {
		return err
	}
	reopenFD, err := openAt(ctx, lease.binFD(), stage.Name, openFileFlags)
	if err != nil {
		return err
	}
	reopened := os.NewFile(uintptr(reopenFD), stage.Name)
	defer func() { _ = reopened.Close() }()
	reopenedMeta, err := metadataForFD(ctx, reopenFD)
	if err != nil {
		if errorCode(err) == CodeCanceled {
			return err
		}
		return localError(CodeRaced, err)
	}
	if !sameMetadata(reopenedMeta, stage.metadata) || !isOwnedSingleRegular(reopenedMeta) || reopenedMeta.mode&0o7777 != 0o600 {
		return localError(CodeRaced, nil)
	}
	if aclErr := checkACL(ctx, reopenFD, false); aclErr != nil {
		return classifyLifecycleACLError(CodeRaced, aclErr)
	}
	check := sha256.New()
	if _, err := io.Copy(check, lifecycleReader{ctx, reopened}); err != nil {
		return err
	}
	if !equalDigest(stage.SHA256, check.Sum(nil)) {
		return localError(CodeRaced, nil)
	}
	preChmodMeta, err := metadataForFD(ctx, reopenFD)
	if err != nil {
		if errorCode(err) == CodeCanceled {
			return err
		}
		return localError(CodeRaced, err)
	}
	if !sameMetadata(preChmodMeta, stage.metadata) || !isOwnedSingleRegular(preChmodMeta) || preChmodMeta.mode&0o7777 != 0o600 {
		return localError(CodeRaced, nil)
	}
	mode := uint32(0o600)
	if executable {
		mode = 0o700
	}
	if err := unix.Fchmod(reopenFD, mode); err != nil {
		return err
	}
	if err := syncLifecycleDescriptor(reopenFD); err != nil {
		return err
	}
	stage.executable = executable
	sealedMeta, err := metadataForFD(context.WithoutCancel(ctx), reopenFD)
	if err != nil {
		return err
	}
	stage.metadata = sealedMeta
	if err := reopened.Close(); err != nil {
		return err
	}
	return lease.checkStage(ctx, stage)
}

func (lease *LifecycleLease) CreateStage(ctx context.Context, source *os.File) (*LifecycleStage, error) {
	return lease.createStage(ctx, source, true, nil)
}

func (lease *LifecycleLease) createStage(ctx context.Context, source *os.File, executable bool, checkpoint func(string) error) (_ *LifecycleStage, result error) {
	if err := lease.validate(ctx); err != nil {
		return nil, err
	}
	info, err := source.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, localError(CodeTargetUnsafe, nil)
	}
	if err := lease.checkCapacity(info.Size()); err != nil {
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
	if _, err := source.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	hash := sha256.New()
	writer := io.MultiWriter(file, hash)
	written, err := io.CopyN(writer, lifecycleReader{ctx, source}, info.Size()/2)
	if err == nil && checkpoint != nil {
		err = checkpoint("during_previous_copy")
	}
	if err == nil {
		var rest int64
		rest, err = io.Copy(writer, lifecycleReader{ctx, source})
		written += rest
	}
	if err != nil {
		return nil, err
	}
	if written != info.Size() {
		return nil, localError(CodeRaced, nil)
	}
	after, err := source.Stat()
	if err != nil {
		return nil, err
	}
	if after.Size() != info.Size() || !after.ModTime().Equal(info.ModTime()) {
		return nil, localError(CodeRaced, nil)
	}
	if _, err := source.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	sourceHash := sha256.New()
	if _, err := io.Copy(sourceHash, lifecycleReader{ctx, source}); err != nil {
		return nil, err
	}
	var originalDigest [32]byte
	copy(originalDigest[:], hash.Sum(nil))
	if !equalDigest(originalDigest, sourceHash.Sum(nil)) {
		return nil, localError(CodeRaced, nil)
	}
	copy(stage.SHA256[:], hash.Sum(nil))
	stage.Size = written
	if err := lease.sealStage(ctx, stage, file, executable); err != nil {
		return nil, err
	}
	return stage, nil
}

func stageMode(stage *LifecycleStage) uint32 {
	if stage.executable {
		return 0o700
	}
	return 0o600
}

func equalDigest(expected [32]byte, value []byte) bool {
	if len(value) != len(expected) {
		return false
	}
	var other [32]byte
	copy(other[:], value)
	return expected == other
}

// StageFile opens a verified stage for identity inspection (never for writing).
func (lease *LifecycleLease) StageFile(ctx context.Context, stage *LifecycleStage) (*os.File, error) {
	if err := lease.checkStage(ctx, stage); err != nil {
		return nil, err
	}
	fd, err := openAt(ctx, lease.binFD(), stage.Name, openFileFlags)
	if err != nil {
		return nil, err
	}
	meta, err := metadataForFD(ctx, fd)
	if err != nil || !sameMetadata(meta, stage.metadata) || lifecycleACL(ctx, fd, false) != nil {
		closeDescriptor(fd)
		return nil, localError(CodeRaced, err)
	}
	return os.NewFile(uintptr(fd), stage.Name), nil
}

func (lease *LifecycleLease) checkStage(ctx context.Context, stage *LifecycleStage) error {
	if stage == nil {
		return localError(CodeInvalidArgument, nil)
	}
	if err := lease.validate(ctx); err != nil {
		return err
	}
	meta, absent, err := metadataAt(ctx, lease.binFD(), stage.Name)
	if err != nil {
		return err
	}
	if absent || !sameMetadata(meta, stage.metadata) || meta.mode&0o7777 != stageMode(stage) || meta.linkCount != 1 {
		return localError(CodeTemporaryUnsafe, nil)
	}
	return nil
}

// Publish closes the cancellation window across rename and directory sync.
// expected is the previously admitted target; nil means it must still be absent.
func (lease *LifecycleLease) Publish(ctx context.Context, stage *LifecycleStage, expected *os.File) error {
	if err := lease.checkStage(ctx, stage); err != nil {
		return err
	}
	if !stage.executable {
		return localError(CodeTemporaryUnsafe, nil)
	}
	current, _, err := lease.OpenInstalled(ctx)
	if err != nil {
		return err
	}
	if current != nil {
		defer func() { _ = current.Close() }()
	}
	if (current == nil) != (expected == nil) {
		return localError(CodeRaced, nil)
	}
	if current != nil {
		left, err := current.Stat()
		if err != nil {
			return err
		}
		right, err := expected.Stat()
		if err != nil || !os.SameFile(left, right) {
			return localError(CodeRaced, err)
		}
	}
	file, err := lease.StageFile(ctx, stage)
	if err != nil {
		return err
	}
	hash := sha256.New()
	_, err = io.Copy(hash, lifecycleReader{ctx, file})
	closeErr := file.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if !equalDigest(stage.SHA256, hash.Sum(nil)) {
		return localError(CodeRaced, nil)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := unix.Renameat(lease.binFD(), stage.Name, lease.binFD(), "w8ro"); err != nil {
		return err
	}
	if lease.afterPublish != nil {
		lease.afterPublish()
	}
	return syncLifecycleDescriptor(lease.binFD())
}

func (lease *LifecycleLease) RemoveStage(ctx context.Context, stage *LifecycleStage) error {
	if stage == nil {
		return nil
	}
	meta, absent, err := metadataAt(ctx, lease.binFD(), stage.Name)
	if err != nil || absent {
		return err
	}
	if !sameIdentity(meta, stage.metadata) || meta.uid != uint32(unix.Geteuid()) || typeOf(meta.mode) != EntryTypeRegular {
		return localError(CodeRaced, nil)
	}
	if err := unix.Unlinkat(lease.binFD(), stage.Name, 0); err != nil {
		return err
	}
	return syncLifecycleDescriptor(lease.binFD())
}

func readLifecycleDirectoryNames(ctx context.Context, fd int, match func(string) (bool, error), maxMatched int) ([]string, error) {
	dup, err := openAt(ctx, fd, ".", openDirectoryFlags)
	if err != nil {
		return nil, err
	}
	file := os.NewFile(uintptr(dup), "lifecycle-directory")
	defer func() { _ = file.Close() }()
	names, err := readDirectoryNamesChunked(ctx, file.Readdirnames, match, maxMatched)
	if err != nil {
		return nil, err
	}
	if err := file.Close(); err != nil {
		return nil, err
	}
	return names, nil
}

func readDirectoryNamesChunked(ctx context.Context, readChunk func(int) ([]string, error), match func(string) (bool, error), maxMatched int) ([]string, error) {
	var names []string
	eintrRetries := 0
	for {
		if err := checkContext(ctx); err != nil {
			return nil, err
		}
		batch, err := readChunk(lifecycleDirReadChunk)
		if len(batch) > 0 {
			eintrRetries = 0
			for _, name := range batch {
				if match != nil {
					ok, matchErr := match(name)
					if matchErr != nil {
						return nil, matchErr
					}
					if !ok {
						continue
					}
				}
				if len(names) >= maxMatched {
					return nil, localError(CodeTooLarge, nil)
				}
				names = append(names, name)
			}
		}
		if errors.Is(err, io.EOF) {
			if ctxErr := checkContext(ctx); ctxErr != nil {
				return nil, ctxErr
			}
			return names, nil
		}
		if errors.Is(err, unix.EINTR) {
			eintrRetries++
			if eintrRetries >= maximumEINTRRetries {
				return nil, localError(CodeIOUnavailable, err)
			}
			continue
		}
		if err != nil {
			return nil, err
		}
		if len(batch) == 0 {
			if ctxErr := checkContext(ctx); ctxErr != nil {
				return nil, ctxErr
			}
			return names, nil
		}
	}
}

func isStageCleanupCandidate(name string) bool {
	return strings.HasPrefix(name, ".w8ro.stage.") && len(name) > len(".w8ro.stage.")
}

func isOwnedStageCandidate(meta fileMetadata) bool {
	return meta.uid == uint32(unix.Geteuid()) && typeOf(meta.mode) == EntryTypeRegular && meta.linkCount == 1 && (meta.mode&0o7777 == 0o600 || meta.mode&0o7777 == 0o700)
}

func isOwnedBootstrapCandidate(meta fileMetadata) bool {
	return typeOf(meta.mode) == EntryTypeDirectory && meta.uid == uint32(unix.Geteuid()) && meta.mode&0o7777 == 0o700
}

func (lease *LifecycleLease) cleanupStages(ctx context.Context) error {
	match := func(name string) (bool, error) {
		if !isStageCleanupCandidate(name) {
			return false, nil
		}
		meta, absent, err := metadataAt(ctx, lease.binFD(), name)
		if err != nil {
			return false, err
		}
		return !absent && isOwnedStageCandidate(meta), nil
	}
	names, err := readLifecycleDirectoryNames(ctx, lease.binFD(), match, maxOwnedLifecycleArtifacts)
	if err != nil {
		return err
	}
	for _, name := range names {
		meta, absent, err := metadataAt(ctx, lease.binFD(), name)
		if err != nil {
			return err
		}
		if absent || !isOwnedStageCandidate(meta) {
			continue
		}
		fd, err := openAt(ctx, lease.binFD(), name, openFileFlags)
		if err != nil {
			return err
		}
		opened, statErr := metadataForFD(ctx, fd)
		aclErr := lifecycleACL(ctx, fd, false)
		closeDescriptor(fd)
		if statErr != nil || aclErr != nil || !sameMetadata(opened, meta) {
			return localError(CodeRaced, statErr)
		}
		if err := lease.RemoveStage(ctx, &LifecycleStage{Name: name, metadata: meta}); err != nil {
			return err
		}
	}
	return nil
}

func (lease *LifecycleLease) cleanupBootstraps(ctx context.Context, homeFD int, now time.Time, active string) error {
	match := func(name string) (bool, error) {
		if name == active || !strings.HasPrefix(name, ".w8ro-install.") || len(name) == len(".w8ro-install.") {
			return false, nil
		}
		meta, absent, err := metadataAt(ctx, homeFD, name)
		if err != nil {
			return false, err
		}
		return !absent && isOwnedBootstrapCandidate(meta), nil
	}
	names, err := readLifecycleDirectoryNames(ctx, homeFD, match, maxOwnedLifecycleArtifacts)
	if err != nil {
		return err
	}
	for _, name := range names {
		meta, absent, err := metadataAt(ctx, homeFD, name)
		if err != nil {
			return err
		}
		if absent || !isOwnedBootstrapCandidate(meta) {
			continue
		}
		fd, err := openAt(ctx, homeFD, name, openDirectoryFlags)
		if err != nil {
			return err
		}
		file := os.NewFile(uintptr(fd), name)
		info, err := file.Stat()
		opened, statErr := metadataForFD(ctx, fd)
		if statErr != nil {
			_ = file.Close()
			if errorCode(statErr) == CodeCanceled {
				return statErr
			}
			return localError(CodeRaced, statErr)
		}
		if !sameMetadata(opened, meta) {
			_ = file.Close()
			return localError(CodeRaced, nil)
		}
		if err == nil && now.Sub(info.ModTime()) > time.Hour {
			aclErr := lifecycleACL(ctx, fd, false)
			if aclErr != nil {
				if errorCode(aclErr) == CodeCanceled {
					_ = file.Close()
					return aclErr
				}
				if errors.Is(aclErr, context.Canceled) || errors.Is(aclErr, context.DeadlineExceeded) {
					_ = file.Close()
					return localError(CodeCanceled, aclErr)
				}
			} else {
				err = removeLifecycleTree(ctx, fd)
				if err == nil {
					entry, absent, statErr := metadataAt(ctx, homeFD, name)
					if statErr != nil {
						_ = file.Close()
						if errorCode(statErr) == CodeCanceled {
							return statErr
						}
						return localError(CodeRaced, statErr)
					}
					if absent || !sameDirectoryMetadata(entry, opened) {
						_ = file.Close()
						return localError(CodeRaced, nil)
					}
					err = unix.Unlinkat(homeFD, name, unix.AT_REMOVEDIR)
				}
				if err == nil {
					err = syncLifecycleDescriptor(homeFD)
				}
			}
		}
		closeErr := file.Close()
		if err != nil {
			return err
		}
		if closeErr != nil {
			return closeErr
		}
	}
	return nil
}

type validatedTreeNode struct {
	name     string
	meta     fileMetadata
	isDir    bool
	children []validatedTreeNode
}

func sameDirectoryMetadata(left, right fileMetadata) bool {
	return sameIdentity(left, right) && left.uid == right.uid && left.gid == right.gid && left.mode == right.mode
}

func removeLifecycleTree(ctx context.Context, fd int) error {
	return removeLifecycleTreeWithACL(ctx, fd, lifecycleACL)
}

func removeLifecycleTreeWithACL(ctx context.Context, fd int, checkACL func(context.Context, int, bool) error) error {
	validated := 0
	nodes, err := validateLifecycleTreeAt(ctx, fd, 0, &validated, checkACL)
	if err != nil {
		return err
	}
	return removeValidatedLifecycleTree(ctx, fd, nodes, checkACL)
}

func validateLifecycleTreeAt(ctx context.Context, fd int, depth int, entries *int, checkACL func(context.Context, int, bool) error) ([]validatedTreeNode, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	if depth > maxLifecycleTreeDepth {
		return nil, localError(CodeTargetUnsafe, nil)
	}
	remaining := maxLifecycleTreeEntries - *entries
	names, err := readLifecycleDirectoryNames(ctx, fd, nil, remaining)
	if err != nil {
		return nil, err
	}
	*entries += len(names)
	nodes := make([]validatedTreeNode, 0, len(names))
	for _, name := range names {
		if err := checkContext(ctx); err != nil {
			return nil, err
		}
		meta, absent, err := metadataAt(ctx, fd, name)
		if err != nil {
			return nil, err
		}
		if absent {
			continue
		}
		if meta.uid != uint32(unix.Geteuid()) {
			return nil, localError(CodeTargetUnsafe, nil)
		}
		switch {
		case typeOf(meta.mode) == EntryTypeDirectory:
			if meta.mode&0o700 != 0o700 {
				return nil, localError(CodeTargetUnsafe, nil)
			}
			child, err := openAt(ctx, fd, name, openDirectoryFlags)
			if err != nil {
				return nil, err
			}
			opened, statErr := metadataForFD(ctx, child)
			if statErr != nil {
				closeDescriptor(child)
				return nil, statErr
			}
			if !sameDirectoryMetadata(opened, meta) {
				closeDescriptor(child)
				return nil, localError(CodeRaced, nil)
			}
			if opened.mode&0o700 != 0o700 {
				closeDescriptor(child)
				return nil, localError(CodeTargetUnsafe, nil)
			}
			if aclErr := checkACL(ctx, child, false); aclErr != nil {
				closeDescriptor(child)
				return nil, classifyLifecycleACLError(CodeTargetUnsafe, aclErr)
			}
			children, err := validateLifecycleTreeAt(ctx, child, depth+1, entries, checkACL)
			closeDescriptor(child)
			if err != nil {
				return nil, err
			}
			nodes = append(nodes, validatedTreeNode{
				name:     name,
				meta:     opened,
				isDir:    true,
				children: children,
			})
		case typeOf(meta.mode) == EntryTypeRegular || meta.mode&unix.S_IFMT == unix.S_IFIFO:
			if typeOf(meta.mode) == EntryTypeRegular && meta.linkCount != 1 {
				return nil, localError(CodeTargetUnsafe, nil)
			}
			child, err := openAt(ctx, fd, name, openFileFlags)
			if err != nil {
				return nil, err
			}
			opened, statErr := metadataForFD(ctx, child)
			if statErr != nil {
				closeDescriptor(child)
				return nil, statErr
			}
			if !sameMetadata(opened, meta) {
				closeDescriptor(child)
				return nil, localError(CodeRaced, nil)
			}
			aclErr := checkACL(ctx, child, false)
			closeDescriptor(child)
			if aclErr != nil {
				return nil, classifyLifecycleACLError(CodeTargetUnsafe, aclErr)
			}
			nodes = append(nodes, validatedTreeNode{
				name: name,
				meta: opened,
			})
		default:
			return nil, localError(CodeTargetUnsafe, nil)
		}
	}
	return nodes, nil
}

func removeValidatedLifecycleTree(ctx context.Context, fd int, nodes []validatedTreeNode, checkACL func(context.Context, int, bool) error) error {
	for _, node := range nodes {
		if err := checkContext(ctx); err != nil {
			return err
		}
		flags := 0
		if node.isDir {
			child, err := openAt(ctx, fd, node.name, openDirectoryFlags)
			if err != nil {
				return err
			}
			opened, statErr := metadataForFD(ctx, child)
			if statErr != nil {
				closeDescriptor(child)
				return statErr
			}
			if !sameDirectoryMetadata(opened, node.meta) {
				closeDescriptor(child)
				return localError(CodeRaced, nil)
			}
			if aclErr := checkACL(ctx, child, false); aclErr != nil {
				closeDescriptor(child)
				return classifyLifecycleACLError(CodeTargetUnsafe, aclErr)
			}
			err = removeValidatedLifecycleTree(ctx, child, node.children, checkACL)
			closeDescriptor(child)
			if err != nil {
				return err
			}
			flags = unix.AT_REMOVEDIR
		} else {
			child, err := openAt(ctx, fd, node.name, openFileFlags)
			if err != nil {
				return err
			}
			opened, statErr := metadataForFD(ctx, child)
			if statErr != nil {
				closeDescriptor(child)
				return statErr
			}
			if !sameMetadata(opened, node.meta) {
				closeDescriptor(child)
				return localError(CodeRaced, nil)
			}
			aclErr := checkACL(ctx, child, false)
			closeDescriptor(child)
			if aclErr != nil {
				return classifyLifecycleACLError(CodeTargetUnsafe, aclErr)
			}
		}
		after, missing, err := metadataAt(ctx, fd, node.name)
		if err != nil {
			if errorCode(err) == CodeCanceled {
				return err
			}
			return localError(CodeRaced, err)
		}
		if missing {
			return localError(CodeRaced, nil)
		}
		if node.isDir {
			if !sameDirectoryMetadata(after, node.meta) {
				return localError(CodeRaced, nil)
			}
		} else if !sameMetadata(after, node.meta) {
			return localError(CodeRaced, nil)
		}
		if err := unix.Unlinkat(fd, node.name, flags); err != nil {
			return err
		}
		if err := syncLifecycleDescriptor(fd); err != nil {
			return err
		}
	}
	return nil
}

// RemoveBootstrap removes only the sealed running source, never its directory.
func (lease *LifecycleLease) RemoveBootstrap(ctx context.Context, parent string, source *os.File) error {
	if !strings.HasPrefix(parent, ".w8ro-install.") || len(parent) == len(".w8ro-install.") {
		return localError(CodeTargetUnsafe, nil)
	}
	fd, err := openAt(ctx, lease.chain[lease.homeIndex].fd, parent, openDirectoryFlags)
	if err != nil {
		return err
	}
	defer closeDescriptor(fd)
	meta, err := metadataForFD(ctx, fd)
	if err != nil || !isSafeRoot(meta) || lifecycleACL(ctx, fd, false) != nil {
		return localError(CodeTargetUnsafe, err)
	}
	entry, absent, err := metadataAt(ctx, fd, "w8ro")
	if err != nil || absent {
		return localError(CodeTargetUnsafe, err)
	}
	opened, err := metadataForFD(ctx, int(source.Fd()))
	if err != nil || !sameMetadata(entry, opened) || entry.mode&0o7777 != 0o700 || entry.linkCount != 1 || entry.uid != uint32(unix.Geteuid()) || lifecycleACL(ctx, int(source.Fd()), false) != nil {
		return localError(CodeTargetUnsafe, err)
	}
	if err := unix.Unlinkat(fd, "w8ro", 0); err != nil && !errors.Is(err, unix.ENOENT) {
		return err
	}
	return syncLifecycleDescriptor(fd)
}

// VerifyInstalled binds the final executable's content and metadata to the source.
func (lease *LifecycleLease) VerifyInstalled(ctx context.Context, digest [32]byte) error {
	if err := lease.validate(ctx); err != nil {
		return err
	}
	file, valid, err := lease.OpenInstalled(ctx)
	if err != nil {
		return err
	}
	if file == nil {
		return localError(CodeTargetUnsafe, nil)
	}
	defer func() { _ = file.Close() }()
	if !valid {
		return localError(CodeTargetUnsafe, nil)
	}
	hash := sha256.New()
	if _, err := io.Copy(hash, lifecycleReader{ctx, file}); err != nil {
		return err
	}
	if !equalDigest(digest, hash.Sum(nil)) {
		return localError(CodeRaced, nil)
	}
	current, _, err := lease.OpenInstalled(ctx)
	if err != nil {
		return err
	}
	if current == nil {
		return localError(CodeRaced, nil)
	}
	defer func() { _ = current.Close() }()
	a, err := current.Stat()
	if err != nil {
		return err
	}
	b, err := file.Stat()
	if err != nil || !os.SameFile(a, b) {
		return localError(CodeRaced, err)
	}
	return nil
}
