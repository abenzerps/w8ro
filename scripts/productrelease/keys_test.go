package main

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func TestKeygenDisplaysBackupOnceBeforePrivateWrite(t *testing.T) {
	t.Parallel()
	cfg, tty, home := testConfiguration(t)
	var public bytes.Buffer
	cfg.files.write = func(file *os.File, data []byte) error {
		if tty.writeCalls != 2 || !bytes.Contains(tty.output, []byte("Clear the terminal history")) {
			t.Fatal("private write preceded backup/warning")
		}
		_, err := file.Write(data)
		return err
	}
	if err := run([]string{"keygen"}, &public, cfg); err != nil {
		t.Fatal(err)
	}
	_, backup := testSeeds()
	defer clear(backup)
	encoded := []byte(base64.StdEncoding.EncodeToString(backup))
	defer clear(encoded)
	if len(encoded) != 44 || len(tty.output) < 45 || tty.output[44] != '\n' || bytes.Count(tty.output, encoded) != 1 ||
		bytes.Contains(public.Bytes(), encoded) {
		t.Fatal("backup was not one terminal-only line")
	}
	if !strings.Contains(public.String(), "primary: [32]uint8{") || !strings.Contains(public.String(), "backup: [32]uint8{") {
		t.Fatal("public pins were not pasteable array literals")
	}
	root, err := keyRoot(cfg)
	if err != nil || !ownedDirectory(root, 0o700) {
		t.Fatal("unsafe key root")
	}
	defer root.Close()
	key, err := readPrimary(cfg)
	if err != nil || !bytes.Equal(key[32:], cfg.pins[0][:]) {
		t.Fatal("primary key did not roundtrip")
	}
	clear(key)
	before, err := os.ReadFile(filepath.Join(home, ".w8ro-release", privateKeyName))
	if err != nil {
		t.Fatal(err)
	}
	defer clear(before)
	writes := tty.writeCalls
	if err := run([]string{"keygen"}, io.Discard, cfg); err == nil || tty.writeCalls != writes {
		t.Fatal("existing key was accepted or another backup was displayed")
	}
	after, _ := os.ReadFile(filepath.Join(home, ".w8ro-release", privateKeyName))
	defer clear(after)
	if !bytes.Equal(before, after) {
		t.Fatal("existing key changed")
	}
	entries, _ := os.ReadDir(filepath.Join(home, ".w8ro-release"))
	if len(entries) != 1 || entries[0].Name() != privateKeyName {
		t.Fatal("keygen left another durable artifact")
	}
}

func TestKeygenFailurePathsLeaveNoKeyOrTemporaryFile(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"backup display", "warning display", "private write", "private sync", "private rename", "directory sync"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cfg, tty, home := testConfiguration(t)
			secretCause := errors.New("SENTINEL secret-bearing failure")
			switch name {
			case "backup display":
				tty.failWrite = 1
			case "warning display":
				tty.failWrite = 2
			case "private write":
				cfg.files.write = func(*os.File, []byte) error { return secretCause }
			case "private sync":
				cfg.files.sync = func(*os.File) error { return secretCause }
			case "private rename":
				cfg.files.rename = func(int, string, string) error { return secretCause }
			case "directory sync":
				cfg.files.sync = func(f *os.File) error {
					info, _ := f.Stat()
					if info.IsDir() {
						return secretCause
					}
					return f.Sync()
				}
			}
			var public bytes.Buffer
			err := run([]string{"keygen"}, &public, cfg)
			if err == nil || strings.Contains(err.Error(), "SENTINEL") || public.Len() != 0 {
				t.Fatal("failed keygen succeeded, leaked a cause, or emitted pins")
			}
			entries, readErr := os.ReadDir(filepath.Join(home, ".w8ro-release"))
			if readErr != nil && !os.IsNotExist(readErr) || len(entries) != 0 {
				t.Fatal("failed keygen left a key or temporary file")
			}
			if info, err := os.Stat(filepath.Join(home, ".w8ro-release")); err != nil || info.Mode().Perm() != 0o700 {
				t.Fatal("failed keygen changed the mounted root")
			}
		})
	}
}

