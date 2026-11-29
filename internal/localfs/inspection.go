package localfs

import (
	"context"
	"errors"
	"path/filepath"
	"runtime"
	"sort"
	"strings"

	"github.com/abenzerps/w8ro/internal/fsperm"
	"golang.org/x/sys/unix"
)

const (
	openDirectoryFlags      = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_CLOEXEC | unix.O_NOFOLLOW
	openFileFlags           = unix.O_RDONLY | unix.O_CLOEXEC | unix.O_NOFOLLOW | unix.O_NONBLOCK
	inspectionLockOpenFlags = unix.O_RDONLY | unix.O_CLOEXEC | unix.O_NOFOLLOW | unix.O_NONBLOCK
	maximumEINTRRetries     = 128
)

type EntryType uint8

const (
	EntryTypeUnknown EntryType = iota
	EntryTypeRegular
	EntryTypeDirectory
	EntryTypeSymlink
	EntryTypeOther
)

type EntrySnapshot struct {
	Exists    bool
	Type      EntryType
	Device    uint64
	Inode     uint64
	UID       uint32
	Mode      uint32
	LinkCount uint64
	Size      int64
}

type NamedEntrySnapshot struct {
	Name  EntryName
	Entry EntrySnapshot
}

type LockState uint8

const (
	LockStateNotInspected LockState = iota
	LockStateAbsent
	LockStateShared
	LockStateBusy
	LockStateUnsafe
)

type TargetState uint8

const (
	TargetStateNotInspected TargetState = iota
	TargetStateAbsent
	TargetStateRead
	TargetStateTooLarge
	TargetStateUnsafe
)

type InspectionStability uint8

const (
	InspectionNotScanned InspectionStability = iota
	InspectionStable
	InspectionRaced
)

type Inspection struct {
	ParentSafe bool
	Root       EntrySnapshot

	Lock      EntrySnapshot
	LockState LockState

	Target         EntrySnapshot
	TargetState    TargetState
	TargetContent  []byte
	TargetTooLarge bool

	Temporaries        []NamedEntrySnapshot
	UnsafeTemporaries  []NamedEntrySnapshot
	TemporariesScanned bool
	Stability          InspectionStability
}

type fileMetadata struct {
	device    uint64
	inode     uint64
	uid       uint32
	gid       uint32
	mode      uint32
	linkCount uint64
	size      int64
}

type inspectionOperations struct {
	openAt         func(int, string, int) (int, error)
	statAt         func(int, string) (fileMetadata, error)
	statFD         func(int) (fileMetadata, error)
	read           func(int, []byte) (int, error)
	flock          func(int, int) error
	closeLock      func(int) error
	directoryNames func(context.Context, int) ([]string, error)
}

func newInspectionOperations() inspectionOperations {
	return inspectionOperations{
		openAt:         func(fd int, name string, flags int) (int, error) { return unix.Openat(fd, name, flags, 0) },
		statAt:         platformFstatat,
		statFD:         platformFstat,
		read:           unix.Read,
		flock:          unix.Flock,
		closeLock:      unix.Close,
		directoryNames: directoryNames,
	}
}

func (operations inspectionOperations) valid() bool {
	return operations.openAt != nil && operations.statAt != nil && operations.statFD != nil && operations.read != nil &&
		operations.flock != nil && operations.closeLock != nil && operations.directoryNames != nil
}

