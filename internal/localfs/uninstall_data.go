package localfs

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"time"

	"github.com/abenzerps/w8ro/internal/config"
	"golang.org/x/sys/unix"
)

// DataRemoval owns an existing data root and, when locked, its state lease.
// It never creates a missing root or reads file contents.
type DataRemoval struct {
	scoped       *ScopedEntry
	parent, root int
	lease        *LockLease
	entries      []uninstallEntry
	index        int
	workspaces   []int
	closeErr     error
	hook         func(string) error
}

func openUninstallData(ctx context.Context, home string) (*DataRemoval, error) {
	target, _ := NewEntryName(config.StateFileName)
	lock, _ := NewEntryName(config.MutationLockFileName)
	scoped, err := NewScopedEntry(filepath.Join(home, config.StateDirName), target, lock)
	if err != nil {
		return nil, err
	}
	parent, err := scoped.openParent(ctx)
	if err != nil {
		return nil, err
	}
	root, snapshot, safe, err := scoped.openRoot(ctx, parent)
	if err != nil {
		closeDescriptor(parent)
		return nil, err
	}
	if snapshot.Exists && !safe {
		closeDescriptor(parent)
		return nil, localError(CodeRootUnsafe, nil)
	}
	return &DataRemoval{scoped: scoped, parent: parent, root: root}, nil
}

// UninstallDataPresent observes only root metadata; it never scans or locks data.
func UninstallDataPresent(ctx context.Context, home string) (bool, error) {
	plan, err := openUninstallData(ctx, home)
	if err != nil {
		return false, err
	}
	return uninstallDataPresence(ctx, plan)
}

func uninstallDataPresence(ctx context.Context, plan *DataRemoval) (present bool, result error) {
	defer func() {
		for _, fd := range []int{plan.root, plan.parent} {
			if fd >= 0 {
				result = errors.Join(result, unix.Close(fd))
			}
		}
		plan.root, plan.parent = -1, -1
	}()
	if plan.RootPresent() {
		return true, plan.scoped.validateMutationRoot(ctx, plan.parent, plan.root)
	}
	_, absent, err := metadataAt(ctx, plan.parent, plan.scoped.root.String())
	if err != nil {
		return false, err
	}
	if !absent {
		return false, localError(CodeRaced, nil)
	}
	return false, nil
}

// RootPresent reports whether this removal admitted an existing root.
func (plan *DataRemoval) RootPresent() bool { return plan.root >= 0 }

// CheckUninstallData scans under the state lock without creating a missing root.
// An existing root may receive its missing canonical lock, as for a state writer.
func CheckUninstallData(ctx context.Context, home string) error {
	return CheckUninstallDataWithWait(ctx, home, nil)
}

// CheckUninstallDataWithWait is a test seam for CheckUninstallData that injects
// the busy-lock wait callback without altering production behavior. When wait
// is nil, the production wait callback is used.
func CheckUninstallDataWithWait(ctx context.Context, home string, wait func(context.Context) error) error {
	if wait == nil {
		wait = waitUninstallDataLock
	}
	bounded, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	plan, err := lockUninstallData(bounded, home, wait)
	if err != nil {
		return err
	}
	return plan.Close()
}

// LockUninstallData joins mutation.lock without creating a missing data root.
// A deadline is required; every retry reopens and revalidates the namespace.
func LockUninstallData(ctx context.Context, home string) (*DataRemoval, error) {
	return lockUninstallData(ctx, home, waitUninstallDataLock)
}

func lockUninstallData(ctx context.Context, home string, wait func(context.Context) error) (result *DataRemoval, resultErr error) {
	defer func() {
		if errors.Is(resultErr, context.DeadlineExceeded) {
			resultErr = localError(CodeLockBusy, resultErr)
		}
	}()
	if _, bounded := ctx.Deadline(); !bounded {
		return nil, localError(CodeInvalidArgument, nil)
	}
	for {
		plan, err := openUninstallData(ctx, home)
		if err != nil {
			return nil, err
		}
		if plan.root < 0 {
			return plan, nil
		}
		fd, err := plan.scoped.openMutationLock(ctx, plan.root)
		if err == nil {
			err = tryLockDescriptor(ctx, fd)
			if err == nil {
				plan.lease = &LockLease{state: &lockLeaseState{scoped: plan.scoped, parentFD: plan.parent, rootFD: plan.root, lockFD: fd, active: true}}
				err = plan.validate(ctx)
				if err == nil {
					err = plan.scan(ctx)
				}
				if err == nil {
					return plan, nil
				}
			} else {
				closeDescriptor(fd)
			}
		}
		_ = plan.Close()
		if errorCode(err) != CodeLockBusy {
			return nil, err
		}
		if err := wait(ctx); err != nil {
			return nil, err
		}
	}
}

