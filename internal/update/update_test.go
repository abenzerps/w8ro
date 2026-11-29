package update

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/abenzerps/w8ro/internal/config"
	"github.com/abenzerps/w8ro/internal/lifecycle"
	"github.com/abenzerps/w8ro/internal/localfs"
	"github.com/abenzerps/w8ro/internal/productchannel"
)

type sliceMultiError struct {
	errs []error
}

func (e sliceMultiError) Error() string   { return "multi" }
func (e sliceMultiError) Unwrap() []error { return e.errs }

type errBody struct {
	err error
}

func (b errBody) Read([]byte) (int, error) { return 0, b.err }
func (errBody) Close() error               { return nil }

type stallBody struct {
	ctx   context.Context
	delay time.Duration
}

func (b stallBody) Read(p []byte) (int, error) {
	select {
	case <-b.ctx.Done():
		return 0, b.ctx.Err()
	case <-time.After(b.delay):
		p[0] = 'x'
		return 1, nil
	}
}
func (stallBody) Close() error { return nil }

func makeLocalfsCanceledError(t *testing.T, home string, ctx context.Context) error {
	t.Helper()
	err := localfs.CheckLifecycle(ctx, home, 1)
	var fsErr *localfs.Error
	if !errors.As(err, &fsErr) || fsErr.Code() != localfs.CodeCanceled {
		t.Fatalf("expected localfs CodeCanceled, got %v", err)
	}
	return err
}

func TestClassifyDownloadError(t *testing.T) {
	t.Parallel()

	home := noticeHome(t)
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	deadlineCtx, cancelDeadline := context.WithDeadline(context.Background(), time.Unix(0, 0))
	defer cancelDeadline()

	localfsCanceled := makeLocalfsCanceledError(t, home, canceledCtx)
	localfsDeadline := makeLocalfsCanceledError(t, home, deadlineCtx)
	_, localfsInvalid := localfs.NewEntryName("")
	if localfsInvalid == nil {
		t.Fatal("expected non-canceled localfs.Error")
	}
	pathAccErr := &os.PathError{Op: "remove", Path: "stage", Err: syscall.EACCES}
	pathNoSpaceErr := &os.PathError{Op: "write", Path: "stage", Err: syscall.ENOSPC}
	netResetErr := &net.OpError{
		Op:  "read",
		Net: "tcp",
		Err: &os.SyscallError{Syscall: "read", Err: syscall.ECONNRESET},
	}

	var nilLocalfs *localfs.Error
	var nilPathErr *os.PathError
	var nilSyscallErr *os.SyscallError

	cases := []struct {
		name     string
		err      error
		wantCode string
	}{
		{name: "nil", err: nil, wantCode: "download_failed"},
		{name: "context canceled", err: context.Canceled, wantCode: "download_failed"},
		{name: "context deadline", err: context.DeadlineExceeded, wantCode: "download_failed"},
		{name: "checksum mismatch", err: localfs.ErrDownloadChecksum, wantCode: "checksum_mismatch"},
		{name: "wrapped checksum mismatch", err: fmt.Errorf("verify: %w", localfs.ErrDownloadChecksum), wantCode: "checksum_mismatch"},
		{name: "joined checksum mismatch and remove error", err: errors.Join(localfs.ErrDownloadChecksum, pathAccErr), wantCode: "checksum_mismatch"},
		{name: "network source ECONNRESET", err: &downloadSourceError{cause: netResetErr}, wantCode: "download_failed"},
		{name: "network source ENOSPC does not trigger disk_full", err: &downloadSourceError{cause: syscall.ENOSPC}, wantCode: "download_failed"},
		{name: "joined network source ECONNRESET and remove PathError", err: errors.Join(&downloadSourceError{cause: netResetErr}, pathAccErr), wantCode: "permission_denied"},
		{name: "joined network source ECONNRESET and remove ENOSPC", err: errors.Join(&downloadSourceError{cause: netResetErr}, pathNoSpaceErr), wantCode: "disk_full"},
		{name: "localfs canceled", err: localfsCanceled, wantCode: "download_failed"},
		{name: "localfs deadline canceled", err: localfsDeadline, wantCode: "download_failed"},
		{name: "wrapped localfs canceled", err: fmt.Errorf("wrap: %w", localfsCanceled), wantCode: "download_failed"},
		{name: "joined localfs canceled and nil", err: errors.Join(localfsCanceled, nil), wantCode: "download_failed"},
		{name: "multi unwrap with nil and canceled", err: sliceMultiError{errs: []error{nil, localfsCanceled, context.Canceled}}, wantCode: "download_failed"},
		{name: "typed nil localfs error", err: nilLocalfs, wantCode: "download_failed"},
		{name: "typed nil path error", err: nilPathErr, wantCode: "download_failed"},
		{name: "typed nil syscall error", err: nilSyscallErr, wantCode: "download_failed"},
		{name: "joined typed nil path error and ENOSPC", err: errors.Join(nilPathErr, syscall.ENOSPC), wantCode: "disk_full"},
		{name: "non-canceled localfs error", err: localfsInvalid, wantCode: "permission_denied"},
		{name: "joined localfs canceled then non-canceled localfs", err: errors.Join(localfsCanceled, localfsInvalid), wantCode: "permission_denied"},
		{name: "joined localfs error and ENOSPC", err: errors.Join(localfsInvalid, syscall.ENOSPC), wantCode: "disk_full"},
		{name: "joined canceled and path error", err: errors.Join(context.Canceled, pathAccErr), wantCode: "permission_denied"},
		{name: "joined canceled and ENOSPC", err: errors.Join(context.Canceled, syscall.ENOSPC), wantCode: "disk_full"},
		{name: "path error wrapping ENOSPC", err: pathNoSpaceErr, wantCode: "disk_full"},
		{name: "multi unwrap with nil then path error", err: sliceMultiError{errs: []error{nil, localfsCanceled, pathAccErr}}, wantCode: "permission_denied"},
		{name: "wrapped path error", err: fmt.Errorf("wrap: %w", pathAccErr), wantCode: "permission_denied"},
		{name: "wrapped errno", err: fmt.Errorf("wrap: %w", syscall.EIO), wantCode: "permission_denied"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := classifyDownloadError(tc.err)
			if ErrorCode(got) != tc.wantCode {
				t.Fatalf("classifyDownloadError(%v) = %q (%v); want %q", tc.err, ErrorCode(got), got, tc.wantCode)
			}
		})
	}
}

