package state

import (
	"context"
	"errors"
	"testing"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/localfs"
)

func assertLocalInspectionValidationError(t *testing.T, result localfs.Inspection, want string) {
	t.Helper()
	err := validateLocalInspection(result)
	if err == nil || err.Error() != want {
		t.Fatalf("validation error = %v, want %s", err, want)
	}
	inspection, err := newInspectionTestInspector(t, &inspectionFilesystemStub{result: result}, &testResolver{}).Inspect(context.Background())
	cause := errors.Unwrap(err)
	if stateCode(err) != CodeStateIOUnavailable || cause == nil || cause.Error() != want || len(inspection.Reasons()) != 0 {
		t.Fatalf("invalid observation error = %v (cause %v), want IO unavailable with exact validation cause", err, cause)
	}
}

func TestValidateLocalInspectionUnscannedRootBoundary(t *testing.T) {
	for _, root := range []struct {
		name string
		root localfs.EntrySnapshot
		want string
	}{
		{"missing", localfs.EntrySnapshot{}, "invalid_missing_root_inspection"},
		{"unsafe", func() localfs.EntrySnapshot { value := safeRootSnapshot(); value.Mode = 0o755; return value }(), "invalid_unsafe_root_inspection"},
	} {
		for _, mutation := range []struct {
			name   string
			change func(*localfs.Inspection)
		}{
			{"lock state", func(r *localfs.Inspection) { r.LockState = localfs.LockStateAbsent }},
			{"target state", func(r *localfs.Inspection) { r.TargetState = localfs.TargetStateAbsent }},
			{"stability", func(r *localfs.Inspection) { r.Stability = localfs.InspectionStable }},
			{"lock exists", func(r *localfs.Inspection) { r.Lock = safeLockSnapshot() }},
			{"target exists", func(r *localfs.Inspection) { r.Target = safeFileSnapshot(0) }},
			{"content", func(r *localfs.Inspection) { r.TargetContent = []byte("unexpected") }},
			{"oversize", func(r *localfs.Inspection) { r.TargetTooLarge = true }},
			{"scanned", func(r *localfs.Inspection) { r.TemporariesScanned = true }},
			{"safe temporary", func(r *localfs.Inspection) { r.Temporaries = []localfs.NamedEntrySnapshot{temporarySnapshot(t)} }},
			{"unsafe temporary", func(r *localfs.Inspection) {
				entry := temporarySnapshot(t)
				entry.Entry.Mode = 0o644
				r.UnsafeTemporaries = []localfs.NamedEntrySnapshot{entry}
			}},
		} {
			t.Run(root.name+"/"+mutation.name, func(t *testing.T) {
				result := localfs.Inspection{ParentSafe: true, Root: root.root}
				mutation.change(&result)
				assertLocalInspectionValidationError(t, result, root.want)
			})
		}
	}
}

