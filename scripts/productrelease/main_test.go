package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/testhome"
	"golang.org/x/sys/unix"
)

type terminalHarness struct {
	output     []byte
	input      []byte
	failWrite  int
	writeCalls int
	readCalls  int
	closed     int
}

func (h *terminalHarness) open() (terminal, error) {
	return terminal{
		write: func(p []byte) error {
			h.writeCalls++
			if h.failWrite == h.writeCalls {
				return errors.New("SENTINEL secret-bearing I/O cause")
			}
			h.output = append(h.output, p...)
			return nil
		},
		read: func() ([]byte, error) {
			h.readCalls++
			return h.input, nil
		},
		close: func() error { h.closed++; return nil },
	}, nil
}

func testSeeds() ([]byte, []byte) {
	primary := sha256.Sum256([]byte("productrelease PRIMARY SENTINEL TEST ONLY"))
	backup := sha256.Sum256([]byte("productrelease BACKUP SENTINEL TEST ONLY"))
	return primary[:], backup[:]
}

func testConfiguration(t *testing.T) (configuration, *terminalHarness, string) {
	t.Helper()
	home := safeScratch(t)
	root := filepath.Join(home, ".w8ro-release")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	var rootStat unix.Stat_t
	if err := unix.Stat(root, &rootStat); err != nil {
		t.Fatal(err)
	}
	cfg := productionConfiguration()
	cfg.home = func() (string, error) { return home, nil }
	compat := ed25519.NewKeyFromSeed(compatibilitySeed())
	copy(cfg.compatibilityPin[:], compat[32:])
	clear(compat)
	cfg.statVolume = func(fd int, stat *unix.Stat_t) error {
		if err := unix.Fstat(fd, stat); err != nil {
			return err
		}
		if stat.Dev == rootStat.Dev && stat.Ino == rootStat.Ino {
			stat.Dev++
		}
		return nil
	}
	primary, backup := testSeeds()
	t.Cleanup(func() { clear(primary); clear(backup) })
	for _, seed := range [][]byte{primary, backup} {
		key := ed25519.NewKeyFromSeed(seed)
		var pin [32]byte
		copy(pin[:], key[32:])
		cfg.pins = append(cfg.pins, pin)
		clear(key)
	}
	// Discard production/tag pins; this fixture always owns exactly two keys.
	cfg.pins = cfg.pins[len(cfg.pins)-2:]
	entropy := append(bytes.Clone(primary), backup...)
	t.Cleanup(func() { clear(entropy) })
	cfg.random = bytes.NewReader(entropy)
	cfg.now = func() time.Time { return time.Unix(1793577600, 0).UTC() }
	tty := &terminalHarness{}
	t.Cleanup(func() { clear(tty.output); clear(tty.input) })
	cfg.openTerminal = tty.open
	return cfg, tty, home
}

func createTestKey(t *testing.T, cfg configuration) {
	t.Helper()
	if err := run([]string{"keygen"}, io.Discard, cfg); err != nil {
		t.Fatalf("sentinel keygen failed: %v", err)
	}
	writeCompatibilityKey(t, cfg)
	writeTestRecord(t, cfg)
}

func assertOperationCode(t *testing.T, err error, expected string) {
	t.Helper()
	var operation *operationError
	if !errors.As(err, &operation) || operation.code != expected {
		t.Fatalf("expected operation code %q", expected)
	}
}

func TestNonTerminalRefusesBeforeEntropy(t *testing.T) {
	t.Parallel()
	for _, command := range []string{"keygen", "verify-backup"} {
		t.Run(command, func(t *testing.T) {
			t.Parallel()
			cfg, _, home := testConfiguration(t)
			if command == "verify-backup" {
				createTestKey(t, cfg)
			}
			calls := 0
			cfg.openTerminal = func() (terminal, error) { calls++; return terminal{}, errors.New("not a terminal") }
			cfg.random = failingEntropy{t}
			before := rootTree(t, home)
			assertOperationCode(t, run([]string{command}, io.Discard, cfg), "a terminal is required")
			if calls != 1 || !reflect.DeepEqual(before, rootTree(t, home)) {
				t.Fatal("terminal refusal did not precede writes/entropy")
			}

		})
	}
	// The actual standard descriptors in this test process are pipes/files. The
	// production terminal boundary must reject them without opening /dev/tty.
	if tty, err := openTerminal(); err == nil {
		_ = tty.close()
		t.Fatal("test process standard streams were accepted as a terminal")
	}
}

func TestInjectedHomeIsTheOnlyKeyLocation(t *testing.T) {
	cfg, _, home := testConfiguration(t)
	t.Setenv("HOME", home)
	calls := 0
	cfg.home = func() (string, error) {
		calls++
		value, err := os.UserHomeDir()
		if value != home {
			t.Fatal("HOME injection was bypassed")
		}
		return value, err
	}
	if err := run([]string{"keygen"}, io.Discard, cfg); err != nil {
		t.Fatal(err)
	}
	key, err := readPrimary(cfg)
	if err != nil {
		t.Fatal(err)
	}
	clear(key)
	if calls != 2 {
		t.Fatalf("HOME boundary calls = %d", calls)
	}
	if _, err := os.Stat(filepath.Join(home, ".w8ro-release", privateKeyName)); err != nil {
		t.Fatal("key did not stay under injected HOME")
	}
}

func TestArgumentsAndErrorsNeverEchoInput(t *testing.T) {
	t.Parallel()
	cfg, _, _ := testConfiguration(t)
	secret := "SENTINEL-SECRET-NOT-FOR-OUTPUT"
	for _, args := range [][]string{
		nil, {secret}, {"keygen", secret}, {"verify-backup", secret},
		{"sign", "--key-file", secret}, {"sign", "--backup", secret},
		{"sign", "--valid-for", secret}, {"sign", "--unknown=" + secret},
	} {
		var output bytes.Buffer
		err := run(args, &output, cfg)
		if err == nil || strings.Contains(err.Error()+output.String(), secret) {
			t.Fatal("argument rejection leaked input or succeeded")
		}
	}
	wrapped := failure("backup input failed", errors.New(secret))
	if strings.Contains(wrapped.Error(), secret) || errors.Unwrap(wrapped) == nil {
		t.Fatal("safe error failed to redact or preserve internal cause")
	}
}

func safeScratch(t *testing.T) string {
	t.Helper()
	return testhome.PrivateDir(t, ".w8ro-productrelease-test-")
}
