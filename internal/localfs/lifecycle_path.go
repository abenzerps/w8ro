package localfs

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"github.com/abenzerps/w8ro/internal/fsperm"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

const lifecyclePathLimit = 1 << 20

// UpdateLifecyclePath updates one admitted shell file. createFrom, when nonempty,
// is an existing owned directory below which missing private parents may be made.
// update receives bounded bytes and must return the complete intended contents.
// With empty createFrom, a missing parent returns *Error wrapping fs.ErrNotExist.
func UpdateLifecyclePath(ctx context.Context, path, createFrom string, update func([]byte, bool) ([]byte, error)) (bool, error) {
	return updateLifecyclePath(ctx, path, createFrom, update, nil)
}

// Hooks are per-call fault/cancellation seams; production never installs one.
type lifecyclePathHook func(string) error

type lifecyclePathSnapshot struct {
	metadata          fileMetadata
	gid               uint32
	modified, changed unix.Timespec
	data              []byte
	exists            bool
}

func openLifecyclePathDirectory(ctx context.Context, directory, createFrom string) (*LifecycleLease, error) {
	if !filepath.IsAbs(directory) || filepath.Clean(directory) != directory || directory == "/" || strings.ContainsRune(directory, 0) {
		return nil, localError(CodeParentUnsafe, nil)
	}
	if createFrom != "" && (!filepath.IsAbs(createFrom) || filepath.Clean(createFrom) != createFrom || (directory != createFrom && !strings.HasPrefix(directory, createFrom+"/"))) {
		return nil, localError(CodeParentUnsafe, nil)
	}
	ctx, policy := fsperm.ForOperation(ctx, uint32(unix.Geteuid()))
	lease := &LifecycleLease{lock: -1, homeIndex: -1, policy: policy}
	ok := false
	defer func() {
		if !ok {
			_ = lease.Close()
		}
	}()
	root, err := openAt(ctx, unix.AT_FDCWD, "/", openDirectoryFlags)
	if err != nil {
		return nil, err
	}
	meta, err := metadataForFD(ctx, root)
	if err != nil {
		closeDescriptor(root)
		return nil, err
	}
	lease.chain = append(lease.chain, lifecycleLink{root, -1, "", meta, true, meta})
	prefix := ""
	parts := strings.Split(strings.TrimPrefix(directory, "/"), "/")
	for index, name := range parts {
		prefix += "/" + name
		parent := lease.binFD()
		entry, absent, err := metadataAt(ctx, parent, name)
		if err != nil {
			return nil, err
		}
		if absent {
			if createFrom == "" {
				return nil, localError(CodeParentUnsafe, fs.ErrNotExist)
			}
			if prefix == createFrom || !strings.HasPrefix(prefix, createFrom+"/") {
				return nil, localError(CodeParentUnsafe, nil)
			}
			if err := lease.validate(ctx); err != nil {
				return nil, err
			}
			if err := mkdirAt(ctx, parent, name, 0700); err != nil {
				return nil, err
			}
			if err := syncLifecycleDescriptor(parent); err != nil {
				return nil, err
			}
			entry, absent, err = metadataAt(ctx, parent, name)
			if err != nil || absent {
				return nil, localError(CodeRaced, err)
			}
		}
		leaf := index == len(parts)-1 || (createFrom != "" && (prefix == createFrom || strings.HasPrefix(prefix, createFrom+"/")))
		link, _, err := openLifecycleDirectoryStep(ctx, parent, name, prefix, index, entry, leaf, true, policy, false)
		if err != nil {
			return nil, err
		}
		lease.chain = append(lease.chain, link)
	}
	if err := lease.validate(ctx); err != nil {
		return nil, err
	}
	ok = true
	return lease, nil
}

func lifecyclePathAttributes(fd int, existing bool) error {
	// The name set is bounded; values are never read or copied.
	names := make([]byte, 64<<10)
	n, err := unix.Flistxattr(fd, names)
	if err != nil {
		return err
	}
	return admitLifecyclePathAttributes(names[:n], existing)
}

