// Package releasetrust shares trust admission between the two offline owner tools.
package releasetrust

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"

	"github.com/abenzerps/w8ro/internal/localfs"
)

const RecordName = "trust-pins.json"
const CompatibilityKeyName = "google-gemini-client-presentation-ed25519.pem"
const RecordLimit = 1024

var ErrRecord = errors.New("pin_record_invalid")
var ErrInvalidKeyType = errors.New("signing key unavailable")

// Pins retains the ordered product keys and the independent compatibility key.
type Pins struct {
	ProductPrimary     string `json:"product_primary"`
	ProductBackup      string `json:"product_backup"`
	ClientPresentation string `json:"client_presentation"`
}

func Expected(product [][32]byte, compatibility [32]byte) (Pins, error) {
	if len(product) != 2 || product[0] == product[1] {
		return Pins{}, ErrRecord
	}
	return Pins{base64.StdEncoding.EncodeToString(product[0][:]), base64.StdEncoding.EncodeToString(product[1][:]), base64.StdEncoding.EncodeToString(compatibility[:])}, nil
}

func (p Pins) canonical() ([]byte, error) {
	for _, value := range []string{p.ProductPrimary, p.ProductBackup, p.ClientPresentation} {
		key, err := base64.StdEncoding.Strict().DecodeString(value)
		if err != nil || len(key) != 32 || base64.StdEncoding.EncodeToString(key) != value {
			return nil, ErrRecord
		}
	}
	if p.ProductPrimary == p.ProductBackup {
		return nil, ErrRecord
	}
	raw, err := json.Marshal(p)
	if err != nil {
		return nil, ErrRecord
	}
	return append(raw, '\n'), nil
}

// Match reads no lock and rejects every noncanonical or mismatched record.
func Match(ctx context.Context, entry *localfs.ScopedEntry, expected Pins) error {
	raw, exists, err := entry.Read(ctx, RecordLimit)
	if err != nil {
		return err
	}
	if !exists {
		return ErrRecord
	}
	var actual Pins
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&actual) != nil {
		return ErrRecord
	}
	canonical, err := actual.canonical()
	if err != nil || !bytes.Equal(canonical, raw) || actual != expected {
		return ErrRecord
	}
	if _, err := expected.canonical(); err != nil {
		return ErrRecord
	}
	return nil
}

// Store is called only after the ceremony has independently proved all keys.
func Store(ctx context.Context, entry *localfs.ScopedEntry, proved Pins) error {
	raw, err := proved.canonical()
	if err != nil {
		return err
	}
	return entry.WithExclusive(ctx, RecordLimit, func(_ []byte, _ bool, replace func([]byte) error) error { return replace(raw) })
}

func scoped(root, name string, admit func(int, int) error) (*localfs.ScopedEntry, error) {
	target, err := localfs.NewEntryName(name)
	if err != nil {
		return nil, err
	}
	lock, err := localfs.NewEntryName("mutation.lock")
	if err != nil {
		return nil, err
	}
	return localfs.NewExistingScopedEntry(root, target, lock, admit)
}
func RecordEntry(root string, admit func(int, int) error) (*localfs.ScopedEntry, error) {
	return scoped(root, RecordName, admit)
}
func CompatibilityEntry(root string, admit func(int, int) error) (*localfs.ScopedEntry, error) {
	return scoped(root, CompatibilityKeyName, admit)
}

// CompatibilityPublic reads through the signer's ACL/owner/mode/link boundary.
func CompatibilityPublic(ctx context.Context, entry *localfs.ScopedEntry) ([32]byte, error) {
	var public [32]byte
	raw, exists, err := entry.Read(ctx, 4096)
	defer clear(raw)
	if err != nil || !exists {
		return public, errors.New("compatibility_key_invalid")
	}
	key, err := ParsePrivateKey(raw)
	if err != nil {
		return public, err
	}
	defer clear(key)
	copy(public[:], key[32:])
	return public, nil
}

func ParsePrivateKey(document []byte) (ed25519.PrivateKey, error) {
	invalid := errors.New("signing key unavailable")
	block, trailing := pem.Decode(document)
	if block == nil {
		return nil, invalid
	}
	defer clear(block.Bytes)
	if block.Type != "PRIVATE KEY" || len(block.Headers) != 0 || len(bytes.TrimSpace(trailing)) != 0 {
		return nil, invalid
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, invalid
	}
	key, ok := parsed.(ed25519.PrivateKey)
	if !ok || len(key) != ed25519.PrivateKeySize {
		return nil, ErrInvalidKeyType
	}
	owned := bytes.Clone(key)
	clear(key)
	return owned, nil
}
