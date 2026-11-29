package main

import (
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// These baseline hashes bind the shared linker inputs, default build argv and
// complete isolated env to their accepted bytes. Test configuration extends
// the linker inputs in a separate, explicit branch.
func TestProductionBuildArgumentsUnchanged(t *testing.T) {
	raw, e := os.ReadFile("../build-artifact")
	if e != nil {
		t.Fatal(e)
	}
	s := string(raw)
	before, linker, ok := strings.Cut(s, "linker_flags=")
	if !ok {
		t.Fatal("shared linker inputs missing")
	}
	linker, _, ok = strings.Cut(linker, "\nif [ \"$test_channel_origin_set\" = true ]; then\n    set --")
	if !ok {
		t.Fatal("test branch absent")
	}
	start := strings.Index(before, "set -- \\\n\tbuild")
	if start < 0 {
		t.Fatal("build argv missing")
	}
	_, production, ok := strings.Cut(s, "fi\nset -- \"$@\" \\\n\t-ldflags")
	if !ok {
		t.Fatal("default argv branch missing")
	}
	production = "set -- \"$@\" \\\n\t-ldflags" + production
	production, _, ok = strings.Cut(production, "\numask 022")
	if !ok {
		t.Fatal("default argv end missing")
	}
	envStart := strings.Index(s, "set -- env -i \\\n")
	if envStart < 0 {
		t.Fatal("isolated env missing")
	}
	// Darwin stages its output before signing. Normalize that output operand
	// and the deferred exec while retaining the accepted Linux compiler inputs.
	production = strings.ReplaceAll(production, "$build_output_path", "$output_path")
	environment, _, ok := strings.Cut(s[envStart:], "\n\nif [ \"$target_goos\" != darwin ]; then")
	if !ok {
		t.Fatal("target dispatch missing")
	}
	environment = strings.Replace(environment, "set -- env", "exec env", 1) + "\n"
	parts := []string{before[start:], "linker_flags=" + linker + "\n" + production, environment}
	hashes := []string{"0e84d12a4095ac1a5a86d7eb0b784324c86bd0cfa463306677c474ef9b986664", "53dd0f4bc92d155246c014ad5b002c4e0f0c0f55652a280b594de6476d55c5f1", "2d1c64114c4b610496e23445cff1715babc3db03f325025e7fdcb21deb6ac099"}
	for i, part := range parts {
		if fmt.Sprintf("%x", sha256.Sum256([]byte(part))) != hashes[i] {
			t.Fatalf("default build bytes changed in segment %d", i)
		}
	}
}
func TestBuildScriptRejectsIncompleteTestInputs(t *testing.T) {
	script, e := filepath.Abs("../build-artifact")
	if e != nil {
		t.Fatal(e)
	}
	for _, extra := range [][]string{{"--test-channel-origin", "https://127.0.0.1:18443"}, {"--test-channel-ca", "SENTINEL"}, {"--test-channel-origin", "", "--test-channel-ca", ""}} {
		args := []string{script, "--repository-root", "/SENTINEL", "--output", "/SENTINEL/out", "--source-commit", strings.Repeat("a", 40), "--version", "v1.0.0-alpha.1", "--source-date-epoch", "1", "--goos", "darwin", "--goarch", "arm64", "--goarm64", "v8.0", "--gocache", "/SENTINEL/cache", "--gotmpdir", "/SENTINEL/tmp"}
		c := exec.Command("/bin/sh", append(args, extra...)...)
		if out, err := c.CombinedOutput(); err == nil || (!strings.Contains(string(out), "must be paired") && !strings.Contains(string(out), "are empty")) {
			t.Fatal("incomplete test inputs accepted", err, string(out))
		}
	}
}
