package config

import (
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
)

func TestDataInventoryMatchesUserFilesDoc(t *testing.T) {
	raw, err := os.ReadFile("../../docs/user/files.md")
	if err != nil {
		t.Fatal(err)
	}
	want := append(DataFileNames(), MutationLockFileName)
	slices.Sort(want)
	if len(slices.Compact(slices.Clone(want))) != len(want) {
		t.Fatal("duplicate canonical name")
	}
	for _, name := range want {
		if strings.ContainsAny(name, "/\\") {
			t.Fatal("noncanonical name")
		}
	}
	const tableHeader = "| File under `~/.w8ro` | Contents |\n|---|---|\n"
	if strings.Count(string(raw), tableHeader) != 1 {
		t.Fatalf("docs/user/files.md saved data table header count = %d, want 1", strings.Count(string(raw), tableHeader))
	}
	_, remainder, _ := strings.Cut(string(raw), tableHeader)
	codePattern := regexp.MustCompile("`([^`]+)`")
	var names []string
	for _, line := range strings.Split(remainder, "\n") {
		if !strings.HasPrefix(line, "|") {
			break
		}
		columns := strings.Split(line, "|")
		if len(columns) < 3 {
			t.Fatalf("malformed table row: %q", line)
		}
		matches := codePattern.FindAllStringSubmatch(columns[1], -1)
		if len(matches) == 0 {
			t.Fatalf("table row missing file name: %q", line)
		}
		for _, match := range matches {
			names = append(names, match[1])
		}
	}
	slices.Sort(names)
	if len(slices.Compact(slices.Clone(names))) != len(names) {
		t.Fatalf("duplicate file name in docs/user/files.md: %v", names)
	}
	if !slices.Equal(names, want) {
		t.Fatalf("docs/user/files.md saved data inventory mismatch: got %v, want %v", names, want)
	}
}