func waitUninstallDataLock(ctx context.Context) error {
	timer := time.NewTimer(exclusiveLockRetryInterval)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return checkContext(ctx)
	case <-timer.C:
		return nil
	}
}

func (plan *DataRemoval) scan(ctx context.Context) error {
	if err := lifecycleACL(ctx, plan.root, false); err != nil {
		return localError(CodeRootUnsafe, err)
	}
	names, err := plan.scoped.inspection.directoryNames(ctx, plan.root)
	if err != nil {
		return err
	}
	var temps, targets []uninstallEntry
	var state *uninstallEntry
	for _, name := range names {
		if validationDirectoryName(name) {
			entries, err := plan.scanValidationWorkspace(ctx, name)
			if err != nil {
				return err
			}
			temps = append(temps, entries...)
			continue
		}
		known, temporary := name == config.MutationLockFileName, false
		for _, target := range config.DataFileNames() {
			entry, _ := NewEntryName(target)
			matcher := *plan.scoped
			matcher.target = entry
			if name == target {
				known = true
			}
			if matcher.isTemporaryName(name) {
				known, temporary = true, true
			}
		}
		if !known {
			return localError(CodeTargetUnsafe, nil)
		}
		meta, err := plan.inspect(ctx, name)
		if err != nil {
			return err
		}
		if name == config.MutationLockFileName {
			if !isSafeLock(meta) {
				return localError(CodeLockUnsafe, nil)
			}
			continue
		}
		entry := uninstallEntry{name: name, metadata: meta}
		switch {
		case temporary:
			temps = append(temps, entry)
		case name == config.StateFileName:
			state = &entry
		default:
			targets = append(targets, entry)
		}
	}
	plan.entries = append(temps, targets...)
	if state != nil {
		plan.entries = append(plan.entries, *state)
	}
	plan.index = 0
	return plan.scoped.validateMutationRoot(ctx, plan.parent, plan.root)
}

func (plan *DataRemoval) inspect(ctx context.Context, name string) (fileMetadata, error) {
	meta, absent, err := metadataAt(ctx, plan.root, name)
	if err != nil {
		return fileMetadata{}, err
	}
	if absent {
		return fileMetadata{}, localError(CodeRaced, nil)
	}
	if !isSafeCanonicalFile(meta) {
		return fileMetadata{}, localError(CodeTargetUnsafe, nil)
	}
	fd, err := openAt(ctx, plan.root, name, openFileFlags)
	if err != nil {
		if errors.Is(err, unix.EACCES) || errors.Is(err, unix.EPERM) {
			return fileMetadata{}, localError(CodeTargetUnsafe, err)
		}
		return fileMetadata{}, classifyVerifiedOpenError(err)
	}
	defer closeDescriptor(fd)
	opened, err := metadataForFD(ctx, fd)
	if err != nil || !sameMetadata(meta, opened) {
		return fileMetadata{}, localError(CodeRaced, err)
	}
	if err := lifecycleACL(ctx, fd, false); err != nil {
		return fileMetadata{}, localError(CodeTargetUnsafe, err)
	}
	return meta, nil
}

func (plan *DataRemoval) scanValidationWorkspace(ctx context.Context, name string) ([]uninstallEntry, error) {
	fd, present, err := plan.scoped.openValidationResidue(ctx, plan.root, name)
	if err != nil || !present {
		return nil, uninstallWorkspaceError(err)
	}
	if err := tryLockDescriptor(ctx, fd); err != nil {
		closeDescriptor(fd)
		return nil, err
	}
	plan.workspaces = append(plan.workspaces, fd)
	present, err = plan.scoped.validationResiduePresent(ctx, plan.root, name, fd)
	if err != nil || !present {
		return nil, uninstallWorkspaceError(err)
	}
	var removals []validationRemoval
	defer func() {
		for _, entry := range removals {
			closeDescriptor(entry.fd)
		}
	}()
	count := 0
	if err := plan.scoped.scanValidationDirectory(ctx, fd, 0, &count, &removals); err != nil {
		return nil, uninstallWorkspaceError(err)
	}
	root, err := metadataForFD(ctx, fd)
	if err != nil {
		return nil, err
	}
	directories := make(map[int]validationRemoval)
	for _, entry := range removals {
		if entry.directory {
			directories[entry.fd] = entry
		}
	}
	entries := make([]uninstallEntry, 0, len(removals)+1)
	for _, entry := range removals {
		var parents []uninstallParent
		for parent := entry.parentFD; parent != fd; {
			directory, found := directories[parent]
			if !found || len(parents) >= 8 {
				return nil, localError(CodeTargetUnsafe, nil)
			}
			parents = append(parents, uninstallParent{directory.name, directory.identity})
			parent = directory.parentFD
		}
		parents = append(parents, uninstallParent{name, root})
		slices.Reverse(parents)
		entries = append(entries, uninstallEntry{name: entry.name, parents: parents, metadata: entry.identity})
	}
	return append(entries, uninstallEntry{name: name, metadata: root}), nil
}

