package clientpresentationtrust

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"strings"
	"testing"
)

func testSigningKeyPair(seedByte byte) (ed25519.PrivateKey, [ed25519.PublicKeySize]byte) {
	privateKey := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{seedByte}, ed25519.SeedSize))
	var publicKey [ed25519.PublicKeySize]byte
	copy(publicKey[:], privateKey[ed25519.SeedSize:])
	return privateKey, publicKey
}

func signTestManifestV3(
	t *testing.T,
	dto ManifestV3DTO,
	privateKey ed25519.PrivateKey,
	domain string,
) (ManifestV3DTO, []byte) {
	t.Helper()
	unsigned, ok := CanonicalUnsignedManifestV3(dto)
	if !ok {
		t.Fatal("failed to marshal unsigned manifest")
	}
	message := append([]byte(domain), unsigned...)
	dto.Signature = base64.StdEncoding.EncodeToString(ed25519.Sign(privateKey, message))
	document, ok := CanonicalJSON(dto)
	if !ok {
		t.Fatal("failed to marshal signed manifest")
	}
	return dto, document
}

func TestVerifyManifestV3SemanticErrorDistinction(t *testing.T) {
	t.Parallel()

	priv, pub := testSigningKeyPair(0x11)
	_, otherPub := testSigningKeyPair(0x22)
	base := ManifestV3DTO{
		SchemaVersion:            ManifestSchemaVersionV3,
		CompatibilityGeneration:  CompatibilityGenV3,
		Revision:                 5,
		IssuedAtUnix:             1_750_000_000,
		ExpiresAtUnix:            1_750_000_000 + MaxValidityDurationSecs,
		PersonalAPIVersion:       "v1internal",
		PersonalClientVersion:    "1.5.9",
		PersonalClientChangelist: "1021519450",
	}
	wantDTO, validDoc := signTestManifestV3(t, base, priv, SigningDomainV3)

	gotDTO, canonical, ok := VerifyManifestV3(validDoc, pub)
	if !ok || gotDTO != wantDTO || !bytes.Equal(canonical, validDoc) {
		t.Fatalf("VerifyManifestV3(valid) = (%+v, len=%d, %v), want (%+v, exact, true)", gotDTO, len(canonical), ok, wantDTO)
	}

	// Wrong public key: structure and framing pass, Ed25519 fails -> (dto, nil, false).
	gotDTO, canonical, ok = VerifyManifestV3(validDoc, otherPub)
	if ok || canonical != nil || gotDTO != wantDTO {
		t.Fatalf("VerifyManifestV3(wrong key) = (%+v, %v, %v), want (%+v, nil, false)", gotDTO, canonical, ok, wantDTO)
	}

	// Corrupted signature byte with valid strict base64 framing -> (badDTO, nil, false).
	sigBytes, err := base64.StdEncoding.Strict().DecodeString(wantDTO.Signature)
	if err != nil {
		t.Fatal(err)
	}
	sigBytes[0] ^= 0x01
	badSigDTO := wantDTO
	badSigDTO.Signature = base64.StdEncoding.EncodeToString(sigBytes)
	badSigDoc, ok := CanonicalJSON(badSigDTO)
	if !ok {
		t.Fatal("failed to encode bad signature manifest")
	}
	gotDTO, canonical, ok = VerifyManifestV3(badSigDoc, pub)
	if ok || canonical != nil || gotDTO != badSigDTO {
		t.Fatalf("VerifyManifestV3(corrupted sig) = (%+v, %v, %v), want (%+v, nil, false)", gotDTO, canonical, ok, badSigDTO)
	}

	// Pre-signature failures (parse, canonical, schema, field, strict base64) -> (zero DTO, nil, false).
	unpaddedDTO := wantDTO
	unpaddedDTO.Signature = strings.TrimRight(wantDTO.Signature, "=")
	unpaddedDoc, ok := CanonicalJSON(unpaddedDTO)
	if !ok {
		t.Fatal("failed to encode unpadded signature manifest")
	}
	badSchema := base
	badSchema.SchemaVersion = 2
	_, badSchemaDoc := signTestManifestV3(t, badSchema, priv, SigningDomainV3)

	for name, doc := range map[string][]byte{
		"empty":         nil,
		"oversize":      bytes.Repeat([]byte(" "), ManifestMaxBytes+1),
		"noncanonical":  bytes.TrimSuffix(validDoc, []byte("\n")),
		"invalid-json":  []byte("{"),
		"schema-error":  badSchemaDoc,
		"unpadded-b64":  unpaddedDoc,
		"unknown-field": bytes.Replace(validDoc, []byte(`"revision": 5,`), []byte(`"revision": 5, "extra": 1,`), 1),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dto, canon, verified := VerifyManifestV3(doc, pub)
			if verified || canon != nil || dto != (ManifestV3DTO{}) {
				t.Fatalf("VerifyManifestV3(%s) = (%+v, %v, %v), want (zero, nil, false)", name, dto, canon, verified)
			}
		})
	}
}

func TestManifestValidatorsAndBounds(t *testing.T) {
	t.Parallel()

	if !ValidValidityWindow(MinPlausibleUnixSeconds, MinPlausibleUnixSeconds+MaxValidityDurationSecs) {
		t.Fatal("rejected valid maximum validity window")
	}
	if ValidValidityWindow(MinPlausibleUnixSeconds, MinPlausibleUnixSeconds+MaxValidityDurationSecs+1) {
		t.Fatal("accepted validity window exceeding 30 days")
	}
	if !ValidPersonalAPIVersion("v1internal") || !ValidPersonalAPIVersion("v999internal") ||
		ValidPersonalAPIVersion("v0internal") || ValidPersonalAPIVersion("v1000internal") {
		t.Fatal("unexpected ValidPersonalAPIVersion result")
	}
	maxPart := "18446744073709551615"
	exact62 := maxPart + "." + maxPart + "." + maxPart
	if len(exact62) != ClientVersionMaxBytes || !ValidClientVersion(exact62) || ValidClientVersion(exact62+"0") || ValidClientVersion("01.2.3") {
		t.Fatal("unexpected ValidClientVersion result")
	}
	if !ValidClientChangelist("0") || !ValidClientChangelist("9999999999999999999") ||
		ValidClientChangelist("01") || ValidClientChangelist("10000000000000000000") {
		t.Fatal("unexpected ValidClientChangelist result")
	}
}
