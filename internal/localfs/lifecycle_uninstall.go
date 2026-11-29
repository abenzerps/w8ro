package localfs

import (
	"context"
	"errors"
	"slices"
	"strings"

	"golang.org/x/sys/unix"
)

const uninstallEntryLimit = 4096

type uninstallParent struct {
	name     string
	metadata fileMetadata
}
type uninstallEntry struct {
	name     string
	home     bool
	parents  []uninstallParent
	metadata fileMetadata
}

// LifecycleRemoval is a bounded, admitted snapshot, valid only under its lease.
// Children precede their directories; unrelated directory entries are never added.
type LifecycleRemoval struct {
	lease   *LifecycleLease
	entries []uninstallEntry
	binary  *fileMetadata
	index   int
	hook    func(string) error
}

// PlanRemoval inspects every removal target before the first uninstall mutation.
func (lease *LifecycleLease) PlanRemoval(ctx context.Context) (*LifecycleRemoval, error) {
	if err := lease.validate(ctx); err != nil {
		return nil, err
	}
	plan := &LifecycleRemoval{lease: lease}
	names, err := uninstallDirectoryNames(ctx, lease.binFD(), isBinRemovalCandidate, uninstallEntryLimit)
	if err != nil {
		return nil, err
	}
	ordered := []string{previousName, previousNewName, transactionName}
	ordered = append(ordered, lifecycleLingerRemovalNames()...)
	for _, name := range names {
		if transactionTemporary(name) {
			ordered = append(ordered, name)
		}
	}
	for _, name := range names {
		if isStageCleanupCandidate(name) {
			ordered = append(ordered, name)
		}
	}
	for _, name := range ordered {
		if err := plan.inspect(ctx, lease.binFD(), name, false, nil, false); err != nil {
			return nil, err
		}
	}
	homeFD := lease.chain[lease.homeIndex].fd
	remaining := uninstallEntryLimit - len(plan.entries)
	if remaining < 0 {
		return nil, localError(CodeTargetUnsafe, nil)
	}
	names, err = uninstallDirectoryNames(ctx, homeFD, isBootstrapRemovalCandidate, remaining)
	if err != nil {
		return nil, err
	}
	for _, name := range names {
		if err := plan.inspect(ctx, homeFD, name, true, nil, true); err != nil {
			return nil, err
		}
	}
	file, valid, err := lease.OpenInstalled(ctx)
	if err != nil {
		return nil, err
	}
	if file != nil {
		defer func() { _ = file.Close() }()
		if !valid {
			return nil, localError(CodeTargetUnsafe, nil)
		}
		meta, err := metadataForFD(ctx, int(file.Fd()))
		if err != nil {
			return nil, err
		}
		plan.binary = &meta
	}
	return plan, nil
}

func uninstallDirectoryNames(ctx context.Context, fd int, match func(string) (bool, error), maxMatched int) ([]string, error) {
	names, err := readLifecycleDirectoryNames(ctx, fd, match, maxMatched)
	if err != nil {
		if errorCode(err) == CodeTooLarge {
			return nil, localError(CodeTargetUnsafe, err)
		}
		return nil, err
	}
	slices.Sort(names)
	return names, nil
}

func isBinRemovalCandidate(name string) (bool, error) {
	return transactionTemporary(name) || isStageCleanupCandidate(name), nil
}

func isBootstrapRemovalCandidate(name string) (bool, error) {
	return strings.HasPrefix(name, ".w8ro-install.") && len(name) > len(".w8ro-install."), nil
}

func verifyRemovalDescriptor(ctx context.Context, fd int, expected fileMetadata, checkACL func(context.Context, int) error) error {
	opened, err := metadataForFD(ctx, fd)
	if err != nil {
		if errorCode(err) == CodeCanceled {
			return err
		}
		return localError(CodeTargetUnsafe, err)
	}
	if !sameMetadata(expected, opened) {
		return localError(CodeTargetUnsafe, nil)
	}
	if aclErr := checkACL(ctx, fd); aclErr != nil {
		if errors.Is(aclErr, context.Canceled) || errors.Is(aclErr, context.DeadlineExceeded) {
			return localError(CodeCanceled, aclErr)
		}
		return localError(CodeTargetUnsafe, aclErr)
	}
	return nil
}