func TestValidateLocalInspectionRejectionClassesAndPriority(t *testing.T) {
	for _, test := range []struct {
		name   string
		change func(*localfs.Inspection)
		want   string
	}{
		{"parent before missing root", func(r *localfs.Inspection) { *r = localfs.Inspection{} }, "invalid_localfs_inspection"},
		{"invalid root", func(r *localfs.Inspection) { r.Root.LinkCount = 0 }, "invalid_localfs_inspection"},
		{"invalid lock", func(r *localfs.Inspection) { r.Lock.Size = -1 }, "invalid_localfs_inspection"},
		{"invalid target", func(r *localfs.Inspection) { r.Target.Type = localfs.EntryTypeRegular }, "invalid_localfs_inspection"},
		{"invalid temporary name", func(r *localfs.Inspection) {
			r.Temporaries = []localfs.NamedEntrySnapshot{{Entry: safeFileSnapshot(0)}}
		}, "invalid_localfs_inspection"},
		{"unsafe temporary in safe set", func(r *localfs.Inspection) {
			entry := temporarySnapshot(t)
			entry.Entry.Mode = 0o644
			r.Temporaries = []localfs.NamedEntrySnapshot{entry}
		}, "invalid_localfs_inspection"},
		{"safe temporary in unsafe set", func(r *localfs.Inspection) {
			r.UnsafeTemporaries = []localfs.NamedEntrySnapshot{temporarySnapshot(t)}
		}, "invalid_localfs_inspection"},
		{"duplicate temporary", func(r *localfs.Inspection) {
			entry := temporarySnapshot(t)
			r.Temporaries = []localfs.NamedEntrySnapshot{entry, entry}
		}, "invalid_localfs_inspection"},
		{"stability before observations", func(r *localfs.Inspection) {
			r.Stability = localfs.InspectionNotScanned
			r.LockState = localfs.LockStateBusy
		}, "invalid_inspection_stability"},
		{"unknown lock", func(r *localfs.Inspection) { r.LockState = localfs.LockState(99) }, "invalid_inspection_observation"},
		{"unknown target", func(r *localfs.Inspection) { r.TargetState = localfs.TargetState(99) }, "invalid_inspection_observation"},
		{"safe lock labeled unsafe", func(r *localfs.Inspection) {
			r.Lock = safeLockSnapshot()
			r.LockState = localfs.LockStateUnsafe
		}, "invalid_inspection_observation"},
		{"content length mismatch", func(r *localfs.Inspection) {
			*r = stableReadInspection([]byte(minimumStateDocument))
			r.Target.Size++
		}, "invalid_inspection_observation"},
		{"safe scan before unsafe scan", func(r *localfs.Inspection) {
			r.TemporariesScanned = false
			r.Temporaries = []localfs.NamedEntrySnapshot{temporarySnapshot(t)}
			entry := temporarySnapshot(t)
			entry.Entry.Mode = 0o644
			r.UnsafeTemporaries = []localfs.NamedEntrySnapshot{entry}
		}, "invalid_temporary_scan"},
		{"unsafe scan before raced", func(r *localfs.Inspection) {
			*r = racedInspectionBase()
			r.TemporariesScanned = false
			entry := temporarySnapshot(t)
			entry.Entry.Mode = 0o644
			r.UnsafeTemporaries = []localfs.NamedEntrySnapshot{entry}
		}, "invalid_unsafe_temporary_scan"},
		{"raced safe temporary", func(r *localfs.Inspection) {
			*r = racedInspectionBase()
			r.Temporaries = []localfs.NamedEntrySnapshot{temporarySnapshot(t)}
		}, "invalid_raced_inspection"},
		{"raced busy lock", func(r *localfs.Inspection) {
			*r = racedInspectionBase()
			r.Lock = safeLockSnapshot()
			r.LockState = localfs.LockStateBusy
		}, "invalid_raced_inspection"},
		{"raced absent target before raced rule", func(r *localfs.Inspection) {
			*r = racedInspectionBase()
			r.TargetState = localfs.TargetStateAbsent
		}, "invalid_inspection_observation"},
		{"busy lock scan", func(r *localfs.Inspection) {
			r.Lock = safeLockSnapshot()
			r.LockState = localfs.LockStateBusy
		}, "invalid_locked_temporary_scan"},
		{"unsafe lock scan", func(r *localfs.Inspection) {
			r.Lock = safeLockSnapshot()
			r.Lock.LinkCount = 2
			r.LockState = localfs.LockStateUnsafe
		}, "invalid_locked_temporary_scan"},
		{"missing scan", func(r *localfs.Inspection) { r.TemporariesScanned = false }, "missing_temporary_scan"},
	} {
		t.Run(test.name, func(t *testing.T) {
			result := stableBaseInspection()
			test.change(&result)
			assertLocalInspectionValidationError(t, result, test.want)
		})
	}
}

func TestInspectorCombinedFindingsAndObservationAcceptance(t *testing.T) {
	for _, test := range []struct {
		name   string
		result func() localfs.Inspection
		want   []app.StateReason
	}{
		{"busy with forward version", func() localfs.Inspection {
			value := stableReadInspection([]byte(`{"schema_version":3,"revision":1,"accounts":[],"platform_credentials":[]}`))
			value.Lock = safeLockSnapshot()
			value.LockState = localfs.LockStateBusy
			value.TemporariesScanned = false
			return value
		}, []app.StateReason{app.StateReasonMutationInProgress, app.StateReasonUnsupportedVersion}},
		{"unsafe lock with corrupt target", func() localfs.Inspection {
			value := stableReadInspection([]byte("{"))
			value.Lock = safeLockSnapshot()
			value.Lock.LinkCount = 2
			value.LockState = localfs.LockStateUnsafe
			value.TemporariesScanned = false
			return value
		}, []app.StateReason{app.StateReasonLockPathUnsafe, app.StateReasonCorrupt}},
		{"unexpected safe name", func() localfs.Inspection {
			value := stableBaseInspection()
			entry := temporarySnapshot(t)
			entry.Name, _ = localfs.NewEntryName("unexpected.json")
			value.Temporaries = []localfs.NamedEntrySnapshot{entry}
			return value
		}, []app.StateReason{app.StateReasonMissing, app.StateReasonTempUnclassified}},
		{"root link count is not a file link count", func() localfs.Inspection {
			value := stableBaseInspection()
			value.Root.LinkCount = 1
			return value
		}, []app.StateReason{app.StateReasonMissing}},
		{"root symlink precedes owner and permissions", func() localfs.Inspection {
			root := safeRootSnapshot()
			root.Type = localfs.EntryTypeSymlink
			root.UID++
			root.Mode = 0o777
			return localfs.Inspection{ParentSafe: true, Root: root}
		}, []app.StateReason{app.StateReasonRootSymlink}},
		{"target type precedes owner and permissions", func() localfs.Inspection {
			value := stableBaseInspection()
			value.Target = safeFileSnapshot(0)
			value.Target.Type = localfs.EntryTypeDirectory
			value.Target.UID++
			value.Target.Mode = 0o777
			value.TargetState = localfs.TargetStateUnsafe
			return value
		}, []app.StateReason{app.StateReasonFileWrongType}},
	} {
		t.Run(test.name, func(t *testing.T) {
			result := test.result()
			if err := validateLocalInspection(result); err != nil {
				t.Fatal(err)
			}
			inspection, err := newInspectionTestInspector(t, &inspectionFilesystemStub{result: result}, &testResolver{}).Inspect(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			assertReasons(t, inspection, test.want...)
		})
	}
}
