//go:build linux

package openclaw

import (
	"encoding/binary"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/abenzerps/w8ro/internal/posixacl"
)

type syntheticModeFileInfo struct {
	name string
	mode fs.FileMode
}

func (f syntheticModeFileInfo) Name() string       { return f.name }
func (f syntheticModeFileInfo) Size() int64        { return 0 }
func (f syntheticModeFileInfo) Mode() fs.FileMode  { return f.mode }
func (f syntheticModeFileInfo) ModTime() time.Time { return time.Time{} }
func (f syntheticModeFileInfo) IsDir() bool        { return f.mode.IsDir() }
func (f syntheticModeFileInfo) Sys() any           { return nil }

func encodeLinuxPOSIXACL(entries []posixacl.Entry) []byte {
	buf := make([]byte, 4+8*len(entries))
	binary.LittleEndian.PutUint32(buf[:4], posixacl.Version)
	for i, e := range entries {
		off := 4 + i*8
		binary.LittleEndian.PutUint16(buf[off:off+2], uint16(e.Tag))
		binary.LittleEndian.PutUint16(buf[off+2:off+4], e.Perm)
		binary.LittleEndian.PutUint32(buf[off+4:off+8], e.ID)
	}
	return buf
}

func TestRuntimeLinuxACLPolicyMatrix(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "openclaw")
	if err := os.WriteFile(target, []byte("#!/bin/sh\n"), 0o775); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(target, 0o775); err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(target)
	if err != nil {
		t.Fatal(err)
	}
	rawStat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		t.Fatal("missing syscall.Stat_t")
	}
	const (
		testEUID   uint32 = 1000
		foreignUID uint32 = 1001
	)

	makeOps := func(euid uint32, payload []byte, xattrErr error) linuxRuntimeACLOps {
		return linuxRuntimeACLOps{
			open:  func(string, int, uint32) (int, error) { return 42, nil },
			close: func(int) error { return nil },
			fstat: func(_ int, st *unix.Stat_t) error {
				st.Dev = uint64(rawStat.Dev)
				st.Ino = rawStat.Ino
				st.Uid = rawStat.Uid
				st.Mode = rawStat.Mode
				st.Size = rawStat.Size
				st.Mtim = unix.Timespec{Sec: rawStat.Mtim.Sec, Nsec: rawStat.Mtim.Nsec}
				return nil
			},
			lstat: func(string) (os.FileInfo, error) { return info, nil },
			acl: posixacl.Ops{
				Geteuid: func() int { return int(euid) },
				Fgetxattr: func(_ int, _ string, dest []byte) (int, error) {
					if xattrErr != nil {
						return 0, xattrErr
					}
					return copy(dest, payload), nil
				},
			},
		}
	}

	t.Run("ENODATA admits 0775 Homebrew mode", func(t *testing.T) {
		if err := runtimePathACLWithOps(target, info, makeOps(testEUID, nil, unix.ENODATA)); err != nil {
			t.Fatalf("ENODATA rejected: %v", err)
		}
	})

	t.Run("ENOTSUP admits", func(t *testing.T) {
		if err := runtimePathACLWithOps(target, info, makeOps(testEUID, nil, unix.ENOTSUP)); err != nil {
			t.Fatalf("ENOTSUP rejected: %v", err)
		}
	})

	for _, tc := range []struct {
		name string
		err  error
		raw  []byte
	}{
		{"ERANGE_fail_closed", unix.ERANGE, nil},
		{"EIO_fail_closed", unix.EIO, nil},
		{"malformed_acl_fail_closed", nil, []byte{0x01, 0x02}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := runtimePathACLWithOps(target, info, makeOps(testEUID, tc.raw, tc.err)); !errors.Is(err, errRuntimeACL) {
				t.Fatalf("got %v, want errRuntimeACL", err)
			}
		})
	}

	for _, tc := range []struct {
		name    string
		euid    uint32
		entries []posixacl.Entry
		wantErr bool
	}{
		{
			name: "minimal_acl_matching_0775_admitted",
			euid: testEUID,
			entries: []posixacl.Entry{
				{Tag: posixacl.TagUserObj, Perm: 0o7, ID: posixacl.UndefinedID},
				{Tag: posixacl.TagGroupObj, Perm: 0o7, ID: posixacl.UndefinedID},
				{Tag: posixacl.TagOther, Perm: 0o5, ID: posixacl.UndefinedID},
			},
			wantErr: false,
		},
		{
			name: "foreign_user_write_rejected",
			euid: testEUID,
			entries: []posixacl.Entry{
				{Tag: posixacl.TagUserObj, Perm: 0o7, ID: posixacl.UndefinedID},
				{Tag: posixacl.TagUser, Perm: 0o7, ID: foreignUID},
				{Tag: posixacl.TagGroupObj, Perm: 0o5, ID: posixacl.UndefinedID},
				{Tag: posixacl.TagMask, Perm: 0o7, ID: posixacl.UndefinedID},
				{Tag: posixacl.TagOther, Perm: 0o5, ID: posixacl.UndefinedID},
			},
			wantErr: true,
		},
		{
			name: "root_and_self_user_write_admitted",
			euid: testEUID,
			entries: []posixacl.Entry{
				{Tag: posixacl.TagUserObj, Perm: 0o7, ID: posixacl.UndefinedID},
				{Tag: posixacl.TagUser, Perm: 0o7, ID: 0},
				{Tag: posixacl.TagUser, Perm: 0o7, ID: testEUID},
				{Tag: posixacl.TagGroupObj, Perm: 0o5, ID: posixacl.UndefinedID},
				{Tag: posixacl.TagMask, Perm: 0o7, ID: posixacl.UndefinedID},
				{Tag: posixacl.TagOther, Perm: 0o5, ID: posixacl.UndefinedID},
			},
			wantErr: false,
		},
		{
			name: "euid_zero_single_root_entry_admitted",
			euid: 0,
			entries: []posixacl.Entry{
				{Tag: posixacl.TagUserObj, Perm: 0o7, ID: posixacl.UndefinedID},
				{Tag: posixacl.TagUser, Perm: 0o7, ID: 0},
				{Tag: posixacl.TagGroupObj, Perm: 0o5, ID: posixacl.UndefinedID},
				{Tag: posixacl.TagMask, Perm: 0o7, ID: posixacl.UndefinedID},
				{Tag: posixacl.TagOther, Perm: 0o5, ID: posixacl.UndefinedID},
			},
			wantErr: false,
		},
		{
			name: "foreign_user_read_exec_admitted",
			euid: testEUID,
			entries: []posixacl.Entry{
				{Tag: posixacl.TagUserObj, Perm: 0o7, ID: posixacl.UndefinedID},
				{Tag: posixacl.TagUser, Perm: 0o5, ID: foreignUID},
				{Tag: posixacl.TagGroupObj, Perm: 0o5, ID: posixacl.UndefinedID},
				{Tag: posixacl.TagMask, Perm: 0o7, ID: posixacl.UndefinedID},
				{Tag: posixacl.TagOther, Perm: 0o5, ID: posixacl.UndefinedID},
			},
			wantErr: false,
		},
		{
			name: "foreign_group_write_rejected",
			euid: testEUID,
			entries: []posixacl.Entry{
				{Tag: posixacl.TagUserObj, Perm: 0o7, ID: posixacl.UndefinedID},
				{Tag: posixacl.TagGroupObj, Perm: 0o5, ID: posixacl.UndefinedID},
				{Tag: posixacl.TagGroup, Perm: 0o7, ID: 200},
				{Tag: posixacl.TagMask, Perm: 0o7, ID: posixacl.UndefinedID},
				{Tag: posixacl.TagOther, Perm: 0o5, ID: posixacl.UndefinedID},
			},
			wantErr: true,
		},
		{
			name: "other_write_rejected",
			euid: testEUID,
			entries: []posixacl.Entry{
				{Tag: posixacl.TagUserObj, Perm: 0o7, ID: posixacl.UndefinedID},
				{Tag: posixacl.TagGroupObj, Perm: 0o7, ID: posixacl.UndefinedID},
				{Tag: posixacl.TagOther, Perm: 0o7, ID: posixacl.UndefinedID},
			},
			wantErr: true,
		},
		{
			name: "mask_mismatch_with_mode_rejected",
			euid: testEUID,
			entries: []posixacl.Entry{
				{Tag: posixacl.TagUserObj, Perm: 0o7, ID: posixacl.UndefinedID},
				{Tag: posixacl.TagUser, Perm: 0o7, ID: foreignUID},
				{Tag: posixacl.TagGroupObj, Perm: 0o5, ID: posixacl.UndefinedID},
				{Tag: posixacl.TagMask, Perm: 0o5, ID: posixacl.UndefinedID},
				{Tag: posixacl.TagOther, Perm: 0o5, ID: posixacl.UndefinedID},
			},
			wantErr: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := runtimePathACLWithOps(target, info, makeOps(tc.euid, encodeLinuxPOSIXACL(tc.entries), nil))
			if tc.wantErr && !errors.Is(err, errRuntimeACL) {
				t.Fatalf("got %v, want errRuntimeACL", err)
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}

	t.Run("masked_out_foreign_write_admitted_for_0755", func(t *testing.T) {
		if err := os.Chmod(target, 0o755); err != nil {
			t.Fatal(err)
		}
		info755, err := os.Lstat(target)
		if err != nil {
			t.Fatal(err)
		}
		st755 := info755.Sys().(*syscall.Stat_t)
		entries := []posixacl.Entry{
			{Tag: posixacl.TagUserObj, Perm: 0o7, ID: posixacl.UndefinedID},
			{Tag: posixacl.TagUser, Perm: 0o7, ID: foreignUID},
			{Tag: posixacl.TagGroupObj, Perm: 0o5, ID: posixacl.UndefinedID},
			{Tag: posixacl.TagGroup, Perm: 0o7, ID: 200},
			{Tag: posixacl.TagMask, Perm: 0o5, ID: posixacl.UndefinedID},
			{Tag: posixacl.TagOther, Perm: 0o5, ID: posixacl.UndefinedID},
		}
		ops := makeOps(testEUID, encodeLinuxPOSIXACL(entries), nil)
		ops.lstat = func(string) (os.FileInfo, error) { return info755, nil }
		ops.fstat = func(_ int, st *unix.Stat_t) error {
			st.Dev = uint64(st755.Dev)
			st.Ino = st755.Ino
			st.Uid = st755.Uid
			st.Mode = st755.Mode
			st.Size = st755.Size
			st.Mtim = unix.Timespec{Sec: st755.Mtim.Sec, Nsec: st755.Mtim.Nsec}
			return nil
		}
		if err := runtimePathACLWithOps(target, info755, ops); err != nil {
			t.Fatalf("masked-out foreign write rejected: %v", err)
		}
	})

	t.Run("symlink_skipped", func(t *testing.T) {
		link := filepath.Join(dir, "link")
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		linkInfo, err := os.Lstat(link)
		if err != nil {
			t.Fatal(err)
		}
		if err := runtimePathACLWithOps(link, linkInfo, makeOps(testEUID, nil, unix.EIO)); err != nil {
			t.Fatalf("symlink rejected: %v", err)
		}
	})

	for _, tc := range []struct {
		name string
		info os.FileInfo
	}{
		{"fifo_rejected_without_open", syntheticModeFileInfo{name: "pipe", mode: os.ModeNamedPipe | 0o700}},
		{"device_rejected_without_open", syntheticModeFileInfo{name: "dev", mode: os.ModeDevice | 0o700}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			openCalls := 0
			ops := makeOps(testEUID, nil, unix.ENODATA)
			ops.open = func(string, int, uint32) (int, error) {
				openCalls++
				return 42, nil
			}
			if err := runtimePathACLWithOps(target, tc.info, ops); !errors.Is(err, errRuntimeACL) {
				t.Fatalf("got %v, want errRuntimeACL", err)
			}
			if openCalls != 0 {
				t.Fatalf("ops.open called %d times for special file, want 0", openCalls)
			}
		})
	}

	t.Run("validateLinuxRuntimeACL_missing_mask_with_named_user", func(t *testing.T) {
		entries := []posixacl.Entry{
			{Tag: posixacl.TagUserObj, Perm: 0o7, ID: posixacl.UndefinedID},
			{Tag: posixacl.TagUser, Perm: 0o5, ID: foreignUID},
			{Tag: posixacl.TagGroupObj, Perm: 0o7, ID: posixacl.UndefinedID},
			{Tag: posixacl.TagOther, Perm: 0o5, ID: posixacl.UndefinedID},
		}
		if err := validateLinuxRuntimeACL(entries, testEUID, 0o100775); !errors.Is(err, errRuntimeACL) {
			t.Fatalf("got %v, want errRuntimeACL", err)
		}
	})
}
