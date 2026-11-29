package state

import (
	"context"
	"errors"
	"os"
	"reflect"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/localfs"
)

type inspectionFilesystem interface {
	Inspect(context.Context, int64) (localfs.Inspection, error)
}

type Inspector struct {
	fs    inspectionFilesystem
	codec *Codec
}

var _ inspectionFilesystem = (*localfs.ScopedEntry)(nil)

func NewInspector(fs inspectionFilesystem, resolver app.CredentialResolver) (*Inspector, error) {
	if nilInterface(fs) {
		return nil, stateError(CodeStateInvalidValue, nil)
	}
	if nilInterface(resolver) {
		return nil, stateError(CodeStateCodecUnavailable, nil)
	}
	codec, err := NewCodec(resolver)
	if err != nil {
		return nil, err
	}
	return &Inspector{fs: fs, codec: codec}, nil
}

func (inspector *Inspector) Inspect(ctx context.Context) (app.StateInspection, error) {
	if inspector == nil || nilInterface(inspector.fs) || inspector.codec == nil || ctx == nil {
		return app.StateInspection{}, stateError(CodeStateInvalidValue, nil)
	}
	if err := ctx.Err(); err != nil {
		return app.StateInspection{}, inspectionContextCause(ctx)
	}

	result, err := inspector.fs.Inspect(ctx, maxStateBytes)
	defer clear(result.TargetContent)
	if contextErr := ctx.Err(); contextErr != nil {
		return app.StateInspection{}, inspectionContextCause(ctx)
	}
	if err != nil {
		return inspector.mapFilesystemError(err)
	}
	if err := validateLocalInspection(result); err != nil {
		return app.StateInspection{}, stateError(CodeStateIOUnavailable, err)
	}
	return inspector.mapInspection(result)
}

func (inspector *Inspector) mapFilesystemError(err error) (app.StateInspection, error) {
	var localError interface{ Code() localfs.Code }
	if errors.As(err, &localError) && localError.Code() == localfs.CodeParentUnsafe {
		return app.NewStateInspection([]app.StateReason{app.StateReasonParentUnsafe})
	}
	return app.NewStateInspection([]app.StateReason{app.StateReasonIOUnavailable})
}

func (inspector *Inspector) mapInspection(result localfs.Inspection) (app.StateInspection, error) {
	if !result.Root.Exists {
		return app.NewStateInspection([]app.StateReason{app.StateReasonNotInitialized})
	}
	if reason, unsafe := unsafeRootReason(result.Root); unsafe {
		return app.NewStateInspection([]app.StateReason{reason})
	}

	reasons := make([]app.StateReason, 0, 5)
	if result.LockState == localfs.LockStateUnsafe {
		reasons = append(reasons, app.StateReasonLockPathUnsafe)
	} else if result.LockState == localfs.LockStateBusy && result.Stability == localfs.InspectionStable {
		reasons = append(reasons, app.StateReasonMutationInProgress)
	}

	if result.Stability == localfs.InspectionRaced {
		if result.TargetTooLarge {
			reasons = append(reasons, app.StateReasonTooLarge)
		}
		if result.TargetState == localfs.TargetStateUnsafe {
			reasons = append(reasons, unsafeTargetReason(result.Target))
		}
		if len(result.UnsafeTemporaries) != 0 {
			reasons = append(reasons, app.StateReasonTempUnsafe)
		}
		reasons = append(reasons, app.StateReasonInspectionRaced)
		return app.NewStateInspection(reasons)
	}

	switch result.TargetState {
	case localfs.TargetStateAbsent:
		reasons = append(reasons, app.StateReasonMissing)
	case localfs.TargetStateRead:
		decoded, err := inspector.codec.Decode(result.TargetContent)
		if err != nil {
			reasons = append(reasons, codecReason(err))
		} else {
			disposeSnapshotCredentials(&decoded)
			reasons = append(reasons, app.StateReasonReady)
		}
	case localfs.TargetStateTooLarge:
		reasons = append(reasons, app.StateReasonTooLarge)
	case localfs.TargetStateUnsafe:
		reasons = append(reasons, unsafeTargetReason(result.Target))
	default:
		return app.StateInspection{}, stateError(CodeStateIOUnavailable, nil)
	}

	if len(result.UnsafeTemporaries) != 0 {
		reasons = append(reasons, app.StateReasonTempUnsafe)
	}
	if len(result.Temporaries) != 0 {
		switch result.LockState {
		case localfs.LockStateShared:
			reasons = append(reasons, app.StateReasonTempOrphaned)
		case localfs.LockStateAbsent:
			reasons = append(reasons, app.StateReasonTempUnclassified)
		default:
			return app.StateInspection{}, stateError(CodeStateIOUnavailable, nil)
		}
	}
	return app.NewStateInspection(reasons)
}

