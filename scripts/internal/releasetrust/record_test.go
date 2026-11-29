package releasetrust

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/testhome"
)

func TestRecordCanonicalAdmissionAndAtomicUpdate(t *testing.T) {
	root := safeScratch(t)
	entry, err := RecordEntry(root, func(int, int) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	first, err := Expected([][32]byte{{1}, {2}}, [32]byte{3})
	if err != nil {
		t.Fatal(err)
	}
	canonical, err := first.canonical()
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string][]byte{
		"empty": {}, "not json": []byte("SENTINEL INVALID"), "extra LF": append(bytes.Clone(canonical), '\n'),
		"unknown":      bytes.Replace(canonical, []byte("{"), []byte("{\"unknown\":1,"), 1),
		"duplicate":    bytes.Replace(canonical, []byte("{"), []byte("{\"product_primary\":\"x\","), 1),
		"noncanonical": bytes.Replace(canonical, []byte(":"), []byte(": "), 1),
		"missing":      []byte("{}\n"), "wrong value type": []byte("{\"product_primary\":1}\n"),
		"invalid base64":         bytes.Replace(canonical, []byte(first.ProductPrimary), []byte("INVALID"), 1),
		"identical product keys": bytes.Replace(canonical, []byte(first.ProductBackup), []byte(first.ProductPrimary), 1),
	}
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			if err := os.WriteFile(filepath.Join(root, RecordName), raw, 0o600); err != nil {
				t.Fatal(err)
			}
			if Match(context.Background(), entry, first) == nil {
				t.Fatal("invalid record admitted")
			}
			if _, err := os.Lstat(filepath.Join(root, "mutation.lock")); !os.IsNotExist(err) {
				t.Fatal("read created lock")
			}
		})
	}
	for _, pins := range []Pins{first, {ProductPrimary: first.ProductPrimary, ProductBackup: first.ProductBackup, ClientPresentation: first.ProductBackup}} {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		err := Store(ctx, entry, pins)
		cancel()
		if err != nil {
			t.Fatal(err)
		}
		if err := Match(context.Background(), entry, pins); err != nil {
			t.Fatal(err)
		}
		raw, err := os.ReadFile(filepath.Join(root, RecordName))
		if err != nil {
			t.Fatal(err)
		}
		want, _ := pins.canonical()
		if !bytes.Equal(raw, want) {
			t.Fatal("partial/noncanonical commit")
		}
		entries, err := os.ReadDir(root)
		if err != nil || len(entries) != 2 {
			t.Fatal("temporary file survived commit")
		}
	}
	// Unsafe existing target cannot be replaced, even by a fully proved record.
	before, err := os.ReadFile(filepath.Join(root, RecordName))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(root, RecordName), filepath.Join(root, "alias")); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if Store(ctx, entry, first) == nil {
		t.Fatal("hardlinked record replaced")
	}
	after, err := os.ReadFile(filepath.Join(root, RecordName))
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("rejected replacement mutated record")
	}
}

func safeScratch(t *testing.T) string {
	t.Helper()
	return testhome.PrivateDir(t, ".w8ro-releasetrust-test-")
}

func TestParsePrivateKeyDistinguishesInvalidKeyType(t *testing.T) {
	edSeed := bytes.Repeat([]byte{0x5a}, ed25519.SeedSize)
	edKey := ed25519.NewKeyFromSeed(edSeed)
	defer clear(edKey)
	edDER, err := x509.MarshalPKCS8PrivateKey(edKey)
	if err != nil {
		t.Fatal(err)
	}
	edPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: edDER})
	parsed, err := ParsePrivateKey(edPEM)
	if err != nil {
		t.Fatalf("ParsePrivateKey(valid ed25519) failed: %v", err)
	}
	defer clear(parsed)
	if !bytes.Equal(parsed, edKey) {
		t.Fatal("parsed Ed25519 key bytes differ from input")
	}

	if _, err := ParsePrivateKey([]byte("not a pem block")); err == nil || errors.Is(err, ErrInvalidKeyType) {
		t.Fatalf("ParsePrivateKey(invalid pem) = %v, want encoding error distinct from ErrInvalidKeyType", err)
	}

	ecKey, err := ecdsa.ParseRawPrivateKey(elliptic.P256(), bytes.Repeat([]byte{0x11}, 32))
	if err != nil {
		t.Fatal(err)
	}
	ecDER, err := x509.MarshalPKCS8PrivateKey(ecKey)
	if err != nil {
		t.Fatal(err)
	}
	ecPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: ecDER})
	_, err = ParsePrivateKey(ecPEM)
	if !errors.Is(err, ErrInvalidKeyType) {
		t.Fatalf("ParsePrivateKey(ecdsa pkcs8) = %v, want ErrInvalidKeyType", err)
	}
	if err.Error() != "signing key unavailable" {
		t.Fatalf("ErrInvalidKeyType.Error() = %q, want %q", err.Error(), "signing key unavailable")
	}
}
