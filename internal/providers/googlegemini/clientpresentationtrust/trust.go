// Package clientpresentationtrust owns the compile-time trust anchors for the
// Google Gemini Personal client-presentation manifest.
package clientpresentationtrust

import (
	"crypto/ed25519"
	"github.com/abenzerps/w8ro/internal/config"
)

const (
	ManifestURLV3   = "https://compat.w8ro.com/google-gemini-client-presentation-v3.json"
	SigningDomainV3 = "w8ro.google-gemini.client-presentation.v3\x00"
	LKGFileNameV3   = config.ClientPresentationV3FileName
)

// PublicKey returns a value copy so callers cannot mutate the production pin.
func PublicKey() [ed25519.PublicKeySize]byte {
	return [ed25519.PublicKeySize]byte{
		201, 195, 183, 162, 84, 196, 227, 88,
		41, 166, 68, 14, 140, 3, 142, 234,
		99, 178, 214, 35, 209, 69, 39, 189,
		254, 5, 248, 220, 242, 59, 45, 157,
	}
}