func uninstallWorkspaceError(err error) error {
	switch errorCode(err) {
	case CodeTemporaryUnsafe, CodeRootUnsafe, CodeRaced, CodeTooLarge:
		return localError(CodeTargetUnsafe, err)
	default:
		return err
	}
}

func (plan *DataRemoval) validate(ctx context.Context) error {
	if plan.lease == nil {
		return localError(CodeLeaseClosed, nil)
	}
	state, err := plan.lease.lockActive(ctx)
	if err != nil {
		return err
	}
	defer state.mu.Unlock()
	if err := state.validate(ctx); err != nil {
		return err
	}
	if err := lifecycleACL(ctx, plan.root, false); err != nil {
		return localError(CodeRootUnsafe, err)
	}
	if err := lifecycleACL(ctx, state.lockFD, false); err != nil {
		return localError(CodeTargetUnsafe, err)
	}
	return nil
}

func (plan *DataRemoval) Remaining() int { return len(plan.entries) - plan.index }

// RemoveNext unlinks one exact admitted entry and syncs its parent.
func (plan *DataRemoval) RemoveNext(ctx context.Context) error {
	if err := plan.validate(ctx); err != nil {
		return err
	}
	if plan.Remaining() == 0 {
		return nil
	}
	entry := plan.entries[plan.index]
	removal := LifecycleRemoval{hook: plan.hook}
	var removed bool
	var err error
	if len(entry.parents) > 0 || validationDirectoryName(entry.name) {
		removed, err = plan.removeValidationEntry(ctx, &removal, entry)
	} else {
		removed, err = removal.unlink(ctx, plan.root, entry.name, entry.metadata)
	}
	if !removed && err == nil {
		return localError(CodeRaced, nil)
	}
	if err == nil {
		plan.index++
	}
	return err
}

func (plan *DataRemoval) removeValidationEntry(ctx context.Context, removal *LifecycleRemoval, entry uninstallEntry) (bool, error) {
	parent := plan.root
	var descriptors []int
	defer func() {
		for _, fd := range descriptors {
			closeDescriptor(fd)
		}
	}()
	for _, part := range entry.parents {
		fd, err := plan.scoped.openValidationNode(ctx, parent, part.name, true)
		if err != nil {
			return false, err
		}
		descriptors = append(descriptors, fd)
		meta, err := metadataForFD(ctx, fd)
		if err != nil || !sameIdentity(meta, part.metadata) || meta.uid != part.metadata.uid || meta.mode != part.metadata.mode {
			return false, firstError(err, localError(CodeRaced, nil))
		}
		parent = fd
	}
	checkACL := plan.scoped.checkTemporaryACL
	if typeOf(entry.metadata.mode) == EntryTypeDirectory {
		checkACL = plan.scoped.checkRootACL
	}
	return removal.unlinkWithACL(ctx, parent, entry.name, entry.metadata, checkACL)
}

// Finish is the terminal mutation window: lock unlink, root rmdir, parent sync.
// After lock unlink no other file may be removed, including a recreated lock.
func (plan *DataRemoval) Finish(ctx context.Context) (bool, error) {
	if plan.root < 0 {
		_, absent, err := metadataAt(ctx, plan.parent, plan.scoped.root.String())
		if err != nil || !absent {
			return false, localError(CodeRaced, err)
		}
		return true, nil
	}
	if err := plan.validate(ctx); err != nil {
		return false, err
	}
	names, err := directoryNames(ctx, plan.root)
	if err != nil {
		return false, err
	}
	if plan.Remaining() != 0 || !slices.Equal(names, []string{config.MutationLockFileName}) {
		return false, localError(CodeRaced, nil)
	}
	meta, err := metadataForFD(ctx, plan.lease.state.lockFD)
	if err != nil {
		return false, err
	}
	removal := LifecycleRemoval{hook: plan.hook}
	if _, err := removal.unlink(ctx, plan.root, config.MutationLockFileName, meta); err != nil {
		return false, err
	}
	root, err := metadataForFD(ctx, plan.root)
	if err != nil {
		return false, err
	}
	return removal.unlink(ctx, plan.parent, plan.scoped.root.String(), root)
}

func (plan *DataRemoval) Close() error {
	for _, fd := range plan.workspaces {
		plan.closeErr = errors.Join(plan.closeErr, releaseLockedDescriptor(fd))
	}
	plan.workspaces = nil
	if plan.lease != nil {
		return errors.Join(plan.closeErr, plan.lease.Close())
	}
	closeDescriptor(plan.root)
	closeDescriptor(plan.parent)
	plan.root, plan.parent = -1, -1
	return plan.closeErr
}
