//go:build hermes_e2e

package main

import "testing"

func TestHermesSourceReproduction(t *testing.T) {
	reproducePlatform(t, "hermes", "W8RO_HERMES", "hermes-0.22.2", "d923a5eb487a17c0a68801bba9ef0f56c81040a8")
}
