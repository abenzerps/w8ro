//go:build darwin

package main

import (
	"errors"

	"golang.org/x/sys/unix"
)

// terminalInputDescriptor uses select because Darwin poll(2) does not support
// all terminal devices, including a reopened controlling /dev/tty. Each slice
// owns fresh sets and timeout; waitForInput owns cancellation and EINTR retries.
func terminalInputDescriptor(fd int) (inputPollEvent, error) {
	return selectInputDescriptor(fd, unix.Select)
}

func selectInputDescriptor(fd int, selectCall func(int, *unix.FdSet, *unix.FdSet, *unix.FdSet, *unix.Timeval) (int, error)) (inputPollEvent, error) {
	if fd < 0 || fd >= unix.FD_SETSIZE {
		return inputPollFailure, errInputUnavailable
	}
	var readable unix.FdSet
	readable.Set(fd)
	timeout := unix.NsecToTimeval(inputReadPollIntervalMillis * 1_000_000)
	count, err := selectCall(fd+1, &readable, nil, nil, &timeout)
	if errors.Is(err, unix.EINTR) {
		return inputPollInterrupted, nil
	}
	if err != nil {
		return inputPollFailure, errInputUnavailable
	}
	if count > 0 && readable.IsSet(fd) {
		return inputPollReadable, nil
	}
	return inputPollTimeout, nil
}
