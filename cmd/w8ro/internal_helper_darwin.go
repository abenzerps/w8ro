//go:build darwin && arm64

package main

import (
	"io"

	"github.com/abenzerps/w8ro/internal/localfs/aclprobe"
)

func dispatchInternalHelper(args []string, stdout, stderr io.Writer) (int, bool) {
	return aclprobe.DispatchInternalHelper(args, stdout, stderr)
}
