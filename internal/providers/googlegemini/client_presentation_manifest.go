package googlegemini

import (
	"bytes"
	"crypto/ed25519"

	"github.com/abenzerps/w8ro/internal/providers/googlegemini/clientpresentationtrust"
)

const (
	maxClientPresentationManifestBytes        = clientpresentationtrust.ManifestMaxBytes
	clientPresentationSigningDomainV3         = clientpresentationtrust.SigningDomainV3
	clientPresentationManifestSchemaVersionV3 = clientpresentationtrust.ManifestSchemaVersionV3
	clientPresentationCompatibilityGenV3      = clientpresentationtrust.CompatibilityGenV3
)

type clientPresentationVerifier struct {
	publicKey ed25519.PublicKey
}

func newClientPresentationVerifier(publicKey []byte) (*clientPresentationVerifier, bool) {
	if len(publicKey) != ed25519.PublicKeySize {
		return nil, false
	}
	return &clientPresentationVerifier{publicKey: bytes.Clone(publicKey)}, true
}

type clientPresentationManifestV3DTO = clientpresentationtrust.ManifestV3DTO

type verifiedPersonalPresentationV3 struct {
	presentation personalPresentationV3
	canonical    string
}

func (verifier *clientPresentationVerifier) verifyV3(
	document []byte,
) (verifiedPersonalPresentationV3, bool) {
	if verifier == nil || len(verifier.publicKey) != ed25519.PublicKeySize {
		return verifiedPersonalPresentationV3{}, false
	}
	var publicKey [ed25519.PublicKeySize]byte
	copy(publicKey[:], verifier.publicKey)
	dto, canonical, ok := clientpresentationtrust.VerifyManifestV3(document, publicKey)
	if !ok {
		return verifiedPersonalPresentationV3{}, false
	}
	version, versionOK := parseClientVersion(dto.PersonalClientVersion)
	if !versionOK {
		return verifiedPersonalPresentationV3{}, false
	}
	return verifiedPersonalPresentationV3{
		presentation: personalPresentationV3{
			compatibilityGeneration: dto.CompatibilityGeneration,
			revision:                dto.Revision,
			issuedAtUnix:            dto.IssuedAtUnix,
			expiresAtUnix:           dto.ExpiresAtUnix,
			personalAPIVersion:      dto.PersonalAPIVersion,
			clientVersion:           version,
			clientChangelist:        dto.PersonalClientChangelist,
		},
		canonical: string(canonical),
	}, true
}
