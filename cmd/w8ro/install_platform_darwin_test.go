//go:build darwin

package main

import "testing"

func TestInstallMacOSVersionAdmission(t *testing.T) {
	for _, test := range []struct {
		version  string
		accepted bool
	}{
		{"13.0", true}, {"13.0.1", true}, {"26.0.1", true}, {"12.6.9", false}, {"", false}, {"13", false}, {"13..0", false}, {"13.x", false}, {"13.0\n", false}, {"-13.0", false}, {"13.0.0.1", false},
	} {
		if got := installMacOSVersion(test.version); got != test.accepted {
			t.Fatalf("version %q: %v want %v", test.version, got, test.accepted)
		}
	}
}