func pathSnapshot(ctx context.Context, lease *LifecycleLease, name string) (lifecyclePathSnapshot, error) {
	var snapshot lifecyclePathSnapshot
	if err := lease.validate(ctx); err != nil {
		return snapshot, err
	}
	entry, absent, err := metadataAt(ctx, lease.binFD(), name)
	if err != nil {
		return snapshot, err
	}
	if absent {
		return snapshot, nil
	}
	if !safeLifecyclePathFile(entry, lease.policy) {
		return snapshot, localError(CodeTargetUnsafe, permissionCause(filepath.Join(lifecycleDirectoryPath(lease), name), entry, lease.policy))
	}
	fd, err := openAt(ctx, lease.binFD(), name, openFileFlags)
	if err != nil {
		return snapshot, err
	}
	file := os.NewFile(uintptr(fd), name)
	defer func() { _ = file.Close() }()
	before, err := metadataForFD(ctx, fd)
	if err != nil || !sameMetadata(entry, before) || lifecycleACL(ctx, fd, false) != nil {
		return snapshot, localError(CodeRaced, err)
	}
	if err := lifecyclePathAttributes(fd, true); err != nil {
		return snapshot, err
	}
	gid, modified, changed, err := lifecyclePathTimes(fd)
	if err != nil {
		return snapshot, err
	}
	data, err := io.ReadAll(io.LimitReader(lifecycleReader{ctx, file}, lifecyclePathLimit+1))
	if err != nil || !boundedLifecyclePath(data) {
		return snapshot, localError(CodeTargetUnsafe, err)
	}
	after, err := metadataForFD(ctx, fd)
	afterGID, afterModified, afterChanged, timeErr := lifecyclePathTimes(fd)
	current, missing, pathErr := metadataAt(ctx, lease.binFD(), name)
	if err != nil || timeErr != nil || pathErr != nil || missing || !sameMetadata(before, after) || !sameMetadata(after, current) || gid != afterGID || modified != afterModified || changed != afterChanged || int64(len(data)) != after.size {
		return snapshot, localError(CodeRaced, err)
	}
	return lifecyclePathSnapshot{after, gid, modified, changed, data, true}, nil
}

func safeLifecyclePathFile(meta fileMetadata, policy fsperm.Policy) bool {
	mode := meta.mode & 07777
	return typeOf(meta.mode) == EntryTypeRegular && meta.uid == uint32(unix.Geteuid()) && meta.linkCount == 1 && meta.size <= lifecyclePathLimit && (mode == 0600 || mode == 0640 || mode == 0644 || (mode == 0660 || mode == 0664) && localPermission(meta, policy).Allowed)
}

func boundedLifecyclePath(data []byte) bool {
	lines := bytes.Count(data, []byte{'\n'})
	if len(data) > 0 && data[len(data)-1] != '\n' {
		lines++
	}
	return len(data) <= lifecyclePathLimit && lines <= 65536
}

func equalPathSnapshot(left, right lifecyclePathSnapshot) bool {
	return left.exists == right.exists && left.metadata == right.metadata && left.gid == right.gid && left.modified == right.modified && left.changed == right.changed && bytes.Equal(left.data, right.data)
}

