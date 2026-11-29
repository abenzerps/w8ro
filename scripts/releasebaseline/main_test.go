package main

import (
	"bytes"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	pathpkg "path"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
)

var canonicalAccountIDPattern = regexp.MustCompile(`acct_[A-Za-z0-9_-]{43}`)

type accountIDPolicyFinding struct {
	rule string
	path string
	line int
}

type accountIDScanScope struct {
	files       map[string]struct{}
	directories map[string]struct{}
}

func (finding accountIDPolicyFinding) diagnostic() string {
	if finding.line == 0 {
		return fmt.Sprintf("%s account identifier policy violation at %s", finding.rule, finding.path)
	}
	return fmt.Sprintf(
		"%s account identifier policy violation at %s:%d",
		finding.rule,
		finding.path,
		finding.line,
	)
}

func TestRepositoryAccountIdentifierLiteralsHaveSyntheticProvenance(t *testing.T) {
	repository := releaseBaselineRepository(t)
	allowedValue := syntheticGoldenAccountID(t)
	findings, err := scanAccountIdentifiers(
		os.DirFS(repository),
		"internal/core/accounts/identity_test.go",
		allowedValue,
		trackedAccountIDScanScope(t, repository),
	)
	if err != nil {
		t.Fatal(err)
	}
	for _, finding := range findings {
		t.Error(finding.diagnostic())
	}
}

