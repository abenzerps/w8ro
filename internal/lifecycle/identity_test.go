package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestBinaryIdentityProtocolAndBounds(t *testing.T) {
	t.Parallel()
	for _, raw := range []string{`{}`, `{"schema_version":2,"version":"v1.0.0","revision":"dev"}`, `{"schema_version":1,"version":"bad","revision":"dev"}`, `{"schema_version":1,"version":"v1.0.0","revision":"dev"} {}`, `{"schema_version":1,"version":"v1.0.0","revision":"a\nb"}`} {
		if _, _, err := inspectIdentity(context.Background(), "unused", false, func(context.Context, string, []string) ([]byte, int, error) { return []byte(raw), 0, nil }); err == nil {
			t.Fatal("malformed protocol accepted")
		}
	}
	id, legacy, err := inspectIdentity(context.Background(), "unused", true, func(_ context.Context, _ string, args []string) ([]byte, int, error) {
		if len(args) == 2 {
			return nil, 2, nil
		}
		return []byte("w8ro v1.0.0\nrevision sentinel\n"), 0, nil
	})
	if err != nil || !legacy || id.Version != "v1.0.0" {
		t.Fatal("legacy rejected")
	}
	for _, mode := range []string{"environment", "overflow", "sleep", "descendant"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			path := "/bin/sh"
			var args []string
			body := "#!/bin/sh\n"
			switch mode {
			case "environment":
				// A new executable's first-exec cost is not part of the environment check.
				args = []string{"-c", `test -z "${HOME+x}" && test "$PATH" = /usr/bin:/bin && test "$LANG" = C && test "$LC_ALL" = C && ! read value && printf sentinel`}
			case "overflow":
				body += "i=0; while [ $i -lt 10000 ]; do printf x; i=$((i+1)); done\n"
			case "sleep":
				body += "exec /bin/sleep 10\n"
			case "descendant":
				body += "/bin/sleep 10 &\nexit 0\n"
			}
			if mode != "environment" {
				path = filepath.Join(t.TempDir(), "identity")
				if err := os.WriteFile(path, []byte(body), 0700); err != nil {
					t.Fatal(err)
				}
			}
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer cancel()
			started := time.Now()
			raw, exit, err := RunIdentity(ctx, path, args)
			if mode == "sleep" && (ctx.Err() != nil || !errors.Is(err, errProcessBound)) {
				t.Fatal("foreign query borrowed the wider parent/candidate budget")
			}
			if mode == "environment" {
				if err != nil || exit != 0 || string(raw) != "sentinel" {
					t.Fatalf("environment %q/%d/%v", raw, exit, err)
				}
			} else if mode != "descendant" && err == nil {
				t.Fatal("unbounded process accepted")
			}
			if len(raw) > 8192 || time.Since(started) > 5*time.Second {
				t.Fatal("process escaped bound")
			}
		})
	}
}
func TestCandidateArchitecture(t *testing.T) {
	f := newFixture(t)
	for _, kind := range []string{"fat", "wrong", "text"} {
		t.Run(kind, func(t *testing.T) {
			b := binaryFixture()
			switch kind {
			case "fat":
				b = []byte{0xca, 0xfe, 0xba, 0xbe, 0, 0, 0, 0}
			case "wrong":
				b[4] = 0
			case "text":
				b = []byte("not an executable")
			}
			if err := os.WriteFile(f.installer.Source, b, 0700); err != nil {
				t.Fatal(err)
			}
			file, err := os.Open(f.installer.Source)
			if err != nil {
				t.Fatal(err)
			}
			defer file.Close()
			if CheckPlatform(file, f.installer.Platform) == nil {
				t.Fatal("invalid architecture accepted")
			}
		})
	}
}
func TestInstallStageCancellationCleanup(t *testing.T) {
	f := newFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	f.installer.Run = func(context.Context, string, []string) ([]byte, int, error) { cancel(); return nil, 1, ctx.Err() }
	if ErrorCode(f.installer.Install(ctx)) != "interrupted" {
		t.Fatal("lost cancellation")
	}
	f.noStages()
	if len(f.service.calls) != 0 {
		t.Fatal("cancellation touched service")
	}
}
func TestInstallErrorTextSafe(t *testing.T) {
	for _, code := range []string{"candidate_invalid", "permission_denied", "disk_full", "busy"} {
		if strings.Contains(fmt.Sprint(failure(code)), "/") {
			t.Fatal("unsafe error")
		}
	}
}
