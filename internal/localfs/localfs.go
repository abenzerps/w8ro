package localfs

import (
	"context"
	"errors"
	"math"
	"path/filepath"
	"strings"
)

type Code string

const (
	CodeInvalidArgument Code = "localfs_invalid_argument"
	CodeParentUnsafe    Code = "localfs_parent_unsafe"
	CodeRootUnsafe      Code = "localfs_root_unsafe"
	CodeTargetUnsafe    Code = "localfs_target_unsafe"
	CodeTooLarge        Code = "localfs_too_large"
	CodeIOUnavailable   Code = "localfs_io_unavailable"
	CodeCanceled        Code = "localfs_canceled"
	CodeRaced           Code = "localfs_raced"
	CodeLockUnsafe      Code = "localfs_lock_unsafe"
	CodeLockBusy        Code = "localfs_lock_busy"
	CodeLeaseClosed     Code = "localfs_lease_closed"
	CodeTemporaryUnsafe Code = "localfs_temporary_unsafe"
	CodeCleanupFailed   Code = "localfs_cleanup_failed"
	CodeDurability      Code = "localfs_durability_uncertain"
)

type Error struct {
	code  Code
	cause error
}

func (err *Error) Error() string {
	if err == nil {
		return string(CodeIOUnavailable)
	}
	return string(err.code)
}

func (err *Error) Code() Code {
	if err == nil {
		return CodeIOUnavailable
	}
	return err.code
}

func (err *Error) Unwrap() error {
	if err == nil {
		return nil
	}
	return err.cause
}

func localError(code Code, cause error) error { return &Error{code: code, cause: cause} }

type EntryName struct{ value string }

func NewEntryName(value string) (EntryName, error) {
	if len(value) == 0 || len(value) > 64 || value == "." || value == ".." {
		return EntryName{}, localError(CodeInvalidArgument, nil)
	}
	for index := range len(value) {
		character := value[index]
		if character > 0x7f || character == 0 || character == '/' || character == '\\' {
			return EntryName{}, localError(CodeInvalidArgument, nil)
		}
	}
	return EntryName{value: value}, nil
}

func (name EntryName) String() string { return name.value }

func (name EntryName) Validate() error {
	_, err := NewEntryName(name.value)
	return err
}

type ScopedEntry struct {
	existingOnly         bool
	admit                func(parentFD, rootFD int) error
	parentComponents     []string
	root                 EntryName
	target               EntryName
	lock                 EntryName
	inspection           inspectionOperations
	operations           mutationOperations
	onAfterRecoveryRead  func()
	onAfterExclusiveRead func()
	acl                  platformACLState
}

func NewScopedEntry(root string, target EntryName, lock EntryName) (*ScopedEntry, error) {
	if root == "" || strings.IndexByte(root, 0) >= 0 || !filepath.IsAbs(root) ||
		filepath.Clean(root) != root || root == string(filepath.Separator) ||
		target.Validate() != nil || lock.Validate() != nil || target == lock {
		return nil, localError(CodeInvalidArgument, nil)
	}
	components := strings.Split(strings.TrimPrefix(root, string(filepath.Separator)), string(filepath.Separator))
	if len(components) == 0 {
		return nil, localError(CodeInvalidArgument, nil)
	}
	rootName, err := NewEntryName(components[len(components)-1])
	if err != nil {
		return nil, localError(CodeInvalidArgument, err)
	}
	parents := append([]string(nil), components[:len(components)-1]...)
	for _, component := range parents {
		if component == "" || component == "." || component == ".." {
			return nil, localError(CodeInvalidArgument, nil)
		}
	}
	return &ScopedEntry{
		parentComponents: parents,
		root:             rootName,
		target:           target,
		lock:             lock,
		inspection:       newInspectionOperations(),
		operations:       newMutationOperations(),
		acl:              newPlatformACLState(),
	}, nil
}

// NewExistingScopedEntry retains the normal admission and transaction rules but
// never creates the root. admit runs on every admitted root opening, before any
// lock or target access. It must not close or retain the borrowed descriptors.
func NewExistingScopedEntry(root string, target EntryName, lock EntryName, admit func(parentFD, rootFD int) error) (*ScopedEntry, error) {
	if admit == nil {
		return nil, localError(CodeInvalidArgument, nil)
	}
	scoped, err := NewScopedEntry(root, target, lock)
	if err != nil {
		return nil, err
	}
	scoped.existingOnly, scoped.admit = true, admit
	return scoped, nil
}

func (scoped *ScopedEntry) Read(ctx context.Context, limit int64) ([]byte, bool, error) {
	if scoped == nil || ctx == nil || limit <= 0 || limit == math.MaxInt64 {
		return nil, false, localError(CodeInvalidArgument, nil)
	}
	return scoped.read(ctx, limit)
}

func (scoped *ScopedEntry) Inspect(ctx context.Context, limit int64) (Inspection, error) {
	if scoped == nil || ctx == nil || limit <= 0 || limit == math.MaxInt64 || !scoped.inspection.valid() {
		return Inspection{}, localError(CodeInvalidArgument, nil)
	}
	return scoped.inspect(ctx, limit)
}

func checkContext(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return localError(CodeCanceled, err)
	}
	return nil
}

func errorCode(err error) Code {
	var typed *Error
	if errors.As(err, &typed) {
		return typed.Code()
	}
	return ""
}
