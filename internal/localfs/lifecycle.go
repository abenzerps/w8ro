package localfs

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/abenzerps/w8ro/internal/fsperm"
	"golang.org/x/sys/unix"
)

const lifecycleLockName = ".w8ro.lock"

type lifecycleLink struct {
	fd, parent      int
	name            string
	metadata        fileMetadata
	allowDenyDelete bool
	linkMetadata    fileMetadata
}

// LifecycleLease owns the canonical binary directory and its nonblocking lock.
// No state-file policy is shared with this executable-file namespace.
type LifecycleLease struct {
	policy       fsperm.Policy
	chain        []lifecycleLink
	lock         int
	homeIndex    int
	resolvedHome string
	afterPublish func()
}

// ResolveLifecycleHome validates home with the lifecycle ancestor policy
// without creating files and returns the canonical resolved home path.
func ResolveLifecycleHome(ctx context.Context, home string) (string, error) {
	lease, err := openLifecycle(ctx, home, false)
	if err != nil {
		return "", err
	}
	resolved := lease.resolvedHome
	_ = lease.Close()
	return resolved, nil
}

// CheckLifecycle checks all existing nodes and capacity without creating files.
func CheckLifecycle(ctx context.Context, home string, size int64) error {
	lease, err := openLifecycle(ctx, home, false)
	if err != nil {
		return err
	}
	defer func() { _ = lease.Close() }()
	return lease.checkCapacity(size)
}

// LockLifecycle creates only missing private directories, then takes one lease.
func LockLifecycle(ctx context.Context, home string) (*LifecycleLease, error) {
	return lockLifecycle(ctx, home, nil)
}

func lockLifecycle(ctx context.Context, home string, afterLock func()) (*LifecycleLease, error) {
	if ctx == nil {
		return nil, localError(CodeParentUnsafe, nil)
	}
	ctx, _ = fsperm.ForOperation(ctx, uint32(unix.Geteuid()))
	if err := CheckLifecycle(ctx, home, 0); err != nil {
		return nil, err
	}
	for attempt := 0; attempt < 8; attempt++ {
		lease, err := openLifecycle(ctx, home, true)
		if err != nil {
			return nil, err
		}
		fd, err := openAtMode(ctx, lease.binFD(), lifecycleLockName, lockCreateFlags, 0o600)
		if errors.Is(err, unix.EEXIST) {
			fd, err = openAt(ctx, lease.binFD(), lifecycleLockName, lockOpenFlags)
		}
		if err != nil {
			_ = lease.Close()
			return nil, localError(CodeLockUnsafe, err)
		}
		lease.lock = fd
		meta, err := metadataForFD(ctx, fd)
		if err == nil && !isSafeLock(meta) {
			err = localError(CodeLockUnsafe, nil)
		}
		if err == nil {
			if aclErr := lifecycleACL(ctx, fd, false); aclErr != nil {
				err = classifyLifecycleACLError(CodeLockUnsafe, aclErr)
			}
		}
		if err == nil {
			err = tryLockDescriptor(ctx, fd)
		}
		if err == nil && afterLock != nil {
			afterLock()
		}
		if err == nil {
			err = lease.validate(ctx)
		}
		if err == nil {
			pathMeta, absent, statErr := metadataAt(ctx, lease.binFD(), lifecycleLockName)
			if statErr != nil {
				err = statErr
			} else if absent || !sameIdentity(meta, pathMeta) {
				err = localError(CodeRaced, nil)
			}
		}
		if err == nil {
			return lease, nil
		}
		_ = lease.Close()
		if errorCode(err) != CodeRaced {
			return nil, err
		}
	}
	return nil, localError(CodeRaced, nil)
}

