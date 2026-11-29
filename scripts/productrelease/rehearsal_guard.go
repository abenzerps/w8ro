package main

import (
	"bytes"
	"debug/buildinfo"
	"io"
	"os"
)

// rejectTestArtifact is shared by build verification, inventory and signing.
// Metadata can omit linker inputs, so the linked-symbol scan is also required.
func rejectTestArtifact(file *os.File) error {
	rejected := func() error { return failure("test_artifact_refused", nil) }
	if info, err := buildinfo.Read(file); err == nil {
		for _, setting := range info.Settings {
			if setting.Key == "-tags" && setting.Value != "" {
				return rejected()
			}
			if setting.Key == "-ldflags" && testBuildMarker([]byte(setting.Value)) {
				return rejected()
			}
		}
	}
	reader := io.NewSectionReader(file, 0, 128<<20)
	buffer := make([]byte, 65536+256)
	tail := 0
	for {
		n, err := reader.Read(buffer[tail:])
		data := buffer[:tail+n]
		if testBuildMarker(data) {
			return rejected()
		}
		if err != nil {
			if err == io.EOF {
				return nil
			}
			return rejected()
		}
		tail = min(len(data), 256)
		copy(buffer, data[len(data)-tail:])
	}
}

func testBuildMarker(data []byte) bool {
	for _, marker := range []string{"channeltest", "bootstraptest", "internal/update.TestOrigin", "internal/update.TestCA", "main.rehearsalOrigin", "main.rehearsalCA", "w8ro-channel-test.invalid", "w8ro product channel SENTINEL TEST ONLY v1"} {
		if bytes.Contains(data, []byte(marker)) {
			return true
		}
	}
	// Keep the check independent of buildinfo's quoted -ldflags encoding.
	return bytes.Contains(data, []byte("--test-channel-"))
}
