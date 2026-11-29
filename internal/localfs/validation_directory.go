package localfs

import (
	"context"
	"encoding/hex"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

const validationDirectoryPrefix = ".openclaw-validate-"

// ValidationDirectory owns a private, parent-only directory lease. No descriptor
// is inherited by the validator child. Its files never leave the admitted root.
type ValidationDirectory struct {
	scoped   *ScopedEntry
	parentFD int
	rootFD   int
	fd       int
	name     string
	path     string
	once     sync.Once
	closeErr error
}

// CreateValidationDirectory allocates the OpenClaw validator's candidate and
// state directory. The canonical mutation lock is released before returning.
func (scoped *ScopedEntry) CreateValidationDirectory(ctx context.Context, candidate []byte) (directory *ValidationDirectory, result error) {
	if ctx == nil || len(candidate) == 0 {
		return nil, localError(CodeInvalidArgument, nil)
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	lease, err := scoped.AcquireExclusive(ctx)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err := lease.Close(); err != nil {
			result = errors.Join(result, err)
		}
		if result != nil && directory != nil {
			cleanupCtx, cleanupCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cleanupCancel()
			result = errors.Join(result, directory.Close(cleanupCtx))
			directory = nil
		}
	}()
	state, err := lease.lockActive(ctx)
	if err != nil {
		return nil, err
	}
	defer state.mu.Unlock()
	if err := state.validate(ctx); err != nil {
		return nil, err
	}
	if err := state.cleanupValidationDirectories(ctx); err != nil {
		return nil, err
	}
	directory, err = state.createValidationDirectory(ctx)
	if err != nil {
		return directory, err
	}
	if err := directory.writeCandidate(ctx, candidate); err != nil {
		return directory, err
	}
	return directory, state.validate(ctx)
}

// Path is the admitted absolute directory passed to the validator.
func (directory *ValidationDirectory) Path() string { return directory.path }

// Close removes only the leased directory, after a complete bounded safety
// scan. A failure leaves private residue for the next validation to inspect.
func (directory *ValidationDirectory) Close(ctx context.Context) error {
	directory.once.Do(func() {
		defer closeDescriptor(directory.parentFD)
		defer closeDescriptor(directory.rootFD)
		defer func() { directory.closeErr = errors.Join(directory.closeErr, releaseLockedDescriptor(directory.fd)) }()
		if err := directory.scoped.validateMutationRoot(ctx, directory.parentFD, directory.rootFD); err != nil {
			directory.closeErr = err
			return
		}
		directory.closeErr = directory.scoped.removeValidationDirectory(ctx, directory.rootFD, directory.name, directory.fd)
	})
	return directory.closeErr
}

func (state *lockLeaseState) cleanupValidationDirectories(ctx context.Context) error {
	names, err := state.scoped.inspection.directoryNames(ctx, state.rootFD)
	if err != nil {
		return err
	}
	for _, name := range names {
		if !validationDirectoryName(name) {
			continue
		}
		fd, present, err := state.scoped.openValidationResidue(ctx, state.rootFD, name)
		if err != nil {
			return err
		}
		if !present {
			continue
		}
		if err := tryLockDescriptor(ctx, fd); err != nil {
			closeDescriptor(fd)
			if errorCode(err) == CodeLockBusy {
				continue
			}
			return err
		}
		present, err = state.scoped.validationResiduePresent(ctx, state.rootFD, name, fd)
		if err == nil && present {
			err = state.validate(ctx)
		}
		if err == nil && present {
			err = state.scoped.removeValidationDirectory(ctx, state.rootFD, name, fd)
		}
		closeErr := releaseLockedDescriptor(fd)
		if err != nil || closeErr != nil {
			return errors.Join(err, closeErr)
		}
	}
	return nil
}

// A listed workspace may have been removed by its parent's Close, which does
// not take mutation.lock. Only proven absence is ignored; replacement and
// unsafe existing entries retain their errors.
func (scoped *ScopedEntry) openValidationResidue(ctx context.Context, parentFD int, name string) (int, bool, error) {
	fd, err := scoped.openValidationNode(ctx, parentFD, name, true)
	if err == nil {
		return fd, true, nil
	}
	_, absent, probeErr := metadataAt(ctx, parentFD, name)
	if probeErr == nil && absent {
		return -1, false, nil
	}
	return -1, false, firstError(err, probeErr)
}

func (scoped *ScopedEntry) validationResiduePresent(ctx context.Context, parentFD int, name string, fd int) (bool, error) {
	current, absent, err := metadataAt(ctx, parentFD, name)
	if err != nil || absent {
		return false, err
	}
	opened, err := metadataForFD(ctx, fd)
	if err != nil {
		return false, err
	}
	if !sameIdentity(current, opened) || !isSafeRoot(current) || !isSafeRoot(opened) {
		return false, localError(CodeTemporaryUnsafe, nil)
	}
	if err := scoped.checkRootACL(ctx, fd); err != nil {
		return false, err
	}
	return true, nil
}

func validationDirectoryName(name string) bool {
	if !strings.HasPrefix(name, validationDirectoryPrefix) {
		return false
	}
	suffix := strings.TrimPrefix(name, validationDirectoryPrefix)
	if len(suffix) != temporaryRandomBytes*2 {
		return false
	}
	for _, character := range suffix {
		if !(character >= '0' && character <= '9' || character >= 'a' && character <= 'f') {
			return false
		}
	}
	return true
}

func (state *lockLeaseState) createValidationDirectory(ctx context.Context) (*ValidationDirectory, error) {
	for range maximumCreateAttempts {
		var random [temporaryRandomBytes]byte
		if err := state.scoped.operations.random(random[:]); err != nil {
			return nil, localError(CodeIOUnavailable, err)
		}
		name := validationDirectoryPrefix + hex.EncodeToString(random[:])
		if err := mkdirAt(ctx, state.rootFD, name, 0o700); err != nil {
			if errors.Is(err, unix.EEXIST) {
				continue
			}
			return nil, err
		}
		fd, err := state.scoped.openValidationNode(ctx, state.rootFD, name, true)
		if err != nil {
			return nil, err
		}
		if err := tryLockDescriptor(ctx, fd); err != nil {
			closeDescriptor(fd)
			return nil, err
		}
		rootFD, err := duplicateDescriptorCloseOnExec(ctx, state.rootFD)
		if err != nil {
			_ = releaseLockedDescriptor(fd)
			return nil, err
		}
		parentFD, err := duplicateDescriptorCloseOnExec(ctx, state.parentFD)
		if err != nil {
			closeDescriptor(rootFD)
			_ = releaseLockedDescriptor(fd)
			return nil, err
		}
		parts := append([]string{string(filepath.Separator)}, state.scoped.parentComponents...)
		parts = append(parts, state.scoped.root.String(), name)
		return &ValidationDirectory{scoped: state.scoped, parentFD: parentFD, rootFD: rootFD, fd: fd, name: name, path: filepath.Join(parts...)}, nil
	}
	return nil, localError(CodeIOUnavailable, nil)
}

func (directory *ValidationDirectory) writeCandidate(ctx context.Context, candidate []byte) (result error) {
	fd, err := openAtMode(ctx, directory.fd, "openclaw.json", temporaryOpenFlags, 0o600)
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, unix.Close(fd)) }()
	if err := setDescriptorMode(fd, 0o600); err != nil {
		return err
	}
	if err := directory.scoped.checkTemporaryACL(ctx, fd); err != nil {
		return err
	}
	if err := writeFull(ctx, directory.scoped.operations.write, fd, candidate); err != nil {
		return err
	}
	return mkdirAt(ctx, directory.fd, "state", 0o700)
}

