//go:build heavy

package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestLocalRehearsalUpdateRollback(t *testing.T) {
	if testing.Short() {
		t.Skip("builds native and cross-platform rehearsal binaries")
	}
	started := time.Now()
	o := rehearsalOptions(t)
	base := filepath.Dir(o.dir)
	source, e := filepath.Abs("../..")
	if e != nil {
		t.Fatal(e)
	}
	goTool := filepath.Join(runtime.GOROOT(), "bin/go") //nolint:staticcheck // Use the pinned test compiler.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	build := func(output, tags, ldflags, target, pkg string) {
		t.Helper()
		args := []string{"build", "-mod=readonly", "-tags", tags, "-ldflags", ldflags, "-o", output, pkg}
		c := exec.CommandContext(ctx, goTool, args...)
		c.Dir = source
		c.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS="+target, "GOARCH="+map[string]string{"darwin": "arm64", "linux": "amd64"}[target])
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("build %s: %v %s", pkg, err, out)
		}
		if err := os.Chmod(output, 0o755); err != nil {
			t.Fatalf("chmod %s: %v", output, err)
		}
	}
	helper := filepath.Join(base, "localrehearsal")
	build(helper, "", "", runtime.GOOS, "./scripts/localrehearsal")
	helperRun := func(args ...string) {
		t.Helper()
		c := exec.CommandContext(ctx, helper, args...)
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("helper %s: %v %s", args[0], err, out)
		}
	}
	helperRun("init", "--dir", o.dir, "--listen", o.listen)
	ca, e := os.ReadFile(filepath.Join(o.dir, "ca.der.b64"))
	if e != nil {
		t.Fatal(e)
	}
	binaries := map[string]string{}
	for _, v := range []string{"1", "2"} {
		p := filepath.Join(base, "w8ro-alpha"+v+"-"+runtime.GOOS)
		flags := "-X github.com/abenzerps/w8ro/internal/version.buildVersion=v1.0.0-alpha." + v + " -X github.com/abenzerps/w8ro/internal/version.buildRevision=" + strings.Repeat(v, 40) + " -X github.com/abenzerps/w8ro/internal/update.TestOrigin=https://" + o.listen + " -X github.com/abenzerps/w8ro/internal/update.TestCA=" + string(ca)
		build(p, "channeltest,bootstraptest", flags, runtime.GOOS, "./cmd/w8ro")
		binaries[v+runtime.GOOS] = p
	}
	// The other platform's channel slot is never executed. Its header still
	// identifies the correct target, without compiling an unused executable.
	other := "linux"
	if runtime.GOOS == "linux" {
		other = "darwin"
	}
	sentinel := filepath.Join(base, "other-platform-sentinel")
	if err := os.WriteFile(sentinel, rehearsalArtifactSentinel(other), 0700); err != nil {
		t.Fatal(err)
	}
	binaries["2"+other] = sentinel

	helperRun("publish", "--dir", o.dir, "--version", o.version, "--sequence", "1", "--darwin-arm64", binaries["2darwin"], "--linux-amd64", binaries["2linux"])
	server := exec.CommandContext(ctx, helper, "serve", "--dir", o.dir)
	stdout, e := server.StdoutPipe()
	if e != nil {
		t.Fatal(e)
	}
	var serverErr bytes.Buffer
	server.Stderr = &serverErr
	if err := server.Start(); err != nil {
		t.Fatal(err)
	}
	joined := false
	defer func() {
		if !joined {
			_ = server.Process.Kill()
			_ = server.Wait()
		}
	}()
	ready := make(chan bool, 1)
	go func() { scan := bufio.NewScanner(stdout); ready <- scan.Scan() }()
	select {
	case ok := <-ready:
		if !ok {
			t.Fatal("server failed", serverErr.String())
		}
	case <-ctx.Done():
		t.Fatal("server readiness guard")
	}
	home := filepath.Join(base, "home")
	traps := filepath.Join(base, "traps")
	os.Mkdir(home, 0700)
	os.Mkdir(traps, 0700)
	trapRecord := filepath.Join(base, "MANAGER_MUST_NOT_RUN")
	for _, manager := range []string{"launchctl", "systemctl"} {
		text := fmt.Sprintf("#!/bin/sh\nprintf 'forbidden' > '%s'\nexit 99\n", trapRecord)
		if err := os.WriteFile(filepath.Join(traps, manager), []byte(text), 0700); err != nil {
			t.Fatal(err)
		}
	}
	env := append(os.Environ(), "HOME="+home, "PATH="+traps+":/usr/bin:/bin", "SHELL=/bin/zsh", "TERM=dumb", "CI=1", "HTTPS_PROXY=http://127.0.0.1:1")
	run := func(binary string, args ...string) string {
		t.Helper()
		c := exec.CommandContext(ctx, binary, args...)
		c.Env = env
		out, err := c.CombinedOutput()
		if err != nil {
			t.Fatalf("binary %v: %v %s", args, err, out)
		}
		return string(out)
	}
	run(binaries["1"+runtime.GOOS], "install", "--no-launch")
	installed := filepath.Join(home, ".local/bin/w8ro")
	output := run(installed, "update")
	if !strings.Contains(output, "Health check passed (version v1.0.0-alpha.2, serving)") {
		t.Fatal(output)
	}
	hashFile := func(p string) [32]byte {
		t.Helper()
		raw, e := os.ReadFile(p)
		if e != nil {
			t.Fatal(e)
		}
		return sha256.Sum256(raw)
	}
	if hashFile(installed) != hashFile(binaries["2"+runtime.GOOS]) {
		t.Fatal("update digest")
	}
	previous := filepath.Join(home, ".local/bin/.w8ro.previous")
	if hashFile(previous) != hashFile(binaries["1"+runtime.GOOS]) {
		t.Fatal("update previous digest")
	}
	floor := filepath.Join(home, ".w8ro/product-channel-rc.json")
	floorHash := hashFile(floor)
	floorInfo, e := os.Stat(floor)
	if e != nil {
		t.Fatal(e)
	}
	if err := server.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if err := server.Wait(); err != nil {
		t.Fatal("server stop", err, serverErr.String())
	}
	joined = true
	for _, v := range []string{"1", "2"} {
		output = run(installed, "update", "--rollback")
		if !strings.Contains(output, "w8ro rollback: Restored v1.0.0-alpha."+v+" from the previous copy") {
			t.Fatal(output)
		}
		if hashFile(installed) != hashFile(binaries[v+runtime.GOOS]) {
			t.Fatal("rollback digest")
		}
		previousVersion := "2"
		if v == "2" {
			previousVersion = "1"
		}
		if hashFile(previous) != hashFile(binaries[previousVersion+runtime.GOOS]) {
			t.Fatal("rollback previous digest")
		}
		info, e := os.Stat(floor)
		if e != nil || !os.SameFile(floorInfo, info) || !info.ModTime().Equal(floorInfo.ModTime()) || hashFile(floor) != floorHash {
			t.Fatal("rollback changed floor/LKG")
		}
		if !strings.Contains(run(installed, "version", "--json"), "v1.0.0-alpha."+v) {
			t.Fatal("version identity")
		}
	}
	if _, err := os.Lstat(trapRecord); !os.IsNotExist(err) {
		t.Fatal("real service-manager dispatch attempted")
	}
	helperRun("clean", "--dir", o.dir)
	t.Logf("TestLocalRehearsalUpdateRollback duration=%s; builds=3; service=fake; server-off rollback=true", time.Since(started))
}

// rehearsalArtifactSentinel matches the channel's unused target architecture.
func rehearsalArtifactSentinel(platform string) []byte {
	raw := make([]byte, 64)
	if platform == "darwin" {
		binary.LittleEndian.PutUint32(raw, 0xfeedfacf)
		binary.LittleEndian.PutUint32(raw[4:], 0x100000c)
		binary.LittleEndian.PutUint32(raw[12:], 2)
	} else {
		copy(raw, []byte{0x7f, 'E', 'L', 'F', 2, 1, 1})
		binary.LittleEndian.PutUint16(raw[16:], 2)
		binary.LittleEndian.PutUint16(raw[18:], 62)
		binary.LittleEndian.PutUint32(raw[20:], 1)
		binary.LittleEndian.PutUint16(raw[52:], 64)
	}
	return raw
}
