//go:build heavy

package main

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestRollbackOSInterrupt(t *testing.T) {
	c := exec.Command(os.Args[0], "-test.run=^TestRollbackSignalChild$")
	c.Env = append(os.Environ(), "W8RO_ROLLBACK_SIGNAL_CHILD=1")
	if out, err := c.CombinedOutput(); err != nil {
		t.Fatalf("real SIGINT: %v %s", err, out)
	}
}
func TestRollbackSignalChild(t *testing.T) {
	if os.Getenv("W8RO_ROLLBACK_SIGNAL_CHILD") != "1" {
		return
	}
	c := rollbackCLI(t, "success")
	c.context = installSignalContext
	c.updater.Admission = func(ctx context.Context) error {
		if err := syscall.Kill(os.Getpid(), syscall.SIGINT); err != nil {
			t.Fatal(err)
		}
		<-ctx.Done()
		return ctx.Err()
	}
	var out, errout bytes.Buffer
	if code := runUpdateCommand([]string{"--rollback"}, &out, &errout, c); code != 130 || !strings.Contains(out.String(), "Interrupted; run 'w8ro version' to see which version is installed.") {
		t.Fatal(code, out.String())
	}
	raw, err := os.ReadFile(filepath.Join(c.updater.Home, ".local/bin/w8ro"))
	if err != nil || !bytes.Equal(raw, rollbackCLIBytes('C')) {
		t.Fatal("signal changed installed binary")
	}
}
