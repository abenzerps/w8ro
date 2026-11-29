package localfs

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func TestMutationValidationPreservesDescriptorAndLockOwnership(t *testing.T) {
	for _, kind := range []string{"directory", "file", "unsafe-directory", "unsafe-file", "hardlink", "missing", "different-inode", "invalid-descriptor", "canceled"} {
		t.Run(kind, func(t *testing.T) {
			parent := safeScratch(t)
			path := filepath.Join(parent, "entry")
			if kind == "directory" || kind == "unsafe-directory" {
				mustMkdir(t, path, 0700)
			} else {
				mustWrite(t, path, 0600, nil)
			}
			if kind == "unsafe-directory" || kind == "unsafe-file" {
				if err := os.Chmod(path, 0755); err != nil {
					t.Fatal(err)
				}
			}
			if kind == "hardlink" {
				if err := os.Link(path, filepath.Join(parent, "other")); err != nil {
					t.Fatal(err)
				}
			}
			file, err := os.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer file.Close()
			parentFile, err := os.Open(parent)
			if err != nil {
				t.Fatal(err)
			}
			defer parentFile.Close()
			fd, parentFD := int(file.Fd()), int(parentFile.Fd())
			if err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB); err != nil {
				t.Fatal(err)
			}
			defer unix.Flock(fd, unix.LOCK_UN)
			competitor, err := os.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer competitor.Close()
			ctx := context.Background()
			if kind == "canceled" {
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			}
			if kind == "missing" || kind == "different-inode" {
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				if kind == "different-inode" {
					mustWrite(t, path, 0600, nil)
				}
			}
			checkedFD := fd
			if kind == "invalid-descriptor" {
				checkedFD = -1
			}
			scoped, _ := newTestScope(t, parent)
			// Both validators receive the same path/descriptor inputs and retain
			// their distinct root-directory and empty-lock-file admission rules.
			scoped.root = mustName(t, "entry")
			scoped.lock = mustName(t, "entry")
			for _, validator := range []struct {
				name string
				call func(context.Context, int, int) error
				code Code
			}{
				{"root", scoped.validateMutationRoot, CodeRootUnsafe},
				{"lock", scoped.validateMutationLock, CodeLockUnsafe},
			} {
				want := validator.code
				switch kind {
				case "directory":
					if validator.name == "root" {
						want = ""
					}
				case "file":
					if validator.name == "lock" {
						want = ""
					}
				case "missing", "different-inode":
					want = CodeRaced
				case "invalid-descriptor":
					want = CodeIOUnavailable
				case "canceled":
					want = CodeCanceled
				}
				err := validator.call(ctx, parentFD, checkedFD)
				if errorCode(err) != want || want == "" && err != nil || kind == "invalid-descriptor" && !errors.Is(err, unix.EBADF) || kind == "canceled" && !errors.Is(err, context.Canceled) {
					t.Fatalf("%s: err=%v want=%s", validator.name, err, want)
				}
				for _, openFD := range []int{parentFD, fd} {
					var stat unix.Stat_t
					if err := unix.Fstat(openFD, &stat); err != nil {
						t.Fatal("validator closed a caller-owned descriptor", err)
					}
				}
				if err := unix.Flock(int(competitor.Fd()), unix.LOCK_EX|unix.LOCK_NB); !errors.Is(err, unix.EWOULDBLOCK) && !errors.Is(err, unix.EAGAIN) {
					t.Fatal("validator changed caller-owned lock", err)
				}
			}
		})
	}
}