func (scoped *ScopedEntry) openValidationNode(ctx context.Context, parentFD int, name string, isDirectory bool) (int, error) {
	before, absent, err := metadataAt(ctx, parentFD, name)
	if err != nil || absent {
		return -1, firstError(err, localError(CodeRaced, nil))
	}
	safe, flags := isSafeCanonicalFile(before), openFileFlags
	if isDirectory {
		safe, flags = isSafeRoot(before), openDirectoryFlags
	}
	if !safe {
		return -1, localError(CodeTemporaryUnsafe, nil)
	}
	fd, err := scoped.inspectionOpenAt(ctx, parentFD, name, flags)
	if err != nil {
		return -1, classifyVerifiedOpenError(err)
	}
	opened, err := metadataForFD(ctx, fd)
	matching := sameMetadata(before, opened)
	if isDirectory {
		// A live parent's Close can change directory size/link count before
		// this opener acquires the lease. Admission still pins identity,
		// ownership, mode and ACL; subtree scanning follows lease acquisition.
		matching = sameIdentity(before, opened) && before.uid == opened.uid && before.gid == opened.gid && before.mode == opened.mode
	}
	if err == nil && !matching {
		err = localError(CodeRaced, nil)
	}
	if err == nil {
		if isDirectory {
			err = scoped.checkRootACL(ctx, fd)
		} else {
			err = scoped.checkTemporaryACL(ctx, fd)
		}
	}
	if err != nil {
		closeDescriptor(fd)
		return -1, err
	}
	return fd, nil
}