func (plan *LifecycleRemoval) inspect(ctx context.Context, parent int, name string, home bool, parents []uninstallParent, tree bool) error {
	if len(parents) > 32 || len(plan.entries) >= uninstallEntryLimit {
		return localError(CodeTargetUnsafe, nil)
	}
	meta, absent, err := metadataAt(ctx, parent, name)
	if err != nil || absent {
		return err
	}
	directory := typeOf(meta.mode) == EntryTypeDirectory
	fifo := isBootstrapStreamFIFO(meta, tree, parents, name)
	mode := meta.mode & 07777
	allowed := isOwnedSingleRegular(meta) && (mode == 0600 || mode == 0700)
	if !tree {
		allowed = allowed && (mode == 0600 || name == previousNewName || strings.HasPrefix(name, ".w8ro.stage."))
	}
	if tree && directory {
		allowed = meta.uid == uint32(unix.Geteuid()) && mode == 0700
	}
	if fifo {
		allowed = true
	}
	// A bootstrap root must be a directory, never an unrelated prefixed file.
	if tree && len(parents) == 0 {
		allowed = allowed && directory
	}
	if !allowed {
		return localError(CodeTargetUnsafe, nil)
	}
	flags := openFileFlags
	if directory {
		flags = openDirectoryFlags
	} else if fifo {
		flags = openFileFlags | unix.O_NONBLOCK
	}
	fd, err := openAt(ctx, parent, name, flags)
	if err != nil {
		return err
	}
	defer closeDescriptor(fd)
	if err := verifyRemovalDescriptor(ctx, fd, meta, func(ctx context.Context, fd int) error {
		return lifecycleACL(ctx, fd, false)
	}); err != nil {
		return err
	}
	if directory {
		remaining := uninstallEntryLimit - len(plan.entries) - len(parents) - 1
		if remaining < 0 {
			return localError(CodeTargetUnsafe, nil)
		}
		names, err := uninstallDirectoryNames(ctx, fd, nil, remaining)
		if err != nil {
			return err
		}
		next := append(slices.Clone(parents), uninstallParent{name, meta})
		for _, child := range names {
			if err := plan.inspect(ctx, fd, child, home, next, true); err != nil {
				return err
			}
		}
	}
	if len(plan.entries) >= uninstallEntryLimit {
		return localError(CodeTargetUnsafe, nil)
	}
	plan.entries = append(plan.entries, uninstallEntry{name, home, slices.Clone(parents), meta})
	return nil
}

func (plan *LifecycleRemoval) Remaining() int { return len(plan.entries) - plan.index }

// RemoveNext closes one unlink and parent sync before observing cancellation.
func (plan *LifecycleRemoval) RemoveNext(ctx context.Context) (bool, error) {
	if plan.Remaining() == 0 {
		return false, nil
	}
	lease := plan.lease
	if err := lease.validate(ctx); err != nil {
		return false, err
	}
	entry := plan.entries[plan.index]
	parent := lease.binFD()
	if entry.home {
		parent = lease.chain[lease.homeIndex].fd
	}
	var descriptors []int
	defer func() {
		for _, fd := range descriptors {
			closeDescriptor(fd)
		}
	}()
	for _, part := range entry.parents {
		fd, err := openAt(ctx, parent, part.name, openDirectoryFlags)
		if err != nil {
			return false, err
		}
		descriptors = append(descriptors, fd)
		meta, err := metadataForFD(ctx, fd)
		current, absent, pathErr := metadataAt(ctx, parent, part.name)
		if err != nil || pathErr != nil || absent || !sameIdentity(meta, part.metadata) || !sameIdentity(meta, current) || meta.uid != part.metadata.uid || meta.mode != part.metadata.mode || lifecycleACL(ctx, fd, false) != nil {
			return false, localError(CodeRaced, err)
		}
		parent = fd
	}
	removed, err := plan.unlink(ctx, parent, entry.name, entry.metadata)
	if err == nil {
		plan.index++
	}
	return removed, err
}

