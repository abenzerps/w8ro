//go:build heavy && (darwin || linux)

package localfs

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestLifecyclePublishSecondSignalChild(t *testing.T) {
	home := os.Getenv("W8RO_TEST_PUBLISH_HOME")
	if home == "" {
		return
	}
	lease, err := LockLifecycle(context.Background(), home)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	source, err := os.Open(filepath.Join(home, "source"))
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	stage, err := lease.CreateStage(context.Background(), source)
	if err != nil {
		t.Fatal(err)
	}
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM)
	lease.afterPublish = func() {
		fmt.Fprintln(os.Stderr, "renamed")
		<-signals
		signal.Stop(signals)
		fmt.Fprintln(os.Stderr, "first signal released")
		time.Sleep(10 * time.Second)
	}
	if err := lease.Publish(context.Background(), stage, nil); err != nil {
		t.Fatal(err)
	}
}
func TestLifecyclePublishAtomicAcrossSecondSignal(t *testing.T) {
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	source := bytes.Repeat([]byte("SENTINEL_BINARY"), 4096)
	if err := os.WriteFile(filepath.Join(home, "source"), source, 0700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestLifecyclePublishSecondSignalChild$")
	command.Env = append(os.Environ(), "W8RO_TEST_PUBLISH_HOME="+home)
	stderr, err := command.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	defer command.Process.Kill()
	lines := bufio.NewScanner(stderr)
	if !lines.Scan() || lines.Text() != "renamed" {
		t.Fatal("rename seam not reached")
	}
	if err := command.Process.Signal(syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	if !lines.Scan() || lines.Text() != "first signal released" {
		t.Fatal("first signal did not release handler")
	}
	if err := command.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if err := command.Wait(); err == nil {
		t.Fatal("second signal did not terminate")
	}
	after, err := os.ReadFile(filepath.Join(home, ".local", "bin", "w8ro"))
	if err != nil || !bytes.Equal(after, source) {
		t.Fatal("second signal exposed partial binary")
	}
	stages, _ := filepath.Glob(filepath.Join(home, ".local", "bin", ".w8ro.stage.*"))
	if len(stages) != 0 {
		t.Fatal("published stage remained")
	}
}
