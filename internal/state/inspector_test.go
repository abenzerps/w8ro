package state

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	"github.com/abenzerps/w8ro/internal/localfs"
)

const minimumStateDocument = `{"schema_version":1,"revision":1,"accounts":[],"platform_credentials":[]}`

type inspectionFilesystemStub struct {
	result localfs.Inspection
	err    error
	calls  int
	limit  int64
	before func()
}

func (filesystem *inspectionFilesystemStub) Inspect(context.Context, int64) (localfs.Inspection, error) {
	filesystem.calls++
	if filesystem.before != nil {
		filesystem.before()
	}
	return filesystem.result, filesystem.err
}

type codedInspectionError struct {
	code  localfs.Code
	cause error
}

func (err codedInspectionError) Error() string      { return string(err.code) }
func (err codedInspectionError) Code() localfs.Code { return err.code }
func (err codedInspectionError) Unwrap() error      { return err.cause }

type typedNilInspectionResolver struct{}

func (*typedNilInspectionResolver) ResolveCredentialCodec(accounts.ProviderID) (app.CredentialCodec, error) {
	return nil, nil
}

func TestInspectorConstructorAndContextContracts(t *testing.T) {
	resolver := &testResolver{}
	var nilFilesystem *inspectionFilesystemStub
	if _, err := NewInspector(nil, resolver); stateCode(err) != CodeStateInvalidValue {
		t.Fatalf("NewInspector(nil) error = %v", err)
	}
	if _, err := NewInspector(nilFilesystem, resolver); stateCode(err) != CodeStateInvalidValue {
		t.Fatalf("NewInspector(typed nil fs) error = %v", err)
	}
	var nilResolver *typedNilInspectionResolver
	if _, err := NewInspector(&inspectionFilesystemStub{}, nilResolver); stateCode(err) != CodeStateCodecUnavailable {
		t.Fatalf("NewInspector(typed nil resolver) error = %v", err)
	}
	inspector, err := NewInspector(&inspectionFilesystemStub{}, resolver)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := inspector.Inspect(nil); stateCode(err) != CodeStateInvalidValue {
		t.Fatalf("Inspect(nil) error = %v", err)
	}
	var nilInspector *Inspector
	if _, err := nilInspector.Inspect(context.Background()); stateCode(err) != CodeStateInvalidValue {
		t.Fatalf("nil Inspector error = %v", err)
	}

	cause := errors.New("SENTINEL_CONTEXT_CAUSE_DO_NOT_ECHO")
	ctx, cancel := context.WithCancelCause(context.Background())
	cancel(cause)
	filesystem := &inspectionFilesystemStub{}
	inspector, err = NewInspector(filesystem, resolver)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := inspector.Inspect(ctx); !errors.Is(err, cause) || filesystem.calls != 0 {
		t.Fatalf("canceled Inspect error/calls = %v/%d", err, filesystem.calls)
	}
}

func TestInspectorUsesExactBoundAndZerosContent(t *testing.T) {
	content := []byte(minimumStateDocument)
	filesystem := &inspectionFilesystemStub{result: stableReadInspection(content)}
	inspector := newInspectionTestInspector(t, filesystem, &testResolver{})
	inspection, err := inspector.Inspect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if filesystem.calls != 1 || filesystem.limit != maxStateBytes {
		t.Fatalf("filesystem calls/limit = %d/%d, want 1/%d", filesystem.calls, filesystem.limit, maxStateBytes)
	}
	assertReasons(t, inspection, app.StateReasonReady)
	assertInspectionZeroed(t, content)
}