func (plan *LifecycleRemoval) unlink(ctx context.Context, parent int, name string, expected fileMetadata) (bool, error) {
	return plan.unlinkWithACL(ctx, parent, name, expected, func(ctx context.Context, fd int) error {
		return lifecycleACL(ctx, fd, false)
	})
}

func isBootstrapStreamFIFO(meta fileMetadata, tree bool, parents []uninstallParent, name string) bool {
	return tree && len(parents) == 1 && name == "stream" &&
		meta.mode&unix.S_IFMT == unix.S_IFIFO &&
		meta.uid == uint32(unix.Geteuid()) &&
		meta.linkCount == 1 &&
		meta.mode&07777 == 0600
}

func (plan *LifecycleRemoval) unlinkWithACL(ctx context.Context, parent int, name string, expected fileMetadata, checkACL func(context.Context, int) error) (bool, error) {
	flags, unlinkFlags := openFileFlags, 0
	directory := typeOf(expected.mode) == EntryTypeDirectory
	if directory {
		flags, unlinkFlags = openDirectoryFlags, unix.AT_REMOVEDIR
	} else if expected.mode&unix.S_IFMT == unix.S_IFIFO {
		flags = openFileFlags | unix.O_NONBLOCK
	}
	current, absent, err := metadataAt(ctx, parent, name)
	if err != nil || absent {
		return false, err
	}
	equal := sameMetadata(current, expected)
	if directory {
		equal = sameIdentity(current, expected) && current.mode == expected.mode && current.uid == expected.uid
	}
	if !equal {
		return false, localError(CodeRaced, nil)
	}
	fd, err := openAt(ctx, parent, name, flags)
	if err != nil {
		return false, err
	}
	defer closeDescriptor(fd)
	meta, err := metadataForFD(ctx, fd)
	if err != nil || !sameMetadata(meta, current) || checkACL(ctx, fd) != nil {
		return false, localError(CodeRaced, err)
	}
	if plan.hook != nil {
		if err := plan.hook("before-unlink"); err != nil {
			return false, err
		}
	}
	after, absent, err := metadataAt(ctx, parent, name)
	if err != nil || absent || !sameMetadata(after, meta) {
		return false, localError(CodeRaced, err)
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if err := unix.Unlinkat(parent, name, unlinkFlags); err != nil {
		return false, err
	}
	if plan.hook != nil {
		if err := plan.hook("after-unlink"); err != nil {
			return true, err
		}
	}
	if err := syncLifecycleDescriptor(parent); err != nil {
		return true, err
	}
	if plan.hook != nil {
		if err := plan.hook("after-sync"); err != nil {
			return true, err
		}
	}
	return true, nil
}

func (plan *LifecycleRemoval) RemoveBinary(ctx context.Context) (bool, error) {
	if err := plan.lease.validate(ctx); err != nil {
		return false, err
	}
	if plan.binary == nil {
		_, absent, err := metadataAt(ctx, plan.lease.binFD(), "w8ro")
		if err != nil || !absent {
			return false, localError(CodeRaced, err)
		}
		return false, nil
	}
	return plan.unlink(ctx, plan.lease.binFD(), "w8ro", *plan.binary)
}

// RemoveLock is the final namespace mutation. No lease operation may follow it.
// The descriptor stays locked until Close; a new pathname inode may be acquired.
func (plan *LifecycleRemoval) RemoveLock(ctx context.Context) error {
	lease := plan.lease
	if err := lease.validate(ctx); err != nil {
		return err
	}
	meta, err := metadataForFD(ctx, lease.lock)
	if err != nil {
		return err
	}
	_, err = plan.unlink(ctx, lease.binFD(), lifecycleLockName, meta)
	return err
}
