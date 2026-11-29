package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestProfileInputCLIOnlyProfiles(t *testing.T) {
	common := []string{"-repository-root", "/repository", "-private-root", "/private", "-output", "/output", "-version", "v1.0.0", "-goos", "darwin", "-goarch", "arm64", "-goarm64", "v8.0"}
	for _, test := range []struct {
		inputs []string
		valid  bool
	}{
		{[]string{"-profiles-dir", "/profiles"}, true},
		{nil, false},
		{[]string{"-reference-root", "/reference"}, false},
		{[]string{"-profiles-dir", "/profiles", "-reference-root", "/reference"}, false},
		{[]string{"import-reference"}, false},
	} {
		if _, ok := parseCLI(append(append([]string(nil), common...), test.inputs...)); ok != test.valid {
			t.Fatal("profile-only grammar differs")
		}
	}
}
func TestProfilesBuildRejectsOverlappingPaths(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(root, 0o700); err != nil {
		t.Fatal(err)
	}
	valid := binderConfig{
		repositoryRoot: filepath.Join(root, "repository"),
		privateRoot:    filepath.Join(root, "private"),
		outputPath:     filepath.Join(root, "output"),
		profilesDir:    filepath.Join(root, "profiles"),
	}
	if err := os.Mkdir(valid.repositoryRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, _, _, _, err := canonicalPaths(valid); err != nil {
		t.Fatalf("separate profile input rejected: %v", err)
	}
	for _, overlap := range []string{"repository", "repository-child", "private", "output"} {
		config := valid
		switch overlap {
		case "repository":
			config.profilesDir = config.repositoryRoot
		case "repository-child":
			config.profilesDir = filepath.Join(config.repositoryRoot, "profiles")
		case "private":
			config.profilesDir = config.privateRoot
		case "output":
			config.profilesDir = config.outputPath
		}
		if _, _, _, _, err := canonicalPaths(config); err == nil || err.Error() != codeInvalidArguments {
			t.Fatalf("%s overlap returned %v, want %s", overlap, err, codeInvalidArguments)
		}
	}
}
