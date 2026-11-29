//go:build darwin

package runtime

import (
	"errors"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestZombieOnlyGroupProbeIsNotAbsenceEvidence documents the observed Darwin
// behavior at the evidence level, independently of the production path: while
// the direct child is an unreaped zombie, the group signal probe does not
// report the own group as gone. Production never infers anything from this
// errno; the cleanup probe is deferred until the wait owner has reaped the
// child, and every non-ESRCH probe failure is cleanup uncertainty.
func TestZombieOnlyGroupProbeIsNotAbsenceEvidence(t *testing.T) {
	command := exec.Command("/bin/sh", "-c", "exit 0")
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	pid := command.Process.Pid
	deadline := time.Now().Add(3 * time.Second)
	zombie := false
	for time.Now().Before(deadline) {
		output, err := exec.Command(
			"/bin/ps",
			"-o", "stat=",
			"-p", strconv.Itoa(pid),
		).Output()
		if err == nil &&
			strings.HasPrefix(strings.TrimSpace(string(output)), "Z") {
			zombie = true
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !zombie {
		_ = command.Process.Kill()
		_, _ = command.Process.Wait()
		t.Fatal("child never became an unreaped zombie")
	}
	probeErr := syscall.Kill(-pid, 0)
	_, _ = command.Process.Wait()
	if probeErr == nil || errors.Is(probeErr, syscall.ESRCH) {
		t.Fatalf(
			"zombie-only group probe = %v; want a non-ESRCH failure",
			probeErr,
		)
	}
}
