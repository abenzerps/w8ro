//go:build openclaw_e2e

package main

import "testing"

func TestOpenClawSourceReproduction(t *testing.T) {
	reproducePlatform(t, "openclaw", "W8RO_OPENCLAW", "openclaw-2026.7.1-2", "0790d9f593ad30c940ed93b5872a8cf6d6f3cf8c")
}