func (scoped *ScopedEntry) inspect(ctx context.Context, limit int64) (result Inspection, resultErr error) {
	result = Inspection{
		Temporaries:       make([]NamedEntrySnapshot, 0),
		UnsafeTemporaries: make([]NamedEntrySnapshot, 0),
	}
	lockFD := -1
	sharedLockHeld := false
	defer func() {
		if lockFD >= 0 {
			closeErr := scoped.closeInspectionLock(lockFD, sharedLockHeld)
			lockFD = -1
			if closeErr != nil {
				clear(result.TargetContent)
				result = Inspection{}
				resultErr = closeErr
			}
		}
		if resultErr != nil {
			clear(result.TargetContent)
			result = Inspection{}
		}
	}()

	parentFD, err := scoped.openParent(ctx)
	if err != nil {
		return Inspection{}, err
	}
	defer closeDescriptor(parentFD)
	result.ParentSafe = true

	rootFD, root, safe, err := scoped.openRoot(ctx, parentFD)
	result.Root = root
	if err != nil {
		return Inspection{}, err
	}
	if !root.Exists || !safe {
		return result, nil
	}
	defer closeDescriptor(rootFD)

	rootEntryInitial, rootAbsent, err := scoped.inspectionMetadataAt(ctx, parentFD, scoped.root.String())
	if err != nil {
		return Inspection{}, err
	}
	rootFDInitial, err := scoped.inspectionMetadataForFD(ctx, rootFD)
	if err != nil {
		return Inspection{}, err
	}
	if rootAbsent || !sameIdentity(rootEntryInitial, rootFDInitial) {
		result.Stability = InspectionRaced
		return result, nil
	}
	if !isSafeRoot(rootEntryInitial) || !isSafeRoot(rootFDInitial) {
		if !isSafeRoot(rootFDInitial) {
			result.Root = snapshotOf(rootFDInitial)
		} else {
			result.Root = snapshotOf(rootEntryInitial)
		}
		return result, nil
	}
	result.Root = snapshotOf(rootFDInitial)

	raced := false
	lockOpened := false
	var lockEntryInitial, lockFDInitial fileMetadata
	lockEntryInitial, lockAbsent, err := scoped.inspectionMetadataAt(ctx, rootFD, scoped.lock.String())
	if err != nil {
		return Inspection{}, err
	}
	switch {
	case lockAbsent:
		result.LockState = LockStateAbsent
	case !isSafeLock(lockEntryInitial):
		result.Lock = snapshotOf(lockEntryInitial)
		result.LockState = LockStateUnsafe
	default:
		lockFD, err = scoped.inspectionOpenAt(ctx, rootFD, scoped.lock.String(), inspectionLockOpenFlags)
		if err != nil {
			if isInspectionRaceError(err) {
				raced = true
				break
			}
			return Inspection{}, classifyInspectionOpenError(err)
		}
		lockOpened = true
		lockFDInitial, err = scoped.inspectionMetadataForFD(ctx, lockFD)
		if err != nil {
			return Inspection{}, err
		}
		result.Lock = snapshotOf(lockFDInitial)
		if !isSafeLock(lockFDInitial) {
			result.LockState = LockStateUnsafe
			raced = true
		}
		if !sameMetadata(lockEntryInitial, lockFDInitial) {
			raced = true
		}
		if err := scoped.checkLockACL(ctx, lockFD); err != nil {
			if !isACLPolicyError(err) {
				return Inspection{}, err
			}
			result.LockState = LockStateUnsafe
			raced = true
		}
		if !raced {
			result.LockState, err = scoped.acquireInspectionLock(ctx, lockFD)
			if err != nil {
				return Inspection{}, err
			}
			sharedLockHeld = result.LockState == LockStateShared
		}
	}

	targetFD := -1
	defer func() { closeDescriptor(targetFD) }()
	var targetFirst, targetPre, targetPost fileMetadata
	var targetFirstAbsent bool
	targetOpened := false
	targetFirst, targetFirstAbsent, err = scoped.inspectionMetadataAt(ctx, rootFD, scoped.target.String())
	if err != nil {
		return Inspection{}, err
	}
	if targetFirstAbsent {
		result.TargetState = TargetStateAbsent
	} else {
		result.Target = snapshotOf(targetFirst)
		if !isSafeCanonicalFile(targetFirst) || targetFirst.size < 0 {
			result.TargetState = TargetStateUnsafe
		} else {
			targetFD, err = scoped.inspectionOpenAt(ctx, rootFD, scoped.target.String(), openFileFlags)
			if err != nil {
				if !isInspectionRaceError(err) {
					return Inspection{}, classifyInspectionOpenError(err)
				}
				raced = true
			} else {
				targetOpened = true
				targetPre, err = scoped.inspectionMetadataForFD(ctx, targetFD)
				if err != nil {
					return Inspection{}, err
				}
				if !isSafeCanonicalFile(targetPre) || targetPre.size < 0 {
					result.Target = snapshotOf(targetPre)
					result.TargetState = TargetStateUnsafe
					raced = true
				}
				if !sameMetadata(targetFirst, targetPre) {
					raced = true
				}
				if err := scoped.checkTargetACL(ctx, targetFD); err != nil {
					if !isACLPolicyError(err) {
						return Inspection{}, err
					}
					result.Target = snapshotOf(targetPre)
					result.TargetState = TargetStateUnsafe
					raced = true
				}
				if result.TargetState != TargetStateUnsafe && sameMetadata(targetFirst, targetPre) {
					if targetPre.size > limit {
						result.TargetState = TargetStateTooLarge
						result.TargetTooLarge = true
					} else {
						result.TargetContent, err = readBoundedWith(ctx, targetFD, limit, scoped.inspection.read)
						if err != nil {
							if errorCode(err) != CodeTooLarge {
								return Inspection{}, err
							}
							result.TargetState = TargetStateTooLarge
							result.TargetTooLarge = true
							result.TargetContent = nil
						} else {
							result.TargetState = TargetStateRead
						}
					}
				}
				targetPost, err = scoped.inspectionMetadataForFD(ctx, targetFD)
				if err != nil {
					return Inspection{}, err
				}
				if !isSafeCanonicalFile(targetPost) || targetPost.size < 0 {
					result.Target = snapshotOf(targetPost)
					result.TargetState = TargetStateUnsafe
					raced = true
				}
				if !sameMetadata(targetPre, targetPost) {
					raced = true
				}
			}
		}
	}

	var firstTemporaries, secondTemporaries []inspectedTemporary
	if result.LockState == LockStateAbsent || result.LockState == LockStateShared {
		result.TemporariesScanned = true
		var scanRaced bool
		firstTemporaries, scanRaced, err = scoped.scanInspectionTemporaries(ctx, rootFD)
		if err != nil {
			return Inspection{}, err
		}
		raced = raced || scanRaced
	}

	targetSecond, targetSecondAbsent, err := scoped.inspectionMetadataAt(ctx, rootFD, scoped.target.String())
	if err != nil {
		return Inspection{}, err
	}
	if !targetSecondAbsent && (!isSafeCanonicalFile(targetSecond) || targetSecond.size < 0) {
		result.Target = snapshotOf(targetSecond)
		result.TargetState = TargetStateUnsafe
	}
	switch {
	case targetFirstAbsent:
		if !targetSecondAbsent {
			raced = true
		}
	case targetSecondAbsent:
		raced = true
	case targetOpened:
		if !sameMetadata(targetFirst, targetPre) || !sameMetadata(targetPre, targetPost) || !sameMetadata(targetPost, targetSecond) {
			raced = true
		}
	default:
		if !sameMetadata(targetFirst, targetSecond) {
			raced = true
		}
	}

	if result.TemporariesScanned {
		var scanRaced bool
		secondTemporaries, scanRaced, err = scoped.scanInspectionTemporaries(ctx, rootFD)
		if err != nil {
			return Inspection{}, err
		}
		raced = raced || scanRaced || !sameInspectedTemporaries(firstTemporaries, secondTemporaries)
		result.Temporaries, result.UnsafeTemporaries = classifyTemporarySnapshots(firstTemporaries, secondTemporaries)
	}

	rootEntryFinal, rootFinalAbsent, err := scoped.inspectionMetadataAt(ctx, parentFD, scoped.root.String())
	if err != nil {
		return Inspection{}, err
	}
	rootFDFinal, err := scoped.inspectionMetadataForFD(ctx, rootFD)
	if err != nil {
		return Inspection{}, err
	}
	if rootFinalAbsent || !sameIdentity(rootEntryFinal, rootFDFinal) || !sameIdentity(rootEntryInitial, rootEntryFinal) {
		raced = true
	}
	if !rootFinalAbsent && (!isSafeRoot(rootEntryFinal) || !isSafeRoot(rootFDFinal)) {
		if !isSafeRoot(rootFDFinal) {
			result.Root = snapshotOf(rootFDFinal)
		} else {
			result.Root = snapshotOf(rootEntryFinal)
		}
		raced = true
	}
	if err := scoped.checkRootACL(ctx, rootFD); err != nil {
		if !isACLPolicyError(err) {
			return Inspection{}, err
		}
		raced = true
	}

	if lockOpened {
		lockEntryFinal, lockFinalAbsent, finalErr := scoped.inspectionMetadataAt(ctx, rootFD, scoped.lock.String())
		if finalErr != nil {
			return Inspection{}, finalErr
		}
		lockFDFinal, finalErr := scoped.inspectionMetadataForFD(ctx, lockFD)
		if finalErr != nil {
			return Inspection{}, finalErr
		}
		if !lockFinalAbsent && !isSafeLock(lockEntryFinal) {
			result.Lock = snapshotOf(lockEntryFinal)
			result.LockState = LockStateUnsafe
		}
		if !isSafeLock(lockFDFinal) {
			result.Lock = snapshotOf(lockFDFinal)
			result.LockState = LockStateUnsafe
		}
		if lockFinalAbsent || !sameMetadata(lockEntryInitial, lockEntryFinal) || !sameMetadata(lockFDInitial, lockFDFinal) ||
			!sameMetadata(lockEntryFinal, lockFDFinal) {
			raced = true
		}
		if err := scoped.checkLockACL(ctx, lockFD); err != nil {
			if !isACLPolicyError(err) {
				return Inspection{}, err
			}
			result.Lock = snapshotOf(lockFDFinal)
			result.LockState = LockStateUnsafe
			raced = true
		}
	}

	if targetOpened {
		if err := scoped.checkTargetACL(ctx, targetFD); err != nil {
			if !isACLPolicyError(err) {
				return Inspection{}, err
			}
			result.Target = snapshotOf(targetPost)
			result.TargetState = TargetStateUnsafe
			clear(result.TargetContent)
			result.TargetContent = nil
			raced = true
		}
	}

	if raced {
		invalidateInspection(&result)
	} else {
		result.Stability = InspectionStable
	}
	return result, nil
}

