package googlegemini

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"

	"github.com/abenzerps/w8ro/internal/providers/googlegemini/clientpresentationtrust"
)

func TestClientPresentationManifestV3CanonicalSignatureRoundTrip(t *testing.T) {
	verifier, key := clientPresentationSigningFixture(t)
	document := signedClientPresentationManifestV3ForTest(t, key, 7, 1770000000, 1770086400, "v1internal", "1.2.3", "456")
	verified, ok := verifier.verifyV3(document)
	if !ok || verified.presentation.revision != 7 || verified.presentation.clientVersion.value != "1.2.3" || verified.presentation.clientChangelist != "456" || verified.canonical != string(document) {
		t.Fatalf("verified manifest = %#v/%t", verified, ok)
	}
	canonical := canonicalManifestV3ForTest(t, 3, 3, 7, 1770000000, 1770086400, "v1internal", "1.2.3", "456", manifestV3SignatureForTest(t, key, 7, 1770000000, 1770086400, "v1internal", "1.2.3", "456"))
	if !bytes.Equal(canonical, document) {
		t.Fatal("canonical manifest encoding is not stable")
	}
}

func TestClientPresentationManifestV3StrictRejections(t *testing.T) {
	verifier, key := clientPresentationSigningFixture(t)
	valid := signedClientPresentationManifestV3ForTest(t, key, 9, 1770000000, 1770086400, "v1internal", "1.2.3", "456")
	wrong, _ := clientPresentationSigningFixtureWithSeed(t, 0x55)
	if got, ok := wrong.verifyV3(valid); ok || got != (verifiedPersonalPresentationV3{}) {
		t.Fatalf("wrong verification key returned (%#v, %t), want (zero, false)", got, ok)
	}
	if bad, ok := newClientPresentationVerifier(make([]byte, ed25519.PublicKeySize-1)); ok || bad != nil {
		t.Fatal("invalid public key length accepted")
	}
	text := string(valid)
	for name, document := range map[string][]byte{
		"empty":             {},
		"negative revision": []byte(strings.Replace(text, `"revision": 9`, `"revision": -1`, 1)),
		"revision overflow": []byte(strings.Replace(text, `"revision": 9`, `"revision": 18446744073709551616`, 1)),
		"altered revision":  []byte(strings.Replace(text, `"revision": 9`, `"revision": 8`, 1)),
		"altered version":   []byte(strings.Replace(text, `"1.2.3"`, `"1.2.4"`, 1)),
		"version injection": canonicalManifestV3ForTest(t, 3, 3, 9, 1770000000, 1770086400, "v1internal", "1.2.3\r\nInjected", "456", ""),
		"version overflow":  canonicalManifestV3ForTest(t, 3, 3, 9, 1770000000, 1770086400, "v1internal", "1.2.18446744073709551616", "456", ""),
		"invalid base64":    canonicalManifestV3ForTest(t, 3, 3, 9, 1770000000, 1770086400, "v1internal", "1.2.3", "456", "%%%"),
		"short signature":   canonicalManifestV3ForTest(t, 3, 3, 9, 1770000000, 1770086400, "v1internal", "1.2.3", "456", base64.StdEncoding.EncodeToString([]byte("short"))),
	} {
		t.Run(name, func(t *testing.T) {
			if got, ok := verifier.verifyV3(document); ok || got != (verifiedPersonalPresentationV3{}) {
				t.Fatalf("invalid manifest returned (%#v, %t), want (zero, false)", got, ok)
			}
		})
	}
}

func TestClientPresentationManifestSignatureBase64MustBeCanonical(t *testing.T) {
	verifier, key := clientPresentationSigningFixture(t)
	signature := manifestV3SignatureForTest(t, key, 3, 1770000000, 1770086400, "v1internal", "1.2.3", "456")
	document := canonicalManifestV3ForTest(t, 3, 3, 3, 1770000000, 1770086400, "v1internal", "1.2.3", "456", strings.TrimRight(signature, "="))
	if _, ok := verifier.verifyV3(document); ok {
		t.Fatal("unpadded base64 signature accepted")
	}
}

func TestClientPresentationVerifierOwnsPublicKeyCopy(t *testing.T) {
	key := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{0x33}, ed25519.SeedSize))
	publicKey := bytes.Clone(key.Public().(ed25519.PublicKey))
	verifier, ok := newClientPresentationVerifier(publicKey)
	if !ok {
		t.Fatal("newClientPresentationVerifier failed")
	}
	clear(publicKey)
	document := signedClientPresentationManifestV3ForTest(t, key, 4, 1770000000, 1770086400, "v1internal", "1.2.3", "456")
	if _, ok := verifier.verifyV3(document); !ok {
		t.Fatal("caller public-key mutation changed verifier")
	}
}