func TestDownloadErrorClassification(t *testing.T) {
	home := noticeHome(t)
	lease, err := lifecycle.Acquire(context.Background(), home)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lease.Close() }()

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	deadlineCtx, cancelDeadline := context.WithDeadline(context.Background(), time.Unix(0, 0))
	defer cancelDeadline()

	localfsCanceled := makeLocalfsCanceledError(t, home, canceledCtx)
	localfsDeadline := makeLocalfsCanceledError(t, home, deadlineCtx)
	artifact := productchannel.Artifact{
		URL:    "https://dl.w8ro.com/v1.0.0/w8ro",
		Size:   16,
		SHA256: sha256.Sum256([]byte("0123456789abcdef")),
	}

	runDownload := func(ctx context.Context, activeLease *localfs.LifecycleLease, body io.ReadCloser) error {
		u := Updater{
			Do: func(*http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode:    http.StatusOK,
					Header:        make(http.Header),
					Body:          body,
					ContentLength: -1,
				}, nil
			},
		}
		_, err := u.download(ctx, activeLease, artifact)
		return err
	}

	t.Run("typed-nil PathError and localfs.Error from body do not panic and map to download_failed", func(t *testing.T) {
		var nilPathErr *os.PathError
		var nilLocalfsErr *localfs.Error
		for _, injected := range []error{nilPathErr, nilLocalfsErr} {
			err := runDownload(context.Background(), lease, errBody{err: injected})
			if ErrorCode(err) != "download_failed" {
				t.Fatalf("download(%T(nil)) code = %q (err=%v); want download_failed", injected, ErrorCode(err), err)
			}
		}
	})

	t.Run("network OpError and ECONNRESET from response body map to download_failed", func(t *testing.T) {
		netReset := &net.OpError{
			Op:  "read",
			Net: "tcp",
			Err: &os.SyscallError{Syscall: "read", Err: syscall.ECONNRESET},
		}
		for _, injected := range []error{netReset, syscall.ECONNRESET, syscall.ETIMEDOUT} {
			err := runDownload(context.Background(), lease, errBody{err: injected})
			if ErrorCode(err) != "download_failed" {
				t.Fatalf("download(%v) code = %q (err=%v); want download_failed", injected, ErrorCode(err), err)
			}
		}
	})

	t.Run("pure localfs CodeCanceled maps to download_failed when parent ctx active", func(t *testing.T) {
		for _, injected := range []error{localfsCanceled, localfsDeadline, errors.Join(localfsCanceled, nil)} {
			err := runDownload(context.Background(), lease, errBody{err: injected})
			if ErrorCode(err) != "download_failed" {
				t.Fatalf("download(%v) code = %q (err=%v); want download_failed", injected, ErrorCode(err), err)
			}
		}
	})

	t.Run("real localfs stage failure maps to permission_denied", func(t *testing.T) {
		fsHome := noticeHome(t)
		fsLease, err := lifecycle.Acquire(context.Background(), fsHome)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = fsLease.Close() }()

		binDir := filepath.Join(fsHome, ".local", "bin")
		t.Cleanup(func() { _ = os.Chmod(binDir, 0o700) })
		if err := os.Chmod(binDir, 0o755); err != nil {
			t.Fatal(err)
		}

		err = runDownload(context.Background(), fsLease, errBody{err: io.EOF})
		if ErrorCode(err) != "permission_denied" {
			t.Fatalf("real localfs stage error code = %q (err=%v); want permission_denied", ErrorCode(err), err)
		}
	})

	t.Run("parent context cancellation keeps priority", func(t *testing.T) {
		parentCtx, parentCancel := context.WithCancel(context.Background())
		body := &cancelOnReadBody{cancel: parentCancel, err: errors.Join(context.Canceled, syscall.ENOSPC)}
		err := runDownload(parentCtx, lease, body)
		if !errors.Is(err, context.Canceled) || ErrorCode(err) != "interrupted" {
			t.Fatalf("parent cancel err = %v (code=%q); want context.Canceled / interrupted", err, ErrorCode(err))
		}
	})

	t.Run("parent context deadline during HTTP response returns DeadlineExceeded while inner deadline returns download_failed", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			u := Updater{
				Do: func(r *http.Request) (*http.Response, error) {
					<-r.Context().Done()
					return nil, r.Context().Err()
				},
			}
			parentCtx, parentCancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer parentCancel()
			_, err := u.download(parentCtx, lease, artifact)
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("parent deadline during response = %v; want context.DeadlineExceeded", err)
			}

			_, err = u.download(context.Background(), lease, artifact)
			if ErrorCode(err) != "download_failed" {
				t.Fatalf("inner downloadCtx deadline during response = %v (code=%q); want download_failed", err, ErrorCode(err))
			}
		})
	})

	t.Run("internal stall cancellation maps to download_failed", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			u := Updater{
				Do: func(r *http.Request) (*http.Response, error) {
					return &http.Response{
						StatusCode:    http.StatusOK,
						Header:        make(http.Header),
						Body:          stallBody{ctx: r.Context(), delay: time.Minute},
						ContentLength: -1,
					}, nil
				},
			}
			_, err := u.download(context.Background(), lease, artifact)
			if ErrorCode(err) != "download_failed" {
				t.Fatalf("stall download err = %v (code=%q); want download_failed", err, ErrorCode(err))
			}
		})
	})
}