func updateLifecyclePath(ctx context.Context, path, createFrom string, update func([]byte, bool) ([]byte, error), hook lifecyclePathHook) (added bool, result error) {
	if ctx == nil || update == nil || !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return false, localError(CodeInvalidArgument, nil)
	}
	lease, err := openLifecyclePathDirectory(ctx, filepath.Dir(path), createFrom)
	if err != nil {
		return false, err
	}
	defer func() { _ = lease.Close() }()
	checkpoint := func(point string) error {
		if hook != nil {
			if err := hook(point); err != nil {
				return err
			}
		}
		return ctx.Err()
	}
	name := filepath.Base(path)
	before, err := pathSnapshot(ctx, lease, name)
	if err != nil {
		return false, err
	}
	expected, err := update(bytes.Clone(before.data), before.exists)
	if err != nil || !boundedLifecyclePath(expected) {
		return false, localError(CodeTargetUnsafe, err)
	}
	if err := checkpoint("snapshot"); err != nil {
		return false, err
	}
	if bytes.Equal(expected, before.data) {
		after, err := pathSnapshot(ctx, lease, name)
		if err != nil || !equalPathSnapshot(before, after) {
			return false, localError(CodeRaced, err)
		}
		return false, nil
	}
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return false, err
	}
	temp := ".w8ro.path." + hex.EncodeToString(random[:])
	fd, err := openAtMode(ctx, lease.binFD(), temp, unix.O_RDWR|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0600)
	if err != nil {
		return false, err
	}
	file := os.NewFile(uintptr(fd), temp)
	// The open descriptor is registered before any cancellation checkpoint.
	identity, identityErr := metadataForFD(context.WithoutCancel(ctx), fd)
	defer func() {
		_ = file.Close()
		result = cleanupLifecyclePathTemporary(ctx, lease, temp, identity, identityErr, result)
	}()
	if identityErr != nil || identity.mode&07777 != 0600 || identity.linkCount != 1 || lifecycleACL(ctx, fd, false) != nil {
		return false, localError(CodeTemporaryUnsafe, identityErr)
	}
	if err := checkpoint("created"); err != nil {
		return false, err
	}
	staged, err := stageLifecyclePath(ctx, file, fd, lease.policy, identity, before, expected, checkpoint)
	if err != nil {
		return false, err
	}
	if err := checkpoint("publish"); err != nil {
		return false, err
	}
	if err := verifyLifecyclePathSnapshots(ctx, lease, name, temp, before, staged); err != nil {
		return false, err
	}
	return publishLifecyclePath(ctx, lease, name, temp, before, staged, hook)
}

func cleanupLifecyclePathTemporary(ctx context.Context, lease *LifecycleLease, temp string, identity fileMetadata, identityErr, result error) error {
	current, absent, err := metadataAt(context.WithoutCancel(ctx), lease.binFD(), temp)
	if err == nil && !absent && identityErr == nil && sameIdentity(identity, current) && current.uid == uint32(unix.Geteuid()) && typeOf(current.mode) == EntryTypeRegular {
		if err := unix.Unlinkat(lease.binFD(), temp, 0); result == nil && err != nil {
			result = err
		}
		if err := syncLifecycleDescriptor(lease.binFD()); result == nil && err != nil {
			result = err
		}
	}
	return result
}

