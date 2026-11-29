//go:build linux

package opencode

import (
	"context"
	"encoding/binary"
	"errors"
	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/fsperm"
	"github.com/abenzerps/w8ro/internal/posixacl"
	"golang.org/x/sys/unix"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestTargetDirectoryPrivateGroupPolicy(t *testing.T) {
	id := filesystemIdentity{present: true, mode: os.ModeDir | 0775, uid: uint32(os.Geteuid()), gid: 1234}
	p := fsperm.Policy{Owner: id.uid, Primary: 1234, Private: true}
	if !safeConfigDirectory(id, p) {
		t.Fatal("private group rejected")
	}
	p.Private = false
	if safeConfigDirectory(id, p) {
		t.Fatal("shared group accepted")
	}
	p.Private = true
	id.mode = os.ModeDir | 0777
	if safeConfigDirectory(id, p) {
		t.Fatal("other write accepted")
	}
}

func TestPrivateGroupDirectoryReconcileAndSharedRejection(t *testing.T) {
	port, _, coordinator := fixture(t)
	writeFixture(t, port, "opencode.jsonc", `{}`, 0600)
	if err := os.Chmod(port.directory, 0775); err != nil {
		t.Fatal(err)
	}
	var st unix.Stat_t
	if err := unix.Stat(port.directory, &st); err != nil {
		t.Fatal(err)
	}
	p := fsperm.Policy{Owner: st.Uid, Primary: st.Gid, Private: true}
	ctx := fsperm.WithTestPolicy(context.Background(), p)
	inspection, err := port.Inspect(ctx)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := port.Plan(inspection, app.PlatformDesiredConnected)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := port.Apply(ctx, plan, coordinator); err != nil {
		t.Fatalf("private directory apply: %v", err)
	}
	info, err := os.Stat(port.directory)
	if err != nil || info.Mode().Perm() != 0775 {
		t.Fatal("directory mode changed")
	}
	p.Private = false
	ctx = fsperm.WithTestPolicy(context.Background(), p)
	inspection, err = port.InspectModelList(ctx, coordinator)
	if err != nil {
		t.Fatal(err)
	}
	_, err = port.Plan(inspection, app.PlatformDesiredConnected)
	var violation *fsperm.Violation
	if !errors.As(err, &violation) || violation.Path != port.directory {
		t.Fatalf("shared directory cause lost: %v", err)
	}
}

func TestOpenCodeTargetRejectsNamedACLWrite(t *testing.T) {
	for _, kind := range []string{"user", "group", "basic", "absent", "error", "unsupported"} {
		t.Run(kind, func(t *testing.T) {
			port, _, coordinator := fixture(t)
			writeFixture(t, port, "opencode.jsonc", `{}`, 0600)
			if err := os.Chmod(port.directory, 0775); err != nil {
				t.Fatal(err)
			}
			info, err := os.Stat(port.directory)
			if err != nil {
				t.Fatal(err)
			}
			id, err := identity(info, true)
			if err != nil {
				t.Fatal(err)
			}
			policy := fsperm.Policy{Owner: id.uid, Primary: id.gid, Private: true}
			ctx := fsperm.WithTestPolicy(context.Background(), policy)
			ops := privateACLFixture(kind)
			port.directoryACL.ops = &ops
			want := kind == "basic" || kind == "absent"
			got, admissionErr := port.admitConfigDirectory(ctx, port.directory, id, policy)
			if got != want {
				t.Fatalf("ACL %s: allowed=%v want=%v", kind, got, want)
			}
			if !want {
				cause := fsperm.ErrPrivateACL
				if kind == "error" {
					cause = unix.EIO
				}
				if kind == "unsupported" {
					cause = unix.ENOTSUP
				}
				if !errors.Is(admissionErr, cause) {
					t.Fatalf("rejection missed ACL cause %v: %v", cause, admissionErr)
				}
				t.Logf("ACL rejection cause verified: %v", cause)
			} else if admissionErr != nil {
				t.Fatal(admissionErr)
			}
			safe, err := port.connectionAdmission(ctx)
			if want && err != nil {
				t.Fatal(err)
			}
			if !want {
				assertCode(t, err, "opencode_apply_unavailable")
			}
			if safe != want {
				t.Fatalf("connection admission %v want %v", safe, want)
			}
			doc, source, err := port.readSource(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer doc.clear()
			if source.unsafeDirectory == want {
				t.Fatal("source admission disagrees with ACL")
			}
			inspection, err := port.InspectModelList(ctx, coordinator)
			if err != nil {
				t.Fatal(err)
			}
			if !want && inspection.View().ModelList != app.PlatformModelListBlocked {
				t.Fatal("ACL-unsafe connection exposed")
			}
			if !want && coordinator.calls != 0 {
				t.Fatal("unsafe target borrowed a key")
			}
		})
	}
}

func privateACLFixture(kind string) posixacl.Ops {
	entries := []posixacl.Entry{{Tag: posixacl.TagUserObj, Perm: 7, ID: posixacl.UndefinedID}, {Tag: posixacl.TagGroupObj, Perm: 7, ID: posixacl.UndefinedID}, {Tag: posixacl.TagOther, Perm: 5, ID: posixacl.UndefinedID}}
	if kind == "user" || kind == "group" {
		tag := posixacl.TagUser
		if kind == "group" {
			tag = posixacl.TagGroup
		}
		entries = append(entries, posixacl.Entry{Tag: posixacl.TagMask, Perm: 7, ID: posixacl.UndefinedID}, posixacl.Entry{Tag: tag, Perm: 7, ID: 424242})
	}
	payload := make([]byte, 4+8*len(entries))
	binary.LittleEndian.PutUint32(payload, posixacl.Version)
	for i, entry := range entries {
		offset := 4 + 8*i
		binary.LittleEndian.PutUint16(payload[offset:], uint16(entry.Tag))
		binary.LittleEndian.PutUint16(payload[offset+2:], entry.Perm)
		binary.LittleEndian.PutUint32(payload[offset+4:], entry.ID)
	}
	ops := posixacl.DefaultOps()
	ops.Fgetxattr = func(_ int, _ string, dest []byte) (int, error) {
		if kind == "error" {
			return 0, unix.EIO
		}
		if kind == "unsupported" {
			return 0, unix.ENOTSUP
		}
		if kind == "absent" {
			return 0, unix.ENODATA
		}
		return copy(dest, payload), nil
	}
	return ops
}

func TestSharedTargetDirectoryKeepsPublicCodes(t *testing.T) {
	for _, location := range []string{"home", "outside-home", "unsafe-characters"} {
		t.Run(location, func(t *testing.T) {
			port, _, coordinator := fixture(t)
			if location == "outside-home" {
				port.directory = filepath.Join(t.TempDir(), "opencode")
			}
			if location == "unsafe-characters" {
				port.directory = filepath.Join(filepath.Dir(port.directory), "unsafe name")
			}
			writeFixture(t, port, "opencode.jsonc", `{}`, 0600)
			if err := os.Chmod(port.directory, 0775); err != nil {
				t.Fatal(err)
			}
			info, err := os.Stat(port.directory)
			if err != nil {
				t.Fatal(err)
			}
			id, err := identity(info, true)
			if err != nil {
				t.Fatal(err)
			}
			ctx := fsperm.WithTestPolicy(context.Background(), fsperm.Policy{Owner: id.uid, Primary: id.gid, Private: false})
			value, err := port.InspectModelList(ctx, coordinator)
			if err != nil {
				t.Fatal(err)
			}
			inspected := value.(inspection)
			if inspected.unsafeCode != "opencode_apply_unavailable" || value.View().ConnectionIssue != app.PlatformIssueConfigUnsafe {
				t.Fatalf("target code changed: %s", inspected.unsafeCode)
			}
			_, err = port.SynchronizeModelList(ctx, coordinator)
			assertCode(t, err, "opencode_model_sync_blocked")
			registry, err := app.NewPlatformRegistry([]app.PlatformRegistration{{Descriptor: port.Descriptor(), Factory: func() (app.PlatformPort, error) { return port, nil }}})
			if err != nil {
				t.Fatal(err)
			}
			service, err := app.NewPlatformService(registry, coordinator)
			if err != nil {
				t.Fatal(err)
			}
			for _, desired := range []app.PlatformDesiredState{app.PlatformDesiredConnected, app.PlatformDesiredDisconnected} {
				_, err := service.Reconcile(ctx, PlatformID, desired)
				assertCode(t, err, "opencode_apply_unavailable")
				var violation *fsperm.Violation
				if !errors.As(err, &violation) || violation.Path != port.directory || violation.Scope != fsperm.ScopeOwned {
					t.Fatalf("target cause lost: %v", err)
				}
			}
			if coordinator.calls != 0 {
				t.Fatal("unsafe target borrowed credentials")
			}
		})
	}
}

func TestDirectoryACLFailureClassification(t *testing.T) {
	for _, kind := range []string{"canceled", "deadline", "during-probe", "open", "stat", "identity", "acl", "probe-error"} {
		t.Run(kind, func(t *testing.T) {
			port, _, coordinator := fixture(t)
			writeFixture(t, port, "opencode.jsonc", `{}`, 0600)
			if err := os.Chmod(port.directory, 0775); err != nil {
				t.Fatal(err)
			}
			info, err := os.Stat(port.directory)
			if err != nil {
				t.Fatal(err)
			}
			id, err := identity(info, true)
			if err != nil {
				t.Fatal(err)
			}
			policy := fsperm.Policy{Owner: id.uid, Primary: id.gid, Private: true}
			ctx := fsperm.WithTestPolicy(context.Background(), policy)
			ops := privateACLFixture("absent")
			port.directoryACL.ops = &ops
			var cause error
			unsafe := false
			switch kind {
			case "canceled":
				canceled, cancel := context.WithCancel(ctx)
				cancel()
				ctx = canceled
				cause = context.Canceled
			case "deadline":
				deadline, cancel := context.WithDeadline(ctx, time.Unix(1, 0))
				defer cancel()
				ctx = deadline
				cause = context.DeadlineExceeded
			case "during-probe":
				canceled, cancel := context.WithCancel(ctx)
				defer cancel()
				ctx = canceled
				cause = context.Canceled
				ops.Fgetxattr = func(int, string, []byte) (int, error) { cancel(); return 0, context.Canceled }
			case "open":
				cause = unix.EMFILE
				port.directoryACL.open = func(string, int, uint32) (int, error) { return -1, unix.EMFILE }
			case "stat":
				cause = unix.EBADF
				port.directoryACL.open = func(string, int, uint32) (int, error) { return 424242, nil }
			case "identity":
				unsafe = true
				port.directoryACL.open = func(_ string, flags int, mode uint32) (int, error) {
					return unix.Open(filepath.Dir(port.directory), flags, mode)
				}
			case "acl":
				unsafe = true
				cause = fsperm.ErrPrivateACL
				ops = privateACLFixture("user")
			case "probe-error":
				unsafe = true
				cause = unix.EIO
				ops = privateACLFixture("error")
			}
			admitted, err := port.admitConfigDirectory(ctx, port.directory, id, policy)
			if admitted || err == nil {
				t.Fatal("failed check admitted target")
			}
			if cause != nil && !errors.Is(err, cause) {
				t.Fatalf("cause %v lost: %v", cause, err)
			}
			if kind == "during-probe" {
				fresh, cancel := context.WithCancel(fsperm.WithTestPolicy(context.Background(), policy))
				defer cancel()
				ctx = fresh
				ops.Fgetxattr = func(int, string, []byte) (int, error) { cancel(); return 0, context.Canceled }
			}
			value, err := port.InspectModelList(ctx, coordinator)
			if unsafe {
				if err != nil || value.View().ConnectionIssue != app.PlatformIssueConfigUnsafe {
					t.Fatalf("unsafe classification: %v", err)
				}
				_, err = port.Plan(value, app.PlatformDesiredConnected)
				assertCode(t, err, "opencode_apply_unavailable")
				if cause != nil && !errors.Is(err, cause) {
					t.Fatal("unsafe cause lost")
				}
			} else {
				if value != nil {
					t.Fatal("I/O or cancellation became health issue")
				}
				assertCode(t, err, "opencode_inspect_unavailable")
				if !errors.Is(err, cause) {
					t.Fatalf("I/O cause lost: %v", err)
				}
				doc, _, readErr := port.readSource(ctx)
				doc.clear()
				if !errors.Is(readErr, cause) {
					t.Fatalf("source read swallowed failure: %v", readErr)
				}
			}
			if coordinator.calls != 0 {
				t.Fatal("failure borrowed credentials")
			}
		})
	}
}
