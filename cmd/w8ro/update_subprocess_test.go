//go:build !channeltest

package main

import (
	"os/exec"
	"strings"
	"testing"
)

func TestUpdateTaggedCLI(t *testing.T) {
	t.Parallel()
	expected := []string{
		"TestUpdateChannelCLI",
		"TestUpdateChannelCLIInlineEventOrder",
		"TestDoctorUpdateInspectorReleaseComposition",
		"TestTUIUpdateNoticeMatchesDoctorUpdateStatus",
		"TestTUIDiagnosticsUpdatesGroupMatchesHeaderNotice",
	}
	runPattern := "^(" + strings.Join(expected, "|") + ")$"
	command := exec.Command("go", "test", "-v", "-count=1", "-tags=channeltest", "-run="+runPattern, ".")
	out, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("tagged channeltest: %v\n%s", err, out)
	}
	output := string(out)
	for _, name := range expected {
		if !strings.Contains(output, "--- PASS: "+name+" (") {
			t.Fatalf("tagged channeltest missed expected pass for %s\n%s", name, output)
		}
	}
}