func stageLifecyclePath(ctx context.Context, file *os.File, fd int, policy fsperm.Policy, identity fileMetadata, before lifecyclePathSnapshot, expected []byte, checkpoint func(string) error) (lifecyclePathSnapshot, error) {
	if err := lifecyclePathAttributes(fd, false); err != nil {
		return lifecyclePathSnapshot{}, err
	}
	// Two writes expose a deterministic partial-stage fault seam, never the target.
	middle := len(expected) / 2
	if _, err := file.Write(expected[:middle]); err != nil {
		return lifecyclePathSnapshot{}, err
	}
	if err := checkpoint("write"); err != nil {
		return lifecyclePathSnapshot{}, err
	}
	if _, err := file.Write(expected[middle:]); err != nil {
		return lifecyclePathSnapshot{}, err
	}
	mode := uint32(0600)
	if before.exists {
		mode = before.metadata.mode & 07777
		gid, _, _, err := lifecyclePathTimes(fd)
		if err != nil {
			return lifecyclePathSnapshot{}, err
		}
		if gid != before.gid {
			if err := unix.Fchown(fd, -1, int(before.gid)); err != nil {
				return lifecyclePathSnapshot{}, err
			}
		}
	}
	if err := unix.Fchmod(fd, mode); err != nil {
		return lifecyclePathSnapshot{}, err
	}
	if err := checkpoint("sync"); err != nil {
		return lifecyclePathSnapshot{}, err
	}
	if err := syncLifecycleDescriptor(int(file.Fd())); err != nil {
		return lifecyclePathSnapshot{}, err
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return lifecyclePathSnapshot{}, err
	}
	staged, err := io.ReadAll(io.LimitReader(lifecycleReader{ctx, file}, lifecyclePathLimit+1))
	if err != nil || !bytes.Equal(expected, staged) {
		return lifecyclePathSnapshot{}, localError(CodeRaced, err)
	}
	stagedMeta, err := metadataForFD(ctx, fd)
	if err != nil || !sameIdentity(identity, stagedMeta) || !safeLifecyclePathFile(stagedMeta, policy) || stagedMeta.mode&07777 != mode || lifecycleACL(ctx, fd, false) != nil {
		return lifecyclePathSnapshot{}, localError(CodeTemporaryUnsafe, err)
	}
	if err := lifecyclePathAttributes(fd, false); err != nil {
		return lifecyclePathSnapshot{}, err
	}
	stageGID, stageModified, stageChanged, err := lifecyclePathTimes(fd)
	if err != nil {
		return lifecyclePathSnapshot{}, err
	}
	if err := checkpoint("close"); err != nil {
		return lifecyclePathSnapshot{}, err
	}
	if err := file.Close(); err != nil {
		return lifecyclePathSnapshot{}, err
	}
	return lifecyclePathSnapshot{stagedMeta, stageGID, stageModified, stageChanged, expected, true}, nil
}

func verifyLifecyclePathSnapshots(ctx context.Context, lease *LifecycleLease, name, temp string, before, staged lifecyclePathSnapshot) error {
	after, err := pathSnapshot(ctx, lease, name)
	if err != nil || !equalPathSnapshot(before, after) {
		return localError(CodeRaced, err)
	}
	sealed, err := pathSnapshot(ctx, lease, temp)
	if err != nil || !sealed.exists || !sameMetadata(sealed.metadata, staged.metadata) || sealed.gid != staged.gid || sealed.modified != staged.modified || sealed.changed != staged.changed || !bytes.Equal(sealed.data, staged.data) {
		return localError(CodeRaced, err)
	}
	return nil
}

func publishLifecyclePath(ctx context.Context, lease *LifecycleLease, name, temp string, before, staged lifecyclePathSnapshot, hook lifecyclePathHook) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	// From here cancellation cannot interrupt the publish/unlink/directory-sync.
	if before.exists {
		if err := unix.Renameat(lease.binFD(), temp, lease.binFD(), name); err != nil {
			return false, err
		}
	} else {
		if err := unix.Linkat(lease.binFD(), temp, lease.binFD(), name, 0); err != nil {
			return false, err
		}
		if hook != nil {
			if err := hook("temp-unlink"); err != nil {
				return true, err
			}
		}
		if err := unix.Unlinkat(lease.binFD(), temp, 0); err != nil {
			return true, err
		}
	}
	if hook != nil {
		if err := hook("published"); err != nil {
			return true, err
		}
	}
	if err := syncLifecycleDescriptor(lease.binFD()); err != nil {
		return true, err
	}
	if hook != nil {
		if err := hook("directory-sync"); err != nil {
			return true, err
		}
	}
	if hook != nil {
		if err := hook("post-publish-snapshot"); err != nil {
			return true, err
		}
	}
	final, err := pathSnapshot(context.WithoutCancel(ctx), lease, name)
	if err != nil || !final.exists || !sameIdentity(staged.metadata, final.metadata) || final.metadata.mode&07777 != staged.metadata.mode&07777 || !bytes.Equal(final.data, staged.data) || (before.exists && final.gid != before.gid) {
		return true, localError(CodeRaced, err)
	}
	return true, ctx.Err()
}

func lifecycleDirectoryPath(lease *LifecycleLease) string {
	names := []string{"/"}
	for _, link := range lease.chain {
		if link.name != "" {
			names = append(names, link.name)
		}
	}
	return filepath.Join(names...)
}