func TestBackupPinAndSecretInputClearing(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"backup", "primary", "unknown", "invalid length", "invalid base64", "noncanonical", "unpadded", "only one pin"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cfg, tty, _ := testConfiguration(t)
			createTestKey(t, cfg)
			*tty = terminalHarness{}
			primary, backup := testSeeds()
			defer clear(primary)
			defer clear(backup)
			seed := backup
			if name == "primary" {
				seed = primary
			}
			if name == "unknown" {
				seed = bytes.Repeat([]byte{7}, 32)
				defer clear(seed)
			}
			tty.input = []byte(base64.StdEncoding.EncodeToString(seed))
			switch name {
			case "invalid length":
				tty.input = []byte("SENTINEL")
			case "invalid base64":
				tty.input[0] = '!'
			case "noncanonical":
				tty.input[42] = 'B'
			case "unpadded":
				tty.input = bytes.Repeat([]byte{'A'}, 44)
			case "only one pin":
				cfg.pins = cfg.pins[:1]
			}
			secret := bytes.Clone(tty.input)
			defer clear(secret)
			var output bytes.Buffer
			err := run([]string{"verify-backup"}, &output, cfg)
			if (err == nil) != (name == "backup") {
				t.Fatal("unexpected backup verification result")
			}
			if name != "only one pin" && !bytes.Equal(tty.input, make([]byte, len(tty.input))) {
				t.Fatal("secret input was not cleared")
			}
			if bytes.Contains(output.Bytes(), secret) || bytes.Contains(tty.output, secret) ||
				(err != nil && strings.Contains(err.Error(), string(secret))) {
				t.Fatal("secret escaped its hidden input boundary")
			}
		})
	}
}

func TestPrivateKeyAdmissionRejectsUnsafeFiles(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"symlink", "mode", "hardlink", "directory", "fifo", "root mode", "root symlink", "invalid pem", "trailing pem", "non-ed25519 pkcs8"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cfg, _, home := testConfiguration(t)
			createTestKey(t, cfg)
			root := filepath.Join(home, ".w8ro-release")
			path := filepath.Join(root, privateKeyName)
			expected := "unsafe key file"
			switch name {
			case "symlink":
				if err := os.Rename(path, path+".other"); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(path+".other", path); err != nil {
					t.Fatal(err)
				}
				expected = "key unavailable"
			case "mode":
				if err := os.Chmod(path, 0o640); err != nil {
					t.Fatal(err)
				}
			case "hardlink":
				if err := os.Link(path, path+".other"); err != nil {
					t.Fatal(err)
				}
			case "directory":
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(path, 0o700); err != nil {
					t.Fatal(err)
				}
			case "fifo":
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				if err := unix.Mkfifo(path, 0o600); err != nil {
					t.Fatal(err)
				}
			case "root mode":
				if err := os.Chmod(root, 0o750); err != nil {
					t.Fatal(err)
				}
				expected = "unsafe key directory"
			case "root symlink":
				if err := os.Rename(root, root+".other"); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(root+".other", root); err != nil {
					t.Fatal(err)
				}
				expected = "key directory unavailable"
			case "invalid pem":
				if err := os.WriteFile(path, []byte("SENTINEL invalid PEM"), 0o600); err != nil {
					t.Fatal(err)
				}
				expected = "invalid key encoding"
			case "trailing pem":
				file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := file.WriteString("SENTINEL trailing input"); err != nil {
					_ = file.Close()
					t.Fatal(err)
				}
				if err := file.Close(); err != nil {
					t.Fatal(err)
				}
				expected = "invalid key encoding"
			case "non-ed25519 pkcs8":
				ecKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
				if err != nil {
					t.Fatal(err)
				}
				der, err := x509.MarshalPKCS8PrivateKey(ecKey)
				if err != nil {
					t.Fatal(err)
				}
				encoded := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
				if err := os.WriteFile(path, encoded, 0o600); err != nil {
					t.Fatal(err)
				}
				expected = "invalid key type"
			}
			key, err := readPrimary(cfg)
			clear(key)
			if err == nil || strings.Contains(err.Error(), "SENTINEL") {
				t.Fatal("unsafe key accepted or input leaked")
			}
			assertOperationCode(t, err, expected)
			if errors.Is(err, unix.ENOENT) {
				t.Fatal("fixture reached a missing-path error instead of admission")
			}
		})
	}
	// The production predicate is exercised with injected metadata, without chown
	// privileges or access to another user's filesystem.
	stat := unix.Stat_t{Mode: unix.S_IFREG | 0o600, Nlink: 1, Uid: uint32(os.Geteuid())}
	if !safeRegular(stat, 0o600) {
		t.Fatal("valid metadata rejected")
	}
	stat.Uid++
	if safeRegular(stat, 0o600) {
		t.Fatal("foreign owner accepted")
	}
}

func TestSigningKeyRejectsUnpinnedKey(t *testing.T) {
	t.Parallel()
	cfg, _, _ := testConfiguration(t)
	createTestKey(t, cfg)
	cfg.pins = cfg.pins[1:]
	key, err := signingKey(cfg, false)
	clear(key)
	if err == nil {
		t.Fatal("unpinned primary accepted")
	}
}