type validationRemoval struct {
	parentFD  int
	fd        int
	name      string
	identity  fileMetadata
	directory bool
}

func (scoped *ScopedEntry) removeValidationDirectory(ctx context.Context, parentFD int, name string, fd int) error {
	var removals []validationRemoval
	defer func() {
		for _, removal := range removals {
			closeDescriptor(removal.fd)
		}
	}()
	count := 0
	if err := scoped.scanValidationDirectory(ctx, fd, 0, &count, &removals); err != nil {
		return err
	}
	identity, err := metadataForFD(ctx, fd)
	if err != nil {
		return err
	}
	removals = append(removals, validationRemoval{parentFD: parentFD, fd: -1, name: name, identity: identity, directory: true})
	for _, removal := range removals {
		workspace, missing, err := metadataAt(ctx, parentFD, name)
		if err != nil || missing || !sameIdentity(workspace, identity) || !isSafeRoot(workspace) {
			return firstError(err, localError(CodeRaced, nil))
		}
		current, absent, err := metadataAt(ctx, removal.parentFD, removal.name)
		if err != nil || absent || !sameIdentity(current, removal.identity) || current.mode != removal.identity.mode || current.uid != removal.identity.uid || !removal.directory && current.linkCount != removal.identity.linkCount {
			return firstError(err, localError(CodeRaced, nil))
		}
		checkFD := removal.fd
		if checkFD < 0 {
			checkFD = fd
		}
		flags := 0
		if removal.directory {
			flags = unix.AT_REMOVEDIR
			err = scoped.checkRootACL(ctx, checkFD)
		} else {
			err = scoped.checkTemporaryACL(ctx, checkFD)
		}
		if err != nil {
			return err
		}
		if err := unix.Unlinkat(removal.parentFD, removal.name, flags); err != nil {
			return localError(CodeCleanupFailed, err)
		}
	}
	return nil
}

func (scoped *ScopedEntry) scanValidationDirectory(ctx context.Context, fd, depth int, count *int, removals *[]validationRemoval) error {
	if depth > 8 {
		return localError(CodeTooLarge, nil)
	}
	names, err := directoryNames(ctx, fd)
	if err != nil {
		return err
	}
	for _, name := range names {
		*count++
		if *count > maximumDirectoryEntries {
			return localError(CodeTooLarge, nil)
		}
		identity, absent, err := metadataAt(ctx, fd, name)
		if err != nil || absent {
			return firstError(err, localError(CodeRaced, nil))
		}
		isDirectory := typeOf(identity.mode) == EntryTypeDirectory
		childFD, err := scoped.openValidationNode(ctx, fd, name, isDirectory)
		if err != nil {
			return err
		}
		if isDirectory {
			if err := scoped.scanValidationDirectory(ctx, childFD, depth+1, count, removals); err != nil {
				closeDescriptor(childFD)
				return err
			}
		}
		*removals = append(*removals, validationRemoval{parentFD: fd, fd: childFD, name: name, identity: identity, directory: isDirectory})
	}
	return nil
}