func invalidateInspection(result *Inspection) {
	clear(result.TargetContent)
	result.TargetContent = nil
	if result.TargetState != TargetStateUnsafe {
		if result.TargetTooLarge {
			result.TargetState = TargetStateTooLarge
		} else {
			result.TargetState = TargetStateNotInspected
			result.Target = EntrySnapshot{}
		}
	}
	if result.LockState != LockStateUnsafe {
		result.LockState = LockStateNotInspected
		result.Lock = EntrySnapshot{}
	}
	result.Temporaries = nil
	result.Stability = InspectionRaced
}

func (scoped *ScopedEntry) inspectionMetadataAt(ctx context.Context, fd int, name string) (fileMetadata, bool, error) {
	for attempt := 0; attempt < maximumEINTRRetries; attempt++ {
		if err := checkContext(ctx); err != nil {
			return fileMetadata{}, false, err
		}
		metadata, err := scoped.inspection.statAt(fd, name)
		if err == nil {
			return metadata, false, nil
		}
		if errors.Is(err, unix.ENOENT) {
			return fileMetadata{}, true, nil
		}
		if !errors.Is(err, unix.EINTR) {
			return fileMetadata{}, false, localError(CodeIOUnavailable, err)
		}
	}
	return fileMetadata{}, false, localError(CodeIOUnavailable, nil)
}

