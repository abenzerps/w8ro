//go:build !darwin || !arm64

package main

import (
	"io"
)

func dispatchInternalHelper(args []string, stdout, stderr io.Writer) (int, bool) {
	if len(args) > 0 && args[0] == "__w8_internal_aclprobe_lookup_uid__" {
		if stderr != nil {
			_, _ = io.WriteString(stderr, "w8ro: internal helper unsupported on this platform\n")
		}
		return 1, true
	}
	return 0, false
}
