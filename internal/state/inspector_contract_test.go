package state

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/localfs"
)

func TestInspectorCanonicalReasonMapping(t *testing.T) {
	tests := []struct {
		name   string
		result localfs.Inspection
		want   []app.StateReason
	}{
		{
			name:   "missing root",
			result: localfs.Inspection{ParentSafe: true},
			want:   []app.StateReason{app.StateReasonNotInitialized},
		},
		{
			name:   "safe root missing state",
			result: stableBaseInspection(),
			want:   []app.StateReason{app.StateReasonMissing},
		},
		{
			name: "lock unsafe and ready",
			result: func() localfs.Inspection {
				value := stableReadInspection([]byte(minimumStateDocument))
				value.Lock = safeLockSnapshot()
				value.Lock.Mode = 0o644
				value.LockState = localfs.LockStateUnsafe
				value.TemporariesScanned = false
				return value
			}(),
			want: []app.StateReason{app.StateReasonLockPathUnsafe, app.StateReasonReady},
		},
		{
			name: "busy and ready",
			result: func() localfs.Inspection {
				value := stableReadInspection([]byte(minimumStateDocument))
				value.Lock = safeLockSnapshot()
				value.LockState = localfs.LockStateBusy
				value.TemporariesScanned = false
				return value
			}(),
			want: []app.StateReason{app.StateReasonMutationInProgress, app.StateReasonReady},
		},
		{
			name: "absent lock temp unclassified",
			result: func() localfs.Inspection {
				value := stableReadInspection([]byte(minimumStateDocument))
				value.Temporaries = []localfs.NamedEntrySnapshot{temporarySnapshot(t)}
				return value
			}(),
			want: []app.StateReason{app.StateReasonReady, app.StateReasonTempUnclassified},
		},
		{
			name: "shared lock temp orphaned",
			result: func() localfs.Inspection {
				value := stableReadInspection([]byte(minimumStateDocument))
				value.Lock = safeLockSnapshot()
				value.LockState = localfs.LockStateShared
				value.Temporaries = []localfs.NamedEntrySnapshot{temporarySnapshot(t)}
				return value
			}(),
			want: []app.StateReason{app.StateReasonReady, app.StateReasonTempOrphaned},
		},
		{
			name: "unsafe temp canonicalized",
			result: func() localfs.Inspection {
				value := stableReadInspection([]byte(minimumStateDocument))
				unsafe := temporarySnapshot(t)
				unsafe.Entry.Mode = 0o644
				value.UnsafeTemporaries = []localfs.NamedEntrySnapshot{unsafe, unsafe}
				value.UnsafeTemporaries[1].Name, _ = localfs.NewEntryName(".state.json.tmp-fedcba0987654321")
				return value
			}(),
			want: []app.StateReason{app.StateReasonReady, app.StateReasonTempUnsafe},
		},
		{
			name: "provisional facts removed by race",
			result: func() localfs.Inspection {
				value := stableBaseInspection()
				value.Stability = localfs.InspectionRaced
				value.LockState = localfs.LockStateNotInspected
				value.TargetState = localfs.TargetStateNotInspected
				return value
			}(),
			want: []app.StateReason{app.StateReasonInspectionRaced},
		},
		{
			name: "unsafe and oversize retained with race",
			result: func() localfs.Inspection {
				value := stableBaseInspection()
				value.Stability = localfs.InspectionRaced
				value.Lock = safeLockSnapshot()
				value.Lock.Mode = 0o644
				value.LockState = localfs.LockStateUnsafe
				value.Target = safeFileSnapshot(maxStateBytes + 1)
				value.TargetState = localfs.TargetStateTooLarge
				value.TargetTooLarge = true
				unsafe := temporarySnapshot(t)
				unsafe.Entry.Mode = 0o644
				value.UnsafeTemporaries = []localfs.NamedEntrySnapshot{unsafe}
				return value
			}(),
			want: []app.StateReason{
				app.StateReasonLockPathUnsafe,
				app.StateReasonTooLarge,
				app.StateReasonTempUnsafe,
				app.StateReasonInspectionRaced,
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			filesystem := &inspectionFilesystemStub{result: test.result}
			inspector := newInspectionTestInspector(t, filesystem, &testResolver{})
			inspection, err := inspector.Inspect(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			assertReasons(t, inspection, test.want...)
		})
	}
}

func TestInspectorSuccessfulAndPartialDecodeCredentialOwnership(t *testing.T) {
	t.Run("successful decode disposes before Ready", func(t *testing.T) {
		behavior := &testCodecBehavior{}
		resolver := &testResolver{codec: &testCredentialCodec{behavior: behavior}}
		codec, err := NewCodec(resolver)
		if err != nil {
			t.Fatal(err)
		}
		content, err := codec.Encode(validSnapshot(t))
		if err != nil {
			t.Fatal(err)
		}
		inspection, err := newInspectionTestInspector(
			t,
			&inspectionFilesystemStub{result: stableReadInspection(content)},
			resolver,
		).Inspect(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		assertReasons(t, inspection, app.StateReasonReady)
		assertSingleDisposedDecoded(t, behavior)
		assertInspectionZeroed(t, content)
	})

	t.Run("partial decode remains codec-owned", func(t *testing.T) {
		behavior := &testCodecBehavior{decodeFailureAt: 2}
		resolver := &testResolver{codec: &testCredentialCodec{behavior: behavior}}
		codec, err := NewCodec(resolver)
		if err != nil {
			t.Fatal(err)
		}
		content, err := codec.Encode(twoAccountSnapshot(t))
		if err != nil {
			t.Fatal(err)
		}
		inspection, err := newInspectionTestInspector(
			t,
			&inspectionFilesystemStub{result: stableReadInspection(content)},
			resolver,
		).Inspect(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		assertReasons(t, inspection, app.StateReasonCredentialInvalid)
		assertSingleDisposedDecoded(t, behavior)
		assertInspectionZeroed(t, content)
	})
}

func TestInspectorDisposePanicPropagatesAfterZeroingContent(t *testing.T) {
	behavior := &testCodecBehavior{}
	baseCodec := &testCredentialCodec{behavior: behavior}
	panicCodec := &panicDisposeCodec{delegate: baseCodec}
	resolver := &testResolver{codec: panicCodec}
	codec, err := NewCodec(resolver)
	if err != nil {
		t.Fatal(err)
	}
	content, err := codec.Encode(validSnapshot(t))
	if err != nil {
		t.Fatal(err)
	}
	panicked := false
	func() {
		defer func() {
			if recover() != nil {
				panicked = true
			}
		}()
		_, _ = newInspectionTestInspector(
			t,
			&inspectionFilesystemStub{result: stableReadInspection(content)},
			resolver,
		).Inspect(context.Background())
	}()
	if !panicked {
		t.Fatal("dispose panic did not propagate")
	}
	if len(panicCodec.decoded) != 1 || panicCodec.decoded[0].disposeCalls != 1 {
		t.Fatal("panic disposal was not attempted exactly once")
	}
	assertInspectionZeroed(t, content)
}

func TestInspectorRootAndTargetUnsafeMapping(t *testing.T) {
	rootTests := []struct {
		name   string
		mutate func(*localfs.EntrySnapshot)
		reason app.StateReason
	}{
		{name: "symlink", mutate: func(root *localfs.EntrySnapshot) { root.Type = localfs.EntryTypeSymlink }, reason: app.StateReasonRootSymlink},
		{name: "wrong type", mutate: func(root *localfs.EntrySnapshot) { root.Type = localfs.EntryTypeRegular }, reason: app.StateReasonRootWrongType},
		{name: "wrong owner", mutate: func(root *localfs.EntrySnapshot) { root.UID = uint32(os.Geteuid()) + 1 }, reason: app.StateReasonRootWrongOwner},
		{name: "permissions", mutate: func(root *localfs.EntrySnapshot) { root.Mode = 0o755 }, reason: app.StateReasonRootPermissions},
	}
	for _, test := range rootTests {
		t.Run("root "+test.name, func(t *testing.T) {
			root := safeRootSnapshot()
			test.mutate(&root)
			filesystem := &inspectionFilesystemStub{result: localfs.Inspection{ParentSafe: true, Root: root}}
			inspection, err := newInspectionTestInspector(t, filesystem, &testResolver{}).Inspect(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			assertReasons(t, inspection, test.reason)
		})
	}

	targetTests := []struct {
		name   string
		mutate func(*localfs.EntrySnapshot)
		reason app.StateReason
	}{
		{name: "symlink", mutate: func(target *localfs.EntrySnapshot) { target.Type = localfs.EntryTypeSymlink }, reason: app.StateReasonFileSymlink},
		{name: "wrong type", mutate: func(target *localfs.EntrySnapshot) { target.Type = localfs.EntryTypeDirectory }, reason: app.StateReasonFileWrongType},
		{name: "wrong owner", mutate: func(target *localfs.EntrySnapshot) { target.UID = uint32(os.Geteuid()) + 1 }, reason: app.StateReasonFileWrongOwner},
		{name: "permissions", mutate: func(target *localfs.EntrySnapshot) { target.Mode = 0o644 }, reason: app.StateReasonFilePermissions},
		{name: "hard link", mutate: func(target *localfs.EntrySnapshot) { target.LinkCount = 2 }, reason: app.StateReasonFilePermissions},
	}
	for _, test := range targetTests {
		t.Run("target "+test.name, func(t *testing.T) {
			result := stableBaseInspection()
			result.Target = safeFileSnapshot(10)
			result.TargetState = localfs.TargetStateUnsafe
			test.mutate(&result.Target)
			inspection, err := newInspectionTestInspector(t, &inspectionFilesystemStub{result: result}, &testResolver{}).Inspect(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			assertReasons(t, inspection, test.reason)
		})
	}
}

func TestInspectorCodecErrorMapping(t *testing.T) {
	valid := minimumStateDocument
	tests := []struct {
		name   string
		input  string
		reason app.StateReason
	}{
		{name: "corrupt", input: `{`, reason: app.StateReasonCorrupt},
		{name: "duplicate", input: strings.Replace(valid, `"revision":1`, `"revision":1,"revision":1`, 1), reason: app.StateReasonDuplicateField},
		{name: "unknown", input: strings.Replace(valid, `"revision":1`, `"unknown":1,"revision":1`, 1), reason: app.StateReasonUnknownField},
		{name: "trailing", input: valid + `{}`, reason: app.StateReasonTrailingData},
		{name: "unsupported", input: strings.Replace(valid, `"schema_version":1`, `"schema_version":3`, 1), reason: app.StateReasonUnsupportedVersion},
		{name: "invalid value", input: strings.Replace(valid, `"revision":1`, `"revision":0`, 1), reason: app.StateReasonInvalidValue},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			content := []byte(test.input)
			result := stableReadInspection(content)
			inspection, err := newInspectionTestInspector(t, &inspectionFilesystemStub{result: result}, &testResolver{}).Inspect(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			assertReasons(t, inspection, test.reason)
			assertInspectionZeroed(t, content)
		})
	}

	full := []byte(compactFullState())
	codecUnavailable, err := newInspectionTestInspector(t, &inspectionFilesystemStub{result: stableReadInspection(full)}, &testResolver{}).Inspect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	assertReasons(t, codecUnavailable, app.StateReasonCodecUnavailable)
	assertInspectionZeroed(t, full)

	credential := []byte(compactFullState())
	resolver := &testResolver{codec: &testCredentialCodec{behavior: &testCodecBehavior{decodeError: errors.New("SENTINEL_CREDENTIAL")}}}
	credentialInvalid, err := newInspectionTestInspector(t, &inspectionFilesystemStub{result: stableReadInspection(credential)}, resolver).Inspect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	assertReasons(t, credentialInvalid, app.StateReasonCredentialInvalid)
	assertInspectionZeroed(t, credential)
}

func TestInspectorPreservesRacedOversizeAndUnsafeTargetFindings(t *testing.T) {
	result := stableBaseInspection()
	result.Stability = localfs.InspectionRaced
	result.Lock = safeLockSnapshot()
	result.Lock.Mode = 0o644
	result.LockState = localfs.LockStateUnsafe
	result.Target = safeFileSnapshot(maxStateBytes + 1)
	result.Target.Mode = 0o644
	result.TargetState = localfs.TargetStateUnsafe
	result.TargetTooLarge = true
	unsafeTemporary := temporarySnapshot(t)
	unsafeTemporary.Entry.Mode = 0o644
	result.UnsafeTemporaries = []localfs.NamedEntrySnapshot{unsafeTemporary}

	filesystem := &inspectionFilesystemStub{result: result}
	inspector := newInspectionTestInspector(t, filesystem, &testResolver{panic: true})
	inspection, err := inspector.Inspect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	assertReasons(t, inspection,
		app.StateReasonLockPathUnsafe,
		app.StateReasonTooLarge,
		app.StateReasonFilePermissions,
		app.StateReasonTempUnsafe,
		app.StateReasonInspectionRaced,
	)
}

func TestInspectorV2ReadyAndNoLeak(t *testing.T) {
	t.Parallel()
	v2JSON := `{"schema_version":2,"revision":1,"accounts":[],"platform_credentials":[],"generic_api_keys":[` +
		`{"key_id":"key-001","name":"Key A","created_at":"2026-10-10T00:00:00Z","verifier":"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"}` +
		`],"management_credential":{"gateway_key":"MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY"}}`
	content := []byte(v2JSON)
	result := stableReadInspection(content)
	inspection, err := newInspectionTestInspector(t, &inspectionFilesystemStub{result: result}, &testResolver{}).Inspect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	assertReasons(t, inspection, app.StateReasonReady)
	assertInspectionZeroed(t, content)
}