func (scoped *ScopedEntry) inspectionMetadataForFD(ctx context.Context, fd int) (fileMetadata, error) {
	for attempt := 0; attempt < maximumEINTRRetries; attempt++ {
		if err := checkContext(ctx); err != nil {
			return fileMetadata{}, err
		}
		metadata, err := scoped.inspection.statFD(fd)
		if err == nil {
			return metadata, nil
		}
		if !errors.Is(err, unix.EINTR) {
			return fileMetadata{}, localError(CodeIOUnavailable, err)
		}
	}
	return fileMetadata{}, localError(CodeIOUnavailable, nil)
}

func (scoped *ScopedEntry) inspectionOpenAt(ctx context.Context, fd int, name string, flags int) (int, error) {
	for attempt := 0; attempt < maximumEINTRRetries; attempt++ {
		if err := checkContext(ctx); err != nil {
			return -1, err
		}
		opened, err := scoped.inspection.openAt(fd, name, flags)
		if err == nil {
			return opened, nil
		}
		if !errors.Is(err, unix.EINTR) {
			return -1, err
		}
	}
	return -1, localError(CodeIOUnavailable, nil)
}

func (scoped *ScopedEntry) acquireInspectionLock(ctx context.Context, fd int) (LockState, error) {
	for attempt := 0; attempt < maximumEINTRRetries; attempt++ {
		if err := checkContext(ctx); err != nil {
			return LockStateNotInspected, err
		}
		err := scoped.inspection.flock(fd, unix.LOCK_SH|unix.LOCK_NB)
		if err == nil {
			return LockStateShared, nil
		}
		if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) {
			return LockStateBusy, nil
		}
		if !errors.Is(err, unix.EINTR) {
			return LockStateNotInspected, localError(CodeIOUnavailable, err)
		}
	}
	return LockStateNotInspected, localError(CodeIOUnavailable, nil)
}

func (scoped *ScopedEntry) closeInspectionLock(fd int, held bool) error {
	var unlockErr error
	if held {
		for attempt := 0; attempt < maximumEINTRRetries; attempt++ {
			unlockErr = scoped.inspection.flock(fd, unix.LOCK_UN)
			if unlockErr == nil || !errors.Is(unlockErr, unix.EINTR) {
				break
			}
		}
	}
	closeErr := scoped.inspection.closeLock(fd)
	if unlockErr != nil || closeErr != nil {
		return localError(CodeIOUnavailable, errors.Join(unlockErr, closeErr))
	}
	return nil
}

type inspectedTemporary struct {
	snapshot NamedEntrySnapshot
	isUnsafe bool
}

