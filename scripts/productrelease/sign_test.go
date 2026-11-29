package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/productchannel"
)

func newOutput(t *testing.T, home string) string {
	t.Helper()
	path, err := os.MkdirTemp(home, "output-")
	if err != nil {
		t.Fatal(err)
	}
	return path
}

func testOptions(t *testing.T, home string) signOptions {
	t.Helper()
	darwin, linux := filepath.Join(home, "darwin"), filepath.Join(home, "linux")
	if err := os.WriteFile(darwin, []byte("DARWIN SENTINEL ARTIFACT"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(linux, []byte("LINUX SENTINEL ARTIFACT"), 0o600); err != nil {
		t.Fatal(err)
	}
	o := signOptions{
		channel: "stable", version: "v1.0.0", minimum: "v0.9.0", darwin: darwin, linux: linux,
		root: "https://w8ro.com/releases", notesURL: "https://w8ro.com/notes", output: newOutput(t, home),
		validFor: time.Hour, firstRC: true, firstStable: true,
	}
	writeSigningInventory(t, o)
	return o
}

var sentinelInstallerScript = []byte("#!/bin/sh\n# SENTINEL INSTALLER\n")

func writeSigningInventory(t *testing.T, o signOptions) {
	t.Helper()
	dir := filepath.Join(filepath.Dir(o.darwin), "installer")
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	versionDir := filepath.Join(dir, o.version)
	if err := os.MkdirAll(versionDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(versionDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, scriptPath := range []string{filepath.Join(dir, "install.sh"), filepath.Join(versionDir, "install.sh")} {
		if err := os.WriteFile(scriptPath, sentinelInstallerScript, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(scriptPath, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	inventory := installerInventory{Version: o.version, Commit: strings.Repeat("a", 40), Root: strings.TrimRight(o.root, "/")}
	for i, path := range []string{o.darwin, o.linux} {
		artifact, err := artifactFromFile(path, "")
		if err != nil {
			t.Fatal(err)
		}
		inventory.Artifacts = append(inventory.Artifacts, inventoryArtifact{releaseTargets[i].name, artifact.Size, fmt.Sprintf("%x", artifact.SHA256)})
	}
	scriptSum := fmt.Sprintf("%x", sha256.Sum256(sentinelInstallerScript))
	scriptSize := int64(len(sentinelInstallerScript))
	inventory.Scripts = []inventoryArtifact{{"install.sh", scriptSize, scriptSum}, {o.version + "/install.sh", scriptSize, scriptSum}}
	raw, err := json.Marshal(inventory)
	if err != nil {
		t.Fatal(err)
	}
	inventoryPath := filepath.Join(dir, "installer-inventory.json")
	if err := os.WriteFile(inventoryPath, append(raw, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(inventoryPath, 0o644); err != nil {
		t.Fatal(err)
	}
}

func signArgs(o signOptions) []string {
	args := []string{"sign", "--channel", o.channel, "--version", o.version, "--minimum-version", o.minimum,
		"--darwin-arm64", o.darwin, "--linux-amd64", o.linux, "--artifact-root", o.root, "--notes-url", o.notesURL,
		"--output-dir", o.output, "--valid-for", o.validFor.String()}
	for _, item := range []struct{ name, value string }{{"previous-stable", o.previousStable}, {"previous-rc", o.previousRC}} {
		if item.value != "" {
			args = append(args, "--"+item.name, item.value)
		}
	}
	if o.firstStable {
		args = append(args, "--first-stable")
	}
	if o.firstRC {
		args = append(args, "--first-rc")
	}
	if o.stableOnly {
		args = append(args, "--stable-only")
	}
	if o.backup {
		args = append(args, "--backup")
	}
	if o.approveMajor {
		args = append(args, "--approve-major-increase")
	}
	for _, notice := range o.notices {
		args = append(args, "--notice", notice)
	}
	return args
}

func verifyOutput(t *testing.T, cfg configuration, dir, channel string, floor productchannel.Floor) productchannel.Verified {
	t.Helper()
	path := filepath.Join(dir, channel+".json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	verified, reason := productchannel.Verify(raw, channel, floor, cfg.now(), cfg.pins)
	if reason != "" {
		t.Fatalf("signed output rejected: %s", reason)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o644 {
		t.Fatal("incorrect output mode")
	}
	return verified
}

func writePrevious(t *testing.T, cfg configuration, o signOptions, channel, version string, sequence uint64, issued time.Time, backup bool) string {
	t.Helper()
	darwin, err := artifactFromFile(o.darwin, o.root+"/"+version+"/w8ro-darwin-arm64")
	if err != nil {
		t.Fatal(err)
	}
	linux, err := artifactFromFile(o.linux, o.root+"/"+version+"/w8ro-linux-amd64")
	if err != nil {
		t.Fatal(err)
	}
	primarySeed, backupSeed := testSeeds()
	defer clear(primarySeed)
	defer clear(backupSeed)
	seed := primarySeed
	if backup {
		seed = backupSeed
	}
	key := ed25519.NewKeyFromSeed(seed)
	defer clear(key)
	raw, err := productchannel.Sign(productchannel.SigningInput{
		Channel: channel, Sequence: sequence, Issued: issued.Unix(), Expires: issued.Unix() + 3600,
		Version: version, MinimumVersion: "v0.1.0", DarwinARM64: darwin, LinuxAMD64: linux,
		Notices: []string{}, NotesURL: o.notesURL,
	}, key)
	if err != nil {
		t.Fatal(err)
	}
	home, err := cfg.home()
	if err != nil {
		t.Fatal(err)
	}
	file, err := os.CreateTemp(home, "previous-*.json")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.Write(raw); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	return file.Name()
}

func TestSignRoundTripSequenceRenewalAndBackup(t *testing.T) {
	t.Parallel()
	cfg, tty, home := testConfiguration(t)
	createTestKey(t, cfg)
	o := testOptions(t, home)
	o.notices = []string{"A public notice"}
	o.validFor = 720 * time.Hour
	if err := run(signArgs(o), io.Discard, cfg); err != nil {
		t.Fatal(err)
	}
	firstRC := verifyOutput(t, cfg, o.output, "rc", productchannel.Floor{})
	firstStable := verifyOutput(t, cfg, o.output, "stable", productchannel.Floor{})
	if firstRC.Sequence() != 1 || firstStable.Sequence() != 1 {
		t.Fatal("first sequence is not one")
	}
	artifact, _ := firstRC.Artifact("linux-amd64")
	if artifact.URL != "https://w8ro.com/releases/v1.0.0/w8ro-linux-amd64" || artifact.Size != 23 ||
		artifact.SHA256 != sha256.Sum256([]byte("LINUX SENTINEL ARTIFACT")) {
		t.Fatal("artifact address, measured size or hash mismatch")
	}
	previousDir := o.output
	o.output = newOutput(t, home)
	o.firstRC, o.firstStable = false, false
	o.previousRC, o.previousStable = filepath.Join(previousDir, "rc.json"), filepath.Join(previousDir, "stable.json")
	// Same version is a supported monthly renewal on the stable channel.
	o.channel = "stable"
	if err := run(signArgs(o), io.Discard, cfg); err != nil {
		t.Fatal(err)
	}
	secondRC := verifyOutput(t, cfg, o.output, "rc", firstRC.Floor())
	secondStable := verifyOutput(t, cfg, o.output, "stable", firstStable.Floor())
	if secondRC.Sequence() != 2 || secondStable.Sequence() != 2 {
		t.Fatal("sequence did not increase")
	}
	previousDir = o.output
	o.output = newOutput(t, home)
	o.previousRC, o.previousStable = filepath.Join(previousDir, "rc.json"), filepath.Join(previousDir, "stable.json")
	o.backup = true
	_, seed := testSeeds()
	defer clear(seed)
	tty.input = []byte(base64.StdEncoding.EncodeToString(seed))
	// Backup recovery must work even after the main key is lost.
	if err := os.Remove(filepath.Join(home, ".w8ro-release", privateKeyName)); err != nil {
		t.Fatal(err)
	}
	if err := run(signArgs(o), io.Discard, cfg); err != nil {
		t.Fatal(err)
	}
	if verifyOutput(t, cfg, o.output, "stable", secondStable.Floor()).Sequence() != 3 {
		t.Fatal("backup sequence mismatch")
	}
	if !bytes.Equal(tty.input, make([]byte, len(tty.input))) {
		t.Fatal("backup input survived signing")
	}
}

func TestSignRejectsBeforeWriting(t *testing.T) {
	t.Parallel()
	cases := []string{
		"unpinned key", "empty pins", "lower version", "broken previous", "wrong channel previous", "future previous",
		"no longer pinned previous", "sequence exhausted", "prerelease stable", "prerelease stable history", "final rc",
		"missing history", "ambiguous history", "over thirty days", "zero lifetime", "fractional overflow",
		"existing rc", "existing stable", "artifact query", "artifact percent", "artifact dots", "artifact http",
		"invalid notes", "minimum too high", "four notices", "control notice", "empty artifact", "large artifact", "artifact directory",
	}
	for _, name := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cfg, _, home := testConfiguration(t)
			createTestKey(t, cfg)
			o := testOptions(t, home)
			beforeEntries := 0
			switch name {
			case "unpinned key":
				cfg.pins = cfg.pins[1:]
			case "empty pins":
				cfg.pins = nil
			case "lower version":
				o.firstRC = false
				o.previousRC = writePrevious(t, cfg, o, "rc", "v2.0.0", 9, cfg.now(), false)
			case "broken previous":
				o.firstRC = false
				o.previousRC = filepath.Join(home, "broken.json")
				os.WriteFile(o.previousRC, []byte("{}"), 0o600)
			case "wrong channel previous":
				o.firstRC = false
				o.previousRC = writePrevious(t, cfg, o, "stable", o.version, 1, cfg.now(), false)
			case "future previous":
				o.firstRC = false
				o.previousRC = writePrevious(t, cfg, o, "rc", o.version, 1, cfg.now().Add(301*time.Second), false)
			case "no longer pinned previous":
				o.firstRC = false
				o.previousRC = writePrevious(t, cfg, o, "rc", o.version, 1, cfg.now().Add(-48*time.Hour), true)
				cfg.pins = cfg.pins[:1]
			case "sequence exhausted":
				o.firstRC = false
				o.previousRC = writePrevious(t, cfg, o, "rc", o.version, math.MaxUint64, cfg.now(), false)
			case "prerelease stable":
				o.version = "v1.0.0-rc.1"
			case "prerelease stable history":
				o.channel = "rc"
				o.version = "v1.0.0-rc.1"
			case "final rc":
				o.channel = "rc"
			case "missing history":
				o.firstRC = false
			case "ambiguous history":
				o.previousRC = "unused.json"
			case "over thirty days":
				o.validFor = 720*time.Hour + time.Second
			case "fractional overflow":
				o.validFor = 720*time.Hour + time.Nanosecond
			case "zero lifetime":
				o.validFor = 0
			case "existing rc", "existing stable":
				file := strings.TrimPrefix(name, "existing ") + ".json"
				os.WriteFile(filepath.Join(o.output, file), []byte("EXISTING SENTINEL"), 0o644)
				beforeEntries = 1
			case "artifact query":
				o.root += "?query"
			case "artifact percent":
				o.root += "/%76"
			case "artifact dots":
				o.root += "/.."
			case "artifact http":
				o.root = "http://w8ro.com/releases"
			case "invalid notes":
				o.notesURL = "http://w8ro.com/notes"
			case "minimum too high":
				o.minimum = "v2.0.0"
			case "four notices":
				o.notices = []string{"1", "2", "3", "4"}
			case "control notice":
				o.notices = []string{"control\n"}
			case "empty artifact":
				os.Truncate(o.darwin, 0)
			case "large artifact":
				os.Truncate(o.darwin, (128<<20)+1)
			case "artifact directory":
				o.darwin = home
			}
			var output bytes.Buffer
			if err := run(signArgs(o), &output, cfg); err == nil || output.Len() != 0 {
				t.Fatal("invalid signing succeeded or reported success")
			}
			entries, err := os.ReadDir(o.output)
			if err != nil || len(entries) != beforeEntries {
				t.Fatal("rejected signing wrote a file")
			}
			for _, entry := range entries {
				raw, _ := os.ReadFile(filepath.Join(o.output, entry.Name()))
				if string(raw) != "EXISTING SENTINEL" {
					t.Fatal("existing output changed")
				}
			}
		})
	}
}

func TestExpiredHistoryAndIndependentSequences(t *testing.T) {
	t.Parallel()
	cfg, _, home := testConfiguration(t)
	createTestKey(t, cfg)
	o := testOptions(t, home)
	o.firstRC, o.firstStable = false, false
	o.previousRC = writePrevious(t, cfg, o, "rc", o.version, 8, cfg.now().Add(-48*time.Hour), false)
	o.previousStable = writePrevious(t, cfg, o, "stable", o.version, 3, cfg.now().Add(-48*time.Hour), false)
	if err := run(signArgs(o), io.Discard, cfg); err != nil {
		t.Fatal(err)
	}
	if verifyOutput(t, cfg, o.output, "rc", productchannel.Floor{}).Sequence() != 9 ||
		verifyOutput(t, cfg, o.output, "stable", productchannel.Floor{}).Sequence() != 4 {
		t.Fatal("channel sequences were conflated")
	}
}

func TestPrereleaseOnlyProducesRC(t *testing.T) {
	t.Parallel()
	cfg, _, home := testConfiguration(t)
	createTestKey(t, cfg)
	o := testOptions(t, home)
	o.channel, o.version, o.firstStable = "rc", "v1.0.0-beta.1", false
	o.validFor = time.Nanosecond
	writeSigningInventory(t, o)
	if err := run(signArgs(o), io.Discard, cfg); err != nil {
		t.Fatal(err)
	}
	verifyOutput(t, cfg, o.output, "rc", productchannel.Floor{})
	if _, err := os.Lstat(filepath.Join(o.output, "stable.json")); !os.IsNotExist(err) {
		t.Fatal("prerelease produced stable")
	}
}

func TestBackupSigningRejectsNonTerminal(t *testing.T) {
	t.Parallel()
	cfg, _, home := testConfiguration(t)
	o := testOptions(t, home)
	o.backup = true
	cfg.openTerminal = openTerminal
	if err := run(signArgs(o), io.Discard, cfg); err == nil {
		t.Fatal("backup signing accepted non-terminal")
	}
	entries, _ := os.ReadDir(o.output)
	if len(entries) != 0 {
		t.Fatal("non-terminal backup signing wrote output")
	}
}

func TestSignStableOnly(t *testing.T) {
	t.Parallel()
	t.Run("renewal and hotfix preserve rc", func(t *testing.T) {
		t.Parallel()
		cfg, _, home := testConfiguration(t)
		createTestKey(t, cfg)
		o := testOptions(t, home)
		o.firstRC, o.firstStable, o.stableOnly = false, false, true
		o.version = "v1.0.0"
		o.previousStable = writePrevious(t, cfg, o, "stable", "v1.0.0", 2, cfg.now().Add(-48*time.Hour), false)
		o.previousRC = writePrevious(t, cfg, o, "rc", "v1.1.0-rc.1", 5, cfg.now().Add(-48*time.Hour), false)
		writeSigningInventory(t, o)
		var out bytes.Buffer
		if err := run(signArgs(o), &out, cfg); err != nil {
			t.Fatal(err)
		}
		if out.String() != "Signed channels: stable.json\n" {
			t.Fatalf("unexpected output %q", out.String())
		}
		if verifyOutput(t, cfg, o.output, "stable", productchannel.Floor{}).Sequence() != 3 {
			t.Fatal("stable sequence mismatch")
		}
		if _, err := os.Lstat(filepath.Join(o.output, "rc.json")); !os.IsNotExist(err) {
			t.Fatal("stable-only wrote rc.json")
		}

		// Hotfix v1.0.1 while rc is v1.1.0-rc.1; preexisting rc.json in output dir is untouched.
		o.version = "v1.0.1"
		o.previousStable = filepath.Join(o.output, "stable.json")
		o.output = newOutput(t, home)
		existingRC := filepath.Join(o.output, "rc.json")
		if err := os.WriteFile(existingRC, []byte("EXISTING RC SENTINEL"), 0o644); err != nil {
			t.Fatal(err)
		}
		writeSigningInventory(t, o)
		out.Reset()
		if err := run(signArgs(o), &out, cfg); err != nil {
			t.Fatal(err)
		}
		if verifyOutput(t, cfg, o.output, "stable", productchannel.Floor{}).Sequence() != 4 {
			t.Fatal("hotfix sequence mismatch")
		}
		rawRC, err := os.ReadFile(existingRC)
		if err != nil || string(rawRC) != "EXISTING RC SENTINEL" {
			t.Fatal("stable-only touched existing rc.json")
		}
	})

	t.Run("major increase measured only against previous stable", func(t *testing.T) {
		t.Parallel()
		cfg, _, home := testConfiguration(t)
		createTestKey(t, cfg)
		o := testOptions(t, home)
		o.firstRC, o.firstStable, o.stableOnly = false, false, true
		o.version = "v2.0.0"
		o.previousStable = writePrevious(t, cfg, o, "stable", "v1.9.0", 2, cfg.now(), false)
		o.previousRC = writePrevious(t, cfg, o, "rc", "v2.1.0-rc.1", 5, cfg.now(), false)
		writeSigningInventory(t, o)
		assertOperationCode(t, run(signArgs(o), io.Discard, cfg), "major_increase_approval_required")
		o.approveMajor = true
		if err := run(signArgs(o), io.Discard, cfg); err != nil {
			t.Fatal(err)
		}

		// Same major as previous stable even though previous RC is higher major.
		o.previousStable = filepath.Join(o.output, "stable.json")
		o.previousRC = writePrevious(t, cfg, o, "rc", "v3.0.0-rc.1", 6, cfg.now(), false)
		o.output = newOutput(t, home)
		o.approveMajor = true
		assertOperationCode(t, run(signArgs(o), io.Discard, cfg), "major_increase_approval_unused")
		o.approveMajor = false
		if err := run(signArgs(o), io.Discard, cfg); err != nil {
			t.Fatal(err)
		}
	})

	for _, tc := range []struct {
		name, version, prevRC, wantCode string
		mutate                          func(*testing.T, *configuration, *signOptions, string)
	}{
		{"equal rc", "v1.0.0", "v1.0.0", "stable_only_requires_newer_rc", nil},
		{"older rc final", "v1.0.1", "v1.0.0", "stable_only_requires_newer_rc", nil},
		{"older rc prerelease", "v1.0.0", "v1.0.0-rc.3", "stable_only_requires_newer_rc", nil},
		{"prerelease version", "v1.0.0-rc.1", "v1.1.0-rc.1", "", func(_ *testing.T, _ *configuration, o *signOptions, _ string) {
			o.channel = "rc"
		}},
		{"channel rc", "v1.0.0", "v1.1.0-rc.1", "", func(_ *testing.T, _ *configuration, o *signOptions, _ string) {
			o.channel = "rc"
		}},
		{"first stable", "v1.0.0", "v1.1.0-rc.1", "", func(_ *testing.T, _ *configuration, o *signOptions, _ string) {
			o.firstStable, o.previousStable = true, ""
		}},
		{"first rc", "v1.0.0", "v1.1.0-rc.1", "", func(_ *testing.T, _ *configuration, o *signOptions, _ string) {
			o.firstRC, o.previousRC = true, ""
		}},
		{"wrong channel previous rc", "v1.0.0", "v1.1.0-rc.1", "previous channel verification failed", func(t *testing.T, cfg *configuration, o *signOptions, _ string) {
			o.previousRC = writePrevious(t, *cfg, *o, "stable", "v1.1.0", 5, cfg.now(), false)
		}},
		{"unpinned previous rc", "v1.0.0", "v1.1.0-rc.1", "previous channel verification failed", func(t *testing.T, cfg *configuration, o *signOptions, _ string) {
			o.previousRC = writePrevious(t, *cfg, *o, "rc", "v1.1.0-rc.1", 5, cfg.now(), true)
			cfg.pins = cfg.pins[:1]
		}},
	} {
		t.Run("reject/"+tc.name, func(t *testing.T) {
			t.Parallel()
			cfg, _, home := testConfiguration(t)
			createTestKey(t, cfg)
			o := testOptions(t, home)
			o.firstRC, o.firstStable, o.stableOnly = false, false, true
			o.version = tc.version
			o.previousStable = writePrevious(t, cfg, o, "stable", "v1.0.0", 2, cfg.now(), false)
			o.previousRC = writePrevious(t, cfg, o, "rc", tc.prevRC, 5, cfg.now(), false)
			if tc.mutate != nil {
				tc.mutate(t, &cfg, &o, home)
			}
			writeSigningInventory(t, o)
			var out bytes.Buffer
			err := run(signArgs(o), &out, cfg)
			if err == nil || out.Len() != 0 {
				t.Fatalf("expected rejection for %s, got err=%v out=%q", tc.name, err, out.String())
			}
			if tc.wantCode != "" {
				assertOperationCode(t, err, tc.wantCode)
			}
			entries, err := os.ReadDir(o.output)
			if err != nil || len(entries) != 0 {
				t.Fatal("rejected stable-only wrote output")
			}
		})
	}
}

func TestSignRejectsDuplicateFlags(t *testing.T) {
	t.Parallel()
	_, _, home := testConfiguration(t)
	o := testOptions(t, home)
	base := signArgs(o)
	duplicates := [][]string{
		{"--version", "v1.0.0"},
		{"--channel", "stable"},
		{"--output-dir", o.output},
		{"--artifact-root", o.root},
		{"--minimum-version", o.minimum},
		{"--darwin-arm64", o.darwin},
		{"--linux-amd64", o.linux},
		{"--notes-url", o.notesURL},
		{"--valid-for", "1h"},
		{"--first-stable"},
		{"--first-rc"},
		{"--backup", "--backup"},
		{"--stable-only", "--stable-only"},
		{"--approve-major-increase", "--approve-major-increase"},
		{"--previous-stable", "/a", "--previous-stable", "/b"},
		{"--previous-rc", "/a", "--previous-rc", "/b"},
	}
	for _, extra := range duplicates {
		args := append(append([]string(nil), base[1:]...), extra...)
		_, err := parseSign(args)
		assertOperationCode(t, err, "invalid arguments")
	}
	// Up to 3 notices (including values starting with '-') are allowed; 4th is rejected.
	three := append(append([]string(nil), base[1:]...), "--notice", "- first", "--notice", "- second", "--notice", "- third")
	parsed, err := parseSign(three)
	if err != nil || len(parsed.notices) != 3 {
		t.Fatalf("three notices rejected: %v %v", parsed.notices, err)
	}
	four := append(three, "--notice", "fourth")
	_, err = parseSign(four)
	assertOperationCode(t, err, "invalid arguments")
}