func codecReason(err error) app.StateReason {
	var classified *Error
	if !errors.As(err, &classified) {
		return app.StateReasonIOUnavailable
	}
	switch classified.Code() {
	case CodeStateTooLarge:
		return app.StateReasonTooLarge
	case CodeStateCorrupt:
		return app.StateReasonCorrupt
	case CodeStateDuplicateField:
		return app.StateReasonDuplicateField
	case CodeStateUnknownField:
		return app.StateReasonUnknownField
	case CodeStateTrailingData:
		return app.StateReasonTrailingData
	case CodeStateUnsupportedVersion:
		return app.StateReasonUnsupportedVersion
	case CodeStateInvalidValue:
		return app.StateReasonInvalidValue
	case CodeStateCodecUnavailable:
		return app.StateReasonCodecUnavailable
	case CodeStateCredentialInvalid:
		return app.StateReasonCredentialInvalid
	default:
		return app.StateReasonIOUnavailable
	}
}

func unsafeRootReason(root localfs.EntrySnapshot) (app.StateReason, bool) {
	if root.Type == localfs.EntryTypeSymlink {
		return app.StateReasonRootSymlink, true
	}
	if root.Type != localfs.EntryTypeDirectory {
		return app.StateReasonRootWrongType, true
	}
	if root.UID != uint32(os.Geteuid()) { //nolint:gosec // The supported OS effective UID is nonnegative and fits the native uint32 UID.
		return app.StateReasonRootWrongOwner, true
	}
	if root.Mode != 0o700 {
		return app.StateReasonRootPermissions, true
	}
	return "", false
}

func unsafeTargetReason(target localfs.EntrySnapshot) app.StateReason {
	if target.Type == localfs.EntryTypeSymlink {
		return app.StateReasonFileSymlink
	}
	if target.Type != localfs.EntryTypeRegular {
		return app.StateReasonFileWrongType
	}
	if target.UID != uint32(os.Geteuid()) { //nolint:gosec // The supported OS effective UID is nonnegative and fits the native uint32 UID.
		return app.StateReasonFileWrongOwner
	}
	return app.StateReasonFilePermissions
}

func validateLocalInspection(result localfs.Inspection) error {
	if !result.ParentSafe || !validEntrySnapshot(result.Root) || !validEntrySnapshot(result.Lock) ||
		!validEntrySnapshot(result.Target) || !validNamedSnapshots(result.Temporaries, true) ||
		!validNamedSnapshots(result.UnsafeTemporaries, false) {
		return errors.New("invalid_localfs_inspection")
	}
	if !result.Root.Exists {
		if !validUnscannedRootInspection(result) {
			return errors.New("invalid_missing_root_inspection")
		}
		return nil
	}
	if _, unsafe := unsafeRootReason(result.Root); unsafe {
		if !validUnscannedRootInspection(result) {
			return errors.New("invalid_unsafe_root_inspection")
		}
		return nil
	}
	if result.Stability != localfs.InspectionStable && result.Stability != localfs.InspectionRaced {
		return errors.New("invalid_inspection_stability")
	}
	if !validLockObservation(result) || !validTargetObservation(result) {
		return errors.New("invalid_inspection_observation")
	}
	return validateInspectionTemporaryScan(result)
}

func validUnscannedRootInspection(result localfs.Inspection) bool {
	return result.LockState == localfs.LockStateNotInspected && result.TargetState == localfs.TargetStateNotInspected &&
		result.Stability == localfs.InspectionNotScanned && !result.Lock.Exists && !result.Target.Exists &&
		len(result.TargetContent) == 0 && !result.TargetTooLarge && !result.TemporariesScanned &&
		len(result.Temporaries) == 0 && len(result.UnsafeTemporaries) == 0
}

