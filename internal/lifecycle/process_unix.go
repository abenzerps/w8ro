package lifecycle

import (
	"context"
	"errors"
	"os/exec"
	"sync"
	"syscall"
	"time"
)

type identityOutput struct {
	data     []byte
	cancel   context.CancelFunc
	mu       sync.Mutex
	overflow bool
}

func (output *identityOutput) Write(value []byte) (int, error) {
	output.mu.Lock()
	defer output.mu.Unlock()
	if len(value) > 8192-len(output.data) {
		output.overflow = true
		output.cancel()
		return 0, errProcessBound
	}
	output.data = append(output.data, value...)
	return len(value), nil
}

// RunIdentity executes a bounded identity query in an isolated process group.
// It grants no filesystem sandbox; the child still has the current user's UID.
func RunIdentity(parent context.Context, path string, args []string) ([]byte, int, error) {
	return runIdentity(parent, path, args, 2*time.Second)
}

func runCandidateIdentity(parent context.Context, path string, args []string) ([]byte, int, error) {
	return runIdentity(parent, path, args, candidateIdentityBudget)
}

func runIdentity(parent context.Context, path string, args []string, budget time.Duration) ([]byte, int, error) {
	if err := parent.Err(); err != nil {
		return nil, 1, err
	}
	ctx, cancel := context.WithTimeout(parent, budget)
	defer cancel()
	command := exec.Command(path, args...)
	command.Env = []string{"PATH=/usr/bin:/bin", "LANG=C", "LC_ALL=C"}
	command.Dir = "/"
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stdout, stderr := &identityOutput{cancel: cancel}, &identityOutput{cancel: cancel}
	command.Stdout, command.Stderr = stdout, stderr
	command.WaitDelay = 2 * time.Second
	if err := command.Start(); err != nil {
		return nil, 1, errProcessBound
	}
	finished, joined := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(joined)
		select {
		case <-ctx.Done():
			_ = syscall.Kill(-command.Process.Pid, syscall.SIGTERM)
			timer := time.NewTimer(2 * time.Second)
			defer timer.Stop()
			select {
			case <-finished:
			case <-timer.C:
			}
			_ = syscall.Kill(-command.Process.Pid, syscall.SIGKILL)
		case <-finished:
			// A successful leader may leave a pipe-holding descendant behind.
			_ = syscall.Kill(-command.Process.Pid, syscall.SIGKILL)
		}
	}()
	err := command.Wait()
	close(finished)
	<-joined
	if parent.Err() != nil {
		return nil, 1, parent.Err()
	}
	if stdout.overflow || stderr.overflow || ctx.Err() != nil {
		return nil, 1, errProcessBound
	}
	if err == nil {
		return stdout.data, 0, nil
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return stdout.data, exit.ExitCode(), nil
	}
	return nil, 1, errProcessBound
}