type cancelOnReadBody struct {
	cancel context.CancelFunc
	err    error
}

func (b *cancelOnReadBody) Read([]byte) (int, error) {
	b.cancel()
	return 0, b.err
}
func (*cancelOnReadBody) Close() error { return nil }

func TestStoreStateEntryInvalidHomeAndChannelClassification(t *testing.T) {
	t.Parallel()

	for _, invalidHome := range []string{"", "   ", "relative/home"} {
		if _, err := ReadFloor(context.Background(), invalidHome, "stable"); ErrorCode(err) != "permission_denied" || !errors.Is(err, config.ErrInvalidHome) {
			t.Fatalf("ReadFloor(%q) = %v (code=%q); want permission_denied wrapping ErrInvalidHome", invalidHome, err, ErrorCode(err))
		}
		if err := SaveChannel(context.Background(), invalidHome, "stable", productchannel.Verified{}, time.Now); ErrorCode(err) != "permission_denied" || !errors.Is(err, config.ErrInvalidHome) {
			t.Fatalf("SaveChannel(%q) = %v (code=%q); want permission_denied wrapping ErrInvalidHome", invalidHome, err, ErrorCode(err))
		}
		if state := readCheckState(context.Background(), invalidHome, "stable"); state.rootReady || state.known {
			t.Fatalf("readCheckState(%q) = %+v; want zero state", invalidHome, state)
		}
	}

	home := noticeHome(t)
	if _, err := ReadFloor(context.Background(), home, "nightly"); ErrorCode(err) != "channel_invalid" {
		t.Fatalf("ReadFloor(invalid channel) = %v (code=%q); want channel_invalid", err, ErrorCode(err))
	}
	if err := SaveChannel(context.Background(), home, "nightly", productchannel.Verified{}, time.Now); ErrorCode(err) != "channel_invalid" {
		t.Fatalf("SaveChannel(invalid channel) = %v (code=%q); want channel_invalid", err, ErrorCode(err))
	}
}
