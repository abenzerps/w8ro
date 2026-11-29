//go:build !channeltest

package productchannel

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func runGo(t *testing.T, args ...string) []byte {
	t.Helper()
	// Keep the ambient module/cache configuration, including GOFLAGS.
	command := exec.Command("go", args...)
	command.Env = append(os.Environ(), "GOTOOLCHAIN=local", "GOPROXY=off", "GOSUMDB=off")
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("go %v: %v\n%s", args, err, output)
	}
	return output
}

var productionPinHex = []string{
	"5e497f665e4028e46dd3ab33fefbd8420ac31d1b36016f8f0dff02e0a8091026",
	"10a8a9ba566e95e7577797426912e057de016e49fbbdb709b634269ef7c19838",
}

func TestProductionPinnedKeys(t *testing.T) {
	pins := PinnedKeys()
	if len(pins) != len(productionPinHex) {
		t.Fatal("unexpected production pin count")
	}
	_, sentinel := sentinelKey(sentinelTestSeedLabel)
	for i, pin := range pins {
		if hex.EncodeToString(pin[:]) != productionPinHex[i] || pin == sentinel {
			t.Fatalf("unexpected production pin %d", i)
		}
	}
	pins[0][0] ^= 0xff
	pins[1][0] ^= 0xff
	for i, pin := range PinnedKeys() {
		if hex.EncodeToString(pin[:]) != productionPinHex[i] {
			t.Fatal("mutable pin storage escaped")
		}
	}
}

func TestPinnedKeysIsolation(t *testing.T) {
	directory := t.TempDir()
	_, pin := sentinelKey(sentinelTestSeedLabel)
	seed := sha256.Sum256([]byte(sentinelTestSeedLabel))
	for _, tag := range []string{"", "channeltest"} {
		name := "plain"
		if tag != "" {
			name = tag
		}
		t.Run(name, func(t *testing.T) {
			binary := filepath.Join(directory, name)
			runGo(t, "build", "-tags="+tag, "-o", binary, "./testdata/pinprobe")
			command := exec.Command(binary)
			output, err := command.CombinedOutput()
			if err != nil {
				t.Fatal(err)
			}
			if tag != "" {
				if strings.TrimSpace(string(output)) != hex.EncodeToString(pin[:]) {
					t.Fatalf("tag pin = %q", output)
				}
				return
			}
			if string(output) != strings.Join(productionPinHex, "\n")+"\n" {
				t.Fatalf("production pins = %q", output)
			}
			data, err := os.ReadFile(binary)
			if err != nil {
				t.Fatal(err)
			}
			for label, pattern := range map[string][]byte{"seed": seed[:], "pin": pin[:], "label": []byte(sentinelTestSeedLabel)} {
				if bytes.Contains(data, pattern) {
					t.Fatalf("production binary contains sentinel %s", label)
				}
			}
		})
	}
}

func TestSentinelTagSubprocess(t *testing.T) {
	// This file is excluded under channeltest, including in superset builds.
	if _, got := Verify(signed(fixtureDocument()), "stable", Floor{}, testNow, PinnedKeys()); got != Invalid {
		t.Fatalf("production accepted sentinel: %q", got)
	}
	started := time.Now()
	output := runGo(t, "test", "-count=1", "-tags=channeltest", "-run=^TestSentinelPinnedChannel$", "-v", ".")
	t.Logf("channeltest subprocess duration=%s\n%s", time.Since(started), output)
}
