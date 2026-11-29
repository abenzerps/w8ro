package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestTerminalSetupInteractionRejectsRegularFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "input")
	if err := os.WriteFile(path, []byte("yes\n"), 0600); err != nil {
		t.Fatal(err)
	}
	input, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	var output bytes.Buffer
	interaction, err := newTerminalSetupInteraction(input, &output)
	if interaction != nil || err == nil || err.Error() != codeAccountUnavailable || output.Len() != 0 {
		t.Fatalf("file input: interaction=%v err=%v output=%q", interaction, err, output.String())
	}
}
