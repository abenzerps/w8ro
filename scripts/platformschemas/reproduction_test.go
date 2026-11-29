//go:build hermes_e2e || openclaw_e2e

package main

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"
)

func reproducePlatform(t *testing.T, platform, prefix, directory, revision string) {
	t.Helper()
	source, runtime := os.Getenv(prefix+"_SOURCE"), os.Getenv(prefix+"_RUNTIME")
	if source == "" {
		t.Fatal("platformschemas_source_unavailable")
	}
	if runtime == "" {
		t.Fatal("platformschemas_runtime_unavailable")
	}
	if os.Getenv(prefix+"_REVISION") != revision {
		t.Fatal("platformschemas_revision_mismatch")
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	o := options{Platform: platform, Source: source, Runtime: runtime, Revision: revision, Out: filepath.Join(root, "first")}
	if err := run(context.Background(), o, executeRuntime, io.Discard); err != nil {
		t.Fatal(err)
	}
	second := o
	second.Out = filepath.Join(root, "second")
	if err := run(context.Background(), second, executeRuntime, io.Discard); err != nil {
		t.Fatal(err)
	}
	names := []string{"schemas.json", "manifest.json", "LICENSE"}
	if platform == "openclaw" {
		names = append(names, "raw_schemas.json", "LICENSE.typebox", "LICENSE.ai")
	}
	for _, name := range names {
		if name == "raw_schemas.json" && platform == "hermes" {
			continue
		}
		first, err := os.ReadFile(filepath.Join(o.Out, name))
		if err != nil {
			t.Fatal(err)
		}
		again, err := os.ReadFile(filepath.Join(second.Out, name))
		if err != nil || !bytes.Equal(first, again) {
			t.Fatal("platformschemas_nondeterministic", name)
		}
		archived, err := os.ReadFile(filepath.Join("../../internal/providers/googlegemini/testdata", directory, name))
		if err != nil || !bytes.Equal(first, archived) {
			t.Fatal("platformschemas_archive_mismatch", name)
		}
	}
	t.Logf("%s: two independent generations; schemas, manifest and licenses byte-exact; revision=%s", platform, revision)
}