func (scoped *ScopedEntry) scanInspectionTemporaries(
	ctx context.Context,
	rootFD int,
) ([]inspectedTemporary, bool, error) {
	names, err := scoped.inspection.directoryNames(ctx, rootFD)
	if err != nil {
		switch errorCode(err) {
		case CodeRaced, CodeRootUnsafe:
			return nil, true, nil
		case CodeTooLarge:
			return nil, false, localError(CodeIOUnavailable, err)
		default:
			return nil, false, err
		}
	}
	result := make([]inspectedTemporary, 0)
	raced := false
	for _, name := range names {
		if !scoped.isTemporaryName(name) {
			continue
		}
		entryName, nameErr := NewEntryName(name)
		if nameErr != nil {
			continue
		}
		entry, absent, metadataErr := scoped.inspectionMetadataAt(ctx, rootFD, name)
		if metadataErr != nil {
			return nil, false, metadataErr
		}
		if absent {
			raced = true
			continue
		}
		if !isSafeTemporary(entry) {
			result = append(result, inspectedTemporary{
				snapshot: NamedEntrySnapshot{Name: entryName, Entry: snapshotOf(entry)},
				isUnsafe: true,
			})
			continue
		}
		tempFD, err := scoped.inspectionOpenAt(ctx, rootFD, name, openFileFlags)
		if err != nil {
			if isInspectionRaceError(err) {
				raced = true
				continue
			}
			return nil, false, classifyInspectionOpenError(err)
		}
		opened, err := scoped.inspectionMetadataForFD(ctx, tempFD)
		if err != nil {
			closeDescriptor(tempFD)
			return nil, false, err
		}
		if !sameIdentity(entry, opened) {
			closeDescriptor(tempFD)
			raced = true
			continue
		}
		isUnsafe := !isSafeTemporary(opened)
		aclErr := scoped.checkTemporaryACL(ctx, tempFD)
		closeDescriptor(tempFD)
		if aclErr != nil {
			if !isACLPolicyError(aclErr) {
				return nil, false, aclErr
			}
			isUnsafe = true
		}
		result = append(result, inspectedTemporary{
			snapshot: NamedEntrySnapshot{Name: entryName, Entry: snapshotOf(opened)},
			isUnsafe: isUnsafe,
		})
	}
	sort.Slice(result, func(left, right int) bool {
		return result[left].snapshot.Name.String() < result[right].snapshot.Name.String()
	})
	return result, raced, nil
}

func classifyTemporarySnapshots(
	first []inspectedTemporary,
	second []inspectedTemporary,
) (safe []NamedEntrySnapshot, unsafe []NamedEntrySnapshot) {
	unsafeByName := make(map[string]NamedEntrySnapshot)
	for _, item := range first {
		if item.isUnsafe || !isSafeTemporarySnapshot(item.snapshot.Entry) {
			unsafeByName[item.snapshot.Name.String()] = item.snapshot
		}
	}
	for _, item := range second {
		if item.isUnsafe || !isSafeTemporarySnapshot(item.snapshot.Entry) {
			unsafeByName[item.snapshot.Name.String()] = item.snapshot
			continue
		}
		safe = append(safe, item.snapshot)
	}
	unsafe = make([]NamedEntrySnapshot, 0, len(unsafeByName))
	for _, entry := range unsafeByName {
		unsafe = append(unsafe, entry)
	}
	sort.Slice(unsafe, func(left, right int) bool {
		return unsafe[left].Name.String() < unsafe[right].Name.String()
	})
	return safe, unsafe
}

func sameInspectedTemporaries(left, right []inspectedTemporary) bool {
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		if left[index].snapshot.Name != right[index].snapshot.Name ||
			left[index].snapshot.Entry != right[index].snapshot.Entry ||
			left[index].isUnsafe != right[index].isUnsafe {
			return false
		}
	}
	return true
}

func isSafeTemporarySnapshot(entry EntrySnapshot) bool {
	return entry.Exists && entry.Type == EntryTypeRegular && entry.UID == uint32(unix.Geteuid()) &&
		entry.Mode == 0o600 && entry.LinkCount == 1
}

func sameMetadata(left, right fileMetadata) bool { return left == right }

func isInspectionRaceError(err error) bool {
	return errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR)
}

func classifyInspectionOpenError(err error) error {
	if errorCode(err) != "" {
		return err
	}
	return localError(CodeIOUnavailable, err)
}

func (scoped *ScopedEntry) read(ctx context.Context, limit int64) (content []byte, exists bool, err error) {
	if err := checkContext(ctx); err != nil {
		return nil, false, err
	}
	parentFD, err := scoped.openParent(ctx)
	if err != nil {
		return nil, false, err
	}
	defer closeDescriptor(parentFD)
	rootFD, root, safe, err := scoped.openRoot(ctx, parentFD)
	if err != nil {
		return nil, false, err
	}
	if !root.Exists {
		return nil, false, nil
	}
	if !safe {
		return nil, false, localError(CodeRootUnsafe, nil)
	}
	defer closeDescriptor(rootFD)
	return scoped.readFromRoot(ctx, rootFD, limit)
}