func oldClientPresentationDomainForTest() string {
	return "w" + "8router.google-gemini.client-presentation.v3\x00"
}

func resignClientPresentationV3ForTest(t *testing.T, key ed25519.PrivateKey, document []byte, domain string) []byte {
	t.Helper()
	var dto clientPresentationManifestV3DTO
	if err := json.Unmarshal(document, &dto); err != nil {
		t.Fatal(err)
	}
	unsigned, ok := canonicalUnsignedClientPresentationV3Manifest(dto)
	if !ok {
		t.Fatal("canonical unsigned manifest failed")
	}
	dto.Signature = base64.StdEncoding.EncodeToString(ed25519.Sign(key, append([]byte(domain), unsigned...)))
	signed, ok := canonicalClientPresentationV3Manifest(dto)
	if !ok {
		t.Fatal("canonical signed manifest failed")
	}
	return signed
}

func clientPresentationSigningFixture(
	t *testing.T,
) (*clientPresentationVerifier, ed25519.PrivateKey) {
	t.Helper()
	return clientPresentationSigningFixtureWithSeed(t, 0x42)
}

func clientPresentationSigningFixtureWithSeed(
	t *testing.T,
	value byte,
) (*clientPresentationVerifier, ed25519.PrivateKey) {
	t.Helper()
	privateKey := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{value}, ed25519.SeedSize))
	verifier, ok := newClientPresentationVerifier(privateKey.Public().(ed25519.PublicKey))
	if !ok {
		t.Fatal("newClientPresentationVerifier failed")
	}
	return verifier, privateKey
}

func signedClientPresentationManifestV3ForTest(
	t *testing.T,
	privateKey ed25519.PrivateKey,
	revision uint64,
	issuedAt, expiresAt int64,
	apiVersion, version, changelist string,
) []byte {
	t.Helper()
	return canonicalManifestV3ForTest(
		t,
		clientPresentationManifestSchemaVersionV3,
		clientPresentationCompatibilityGenV3,
		revision,
		issuedAt,
		expiresAt,
		apiVersion,
		version,
		changelist,
		manifestV3SignatureForTest(t, privateKey, revision, issuedAt, expiresAt, apiVersion, version, changelist),
	)
}

func manifestV3SignatureForTest(
	t *testing.T,
	privateKey ed25519.PrivateKey,
	revision uint64,
	issuedAt, expiresAt int64,
	apiVersion, version, changelist string,
) string {
	t.Helper()
	dto := clientPresentationManifestV3DTO{
		SchemaVersion:            clientPresentationManifestSchemaVersionV3,
		CompatibilityGeneration:  clientPresentationCompatibilityGenV3,
		Revision:                 revision,
		IssuedAtUnix:             issuedAt,
		ExpiresAtUnix:            expiresAt,
		PersonalAPIVersion:       apiVersion,
		PersonalClientVersion:    version,
		PersonalClientChangelist: changelist,
	}
	unsigned, ok := canonicalUnsignedClientPresentationV3Manifest(dto)
	if !ok {
		t.Fatal("canonical unsigned v3 manifest failed")
	}
	message := append([]byte(clientPresentationSigningDomainV3), unsigned...)
	return base64.StdEncoding.EncodeToString(ed25519.Sign(privateKey, message))
}

func canonicalManifestV3ForTest(
	t *testing.T,
	schema, compatGen, revision uint64,
	issuedAt, expiresAt int64,
	apiVersion, version, changelist, signature string,
) []byte {
	t.Helper()
	document, ok := canonicalClientPresentationV3Manifest(clientPresentationManifestV3DTO{
		SchemaVersion:            schema,
		CompatibilityGeneration:  compatGen,
		Revision:                 revision,
		IssuedAtUnix:             issuedAt,
		ExpiresAtUnix:            expiresAt,
		PersonalAPIVersion:       apiVersion,
		PersonalClientVersion:    version,
		PersonalClientChangelist: changelist,
		Signature:                signature,
	})
	if !ok {
		t.Fatal("canonical v3 manifest failed")
	}
	return document
}

func canonicalClientPresentationV3Manifest(
	dto clientPresentationManifestV3DTO,
) ([]byte, bool) {
	return clientpresentationtrust.CanonicalJSON(dto)
}

func canonicalUnsignedClientPresentationV3Manifest(
	dto clientPresentationManifestV3DTO,
) ([]byte, bool) {
	return clientpresentationtrust.CanonicalUnsignedManifestV3(dto)
}
