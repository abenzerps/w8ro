package localfs

import (
	"context"
	"crypto/sha256"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestLifecycleTransactionAtomicWrite(t *testing.T) {
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	lease, err := LockLifecycle(context.Background(), home)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	raw := []byte("sentinel\n")
	published, err := lease.WriteTransaction(context.Background(), raw)
	if err != nil || !published {
		t.Fatal(published, err)
	}
	actual, exists, err := lease.ReadTransaction(context.Background())
	if err != nil || !exists || string(actual) != string(raw) {
		t.Fatal(exists, err)
	}
	if _, err := lease.WriteTransaction(context.Background(), raw); err == nil {
		t.Fatal("overwrote transaction")
	}
	if err := lease.Cleanup(context.Background(), time.Time{}, ""); err == nil {
		t.Fatal("cleanup ignored journal")
	}
	removed, err := lease.RemoveTransaction(context.Background())
	if err != nil || !removed {
		t.Fatal(removed, err)
	}
}
func TestLifecycleTransactionAdmissionAndRaces(t *testing.T) {
	for _, kind := range []string{"symlink", "hardlink", "mode", "oversize", "directory", "swap"} {
		t.Run(kind, func(t *testing.T) {
			home, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			lease, err := LockLifecycle(context.Background(), home)
			if err != nil {
				t.Fatal(err)
			}
			defer lease.Close()
			target := filepath.Join(home, ".local", "bin", transactionName)
			other := filepath.Join(home, "other")
			if err := os.WriteFile(other, []byte("sentinel"), 0600); err != nil {
				t.Fatal(err)
			}
			switch kind {
			case "symlink":
				err = os.Symlink(other, target)
			case "hardlink":
				err = os.Link(other, target)
			case "directory":
				err = os.Mkdir(target, 0700)
			case "mode":
				mustWrite(t, target, 0644, make([]byte, 8))
			default:
				size := 8
				if kind == "oversize" {
					size = transactionLimit + 1
				}
				err = os.WriteFile(target, make([]byte, size), 0600)
			}
			if err != nil {
				t.Fatal(err)
			}
			if kind == "swap" {
				file, err := lease.openTransactionFile(context.Background(), transactionName)
				if err != nil {
					t.Fatal(err)
				}
				defer file.Close()
				if err := os.Rename(other, target); err != nil {
					t.Fatal(err)
				}
				if err := lease.sealTransactionFile(context.Background(), file, transactionName); err == nil {
					t.Fatal("swapped path accepted")
				}
			} else {
				if _, _, err := lease.ReadTransaction(context.Background()); err == nil {
					t.Fatal("unsafe record accepted")
				}
			}
		})
	}
}
func TestLifecyclePreviousCopyPublication(t *testing.T) {
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	lease, err := LockLifecycle(context.Background(), home)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	source, err := os.CreateTemp(home, "source")
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	raw := []byte("sentinel bytes")
	if _, err := source.Write(raw); err != nil {
		t.Fatal(err)
	}
	observed := false
	if err := lease.PreparePrevious(context.Background(), source, sha256.Sum256(raw), func(point string) error {
		observed = point == "during_previous_copy"
		_, err := os.Stat(filepath.Join(home, ".local", "bin", previousNewName))
		if !os.IsNotExist(err) {
			t.Fatal("partial copy published")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if !observed {
		t.Fatal("copy seam not reached")
	}
	if err := lease.VerifyPrevious(context.Background(), sha256.Sum256(raw)); err != nil {
		t.Fatal(err)
	}
	if err := lease.VerifyPrevious(context.Background(), [32]byte{}); err == nil {
		t.Fatal("wrong digest accepted")
	}
}
func TestLifecycleSyncVariant(t *testing.T) {
	calls := 0
	err := retryLifecycleSync(1, func(int) error { calls++; return unix.EINTR })
	if !errors.Is(err, unix.EINTR) || calls != maximumEINTRRetries {
		t.Fatal(calls, err)
	}
	defaultOps := newMutationOperations()
	calls = 0
	customOps := newMutationOperationsWithSync(func(int) error { calls++; return nil })
	if err := customOps.sync(-1); err != nil || calls != 1 {
		t.Fatal(err, calls)
	}
	if err := defaultOps.sync(-1); err == nil {
		t.Fatal("state default inherited custom sync")
	}
}

func TestLifecycleTransactionTemporaryCleanup(t *testing.T) {
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	lease, err := LockLifecycle(context.Background(), home)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	directory := filepath.Join(home, ".local", "bin")
	owned := "..w8ro.txn.tmp-0123456789abcdef0123456789abcdef"
	for _, name := range []string{owned, "..w8ro.txn.tmp-not-owned", "w8ro.bak-SENTINEL"} {
		if err := os.WriteFile(filepath.Join(directory, name), []byte("SENTINEL"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := lease.Cleanup(context.Background(), time.Time{}, ""); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{owned, "..w8ro.txn.tmp-not-owned", "w8ro.bak-SENTINEL"} {
		_, err := os.Stat(filepath.Join(directory, name))
		if name == owned {
			if !os.IsNotExist(err) {
				t.Fatal("owned temp remains")
			}
		} else if err != nil {
			t.Fatal("foreign namespace changed", err)
		}
	}
}

func TestLifecyclePreviousMatchesFailClosed(t *testing.T) {
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	lease, err := LockLifecycle(context.Background(), home)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	payload := []byte("SENTINEL_PREVIOUS_BINARY")
	want := sha256.Sum256(payload)
	if lease.PreviousMatches(context.Background(), want) {
		t.Fatal("missing previous matched")
	}
	prevPath := filepath.Join(home, ".local", "bin", previousName)
	if err := os.WriteFile(prevPath, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	if !lease.PreviousMatches(context.Background(), want) {
		t.Fatal("exact previous did not match")
	}
	if lease.PreviousMatches(context.Background(), [32]byte{}) {
		t.Fatal("wrong digest matched")
	}
	if err := os.Chmod(prevPath, 0o644); err != nil {
		t.Fatal(err)
	}
	if lease.PreviousMatches(context.Background(), want) {
		t.Fatal("0644 previous matched")
	}
	if err := os.Remove(prevPath); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(home, "target-prev")
	if err := os.WriteFile(target, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, prevPath); err != nil {
		t.Fatal(err)
	}
	if lease.PreviousMatches(context.Background(), want) {
		t.Fatal("symlink previous matched")
	}
}

func TestResolveLifecycleHome(t *testing.T) {
	rawHome := t.TempDir()
	want, err := filepath.EvalSymlinks(rawHome)
	if err != nil {
		t.Fatal(err)
	}
	got, err := ResolveLifecycleHome(context.Background(), rawHome)
	if err != nil {
		t.Fatalf("ResolveLifecycleHome(%q) error = %v", rawHome, err)
	}
	if got != want {
		t.Fatalf("ResolveLifecycleHome(%q) = %q; want %q", rawHome, got, want)
	}
	linkHome := filepath.Join(want, "linked-home")
	realHome := filepath.Join(want, "real-home")
	if err := os.Mkdir(realHome, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realHome, linkHome); err != nil {
		t.Fatal(err)
	}
	if _, err := ResolveLifecycleHome(context.Background(), linkHome); errorCode(err) != CodeParentUnsafe {
		t.Fatalf("symlink home error = %v; want parent_unsafe", err)
	}
	nested := filepath.Join(linkHome, "child")
	if err := os.Mkdir(nested, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := ResolveLifecycleHome(context.Background(), nested); errorCode(err) != CodeParentUnsafe {
		t.Fatalf("user-owned ancestor symlink error = %v; want parent_unsafe", err)
	}
}
