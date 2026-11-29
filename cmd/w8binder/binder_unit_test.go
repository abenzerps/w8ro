package main

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestCountLiteralLeaks(t *testing.T) {
	t.Parallel()

	sentinelA := []byte("SENTINEL_LITERAL_ALPHA_1A2B")
	sentinelB := []byte("SENTINEL_LITERAL_BETA_3C4D")

	t.Run("no_literals_skips_file_reads", func(t *testing.T) {
		t.Parallel()
		missing := filepath.Join(t.TempDir(), "does-not-exist")
		for _, literals := range [][][]byte{nil, {}} {
			count, err := countLiteralLeaks(literals, []string{missing}, sentinelA)
			if err != nil || count != 0 {
				t.Fatalf("countLiteralLeaks(%v) = (%d, %v), want (0, nil)", literals, count, err)
			}
		}
	})

	t.Run("empty_literal_fails_before_reading_paths", func(t *testing.T) {
		t.Parallel()
		missing := filepath.Join(t.TempDir(), "does-not-exist")
		cases := [][][]byte{
			{nil, sentinelA},
			{sentinelA, {}},
		}
		for _, literals := range cases {
			count, err := countLiteralLeaks(literals, []string{missing}, sentinelA)
			if err == nil || err.Error() != codeLeakDetected || count != 0 {
				t.Fatalf("countLiteralLeaks = (%d, %v), want (0, %q)", count, err, codeLeakDetected)
			}
		}
	})

	t.Run("multi_literal_multi_file_and_extra_total_count", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		fileOne := filepath.Join(dir, "one.bin")
		fileTwo := filepath.Join(dir, "two.bin")
		cleanFile := filepath.Join(dir, "clean.bin")

		if err := os.WriteFile(fileOne, []byte("head "+string(sentinelA)+" mid "+string(sentinelA)+" "+string(sentinelB)), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(fileTwo, []byte("prefix "+string(sentinelB)+" suffix"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(cleanFile, []byte("no sensitive bytes here"), 0o600); err != nil {
			t.Fatal(err)
		}

		extra := []byte(string(sentinelA) + " and " + string(sentinelB) + " and " + string(sentinelB))
		// Expected: extra (1 A + 2 B = 3) + fileOne (2 A + 1 B = 3) + fileTwo (1 B = 1) + cleanFile (0) = 7.
		count, err := countLiteralLeaks([][]byte{sentinelA, sentinelB}, []string{fileOne, cleanFile, fileTwo}, extra)
		if err != nil || count != 7 {
			t.Fatalf("countLiteralLeaks = (%d, %v), want (7, nil)", count, err)
		}
	})

	t.Run("unreadable_path_returns_error", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		present := filepath.Join(dir, "present.bin")
		missing := filepath.Join(dir, "missing.bin")
		if err := os.WriteFile(present, sentinelA, 0o600); err != nil {
			t.Fatal(err)
		}

		count, err := countLiteralLeaks([][]byte{sentinelA, sentinelB}, []string{present, missing}, sentinelA)
		if !errors.Is(err, os.ErrNotExist) || count != 0 {
			t.Fatalf("countLiteralLeaks = (%d, %v), want (0, os.ErrNotExist)", count, err)
		}
	})
}
