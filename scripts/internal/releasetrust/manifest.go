package releasetrust

import (
	"crypto/ed25519"

	"github.com/abenzerps/w8ro/internal/providers/googlegemini/clientpresentationtrust"
)

type ManifestV3DTO = clientpresentationtrust.ManifestV3DTO

type UnsignedManifestV3DTO = clientpresentationtrust.UnsignedManifestV3DTO

func CanonicalJSON(value any) ([]byte, bool) {
	return clientpresentationtrust.CanonicalJSON(value)
}

func ValidVersion(value string) bool {
	return clientpresentationtrust.ValidClientVersion(value)
}

func ValidValidityWindow(issuedAt, expiresAt int64) bool {
	return clientpresentationtrust.ValidValidityWindow(issuedAt, expiresAt)
}

func ValidPersonalAPIVersion(value string) bool {
	return clientpresentationtrust.ValidPersonalAPIVersion(value)
}

func ValidChangelist(value string) bool {
	return clientpresentationtrust.ValidClientChangelist(value)
}

func ScanManifestV3(document []byte) bool {
	return clientpresentationtrust.ScanManifestV3(document)
}

func VerifyManifestV3(document []byte, publicKey [ed25519.PublicKeySize]byte) (ManifestV3DTO, bool) {
	dto, _, verified := clientpresentationtrust.VerifyManifestV3(document, publicKey)
	return dto, verified
}