func (scoped *ScopedEntry) readFromRoot(ctx context.Context, rootFD int, limit int64) (content []byte, exists bool, err error) {
	entry, absent, err := metadataAt(ctx, rootFD, scoped.target.String())
	if err != nil {
		return nil, false, err
	}
	if absent {
		return nil, false, nil
	}
	if !isSafeCanonicalFile(entry) {
		return nil, false, localError(CodeTargetUnsafe, nil)
	}
	targetFD, err := openAt(ctx, rootFD, scoped.target.String(), openFileFlags)
	if err != nil {
		return nil, false, classifyVerifiedOpenError(err)
	}
	defer closeDescriptor(targetFD)
	opened, err := metadataForFD(ctx, targetFD)
	if err != nil {
		return nil, false, err
	}
	if !sameIdentity(entry, opened) {
		return nil, false, localError(CodeRaced, nil)
	}
	if !isSafeCanonicalFile(opened) || opened.size < 0 {
		return nil, false, localError(CodeTargetUnsafe, nil)
	}
	if err := scoped.checkTargetACL(ctx, targetFD); err != nil {
		return nil, false, err
	}
	if opened.size > limit {
		return nil, false, localError(CodeTooLarge, nil)
	}

	defer func() {
		if err != nil {
			clear(content)
			content = nil
		}
	}()
	content, err = readBounded(ctx, targetFD, limit)
	if err != nil {
		return content, false, err
	}
	if err = scoped.checkTargetACL(ctx, targetFD); err != nil {
		return nil, false, err
	}
	if err = scoped.checkRootACL(ctx, rootFD); err != nil {
		return nil, false, err
	}
	return content, true, nil
}

func (scoped *ScopedEntry) openParent(ctx context.Context) (int, error) {
	_, policy := fsperm.ForOperation(ctx, uint32(unix.Geteuid()))
	path := "/"
	fd, err := openAt(ctx, unix.AT_FDCWD, "/", openDirectoryFlags)
	if err != nil {
		if errorCode(err) == CodeCanceled {
			return -1, err
		}
		return -1, localError(CodeIOUnavailable, err)
	}
	metadata, err := metadataForFD(ctx, fd)
	if err != nil {
		closeDescriptor(fd)
		return -1, err
	}
	if !isSafeParent(metadata, policy) {
		closeDescriptor(fd)
		return -1, localError(CodeParentUnsafe, permissionCause(path, metadata, policy))
	}
	if err := scoped.checkParentACL(ctx, fd, metadata); err != nil {
		closeDescriptor(fd)
		return -1, err
	}
	enteredNonRoot := false
	for index, component := range scoped.parentComponents {
		path = filepath.Join(path, component)
		entry, absent, err := metadataAt(ctx, fd, component)
		if err != nil {
			closeDescriptor(fd)
			return -1, err
		}
		if absent {
			closeDescriptor(fd)
			return -1, localError(CodeParentUnsafe, permissionCause(path, entry, policy))
		}
		flags := openDirectoryFlags
		trustedSymlink := false
		if typeOf(entry.mode) == EntryTypeSymlink {
			if runtime.GOOS != "linux" || enteredNonRoot || index >= len(scoped.parentComponents)-1 || entry.uid != 0 {
				closeDescriptor(fd)
				return -1, localError(CodeParentUnsafe, permissionCause(path, entry, policy))
			}
			flags &^= unix.O_NOFOLLOW
			trustedSymlink = true
		} else if !isSafeParent(entry, policy) {
			closeDescriptor(fd)
			return -1, localError(CodeParentUnsafe, permissionCause(path, entry, policy))
		}
		next, err := openAt(ctx, fd, component, flags)
		if err != nil {
			closeDescriptor(fd)
			return -1, classifyVerifiedOpenError(err)
		}
		opened, metadataErr := metadataForFD(ctx, next)
		if metadataErr != nil {
			closeDescriptor(next)
			closeDescriptor(fd)
			return -1, metadataErr
		}
		if trustedSymlink {
			checked, resolveErr := checkTrustedLifecyclePath(ctx, path, 0)
			if resolveErr != nil || !sameIdentity(checked, opened) || opened.uid != 0 {
				closeDescriptor(next)
				closeDescriptor(fd)
				return -1, localError(CodeParentUnsafe, nil)
			}
		} else if !sameIdentity(entry, opened) {
			closeDescriptor(next)
			closeDescriptor(fd)
			return -1, localError(CodeRaced, nil)
		}
		if !isSafeParent(opened, policy) {
			closeDescriptor(next)
			closeDescriptor(fd)
			return -1, localError(CodeParentUnsafe, permissionCause(path, opened, policy))
		}
		if err := scoped.checkParentACL(ctx, next, opened); err != nil {
			closeDescriptor(next)
			closeDescriptor(fd)
			return -1, err
		}
		if opened.uid != 0 {
			enteredNonRoot = true
		}
		closeDescriptor(fd)
		fd = next
	}
	final, err := metadataForFD(ctx, fd)
	if err != nil {
		closeDescriptor(fd)
		return -1, err
	}
	if !isSafeFinalParent(final, policy) {
		closeDescriptor(fd)
		return -1, localError(CodeParentUnsafe, permissionCause(path, final, policy))
	}
	if err := scoped.checkParentACL(ctx, fd, final); err != nil {
		closeDescriptor(fd)
		return -1, err
	}
	return fd, nil
}