func TestAccountIdentifierScannerIsFailClosedAndLeakSafe(t *testing.T) {
	const allowedPath = "internal/core/accounts/identity_test.go"
	allowedValue := syntheticGoldenAccountID(t)
	canonicalSentinel := []byte("acct_" + strings.Repeat("A", 43))
	tests := []struct {
		name       string
		fileSystem fs.FS
	}{
		{
			name: "unexpected content",
			fileSystem: fstest.MapFS{
				"cmd/fixture.go": {Data: append([]byte("fixture "), canonicalSentinel...)},
				allowedPath:      {Data: append([]byte("golden "), allowedValue...)},
			},
		},
		{
			name: "unexpected path",
			fileSystem: fstest.MapFS{
				"fixtures/" + string(canonicalSentinel) + ".txt": {Data: []byte("fixture")},
				allowedPath: {Data: append([]byte("golden "), allowedValue...)},
			},
		},
		{
			name: "unexpected symlink target",
			fileSystem: fstest.MapFS{
				"fixtures/link": {
					Data: append([]byte("../"), canonicalSentinel...),
					Mode: fs.ModeSymlink,
				},
				allowedPath: {Data: append([]byte("golden "), allowedValue...)},
			},
		},
		{
			name: "wrong provenance",
			fileSystem: fstest.MapFS{
				allowedPath: {Data: append([]byte("golden "), canonicalSentinel...)},
			},
		},
		{
			name: "missing golden",
			fileSystem: fstest.MapFS{
				allowedPath: {Data: []byte("no canonical account identifier")},
			},
		},
		{
			name: "duplicate golden",
			fileSystem: fstest.MapFS{
				allowedPath: {
					Data: bytes.Join([][]byte{allowedValue, allowedValue}, []byte("\n")),
				},
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			findings, err := scanAccountIdentifiers(test.fileSystem, allowedPath, allowedValue, nil)
			if err != nil {
				t.Fatal(err)
			}
			if len(findings) == 0 {
				t.Fatal("account identifier policy violation was not detected")
			}
			for _, finding := range findings {
				diagnostic := finding.diagnostic()
				if bytes.Contains([]byte(diagnostic), canonicalSentinel) ||
					bytes.Contains([]byte(diagnostic), allowedValue) {
					t.Fatal("account identifier policy diagnostic exposed a matched value")
				}
			}
		})
	}

	positive := fstest.MapFS{
		allowedPath: {Data: append([]byte("golden "), allowedValue...)},
	}
	findings, err := scanAccountIdentifiers(positive, allowedPath, allowedValue, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(findings) != 0 {
		t.Fatalf("synthetic golden produced %d policy findings", len(findings))
	}

	scoped := fstest.MapFS{
		allowedPath: {
			Data: append([]byte("golden "), allowedValue...),
		},
		"cmd/w8ro/tracked.go": {
			Data: []byte("tracked source"),
		},
		"cmd/w8ro/.runtime-harness/state.json": {
			Data: append([]byte("transient "), canonicalSentinel...),
		},
	}
	findings, err = scanAccountIdentifiers(
		scoped,
		allowedPath,
		allowedValue,
		accountIDScanScopeForPaths([]string{allowedPath, "cmd/w8ro/tracked.go"}),
	)
	if err != nil {
		t.Fatal(err)
	}
	if len(findings) != 0 {
		t.Fatalf("tracked source scope produced %d policy findings", len(findings))
	}

	_, err = scanAccountIdentifiers(
		positive,
		allowedPath,
		allowedValue,
		accountIDScanScopeForPaths([]string{allowedPath, "missing/tracked.go"}),
	)
	if err == nil || err.Error() != "account identifier policy tracked file set is incomplete" {
		t.Fatal("missing tracked source did not fail closed")
	}
}

func scanAccountIdentifiers(
	fileSystem fs.FS,
	allowedPath string,
	allowedValue []byte,
	scope *accountIDScanScope,
) ([]accountIDPolicyFinding, error) {
	var findings []accountIDPolicyFinding
	allowedOccurrences := 0
	visitedFiles := make(map[string]struct{})
	err := fs.WalkDir(fileSystem, ".", func(path string, entry fs.DirEntry, walkErr error) error {
		safePath := redactAccountIDTokens(path)
		if walkErr != nil {
			return fmt.Errorf("account identifier policy cannot inspect %s", safePath)
		}
		if path == ".git" {
			if entry.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if entry.IsDir() {
			if scope != nil {
				if _, included := scope.directories[path]; !included {
					return fs.SkipDir
				}
			}
			return nil
		}
		if scope != nil {
			if _, included := scope.files[path]; !included {
				return nil
			}
			visitedFiles[path] = struct{}{}
		}
		if canonicalAccountIDPattern.MatchString(path) {
			findings = append(findings, accountIDPolicyFinding{
				rule: "PATTERN",
				path: safePath,
			})
		}
		if entry.Type()&fs.ModeSymlink != 0 {
			target, err := fs.ReadLink(fileSystem, path)
			if err != nil {
				return fmt.Errorf("account identifier policy cannot read link %s", safePath)
			}
			if canonicalAccountIDPattern.MatchString(target) {
				findings = append(findings, accountIDPolicyFinding{
					rule: "PATTERN",
					path: safePath,
				})
			}
			return nil
		}
		if !entry.Type().IsRegular() {
			return fmt.Errorf("account identifier policy rejects unsupported entry %s", safePath)
		}
		content, err := fs.ReadFile(fileSystem, path)
		if err != nil {
			return fmt.Errorf("account identifier policy cannot read %s", safePath)
		}
		for _, location := range canonicalAccountIDPattern.FindAllIndex(content, -1) {
			matched := content[location[0]:location[1]]
			hasTokenBoundary := accountIDTokenBoundary(content, location[0], location[1])
			if path == allowedPath && hasTokenBoundary && bytes.Equal(matched, allowedValue) {
				allowedOccurrences++
				continue
			}
			rule := "PATTERN"
			if path == allowedPath {
				rule = "PROVENANCE"
			}
			findings = append(findings, accountIDPolicyFinding{
				rule: rule,
				path: safePath,
				line: 1 + bytes.Count(content[:location[0]], []byte("\n")),
			})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if scope != nil && len(visitedFiles) != len(scope.files) {
		return nil, fmt.Errorf("account identifier policy tracked file set is incomplete")
	}
	if allowedOccurrences != 1 {
		findings = append(findings, accountIDPolicyFinding{
			rule: "PROVENANCE",
			path: redactAccountIDTokens(allowedPath),
		})
	}
	return findings, nil
}

func trackedAccountIDScanScope(t *testing.T, repository string) *accountIDScanScope {
	t.Helper()
	command := exec.Command(
		"git",
		"-c",
		"core.fsmonitor=false",
		"-C",
		repository,
		"ls-files",
		"-z",
	)
	output, err := command.Output()
	if err != nil {
		t.Fatal("cannot enumerate tracked repository paths")
	}
	var paths []string
	for _, record := range bytes.Split(output, []byte{0}) {
		if len(record) == 0 {
			continue
		}
		paths = append(paths, filepath.ToSlash(string(record)))
	}
	if len(paths) == 0 {
		t.Fatal("tracked repository path set is empty")
	}
	return accountIDScanScopeForPaths(paths)
}

func accountIDScanScopeForPaths(paths []string) *accountIDScanScope {
	scope := &accountIDScanScope{
		files:       make(map[string]struct{}, len(paths)),
		directories: map[string]struct{}{".": {}},
	}
	for _, path := range paths {
		scope.files[path] = struct{}{}
		for directory := pathpkg.Dir(path); directory != "."; directory = pathpkg.Dir(directory) {
			scope.directories[directory] = struct{}{}
		}
	}
	return scope
}

func syntheticGoldenAccountID(t *testing.T) []byte {
	t.Helper()
	providerID, err := accounts.ParseProviderID("google-gemini")
	if err != nil {
		t.Fatal(err)
	}
	kind, err := accounts.ParseAccountKind("personal")
	if err != nil {
		t.Fatal(err)
	}
	identity, err := accounts.ParseProviderIdentityKey("subject-123")
	if err != nil {
		t.Fatal(err)
	}
	scope, err := accounts.ParseScopeKey("personal")
	if err != nil {
		t.Fatal(err)
	}
	accountID, err := accounts.DeriveAccountID(providerID, kind, identity, scope)
	if err != nil {
		t.Fatal(err)
	}
	return []byte(accountID.String())
}

func accountIDTokenBoundary(content []byte, start, end int) bool {
	return (start == 0 || !isAccountIDAlphabet(content[start-1])) &&
		(end == len(content) || !isAccountIDAlphabet(content[end]))
}

func isAccountIDAlphabet(value byte) bool {
	return value >= 'a' && value <= 'z' ||
		value >= 'A' && value <= 'Z' ||
		value >= '0' && value <= '9' ||
		value == '_' ||
		value == '-'
}

func redactAccountIDTokens(value string) string {
	return canonicalAccountIDPattern.ReplaceAllString(value, "[REDACTED_ACCOUNT_ID]")
}

func TestReleaseScriptsAndAuditInventory(t *testing.T) {
	repository := releaseBaselineRepository(t)
	for _, relativePath := range []string{
		"scripts/build-artifact",
		"scripts/check-release-audit",
		"scripts/measure-release-baseline",
	} {
		t.Run("sh -n "+filepath.Base(relativePath), func(t *testing.T) {
			command := exec.Command("/bin/sh", "-n", filepath.Join(repository, relativePath))
			if output, err := command.CombinedOutput(); err != nil {
				t.Fatalf("sh -n failed: %v\n%s", err, output)
			}
		})
	}

	auditSource := readReleaseBaselineEvidence(t, filepath.Join(repository, "scripts", "check-release-audit"))
	releaseAuditInventory(t, auditSource)
}

func releaseBaselineRepository(t *testing.T) string {
	t.Helper()
	workingDirectory, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	repository := filepath.Clean(filepath.Join(workingDirectory, "..", ".."))
	if _, err := os.Stat(filepath.Join(repository, "go.mod")); err != nil {
		t.Fatalf("cannot resolve repository root from %q: %v", workingDirectory, err)
	}
	return repository
}

func readReleaseBaselineEvidence(t *testing.T, path string) string {
	t.Helper()
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(content)
}

func releaseAuditInventory(t *testing.T, source string) string {
	t.Helper()
	const opening = "expected_inventory='"
	const closing = "'\n\nbuild_inventory() {"
	if strings.Count(source, opening) != 1 {
		t.Fatalf("check-release-audit expected_inventory opening count = %d, want 1", strings.Count(source, opening))
	}
	remainder := strings.SplitN(source, opening, 2)[1]
	if strings.Count(remainder, closing) != 1 {
		t.Fatalf("check-release-audit expected_inventory closing count = %d, want 1", strings.Count(remainder, closing))
	}
	inventory := strings.SplitN(remainder, closing, 2)[0]
	validateReleaseAuditInventory(t, inventory)
	return inventory
}

func TestCheckReleaseAuditCoversBothReleaseTargets(t *testing.T) {
	repository := releaseBaselineRepository(t)
	auditSource := readReleaseBaselineEvidence(t, filepath.Join(repository, "scripts", "check-release-audit"))
	expectedInventory := releaseAuditInventory(t, auditSource)

	root := t.TempDir()
	checkout := filepath.Join(root, "repo")
	binDir := filepath.Join(root, "bin")
	modRoot := filepath.Join(root, "mods")
	for _, dir := range []string{filepath.Join(checkout, "scripts"), binDir, modRoot} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(checkout, "go.mod"), []byte("module example.invalid/audit\n\ngo 1.27.0\n\ntoolchain go9.9.9\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(checkout, "go.sum"), []byte("example.invalid/mod v1.0.0 h1:sentinel\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	scriptPath := filepath.Join(checkout, "scripts", "check-release-audit")
	if err := os.WriteFile(scriptPath, []byte(auditSource), 0o700); err != nil {
		t.Fatal(err)
	}

	var goListLines []string
	for index, record := range strings.Split(expectedInventory, "\n") {
		fields := strings.Split(record, "|")
		modDir := filepath.Join(modRoot, fmt.Sprintf("mod-%02d", index))
		if err := os.MkdirAll(modDir, 0o700); err != nil {
			t.Fatal(err)
		}
		var licenseBody string
		switch fields[2] {
		case "MIT":
			licenseBody = "Permission is hereby granted, free of charge\nTHE SOFTWARE IS PROVIDED \"AS IS\"\n"
		case "Apache-2.0":
			licenseBody = "Apache License\nVersion 2.0, January 2004\n"
		case "BSD-3-Clause":
			licenseBody = "Redistribution and use in source and binary forms\nNeither the name of\n"
		default:
			t.Fatalf("unexpected audited license %q", fields[2])
		}
		licensePath := filepath.Join(modDir, fields[3])
		if err := os.WriteFile(licensePath, []byte(licenseBody), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(licensePath+".sha256", []byte(fields[4]+"  "+licensePath+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		goListLines = append(goListLines, fields[0]+"|"+fields[1]+"|"+modDir)
	}
	recordsFile := filepath.Join(root, "go-list-records.txt")
	if err := os.WriteFile(recordsFile, []byte(strings.Join(goListLines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	logFile := filepath.Join(root, "calls.log")

	writeExecutable := func(name, content string) string {
		t.Helper()
		path := filepath.Join(binDir, name)
		if err := os.WriteFile(path, []byte(content), 0o700); err != nil {
			t.Fatal(err)
		}
		return path
	}

	writeExecutable("git", fmt.Sprintf(`#!/bin/sh
set -eu
printf '%%s\n' '%s'
`, checkout))

	writeExecutable("shasum", `#!/bin/sh
set -eu
target=$3
if [ -f "$target.sha256" ]; then
	cat "$target.sha256"
	exit 0
fi
printf '0000000000000000000000000000000000000000000000000000000000000000  %s\n' "$target"
`)

	writeExecutable("go", fmt.Sprintf(`#!/bin/sh
set -eu
case "$1" in
	version)
		printf '\tmod\tgolang.org/x/vuln\tv1.9.0\th1:12VaqnI9kJfqwRoPptxoqsUhQtdfrSbdksT7X/KY/sc=\n'
		;;
	mod)
		printf 'all modules verified\n'
		;;
	list)
		printf 'list:%%s/%%s:%%s\n' "$GOOS" "$GOARCH" "${GOARM64-}" >>'%s'
		if [ "${FAIL_LIST_TARGET:-}" = "$GOOS/$GOARCH" ]; then
			exit 1
		fi
		if [ "${DRIFT_INVENTORY_TARGET:-}" = "$GOOS/$GOARCH" ]; then
			head -n 16 '%s'
			exit 0
		fi
		cat '%s'
		;;
	*)
		exit 1
		;;
esac
`, logFile, recordsFile, recordsFile))

	fakeGovulncheck := writeExecutable("govulncheck", fmt.Sprintf(`#!/bin/sh
set -eu
for arg in "$@"; do
	if [ "$arg" = "-version" ]; then
		printf 'Go: go1.27.4\nScanner: govulncheck@v1.9.0\nDB: https://vuln.go.dev\n'
		exit 0
	fi
done
printf 'vuln:%%s/%%s:%%s\n' "$GOOS" "$GOARCH" "${GOARM64-}" >>'%s'
if [ "${FAIL_VULN_TARGET:-}" = "$GOOS/$GOARCH" ]; then
	printf 'Vulnerability #1: GO-0000-0000\n'
	exit 3
fi
printf 'No vulnerabilities found.\n'
`, logFile))

	runAudit := func(extraEnv ...string) (string, error) {
		_ = os.Remove(logFile)
		cmd := exec.Command("/bin/sh", scriptPath)
		cmd.Env = append([]string{
			"HOME=" + root,
			"PATH=" + binDir + ":/usr/bin:/bin",
			"GOVULNCHECK=" + fakeGovulncheck,
		}, extraEnv...)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	wantCalls := "list:darwin/arm64:v8.0\nvuln:darwin/arm64:v8.0\nlist:linux/amd64:\nvuln:linux/amd64:\n"

	t.Run("both_targets_pass", func(t *testing.T) {
		out, err := runAudit()
		if err != nil {
			t.Fatalf("check-release-audit failed: %v\n%s", err, out)
		}
		gotCalls := readReleaseBaselineEvidence(t, logFile)
		if gotCalls != wantCalls {
			t.Fatalf("audit target calls =\n%s\nwant:\n%s", gotCalls, wantCalls)
		}
		for _, needle := range []string{
			"Production license inventory [darwin/arm64]",
			"Production license inventory [linux/amd64]",
			"govulncheck [darwin/arm64]:",
			"govulncheck [linux/amd64]:",
			"Release audit passed for targets: darwin/arm64, linux/amd64",
		} {
			if !strings.Contains(out, needle) {
				t.Fatalf("audit output missing %q:\n%s", needle, out)
			}
		}
	})

	for _, tc := range []struct {
		name       string
		env        string
		wantTarget string
		wantDetail string
	}{
		{
			name:       "darwin_inventory_drift",
			env:        "DRIFT_INVENTORY_TARGET=darwin/arm64",
			wantTarget: "darwin/arm64",
			wantDetail: "w8ro release audit [darwin/arm64]: production dependency or license inventory differs from the audited set",
		},
		{
			name:       "linux_inventory_drift",
			env:        "DRIFT_INVENTORY_TARGET=linux/amd64",
			wantTarget: "linux/amd64",
			wantDetail: "w8ro release audit [linux/amd64]: production dependency or license inventory differs from the audited set",
		},
		{
			name:       "darwin_govulncheck_failure",
			env:        "FAIL_VULN_TARGET=darwin/arm64",
			wantTarget: "darwin/arm64",
			wantDetail: "w8ro release audit [darwin/arm64]: govulncheck scan failed",
		},
		{
			name:       "linux_govulncheck_failure",
			env:        "FAIL_VULN_TARGET=linux/amd64",
			wantTarget: "linux/amd64",
			wantDetail: "w8ro release audit [linux/amd64]: govulncheck scan failed",
		},
		{
			name:       "linux_go_list_failure",
			env:        "FAIL_LIST_TARGET=linux/amd64",
			wantTarget: "linux/amd64",
			wantDetail: "w8ro release audit [linux/amd64]: cannot resolve production cmd/w8ro dependency graph",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := runAudit(tc.env)
			if err == nil {
				t.Fatalf("expected failure for %s, got exit 0:\n%s", tc.name, out)
			}
			gotCalls := readReleaseBaselineEvidence(t, logFile)
			if gotCalls != wantCalls {
				t.Fatalf("audit did not exercise both targets on %s:\n%s\nwant:\n%s", tc.name, gotCalls, wantCalls)
			}
			if !strings.Contains(out, tc.wantDetail) || !strings.Contains(out, "release audit failed for target(s): "+tc.wantTarget) {
				t.Fatalf("failure output did not identify %s:\n%s", tc.wantTarget, out)
			}
		})
	}
}

func validateReleaseAuditInventory(t *testing.T, inventory string) {
	t.Helper()
	const wantRecords = 17
	records := strings.Split(inventory, "\n")
	if len(records) != wantRecords {
		t.Fatalf("release audit inventory record count = %d, want %d", len(records), wantRecords)
	}
	seenModules := make(map[string]struct{}, len(records))
	for index, record := range records {
		fields := strings.Split(record, "|")
		if len(fields) != 5 {
			t.Fatalf("release audit inventory record %d field count = %d, want 5", index+1, len(fields))
		}
		for fieldIndex, field := range fields {
			if field == "" {
				t.Fatalf("release audit inventory record %d field %d is empty", index+1, fieldIndex+1)
			}
		}
		if _, duplicate := seenModules[fields[0]]; duplicate {
			t.Fatalf("release audit inventory has duplicate module %q", fields[0])
		}
		seenModules[fields[0]] = struct{}{}
		if len(fields[4]) != 64 || strings.Trim(fields[4], "0123456789abcdef") != "" {
			t.Fatalf("release audit inventory record %d has invalid SHA-256 %q", index+1, fields[4])
		}
	}
}

func TestRunRejectsInvalidEvidenceArgumentsBeforeInspection(t *testing.T) {
	parent := t.TempDir()
	base := []string{
		"-artifact", filepath.Join(parent, "missing-w8ro"),
		"-measurement-parent", parent,
		"-source-commit", strings.Repeat("a", 40),
		"-version", "v1.0.0",
	}
	if err := run(append(append([]string(nil), base...), "-runs", "19"), io.Discard); err == nil ||
		err.Error() != "runs must be at least 20" {
		t.Fatalf("below-minimum runs error = %v", err)
	}
	invalidCommit := append([]string(nil), base...)
	invalidCommit[5] = "not-an-object-id"
	if err := run(invalidCommit, io.Discard); err == nil ||
		err.Error() != "artifact, full lowercase source commit and product version are required" {
		t.Fatalf("invalid source commit error = %v", err)
	}
	missingVersion := base[:len(base)-2]
	if err := run(missingVersion, io.Discard); err == nil ||
		err.Error() != "artifact, full lowercase source commit and product version are required" {
		t.Fatalf("missing product version error = %v", err)
	}
}

func TestSummarize(t *testing.T) {
	tests := []struct {
		name       string
		samples    []time.Duration
		wantMedian time.Duration
		wantMax    time.Duration
	}{
		{
			name:       "odd",
			samples:    []time.Duration{9, 1, 5},
			wantMedian: 5,
			wantMax:    9,
		},
		{
			name:       "even arithmetic mean",
			samples:    []time.Duration{20, 1, 8, 4},
			wantMedian: 6,
			wantMax:    20,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			summary, err := summarize(test.samples)
			if err != nil {
				t.Fatal(err)
			}
			if summary.median != test.wantMedian || summary.max != test.wantMax {
				t.Fatalf("summary = %v/%v, want %v/%v", summary.median, summary.max, test.wantMedian, test.wantMax)
			}
		})
	}
	if _, err := summarize(nil); err == nil {
		t.Fatal("empty duration samples were accepted")
	}
}

func TestSectionStorage(t *testing.T) {
	for _, flags := range []uint32{0x1, 0xc, 0x12, 0x80000001} {
		if storage := sectionStorage(flags); storage != "zerofill" {
			t.Fatalf("sectionStorage(%#x) = %q, want zerofill", flags, storage)
		}
	}
	if storage := sectionStorage(0x02000000); storage != "file" {
		t.Fatalf("regular section storage = %q, want file", storage)
	}
}

func TestSnapshotTreeDetectsContentAndIgnoresTimestamps(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "fixture")
	if err := os.WriteFile(path, []byte("first"), 0o600); err != nil {
		t.Fatal(err)
	}
	first, err := snapshotTree(root)
	if err != nil {
		t.Fatal(err)
	}
	stamp := time.Unix(1, 0)
	if err := os.Chtimes(path, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	second, err := snapshotTree(root)
	if err != nil {
		t.Fatal(err)
	}
	if string(first) != string(second) {
		t.Fatal("snapshot included access or modification timestamps")
	}
	if err := os.WriteFile(path, []byte("other"), 0o600); err != nil {
		t.Fatal(err)
	}
	third, err := snapshotTree(root)
	if err != nil {
		t.Fatal(err)
	}
	if string(second) == string(third) {
		t.Fatal("snapshot did not detect a same-size content change")
	}
}

func TestHelpCommandRequiresExactStdout(t *testing.T) {
	helpOutput := app.CommandHelp("")
	var help commandSpec
	for _, spec := range baselineCommands("v1.0.0", strings.Repeat("a", 40)) {
		if spec.name == "help" {
			help = spec
		}
	}
	if help.name != "help" || len(help.args) != 1 || help.args[0] != "help" || help.wantStdout != helpOutput {
		t.Fatalf("help command specification = %#v", help)
	}
	root := t.TempDir()
	write := func(name, body string) string {
		t.Helper()
		path := filepath.Join(root, name)
		if err := os.WriteFile(path, []byte(body), 0o500); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, 0o500); err != nil {
			t.Fatal(err)
		}
		return path
	}
	exact := write("exact", "#!/bin/sh\ncat <<'EOF'\n"+helpOutput+"EOF\n")
	if _, err := runCommand(exact, root, root, root, help); err != nil {
		t.Fatalf("exact help output rejected: %v", err)
	}
	extra := write("extra", "#!/bin/sh\ncat <<'EOF'\n"+helpOutput+"extra\nEOF\n")
	if _, err := runCommand(extra, root, root, root, help); err == nil || !strings.Contains(err.Error(), "output mismatch") {
		t.Fatalf("altered help output accepted: %v", err)
	}
}

func TestMeasureCommandUsesFreshCopiesWithoutMutation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX executable fixture")
	}
	root := t.TempDir()
	fixture := filepath.Join(root, "fixture")
	if err := os.WriteFile(fixture, []byte("#!/bin/sh\nprintf 'fixture-output\\n'\n"), 0o500); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(fixture, 0o500); err != nil {
		t.Fatal(err)
	}
	spec := commandSpec{
		name:       "fixture",
		wantStdout: "fixture-output\n",
	}
	samples, err := measureCommand(fixture, filepath.Join(root, "samples"), spec, 3)
	if err != nil {
		t.Fatal(err)
	}
	if len(samples.cold) != 3 || len(samples.warm) != 3 {
		t.Fatalf("sample counts = %d/%d, want 3/3", len(samples.cold), len(samples.warm))
	}
	for _, elapsed := range append(samples.cold, samples.warm...) {
		if elapsed <= 0 {
			t.Fatalf("non-positive elapsed duration %v", elapsed)
		}
	}
	entries, err := os.ReadDir(filepath.Join(root, "samples"))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("measurement left %d sample directories", len(entries))
	}
}

func TestInspectArtifact(t *testing.T) {
	if runtime.GOOS != "darwin" || runtime.GOARCH != "arm64" {
		t.Skip("release artifact format is native macOS arm64")
	}
	path, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	artifact, err := inspectArtifact(path)
	if err != nil {
		t.Fatal(err)
	}
	if artifact.bytes <= 0 || len(artifact.sha256) != 64 || len(artifact.segments) == 0 || len(artifact.sections) == 0 {
		t.Fatalf("incomplete artifact inspection: %#v", artifact)
	}
	if artifact.segmentFileBytes+artifact.paddingFileBytes != uint64(artifact.bytes) {
		t.Fatal("file layout does not reconcile to artifact size")
	}
	if strings.ToLower(artifact.sha256) != artifact.sha256 {
		t.Fatal("artifact SHA-256 is not lowercase")
	}
}