func validateInspectionTemporaryScan(result localfs.Inspection) error {
	if len(result.Temporaries) != 0 && !result.TemporariesScanned {
		return errors.New("invalid_temporary_scan")
	}
	if len(result.UnsafeTemporaries) != 0 && !result.TemporariesScanned {
		return errors.New("invalid_unsafe_temporary_scan")
	}
	if result.Stability == localfs.InspectionRaced {
		if len(result.Temporaries) != 0 || result.LockState == localfs.LockStateBusy ||
			result.TargetState == localfs.TargetStateAbsent || result.TargetState == localfs.TargetStateRead {
			return errors.New("invalid_raced_inspection")
		}
		return nil
	}
	if result.LockState == localfs.LockStateBusy || result.LockState == localfs.LockStateUnsafe {
		if result.TemporariesScanned || len(result.Temporaries) != 0 || len(result.UnsafeTemporaries) != 0 {
			return errors.New("invalid_locked_temporary_scan")
		}
	} else if !result.TemporariesScanned {
		return errors.New("missing_temporary_scan")
	}
	return nil
}

func validLockObservation(result localfs.Inspection) bool {
	switch result.LockState {
	case localfs.LockStateNotInspected:
		return result.Stability == localfs.InspectionRaced && !result.Lock.Exists
	case localfs.LockStateAbsent:
		return result.Stability == localfs.InspectionStable && !result.Lock.Exists
	case localfs.LockStateShared, localfs.LockStateBusy:
		return isSafeLockSnapshot(result.Lock)
	case localfs.LockStateUnsafe:
		return result.Lock.Exists && !isSafeLockSnapshot(result.Lock)
	default:
		return false
	}
}

func validTargetObservation(result localfs.Inspection) bool {
	if result.TargetState != localfs.TargetStateRead && len(result.TargetContent) != 0 {
		return false
	}
	switch result.TargetState {
	case localfs.TargetStateNotInspected:
		return !result.TargetTooLarge && result.Stability == localfs.InspectionRaced && !result.Target.Exists
	case localfs.TargetStateAbsent:
		return !result.TargetTooLarge && result.Stability == localfs.InspectionStable && !result.Target.Exists
	case localfs.TargetStateRead:
		return !result.TargetTooLarge && result.Stability == localfs.InspectionStable && isSafeFileSnapshot(result.Target) &&
			result.Target.Size <= maxStateBytes && int64(len(result.TargetContent)) == result.Target.Size
	case localfs.TargetStateTooLarge:
		return result.TargetTooLarge && isSafeFileSnapshot(result.Target)
	case localfs.TargetStateUnsafe:
		return (!result.TargetTooLarge || result.Stability == localfs.InspectionRaced) &&
			result.Target.Exists && !isSafeFileSnapshot(result.Target)
	default:
		return false
	}
}

func validEntrySnapshot(entry localfs.EntrySnapshot) bool {
	if !entry.Exists {
		return entry == (localfs.EntrySnapshot{})
	}
	return entry.Type >= localfs.EntryTypeRegular && entry.Type <= localfs.EntryTypeOther &&
		entry.LinkCount > 0 && entry.Size >= 0
}

func validNamedSnapshots(entries []localfs.NamedEntrySnapshot, safe bool) bool {
	previous := ""
	for index, entry := range entries {
		entrySafe := isSafeFileSnapshot(entry.Entry)
		if entry.Name.Validate() != nil || !validEntrySnapshot(entry.Entry) || entrySafe != safe {
			return false
		}
		name := entry.Name.String()
		if index != 0 && name <= previous {
			return false
		}
		previous = name
	}
	return true
}

func isSafeLockSnapshot(entry localfs.EntrySnapshot) bool {
	return isSafeFileSnapshot(entry) && entry.Size == 0
}

func isSafeFileSnapshot(entry localfs.EntrySnapshot) bool {
	return entry.Exists && entry.Type == localfs.EntryTypeRegular && entry.UID == uint32(os.Geteuid()) && //nolint:gosec // The supported OS effective UID is nonnegative and fits the native uint32 UID.
		entry.Mode == 0o600 && entry.LinkCount == 1
}

func inspectionContextCause(ctx context.Context) error {
	if cause := context.Cause(ctx); cause != nil {
		return cause
	}
	return ctx.Err()
}

func nilInterface(value any) bool {
	if value == nil {
		return true
	}
	reflected := reflect.ValueOf(value)
	switch reflected.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return reflected.IsNil()
	default:
		return false
	}
}
