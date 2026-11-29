package main

import (
	"crypto/ed25519"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"os"
	"path/filepath"
	"testing"

	"github.com/abenzerps/w8ro/scripts/internal/releasetrust"
)

func compatibilitySeed() []byte { return []byte("SENTINEL COMPATIBILITY SEED 0001") }
func writeCompatibilityKey(t *testing.T, cfg configuration) {
	t.Helper()
	home, err := cfg.home()
	if err != nil {
		t.Fatal(err)
	}
	key := ed25519.NewKeyFromSeed(compatibilitySeed())
	defer clear(key)
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(der)
	raw := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
	defer clear(raw)
	if err := os.WriteFile(filepath.Join(home, ".w8ro-release", releasetrust.CompatibilityKeyName), raw, 0o600); err != nil {
		t.Fatal(err)
	}
}
func writeTestRecord(t *testing.T, cfg configuration) {
	t.Helper()
	home, err := cfg.home()
	if err != nil {
		t.Fatal(err)
	}
	expected, err := expectedPins(cfg)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(expected)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".w8ro-release", releasetrust.RecordName), append(raw, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
}