func TestInspectorClassifiesLegacyPreferredAccountsWithoutMutation(t *testing.T) {
	for _, document := range []string{
		`{"schema_version":1,"revision":1,"preferred_accounts":[],"accounts":[],"platform_credentials":[]}`,
		`{"schema_version":1,"revision":1,"preferred_accounts":[{"provider_id":"provider-a","account_id":"account-a"}],"accounts":[],"platform_credentials":[]}`,
	} {
		content := []byte(document)
		filesystem := &inspectionFilesystemStub{result: stableReadInspection(content)}
		inspector := newInspectionTestInspector(t, filesystem, &testResolver{})
		inspection, err := inspector.Inspect(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		assertReasons(t, inspection, app.StateReasonUnknownField)
		assertInspectionZeroed(t, content)
	}
}

func TestInspectorOversizeSkipsCodec(t *testing.T) {
	resolver := &testResolver{panic: true}
	result := stableBaseInspection()
	result.Target = safeFileSnapshot(maxStateBytes + 1)
	result.TargetState = localfs.TargetStateTooLarge
	result.TargetTooLarge = true
	filesystem := &inspectionFilesystemStub{result: result}
	inspector := newInspectionTestInspector(t, filesystem, resolver)
	inspection, err := inspector.Inspect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	assertReasons(t, inspection, app.StateReasonTooLarge)
}

func TestInspectorZerosContentOnEveryPath(t *testing.T) {
	tests := []struct {
		name   string
		result func([]byte) localfs.Inspection
		err    error
	}{
		{name: "success", result: stableReadInspection},
		{name: "decode error", result: func(content []byte) localfs.Inspection {
			result := stableReadInspection(content)
			return result
		}},
		{name: "filesystem error", result: stableReadInspection, err: errors.New("SENTINEL_IO_CAUSE")},
		{name: "race", result: func(content []byte) localfs.Inspection {
			result := stableBaseInspection()
			result.Stability = localfs.InspectionRaced
			result.LockState = localfs.LockStateNotInspected
			result.TargetState = localfs.TargetStateNotInspected
			result.Target = localfs.EntrySnapshot{}
			result.TemporariesScanned = false
			result.TargetContent = content
			return result
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			content := []byte(minimumStateDocument)
			if test.name == "decode error" {
				content = []byte(`{"broken":`)
			}
			filesystem := &inspectionFilesystemStub{result: test.result(content), err: test.err}
			inspector := newInspectionTestInspector(t, filesystem, &testResolver{})
			_, _ = inspector.Inspect(context.Background())
			assertInspectionZeroed(t, content)
		})
	}
}

func TestInspectorPreservesCancellationCauseAfterFilesystemCall(t *testing.T) {
	cause := errors.New("SENTINEL_CANCEL_CAUSE")
	ctx, cancel := context.WithCancelCause(context.Background())
	content := []byte(minimumStateDocument)
	filesystem := &inspectionFilesystemStub{result: stableReadInspection(content), before: func() { cancel(cause) }}
	inspector := newInspectionTestInspector(t, filesystem, &testResolver{})
	inspection, err := inspector.Inspect(ctx)
	if !errors.Is(err, cause) {
		t.Fatalf("Inspect error = %v, want context cause", err)
	}
	if len(inspection.Reasons()) != 0 {
		t.Fatalf("canceled inspection produced reasons %q", inspection.Reasons())
	}
	assertInspectionZeroed(t, content)
}

func TestInspectorMapsFilesystemErrorsSafely(t *testing.T) {
	for _, test := range []struct {
		name   string
		err    error
		reason app.StateReason
	}{
		{name: "parent unsafe", err: codedInspectionError{code: localfs.CodeParentUnsafe}, reason: app.StateReasonParentUnsafe},
		{name: "typed IO", err: codedInspectionError{code: localfs.CodeIOUnavailable, cause: errors.New("secret cause")}, reason: app.StateReasonIOUnavailable},
		{name: "untyped IO", err: errors.New("secret raw path /private/state.json"), reason: app.StateReasonIOUnavailable},
	} {
		t.Run(test.name, func(t *testing.T) {
			filesystem := &inspectionFilesystemStub{err: test.err}
			inspector := newInspectionTestInspector(t, filesystem, &testResolver{})
			inspection, err := inspector.Inspect(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			assertReasons(t, inspection, test.reason)
			if strings.Contains(fmt.Sprint(inspection.Reasons()), "secret") || strings.Contains(fmt.Sprint(inspection.Reasons()), "/private") {
				t.Fatal("filesystem cause leaked")
			}
		})
	}
}

func TestInspectorRejectsInvalidFilesystemDTOs(t *testing.T) {
	valid := stableBaseInspection()
	invalid := []localfs.Inspection{
		{},
		{ParentSafe: true, Root: safeRootSnapshot()},
		func() localfs.Inspection { value := valid; value.TargetTooLarge = true; return value }(),
		func() localfs.Inspection {
			value := valid
			value.LockState = localfs.LockStateBusy
			value.TemporariesScanned = true
			return value
		}(),
		func() localfs.Inspection { value := valid; value.Stability = localfs.InspectionRaced; return value }(),
		func() localfs.Inspection { value := valid; value.TargetContent = []byte("unexpected"); return value }(),
	}
	for index, result := range invalid {
		filesystem := &inspectionFilesystemStub{result: result}
		inspector := newInspectionTestInspector(t, filesystem, &testResolver{})
		if _, err := inspector.Inspect(context.Background()); stateCode(err) != CodeStateIOUnavailable {
			t.Fatalf("invalid[%d] error = %v", index, err)
		}
	}
}

func TestInspectorTargetTooLargeDTOContract(t *testing.T) {
	stableOversize := stableBaseInspection()
	stableOversize.Target = safeFileSnapshot(maxStateBytes + 1)
	stableOversize.TargetState = localfs.TargetStateTooLarge
	stableOversize.TargetTooLarge = true

	racedOversize := racedInspectionBase()
	racedOversize.Target = safeFileSnapshot(maxStateBytes + 1)
	racedOversize.TargetState = localfs.TargetStateTooLarge
	racedOversize.TargetTooLarge = true

	racedUnsafe := racedInspectionBase()
	racedUnsafe.Target = safeFileSnapshot(maxStateBytes + 1)
	racedUnsafe.Target.Mode = 0o644
	racedUnsafe.TargetState = localfs.TargetStateUnsafe

	racedCombined := racedUnsafe
	racedCombined.TargetTooLarge = true

	for _, test := range []struct {
		name   string
		result localfs.Inspection
	}{
		{name: "stable oversize", result: stableOversize},
		{name: "raced oversize", result: racedOversize},
		{name: "raced unsafe", result: racedUnsafe},
		{name: "raced unsafe and oversize", result: racedCombined},
	} {
		t.Run("accept "+test.name, func(t *testing.T) {
			if err := validateLocalInspection(test.result); err != nil {
				t.Fatalf("valid DTO rejected: %v", err)
			}
		})
	}

	stableUnsafeCombined := stableBaseInspection()
	stableUnsafeCombined.Target = racedCombined.Target
	stableUnsafeCombined.TargetState = localfs.TargetStateUnsafe
	stableUnsafeCombined.TargetTooLarge = true
	readTooLarge := stableReadInspection([]byte(minimumStateDocument))
	readTooLarge.TargetTooLarge = true
	absentTooLarge := stableBaseInspection()
	absentTooLarge.TargetTooLarge = true
	notInspectedTooLarge := racedInspectionBase()
	notInspectedTooLarge.TargetTooLarge = true
	stableOversizeWithoutFact := stableOversize
	stableOversizeWithoutFact.TargetTooLarge = false
	racedCombinedWithContent := racedCombined
	racedCombinedWithContent.TargetContent = []byte("provisional")

	for _, test := range []struct {
		name   string
		result localfs.Inspection
	}{
		{name: "stable unsafe and oversize", result: stableUnsafeCombined},
		{name: "read and oversize", result: readTooLarge},
		{name: "absent and oversize", result: absentTooLarge},
		{name: "not inspected and oversize", result: notInspectedTooLarge},
		{name: "too-large state without fact", result: stableOversizeWithoutFact},
		{name: "raced combined with content", result: racedCombinedWithContent},
	} {
		t.Run("reject "+test.name, func(t *testing.T) {
			if err := validateLocalInspection(test.result); err == nil {
				t.Fatal("invalid DTO accepted")
			}
		})
	}
}

func newInspectionTestInspector(t *testing.T, filesystem *inspectionFilesystemStub, resolver app.CredentialResolver) *Inspector {
	t.Helper()
	wrapped := inspectionFilesystemRecorder{inspectionFilesystemStub: filesystem}
	inspector, err := NewInspector(&wrapped, resolver)
	if err != nil {
		t.Fatal(err)
	}
	return inspector
}

type inspectionFilesystemRecorder struct {
	*inspectionFilesystemStub
}

func (filesystem *inspectionFilesystemRecorder) Inspect(ctx context.Context, limit int64) (localfs.Inspection, error) {
	filesystem.limit = limit
	return filesystem.inspectionFilesystemStub.Inspect(ctx, limit)
}

func stableBaseInspection() localfs.Inspection {
	return localfs.Inspection{
		ParentSafe:         true,
		Root:               safeRootSnapshot(),
		LockState:          localfs.LockStateAbsent,
		TargetState:        localfs.TargetStateAbsent,
		TemporariesScanned: true,
		Stability:          localfs.InspectionStable,
	}
}

func stableReadInspection(content []byte) localfs.Inspection {
	result := stableBaseInspection()
	result.Target = safeFileSnapshot(int64(len(content)))
	result.TargetState = localfs.TargetStateRead
	result.TargetContent = content
	return result
}

func racedInspectionBase() localfs.Inspection {
	result := stableBaseInspection()
	result.Stability = localfs.InspectionRaced
	result.LockState = localfs.LockStateNotInspected
	result.TargetState = localfs.TargetStateNotInspected
	return result
}

func safeRootSnapshot() localfs.EntrySnapshot {
	return localfs.EntrySnapshot{Exists: true, Type: localfs.EntryTypeDirectory, UID: uint32(os.Geteuid()), Mode: 0o700, LinkCount: 2}
}

func safeFileSnapshot(size int64) localfs.EntrySnapshot {
	return localfs.EntrySnapshot{Exists: true, Type: localfs.EntryTypeRegular, UID: uint32(os.Geteuid()), Mode: 0o600, LinkCount: 1, Size: size}
}

func safeLockSnapshot() localfs.EntrySnapshot { return safeFileSnapshot(0) }

func temporarySnapshot(t *testing.T) localfs.NamedEntrySnapshot {
	t.Helper()
	name, err := localfs.NewEntryName(".state.json.tmp-1234567890abcdef")
	if err != nil {
		t.Fatal(err)
	}
	return localfs.NamedEntrySnapshot{Name: name, Entry: safeFileSnapshot(10)}
}

func assertReasons(t *testing.T, inspection app.StateInspection, want ...app.StateReason) {
	t.Helper()
	got := inspection.Reasons()
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("reasons = %q, want %q", got, want)
	}
}

func assertInspectionZeroed(t *testing.T, value []byte) {
	t.Helper()
	for index, character := range value {
		if character != 0 {
			t.Fatalf("content[%d] = %d, want zero", index, character)
		}
	}
}
