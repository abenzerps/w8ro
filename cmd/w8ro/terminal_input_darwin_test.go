//go:build darwin

package main

import (
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"golang.org/x/sys/unix"
)

type selectBoundaryReader struct {
	*strings.Reader
	fd int
}

func (reader selectBoundaryReader) Fd() uintptr { return uintptr(reader.fd) }

func TestSelectInputDescriptorBoundaryFailsWithTypedError(t *testing.T) {
	for _, fd := range []int{unix.FD_SETSIZE, unix.FD_SETSIZE + 1} {
		echo := &terminalEchoFake{}
		interaction := &terminalSetupInteraction{
			input:  selectBoundaryReader{strings.NewReader("SENTINEL_PRIVATE_INPUT\n"), fd},
			output: io.Discard, echo: echo, poll: terminalInputDescriptor,
		}
		input, err := interaction.ReadInput(context.Background(), setupInputRequest(t, app.SetupInputNoEcho))
		if input != nil || err == nil || err.Error() != codeAccountUnavailable || echo.restoreCalls != 1 {
			t.Fatal("descriptor boundary did not fail with the typed interaction error and restore")
		}
	}
}

func TestSelectInputDescriptorBoundsAndErrors(t *testing.T) {
	for _, fd := range []int{-1, unix.FD_SETSIZE, unix.FD_SETSIZE + 1} {
		event, err := selectInputDescriptor(fd, func(int, *unix.FdSet, *unix.FdSet, *unix.FdSet, *unix.Timeval) (int, error) {
			t.Fatal("out-of-range descriptor reached select")
			return 0, nil
		})
		if event != inputPollFailure || err != errInputUnavailable {
			t.Fatalf("fd %d: event=%v err=%v", fd, event, err)
		}
	}
	for _, cause := range []error{unix.EBADF, errors.New("SENTINEL_PRIVATE_CAUSE")} {
		event, err := selectInputDescriptor(0, func(int, *unix.FdSet, *unix.FdSet, *unix.FdSet, *unix.Timeval) (int, error) {
			return -1, cause
		})
		if event != inputPollFailure || err != errInputUnavailable {
			t.Fatalf("select failure was not normalized: event=%v err=%v", event, err)
		}
	}
}

func TestSelectInputDescriptorRebuildsSetsAndBoundsEachSlice(t *testing.T) {
	for _, fd := range []int{0, unix.FD_SETSIZE - 1} {
		for range 2 {
			event, err := selectInputDescriptor(fd, func(n int, read, write, exceptional *unix.FdSet, timeout *unix.Timeval) (int, error) {
				if n != fd+1 || !read.IsSet(fd) || write != nil || exceptional != nil ||
					*timeout != unix.NsecToTimeval(200_000_000) {
					t.Fatal("select sets or timeout were not freshly initialized")
				}
				read.Zero()
				*timeout = unix.Timeval{}
				return 0, nil
			})
			if event != inputPollTimeout || err != nil {
				t.Fatalf("timeout = %v/%v", event, err)
			}
		}
	}
}

func TestSelectInputDescriptorEINTRRechecksContext(t *testing.T) {
	for _, mode := range []string{"continue", "cancel", "deadline"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if mode == "deadline" {
				var release context.CancelFunc
				ctx, release = context.WithTimeout(ctx, 20*time.Millisecond)
				defer release()
			}
			calls := 0
			err := waitForInput(ctx, 0, func(fd int) (inputPollEvent, error) {
				return selectInputDescriptor(fd, func(int, *unix.FdSet, *unix.FdSet, *unix.FdSet, *unix.Timeval) (int, error) {
					calls++
					if calls == 1 {
						if mode == "cancel" {
							cancel()
						} else if mode == "deadline" {
							<-ctx.Done()
						}
						return -1, unix.EINTR
					}
					return 1, nil
				})
			})
			if mode == "continue" {
				if err != nil || calls != 2 {
					t.Fatalf("live retry = %v/%d", err, calls)
				}
			} else if !errors.Is(err, ctx.Err()) || calls != 1 {
				t.Fatalf("interrupted retry = %v/%d", err, calls)
			}
		})
	}
}

func TestSelectInputDescriptorRealReadiness(t *testing.T) {
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	defer writer.Close()
	fd := int(reader.Fd())
	readiness := func() (inputPollEvent, error) {
		return retryRealInputPoll(t, func() (inputPollEvent, error) {
			return terminalInputDescriptor(fd)
		})
	}
	if event, err := readiness(); event != inputPollTimeout || err != nil {
		t.Fatalf("empty pipe = %v/%v", event, err)
	}
	if _, err := io.WriteString(writer, "x"); err != nil {
		t.Fatal(err)
	}
	if event, err := readiness(); event != inputPollReadable || err != nil {
		t.Fatalf("ready pipe = %v/%v", event, err)
	}
}