func (scoped *ScopedEntry) openRoot(ctx context.Context, parentFD int) (int, EntrySnapshot, bool, error) {
	entry, absent, err := metadataAt(ctx, parentFD, scoped.root.String())
	if err != nil {
		return -1, EntrySnapshot{}, false, err
	}
	if absent {
		return -1, EntrySnapshot{}, false, nil
	}
	snapshot := snapshotOf(entry)
	if !isSafeRoot(entry) {
		return -1, snapshot, false, nil
	}
	fd, err := openAt(ctx, parentFD, scoped.root.String(), openDirectoryFlags)
	if err != nil {
		return -1, EntrySnapshot{}, false, classifyVerifiedOpenError(err)
	}
	opened, err := metadataForFD(ctx, fd)
	if err != nil {
		closeDescriptor(fd)
		return -1, EntrySnapshot{}, false, err
	}
	if !sameIdentity(entry, opened) {
		closeDescriptor(fd)
		return -1, EntrySnapshot{}, false, localError(CodeRaced, nil)
	}
	if !isSafeRoot(opened) {
		closeDescriptor(fd)
		return -1, snapshotOf(opened), false, nil
	}
	if err := scoped.checkRootACL(ctx, fd); err != nil {
		closeDescriptor(fd)
		return -1, snapshotOf(opened), false, err
	}
	if scoped.admit != nil {
		if err := scoped.admit(parentFD, fd); err != nil {
			closeDescriptor(fd)
			return -1, snapshotOf(opened), false, err
		}
	}
	return fd, snapshotOf(opened), true, nil
}

func (scoped *ScopedEntry) isTemporaryName(name string) bool {
	prefix := "." + scoped.target.String() + ".tmp-"
	if len(name) != len(prefix)+32 || !strings.HasPrefix(name, prefix) {
		return false
	}
	for _, character := range name[len(prefix):] {
		if (character < '0' || character > '9') && (character < 'a' || character > 'f') {
			return false
		}
	}
	return true
}

func metadataAt(ctx context.Context, fd int, name string) (fileMetadata, bool, error) {
	for attempt := 0; attempt < maximumEINTRRetries; attempt++ {
		if err := checkContext(ctx); err != nil {
			return fileMetadata{}, false, err
		}
		metadata, err := platformFstatat(fd, name)
		if err == nil {
			return metadata, false, nil
		}
		if errors.Is(err, unix.ENOENT) {
			return fileMetadata{}, true, nil
		}
		if !errors.Is(err, unix.EINTR) {
			return fileMetadata{}, false, localError(CodeIOUnavailable, err)
		}
	}
	return fileMetadata{}, false, localError(CodeIOUnavailable, nil)
}

func metadataForFD(ctx context.Context, fd int) (fileMetadata, error) {
	for attempt := 0; attempt < maximumEINTRRetries; attempt++ {
		if err := checkContext(ctx); err != nil {
			return fileMetadata{}, err
		}
		metadata, err := platformFstat(fd)
		if err == nil {
			return metadata, nil
		}
		if !errors.Is(err, unix.EINTR) {
			return fileMetadata{}, localError(CodeIOUnavailable, err)
		}
	}
	return fileMetadata{}, localError(CodeIOUnavailable, nil)
}

func openAt(ctx context.Context, fd int, name string, flags int) (int, error) {
	for attempt := 0; attempt < maximumEINTRRetries; attempt++ {
		if err := checkContext(ctx); err != nil {
			return -1, err
		}
		opened, err := unix.Openat(fd, name, flags, 0)
		if err == nil {
			return opened, nil
		}
		if !errors.Is(err, unix.EINTR) {
			return -1, err
		}
	}
	return -1, localError(CodeIOUnavailable, nil)
}

func duplicateDescriptorCloseOnExec(ctx context.Context, fd int) (int, error) {
	for attempt := 0; attempt < maximumEINTRRetries; attempt++ {
		if err := checkContext(ctx); err != nil {
			return -1, err
		}
		duplicate, err := unix.FcntlInt(uintptr(fd), unix.F_DUPFD_CLOEXEC, 0)
		if err == nil {
			return duplicate, nil
		}
		if !errors.Is(err, unix.EINTR) {
			return -1, localError(CodeIOUnavailable, err)
		}
	}
	return -1, localError(CodeIOUnavailable, nil)
}

