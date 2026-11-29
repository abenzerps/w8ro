//go:build darwin

package localfs

import (
	"errors"
	"golang.org/x/sys/unix"
	"testing"
)

func TestLifecycleFullSyncFallback(t *testing.T) {
	for _, input := range []error{nil, unix.ENOTSUP, unix.EINVAL, unix.EIO, unix.EINTR} {
		calls, fallback := 0, 0
		err := fullLifecycleSync(1, func(int) error { calls++; return input }, func(int) error { fallback++; return nil })
		if errors.Is(input, unix.ENOTSUP) {
			if err != nil || fallback != 1 {
				t.Fatal(err, fallback)
			}
		} else {
			if !errors.Is(err, input) || fallback != 0 {
				t.Fatal(err, input, fallback)
			}
		}
		if errors.Is(input, unix.EINTR) && calls != maximumEINTRRetries {
			t.Fatal("unbounded EINTR")
		}
	}
}