func openLifecycle(ctx context.Context, home string, create bool) (*LifecycleLease, error) {
	if ctx == nil || home == "" || !filepath.IsAbs(home) || filepath.Clean(home) != home || strings.ContainsRune(home, 0) || home == "/" {
		return nil, localError(CodeParentUnsafe, nil)
	}
	ctx, policy := fsperm.ForOperation(ctx, uint32(unix.Geteuid()))
	lease := &LifecycleLease{lock: -1, homeIndex: -1, policy: policy}
	success := false
	defer func() {
		if !success {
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
	parts := strings.Split(strings.TrimPrefix(home, "/"), "/")
	homeDepth := len(parts)
	canonicalHome := "/"
	parts = append(parts, ".local", "bin")
	for index, name := range parts {
		parent := lease.binFD()
		entry, absent, err := metadataAt(ctx, parent, name)
		if err != nil {
			return nil, err
		}
		if absent {
			if index < homeDepth {
				return nil, localError(CodeParentUnsafe, nil)
			}
			if !create {
				break
			}
			if err := lease.validate(ctx); err != nil {
				return nil, err
			}
			if err := mkdirAt(ctx, parent, name, 0o700); err != nil && !errors.Is(err, unix.EEXIST) {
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
		trusted := index < homeDepth
		leaf := index >= homeDepth-1
		prefix := filepath.Join("/", filepath.Join(parts[:index+1]...))
		link, resolvedPath, err := openLifecycleDirectoryStep(ctx, parent, name, prefix, index, entry, leaf, trusted, policy, true)
		if err != nil {
			return nil, err
		}
		if index < homeDepth {
			if typeOf(entry.mode) == EntryTypeSymlink {
				canonicalHome = resolvedPath
			} else {
				canonicalHome = filepath.Join(canonicalHome, name)
			}
		}
		lease.chain = append(lease.chain, link)
		if index == homeDepth-1 {
			lease.homeIndex = len(lease.chain) - 1
			lease.resolvedHome = canonicalHome
		}
	}
	if err := lease.validate(ctx); err != nil {
		return nil, err
	}
	if len(lease.chain) == homeDepth+3 {
		file, _, err := lease.OpenInstalled(ctx)
		if file != nil {
			_ = file.Close()
		}
		if err != nil {
			return nil, err
		}
	}
	success = true
	return lease, nil
}

func openLifecycleDirectoryStep(
	ctx context.Context,
	parent int,
	name, prefix string,
	index int,
	entry fileMetadata,
	leaf, allowDenyDelete bool,
	policy fsperm.Policy,
	wrapOpenErr bool,
) (lifecycleLink, string, error) {
	return openLifecycleDirectoryStepWithACL(ctx, parent, name, prefix, index, entry, leaf, allowDenyDelete, policy, wrapOpenErr, lifecycleACL)
}

func openLifecycleDirectoryStepWithACL(
	ctx context.Context,
	parent int,
	name, prefix string,
	index int,
	entry fileMetadata,
	leaf, allowDenyDelete bool,
	policy fsperm.Policy,
	wrapOpenErr bool,
	checkACL func(context.Context, int, bool) error,
) (lifecycleLink, string, error) {
	// Trusted system links (for example /var -> /private/var) are resolved
	// only when both the link and the final directory are root-owned.
	flags := openDirectoryFlags
	if typeOf(entry.mode) == EntryTypeSymlink {
		if leaf || entry.uid != 0 {
			return lifecycleLink{}, "", localError(CodeParentUnsafe, nil)
		}
		flags &^= unix.O_NOFOLLOW
	}
	fd, err := openAt(ctx, parent, name, flags)
	if err != nil {
		if wrapOpenErr && errorCode(err) != CodeCanceled {
			return lifecycleLink{}, "", localError(CodeParentUnsafe, err)
		}
		return lifecycleLink{}, "", err
	}
	opened, err := metadataForFD(ctx, fd)
	if err != nil {
		closeDescriptor(fd)
		return lifecycleLink{}, "", err
	}
	resolvedPath := ""
	if typeOf(entry.mode) == EntryTypeSymlink {
		// Check every resolved target ancestor too; EvalSymlinks alone is
		// not an admission check. This chain never creates anything.
		checked, resolved, resolveErr := checkTrustedLifecyclePathResolved(ctx, prefix, 0)
		if resolveErr != nil {
			closeDescriptor(fd)
			if errorCode(resolveErr) == CodeCanceled {
				return lifecycleLink{}, "", resolveErr
			}
			return lifecycleLink{}, "", localError(CodeParentUnsafe, resolveErr)
		}
		if !sameIdentity(checked, opened) || opened.uid != 0 {
			closeDescriptor(fd)
			return lifecycleLink{}, "", localError(CodeParentUnsafe, nil)
		}
		resolvedPath = resolved
	} else if !sameIdentity(entry, opened) {
		closeDescriptor(fd)
		return lifecycleLink{}, "", localError(CodeRaced, nil)
	}
	if !safeLifecycleDirectory(opened, leaf, policy) {
		closeDescriptor(fd)
		return lifecycleLink{}, "", localError(CodeParentUnsafe, permissionCause(prefix, opened, policy))
	}
	if aclErr := checkACL(ctx, fd, allowDenyDelete); aclErr != nil {
		closeDescriptor(fd)
		if errors.Is(aclErr, context.Canceled) || errors.Is(aclErr, context.DeadlineExceeded) {
			return lifecycleLink{}, "", localError(CodeCanceled, aclErr)
		}
		return lifecycleLink{}, "", localError(CodeParentUnsafe, fmt.Errorf("ACL at component %d: %w", index, aclErr))
	}
	return lifecycleLink{fd, parent, name, opened, allowDenyDelete, entry}, resolvedPath, nil
}

func safeLifecycleDirectory(meta fileMetadata, leaf bool, policy fsperm.Policy) bool {
	if typeOf(meta.mode) != EntryTypeDirectory || meta.mode&0o200 == 0 {
		return false
	}
	if leaf {
		return meta.uid == uint32(unix.Geteuid()) && meta.mode&0o7000 == 0 && localPermission(meta, policy).Allowed
	}
	if meta.uid != 0 && meta.uid != uint32(unix.Geteuid()) {
		return false
	}
	if meta.uid == 0 && meta.mode&0o7777 == 0o1777 {
		return true
	}
	return meta.mode&0o7000 == 0 && localPermission(meta, policy).Allowed
}

func checkTrustedLifecyclePath(ctx context.Context, path string, depth int) (fileMetadata, error) {
	meta, _, err := checkTrustedLifecyclePathResolved(ctx, path, depth)
	return meta, err
}

func checkTrustedLifecyclePathResolved(ctx context.Context, path string, depth int) (fileMetadata, string, error) {
	if depth >= 32 {
		return fileMetadata{}, "", localError(CodeParentUnsafe, nil)
	}
	fd, err := openAt(ctx, unix.AT_FDCWD, "/", openDirectoryFlags)
	if err != nil {
		return fileMetadata{}, "", err
	}
	defer func() { closeDescriptor(fd) }()
	prefix := "/"
	parts := strings.Split(strings.TrimPrefix(path, "/"), "/")
	for index, name := range parts {
		if name == "" || name == "." {
			continue
		}
		if name == ".." {
			return fileMetadata{}, "", localError(CodeParentUnsafe, nil)
		}
		entry, absent, err := metadataAt(ctx, fd, name)
		if err != nil {
			if errorCode(err) == CodeCanceled {
				return fileMetadata{}, "", err
			}
			return fileMetadata{}, "", localError(CodeParentUnsafe, err)
		}
		if absent {
			return fileMetadata{}, "", localError(CodeParentUnsafe, nil)
		}
		if typeOf(entry.mode) == EntryTypeSymlink {
			if entry.uid != 0 {
				return fileMetadata{}, "", localError(CodeParentUnsafe, nil)
			}
			buffer := make([]byte, 4097)
			n, err := readConfigParentLink(ctx, fd, name, buffer, unix.Readlinkat)
			if err != nil {
				if errorCode(err) == CodeCanceled {
					return fileMetadata{}, "", err
				}
				return fileMetadata{}, "", localError(CodeParentUnsafe, err)
			}
			if n == 0 || n == len(buffer) {
				return fileMetadata{}, "", localError(CodeParentUnsafe, nil)
			}
			target := string(buffer[:n])
			for _, part := range strings.Split(target, "/") {
				if part == ".." {
					return fileMetadata{}, "", localError(CodeParentUnsafe, nil)
				}
			}
			if !filepath.IsAbs(target) {
				target = filepath.Join(prefix, target)
			}
			resolved, resolvedPath, err := checkTrustedLifecyclePathResolved(ctx, target, depth+1)
			if err != nil {
				if errorCode(err) == CodeCanceled {
					return fileMetadata{}, "", err
				}
				return fileMetadata{}, "", localError(CodeParentUnsafe, err)
			}
			if resolved.uid != 0 {
				return fileMetadata{}, "", localError(CodeParentUnsafe, nil)
			}
			after, missing, err := metadataAt(ctx, fd, name)
			if err != nil {
				if errorCode(err) == CodeCanceled {
					return fileMetadata{}, "", err
				}
				return fileMetadata{}, "", localError(CodeRaced, err)
			}
			if missing || !sameMetadata(after, entry) {
				return fileMetadata{}, "", localError(CodeRaced, nil)
			}
			next, err := openAt(ctx, fd, name, openDirectoryFlags&^unix.O_NOFOLLOW)
			if err != nil {
				return fileMetadata{}, "", err
			}
			opened, err := metadataForFD(ctx, next)
			if err != nil {
				closeDescriptor(next)
				if errorCode(err) == CodeCanceled {
					return fileMetadata{}, "", err
				}
				return fileMetadata{}, "", localError(CodeRaced, err)
			}
			if !sameIdentity(opened, resolved) {
				closeDescriptor(next)
				return fileMetadata{}, "", localError(CodeRaced, nil)
			}
			closeDescriptor(fd)
			fd = next
			prefix = resolvedPath
		} else {
			next, err := openAt(ctx, fd, name, openDirectoryFlags)
			if err != nil {
				return fileMetadata{}, "", err
			}
			opened, err := metadataForFD(ctx, next)
			if err != nil {
				closeDescriptor(next)
				if errorCode(err) == CodeCanceled {
					return fileMetadata{}, "", err
				}
				return fileMetadata{}, "", localError(CodeParentUnsafe, err)
			}
			if !sameIdentity(opened, entry) || opened.uid != 0 || !safeLifecycleDirectory(opened, false, fsperm.Policy{}) {
				closeDescriptor(next)
				return fileMetadata{}, "", localError(CodeParentUnsafe, nil)
			}
			if aclErr := lifecycleACL(ctx, next, true); aclErr != nil {
				closeDescriptor(next)
				return fileMetadata{}, "", classifyLifecycleACLError(CodeParentUnsafe, aclErr)
			}
			closeDescriptor(fd)
			fd = next
			prefix = filepath.Join(prefix, parts[index])
		}
	}
	meta, err := metadataForFD(ctx, fd)
	return meta, prefix, err
}

func (lease *LifecycleLease) binFD() int { return lease.chain[len(lease.chain)-1].fd }

func (lease *LifecycleLease) validate(ctx context.Context) error {
	for _, link := range lease.chain {
		opened, err := metadataForFD(ctx, link.fd)
		if err != nil {
			return err
		}
		if !sameIdentity(opened, link.metadata) || opened.uid != link.metadata.uid || opened.mode != link.metadata.mode || opened.gid != link.metadata.gid {
			return localError(CodeRaced, nil)
		}
		if aclErr := lifecycleACL(ctx, link.fd, link.allowDenyDelete); aclErr != nil {
			return classifyLifecycleACLError(CodeRaced, aclErr)
		}
		if link.parent >= 0 {
			entry, absent, err := metadataAt(ctx, link.parent, link.name)
			if err != nil || absent || (!sameIdentity(entry, link.linkMetadata) || entry.uid != link.linkMetadata.uid || entry.mode != link.linkMetadata.mode || entry.gid != link.linkMetadata.gid) {
				return localError(CodeRaced, err)
			}
			var st unix.Stat_t
			if err := unix.Fstatat(link.parent, link.name, &st, 0); err != nil {
				return localError(CodeRaced, err)
			}
			if st.Ino != opened.inode || uint64(st.Dev) != opened.device {
				return localError(CodeRaced, nil)
			}
		}
	}
	if lease.lock >= 0 {
		opened, err := metadataForFD(ctx, lease.lock)
		if err != nil {
			return err
		}
		entry, absent, err := metadataAt(ctx, lease.binFD(), lifecycleLockName)
		if err != nil {
			return err
		}
		if absent || !sameIdentity(opened, entry) {
			return localError(CodeRaced, nil)
		}
		if !isSafeLock(opened) || !isSafeLock(entry) {
			return localError(CodeLockUnsafe, nil)
		}
		if aclErr := lifecycleACL(ctx, lease.lock, false); aclErr != nil {
			return classifyLifecycleACLError(CodeLockUnsafe, aclErr)
		}
	}
	return checkContext(ctx)
}

func (lease *LifecycleLease) checkCapacity(size int64) error {
	if size < 0 {
		return localError(CodeInvalidArgument, nil)
	}
	var stat unix.Statfs_t
	if err := unix.Fstatfs(lease.binFD(), &stat); err != nil {
		return err
	}
	if size > 0 && (uint64(size) > ^uint64(0)/3 || stat.Bavail < (uint64(size)*3+uint64(stat.Bsize)-1)/uint64(stat.Bsize)) {
		return unix.ENOSPC
	}
	return nil
}

// Close releases the lock and descriptors; the persistent lock is never unlinked.
func (lease *LifecycleLease) Close() error {
	if lease == nil {
		return nil
	}
	var err error
	if lease.lock >= 0 {
		err = releaseLockedDescriptor(lease.lock)
		lease.lock = -1
	}
	for _, link := range lease.chain {
		closeDescriptor(link.fd)
	}
	lease.chain = nil
	return err
}

// OpenInstalled admits a safe owner-owned regular file, allowing mode/link repair.
func (lease *LifecycleLease) OpenInstalled(ctx context.Context) (*os.File, bool, error) {
	meta, absent, err := metadataAt(ctx, lease.binFD(), "w8ro")
	if err != nil || absent {
		return nil, false, err
	}
	if typeOf(meta.mode) != EntryTypeRegular || meta.uid != uint32(unix.Geteuid()) || meta.mode&0o7000 != 0 || !localPermission(meta, lease.policy).Allowed {
		return nil, false, localError(CodeTargetUnsafe, permissionCause(filepath.Join(lifecycleDirectoryPath(lease), "w8ro"), meta, lease.policy))
	}
	fd, err := openAt(ctx, lease.binFD(), "w8ro", openFileFlags)
	if err != nil {
		return nil, false, err
	}
	opened, err := metadataForFD(ctx, fd)
	if err == nil && (!sameMetadata(opened, meta) || lifecycleACL(ctx, fd, false) != nil) {
		err = localError(CodeTargetUnsafe, nil)
	}
	if err != nil {
		closeDescriptor(fd)
		return nil, false, err
	}
	return os.NewFile(uintptr(fd), "installed-binary"), meta.mode&0o7777 == 0o700 && meta.linkCount == 1, nil
}

// Cleanup removes only admitted stage files and old, owned bootstrap directories.
func (lease *LifecycleLease) Cleanup(ctx context.Context, now time.Time, active string) error {
	if err := lease.validate(ctx); err != nil {
		return err
	}
	if _, absent, err := metadataAt(ctx, lease.binFD(), transactionName); err != nil || !absent {
		return localError(CodeTargetUnsafe, err)
	}
	if err := lease.FinishPrevious(ctx); err != nil {
		return err
	}
	if err := lease.cleanupTransactionTemporaries(ctx); err != nil {
		return err
	}
	if err := lease.cleanupStages(ctx); err != nil {
		return err
	}
	fd := lease.chain[lease.homeIndex].fd
	return lease.cleanupBootstraps(ctx, fd, now, active)
}