func classifyVerifiedOpenError(err error) error {
	if errorCode(err) != "" {
		return err
	}
	if errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR) {
		return localError(CodeRaced, err)
	}
	return localError(CodeIOUnavailable, err)
}

func readBounded(ctx context.Context, fd int, limit int64) ([]byte, error) {
	return readBoundedWith(ctx, fd, limit, unix.Read)
}

func readBoundedWith(
	ctx context.Context,
	fd int,
	limit int64,
	read func(int, []byte) (int, error),
) ([]byte, error) {
	result := make([]byte, 0)
	chunk := make([]byte, 32*1024)
	defer clear(chunk)
	maximum := limit + 1
	eintrRetries := 0
	for int64(len(result)) < maximum {
		if err := checkContext(ctx); err != nil {
			clear(result)
			return nil, err
		}
		remaining := maximum - int64(len(result))
		window := chunk
		if int64(len(window)) > remaining {
			window = window[:remaining]
		}
		count, err := read(fd, window)
		if count > 0 {
			eintrRetries = 0
			result = append(result, window[:count]...)
			if int64(len(result)) > limit {
				clear(result)
				return nil, localError(CodeTooLarge, nil)
			}
		}
		if err == nil && count == 0 {
			return result, nil
		}
		if errors.Is(err, unix.EINTR) {
			eintrRetries++
			if eintrRetries >= maximumEINTRRetries {
				clear(result)
				return nil, localError(CodeIOUnavailable, nil)
			}
			continue
		}
		if err != nil {
			clear(result)
			return nil, localError(CodeIOUnavailable, err)
		}
	}
	clear(result)
	return nil, localError(CodeTooLarge, nil)
}

func snapshotOf(metadata fileMetadata) EntrySnapshot {
	return EntrySnapshot{Exists: true, Type: typeOf(metadata.mode), Device: metadata.device, Inode: metadata.inode,
		UID: metadata.uid, Mode: metadata.mode & 0o7777, LinkCount: metadata.linkCount, Size: metadata.size}
}

func typeOf(mode uint32) EntryType {
	switch mode & unix.S_IFMT {
	case unix.S_IFREG:
		return EntryTypeRegular
	case unix.S_IFDIR:
		return EntryTypeDirectory
	case unix.S_IFLNK:
		return EntryTypeSymlink
	default:
		return EntryTypeOther
	}
}

func isSafeParent(metadata fileMetadata, policy fsperm.Policy) bool {
	uid := uint32(unix.Geteuid())
	return typeOf(metadata.mode) == EntryTypeDirectory && (metadata.uid == 0 || metadata.uid == uid) && localPermission(metadata, policy).Allowed
}

func isSafeFinalParent(metadata fileMetadata, policy fsperm.Policy) bool {
	return isSafeParent(metadata, policy) && metadata.uid == uint32(unix.Geteuid())
}

func isSafeRoot(metadata fileMetadata) bool {
	return typeOf(metadata.mode) == EntryTypeDirectory && metadata.uid == uint32(unix.Geteuid()) && metadata.mode&0o7777 == 0o700
}

func isSafeOwnedFile(metadata fileMetadata) bool {
	return typeOf(metadata.mode) == EntryTypeRegular && metadata.uid == uint32(unix.Geteuid()) && metadata.mode&0o7777 == 0o600
}

func isSafeCanonicalFile(metadata fileMetadata) bool {
	return isSafeOwnedFile(metadata) && metadata.linkCount == 1
}

func sameIdentity(before, after fileMetadata) bool {
	return before.device == after.device && before.inode == after.inode && typeOf(before.mode) == typeOf(after.mode)
}

func closeDescriptor(fd int) {
	if fd >= 0 {
		_ = unix.Close(fd)
	}
}

func firstError(left, right error) error {
	if left != nil {
		return left
	}
	return right
}

func localPermission(meta fileMetadata, policy fsperm.Policy) fsperm.Decision {
	if meta.uid == 0 || meta.uid != uint32(unix.Geteuid()) {
		policy = fsperm.Policy{}
	}
	return fsperm.Admit(meta.mode, meta.gid, fsperm.ScopeOwned, policy)
}

func permissionCause(path string, meta fileMetadata, policy fsperm.Policy) error {
	if typeOf(meta.mode) != EntryTypeDirectory && typeOf(meta.mode) != EntryTypeRegular {
		return nil
	}
	if meta.uid != uint32(unix.Geteuid()) {
		return nil
	}
	return fsperm.Rejection(path, localPermission(meta, policy))
}
