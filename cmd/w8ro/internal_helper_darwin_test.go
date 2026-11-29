//go:build evidence && darwin && arm64

package main

import (
	"bytes"
	"strconv"
	"syscall"
	"testing"

	"github.com/abenzerps/w8ro/internal/localfs/aclprobe"
)

func TestDispatchInternalHelper_Unclaimed(t *testing.T) {
	cases := [][]string{
		{},
		{"status"},
		{"setup"},
		{"other", "arg"},
	}
	for _, tc := range cases {
		var stdout, stderr bytes.Buffer
		code, claimed := dispatchInternalHelper(tc, &stdout, &stderr)
		if claimed {
			t.Fatalf("expected command %v to be unclaimed", tc)
		}
		if code != 0 {
			t.Fatalf("expected exit 0 for unclaimed, got: %d", code)
		}
		if stdout.Len() != 0 || stderr.Len() != 0 {
			t.Fatalf("expected empty outputs for unclaimed, got: stdout=%q, stderr=%q", stdout.String(), stderr.String())
		}
	}
}

func TestDispatchInternalHelper_Claimed_ArgcMismatch(t *testing.T) {
	cases := [][]string{
		{"__w8_internal_aclprobe_lookup_uid__"},
		{"__w8_internal_aclprobe_lookup_uid__", "501", "extra"},
		{"__w8_internal_aclprobe_lookup_uid__", "501", "extra1", "extra2"},
	}
	for _, tc := range cases {
		var stdout, stderr bytes.Buffer
		code, claimed := dispatchInternalHelper(tc, &stdout, &stderr)
		if !claimed {
			t.Fatalf("expected command to be claimed: %v", tc)
		}
		if code != 2 {
			t.Fatalf("expected exit code 2 on argc mismatch, got: %d", code)
		}
		if stdout.Len() != 0 {
			t.Fatalf("expected empty stdout on argc mismatch, got: %q", stdout.String())
		}
		if stderr.String() != "w8ro: invalid helper arguments\n" {
			t.Fatalf("expected static secret-free error, got: %q", stderr.String())
		}
	}
}

func TestDispatchInternalHelper_Claimed_MalformedUID(t *testing.T) {
	cases := []string{
		"",
		" ",
		" 501",
		"501 ",
		"+501",
		"-1",
		"0501",
		"abc",
		"501a",
		"4294967296", // uint32 overflow
	}
	for _, bad := range cases {
		var stdout, stderr bytes.Buffer
		code, claimed := dispatchInternalHelper([]string{"__w8_internal_aclprobe_lookup_uid__", bad}, &stdout, &stderr)
		if !claimed {
			t.Fatalf("expected command to be claimed for UID %q", bad)
		}
		if code != 2 {
			t.Fatalf("expected exit code 2 for malformed UID %q, got: %d", bad, code)
		}
		if stdout.Len() != 0 {
			t.Fatalf("expected empty stdout on malformed UID, got: %q", stdout.String())
		}
		if stderr.String() != "w8ro: invalid helper arguments\n" {
			t.Fatalf("expected static secret-free error, got: %q", stderr.String())
		}
	}
}

func TestDispatchInternalHelper_Claimed_ForeignUID(t *testing.T) {
	euid := uint32(syscall.Geteuid())
	foreignUID := euid ^ 1
	if foreignUID == euid {
		foreignUID = euid + 1
	}

	var stdout, stderr bytes.Buffer
	code, claimed := dispatchInternalHelper([]string{
		"__w8_internal_aclprobe_lookup_uid__",
		strconv.FormatUint(uint64(foreignUID), 10),
	}, &stdout, &stderr)

	if !claimed {
		t.Fatal("expected command to be claimed")
	}
	if code != 2 {
		t.Fatalf("expected exit code 2 on foreign UID, got: %d", code)
	}
	if stdout.Len() != 0 {
		t.Fatalf("expected empty stdout on foreign UID, got: %q", stdout.String())
	}
	if stderr.String() != "w8ro: invalid helper arguments\n" {
		t.Fatalf("expected static secret-free error, got: %q", stderr.String())
	}
	if bytes.Contains(stderr.Bytes(), []byte(strconv.FormatUint(uint64(foreignUID), 10))) {
		t.Fatal("foreign UID must never be leaked into stderr")
	}
}

func TestDispatchInternalHelper_Claimed_MockSuccessAndFailure(t *testing.T) {
	euid := uint32(syscall.Geteuid())
	validArgv := []string{"__w8_internal_aclprobe_lookup_uid__", strconv.FormatUint(uint64(euid), 10)}

	t.Run("mock success produces exact 37 bytes lowercase uuid+lf", func(t *testing.T) {
		mockGUID := [16]byte{0x01, 0x23, 0x45, 0x67, 0x89, 0xab, 0xcd, 0xef, 0xfe, 0xdc, 0xba, 0x98, 0x76, 0x54, 0x32, 0x10}
		mockLookup := func(uid uint32, uuidBuf *[16]byte) int {
			*uuidBuf = mockGUID
			return 0
		}

		var stdout, stderr bytes.Buffer
		code, claimed := aclprobe.DispatchInternalHelperWithLookup(validArgv, &stdout, &stderr, mockLookup)
		if !claimed {
			t.Fatal("expected command to be claimed")
		}
		if code != 0 {
			t.Fatalf("expected exit 0 on mock success, got: %d", code)
		}
		if stderr.Len() != 0 {
			t.Fatalf("expected empty stderr on success, got: %q", stderr.String())
		}
		out := stdout.Bytes()
		if len(out) != 37 {
			t.Fatalf("expected exact 37 bytes output, got: %d", len(out))
		}
		if out[36] != '\n' {
			t.Fatal("expected terminal newline at index 36")
		}
		expectedHex := "01234567-89ab-cdef-fedc-ba9876543210\n"
		if string(out) != expectedHex {
			t.Fatalf("output mismatch:\nwant: %q\ngot:  %q", expectedHex, string(out))
		}
	})

	t.Run("mock native lookup failure returns 100+errno and secret-free stderr", func(t *testing.T) {
		mockLookup := func(uid uint32, uuidBuf *[16]byte) int {
			return 2 // ENOENT
		}

		var stdout, stderr bytes.Buffer
		code, claimed := aclprobe.DispatchInternalHelperWithLookup(validArgv, &stdout, &stderr, mockLookup)
		if !claimed {
			t.Fatal("expected command to be claimed")
		}
		if code != 102 {
			t.Fatalf("expected exit 102 (100+2), got: %d", code)
		}
		if stdout.Len() != 0 {
			t.Fatalf("expected empty stdout on lookup failure, got: %q", stdout.String())
		}
		if stderr.String() != "w8ro: native lookup failed\n" {
			t.Fatalf("expected static secret-free error, got: %q", stderr.String())
		}
	})
}
