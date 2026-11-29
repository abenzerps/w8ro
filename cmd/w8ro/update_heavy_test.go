//go:build heavy && !channeltest

package main

import (
	"os"
	"os/exec"
	"testing"
)

func TestUpdateOSInterrupt(t *testing.T) {
	command := exec.Command("go", "test", "-count=1", "-tags=heavy,channeltest", "-run=^TestUpdateChannelCLI/interrupted$", ".")
	command.Env = append(os.Environ(), "W8RO_UPDATE_SIGNAL_SELF=1")
	if out, err := command.CombinedOutput(); err != nil {
		t.Fatalf("real signal: %v\n%s", err, out)
	}
}
