package releasetrust

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
)

// Independent contract literals ensure production constant mutations cannot go
// unnoticed by tests sharing the same symbols.
const (
	testSigningDomainV3      = "w8ro.google-gemini.client-presentation.v3\x00"
	testManifestMaxBytes     = 4096
	testVersionMaxBytes      = 62
	testMinPlausibleUnixSecs = 1_700_000_000
	testMaxPlausibleUnixSecs = 4_102_444_800
	testMaxValiditySecs      = 2_592_000 // 30 * 24 * 60 * 60
)

func testManifestSigningPair(seedByte byte) (ed25519.PrivateKey, [ed25519.PublicKeySize]byte) {
	seed := bytes.Repeat([]byte{seedByte}, ed25519.SeedSize)
	privateKey := ed25519.NewKeyFromSeed(seed)
	var publicKey [ed25519.PublicKeySize]byte
	copy(publicKey[:], privateKey[ed25519.SeedSize:])
	return privateKey, publicKey
}

func validUnsignedManifestV3() UnsignedManifestV3DTO {
	return UnsignedManifestV3DTO{
		SchemaVersion:            3,
		CompatibilityGeneration:  3,
		Revision:                 1,
		IssuedAtUnix:             1_750_000_000,
		ExpiresAtUnix:            1_750_000_000 + testMaxValiditySecs,
		PersonalAPIVersion:       "v1internal",
		PersonalClientVersion:    "1.2.3",
		PersonalClientChangelist: "123456789",
	}
}

func signManifestV3WithDomain(
	tb testing.TB,
	unsigned UnsignedManifestV3DTO,
	privateKey ed25519.PrivateKey,
	domain string,
) (ManifestV3DTO, []byte) {
	tb.Helper()
	payload, ok := CanonicalJSON(unsigned)
	if !ok {
		tb.Fatal("failed to marshal unsigned manifest")
	}
	message := append([]byte(domain), payload...)
	signature := ed25519.Sign(privateKey, message)
	dto := ManifestV3DTO{
		SchemaVersion:            unsigned.SchemaVersion,
		CompatibilityGeneration:  unsigned.CompatibilityGeneration,
		Revision:                 unsigned.Revision,
		IssuedAtUnix:             unsigned.IssuedAtUnix,
		ExpiresAtUnix:            unsigned.ExpiresAtUnix,
		PersonalAPIVersion:       unsigned.PersonalAPIVersion,
		PersonalClientVersion:    unsigned.PersonalClientVersion,
		PersonalClientChangelist: unsigned.PersonalClientChangelist,
		Signature:                base64.StdEncoding.EncodeToString(signature),
	}
	document, ok := CanonicalJSON(dto)
	if !ok {
		tb.Fatal("failed to marshal signed manifest")
	}
	return dto, document
}

func TestCanonicalJSONBoundaries(t *testing.T) {
	type payload struct {
		Value string `json:"value"`
	}
	// "{\n  \"value\": \"\"\n}\n" has 18 bytes; fill to exact 4096-byte limit.
	const overhead = len("{\n  \"value\": \"\"\n}\n")
	exact, ok := CanonicalJSON(payload{Value: strings.Repeat("a", testManifestMaxBytes-overhead)})
	if !ok || len(exact) != testManifestMaxBytes || exact[len(exact)-1] != '\n' {
		t.Fatalf("CanonicalJSON(exact limit) ok=%v len=%d", ok, len(exact))
	}
	if _, ok := CanonicalJSON(payload{Value: strings.Repeat("a", testManifestMaxBytes-overhead+1)}); ok {
		t.Fatal("CanonicalJSON accepted document exceeding 4096 bytes")
	}
	if _, ok := CanonicalJSON(make(chan int)); ok {
		t.Fatal("CanonicalJSON accepted unmarshalable value")
	}
}

func TestValidVersion(t *testing.T) {
	maxPart := "18446744073709551615" // MaxUint64 (20 digits); 20+1+20+1+20 == 62 bytes.
	exact62 := maxPart + "." + maxPart + "." + maxPart
	if len(exact62) != testVersionMaxBytes {
		t.Fatalf("expected length %d, got %d", testVersionMaxBytes, len(exact62))
	}
	cases := []struct {
		name  string
		value string
		want  bool
	}{
		{"zero", "0.0.0", true},
		{"standard", "1.2.3", true},
		{"exact-max-bytes", exact62, true},
		{"over-max-bytes", exact62 + "0", false},
		{"empty", "", false},
		{"two-parts", "1.2", false},
		{"four-parts", "1.2.3.4", false},
		{"empty-first", ".1.2", false},
		{"empty-middle", "1..2", false},
		{"empty-last", "1.2.", false},
		{"leading-zero-major", "01.2.3", false},
		{"leading-zero-minor", "1.02.3", false},
		{"leading-zero-patch", "1.2.03", false},
		{"v-prefix", "v1.2.3", false},
		{"prerelease-suffix", "1.2.3-rc.1", false},
		{"non-ascii-digit", "1.2.\u0663", false},
		{"uint64-overflow", "18446744073709551616.0.0", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ValidVersion(tc.value); got != tc.want {
				t.Fatalf("ValidVersion(%q) = %v, want %v", tc.value, got, tc.want)
			}
		})
	}
}

func TestValidValidityWindow(t *testing.T) {
	cases := []struct {
		name      string
		issuedAt  int64
		expiresAt int64
		want      bool
	}{
		{"min-boundary", testMinPlausibleUnixSecs, testMinPlausibleUnixSecs + 1, true},
		{"max-boundary", testMaxPlausibleUnixSecs - 1, testMaxPlausibleUnixSecs, true},
		{"exact-30d", testMinPlausibleUnixSecs, testMinPlausibleUnixSecs + testMaxValiditySecs, true},
		{"30d-plus-1s", testMinPlausibleUnixSecs, testMinPlausibleUnixSecs + testMaxValiditySecs + 1, false},
		{"equal-timestamps", testMinPlausibleUnixSecs, testMinPlausibleUnixSecs, false},
		{"issued-after-expires", testMinPlausibleUnixSecs + 10, testMinPlausibleUnixSecs + 5, false},
		{"issued-zero", 0, testMinPlausibleUnixSecs + 10, false},
		{"expires-zero", testMinPlausibleUnixSecs, 0, false},
		{"issued-negative", -1, testMinPlausibleUnixSecs + 10, false},
		{"issued-below-min", testMinPlausibleUnixSecs - 1, testMinPlausibleUnixSecs + 10, false},
		{"issued-above-max", testMaxPlausibleUnixSecs + 1, testMaxPlausibleUnixSecs + 2, false},
		{"expires-below-min", testMinPlausibleUnixSecs, testMinPlausibleUnixSecs - 1, false},
		{"expires-above-max", testMaxPlausibleUnixSecs, testMaxPlausibleUnixSecs + 1, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ValidValidityWindow(tc.issuedAt, tc.expiresAt); got != tc.want {
				t.Fatalf("ValidValidityWindow(%d, %d) = %v, want %v", tc.issuedAt, tc.expiresAt, got, tc.want)
			}
		})
	}
}

func TestValidPersonalAPIVersion(t *testing.T) {
	cases := []struct {
		name  string
		value string
		want  bool
	}{
		{"v1", "v1internal", true},
		{"v9", "v9internal", true},
		{"v10", "v10internal", true},
		{"v99", "v99internal", true},
		{"v100", "v100internal", true},
		{"v999", "v999internal", true},
		{"v0", "v0internal", false},
		{"leading-zero", "v01internal", false},
		{"v1000-too-long", "v1000internal", false},
		{"no-digits-too-short", "vinternal", false},
		{"uppercase-prefix", "V1internal", false},
		{"uppercase-suffix", "v1Internal", false},
		{"missing-v", "1internal", false},
		{"trailing-space", "v1internal ", false},
		{"non-digit-body", "v1xinternal", false},
		{"empty", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ValidPersonalAPIVersion(tc.value); got != tc.want {
				t.Fatalf("ValidPersonalAPIVersion(%q) = %v, want %v", tc.value, got, tc.want)
			}
		})
	}
}

func TestValidChangelist(t *testing.T) {
	cases := []struct {
		name  string
		value string
		want  bool
	}{
		{"zero", "0", true},
		{"single-digit", "7", true},
		{"nineteen-digits", "9999999999999999999", true},
		{"empty", "", false},
		{"double-zero", "00", false},
		{"leading-zero", "01", false},
		{"twenty-digits", "10000000000000000000", false},
		{"uint64-overflow", "18446744073709551616", false},
		{"negative", "-1", false},
		{"non-digit", "123a", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ValidChangelist(tc.value); got != tc.want {
				t.Fatalf("ValidChangelist(%q) = %v, want %v", tc.value, got, tc.want)
			}
		})
	}
}

func TestScanManifestV3(t *testing.T) {
	priv, _ := testManifestSigningPair(0x11)
	_, validDoc := signManifestV3WithDomain(t, validUnsignedManifestV3(), priv, testSigningDomainV3)
	if !ScanManifestV3(validDoc) {
		t.Fatal("ScanManifestV3 rejected valid manifest")
	}

	requiredKeys := []string{
		"schema_version",
		"compatibility_generation",
		"revision",
		"issued_at_unix",
		"expires_at_unix",
		"personal_api_version",
		"personal_client_version",
		"personal_client_changelist",
		"signature",
	}
	for _, key := range requiredKeys {
		t.Run("missing-"+key, func(t *testing.T) {
			var obj map[string]any
			if err := json.Unmarshal(validDoc, &obj); err != nil {
				t.Fatal(err)
			}
			delete(obj, key)
			raw, err := json.Marshal(obj)
			if err != nil {
				t.Fatal(err)
			}
			if ScanManifestV3(raw) {
				t.Fatalf("ScanManifestV3 accepted manifest missing %q", key)
			}
		})
	}

	cases := map[string][]byte{
		"empty":                  nil,
		"non-object-array":       []byte(`[]`),
		"non-object-string":      []byte(`"manifest"`),
		"non-object-number":      []byte(`123`),
		"non-object-null":        []byte(`null`),
		"duplicate-key":          bytes.Replace(validDoc, []byte(`"revision": 1,`), []byte(`"revision": 1, "revision": 2,`), 1),
		"duplicate-escaped-key":  bytes.Replace(validDoc, []byte(`"revision": 1,`), []byte(`"revision": 1, "revisio\u006e": 2,`), 1),
		"unknown-extra-key":      bytes.Replace(validDoc, []byte(`"revision": 1,`), []byte(`"revision": 1, "unexpected": true,`), 1),
		"unknown-replaced-key":   bytes.Replace(validDoc, []byte(`"signature":`), []byte(`"unknown":`), 1),
		"composite-object-value": bytes.Replace(validDoc, []byte(`"1.2.3"`), []byte(`{"nested":1}`), 1),
		"composite-array-value":  bytes.Replace(validDoc, []byte(`"1.2.3"`), []byte(`["1.2.3"]`), 1),
		"trailing-object":        append(bytes.Clone(validDoc), []byte("{}\n")...),
		"trailing-number":        append(bytes.Clone(validDoc), []byte("1\n")...),
		"truncated-json":         validDoc[:len(validDoc)/2],
	}
	for name, doc := range cases {
		t.Run(name, func(t *testing.T) {
			if ScanManifestV3(doc) {
				t.Fatalf("ScanManifestV3 accepted invalid input %q", name)
			}
		})
	}
}

func TestVerifyManifestV3(t *testing.T) {
	priv, pub := testManifestSigningPair(0x22)
	_, otherPub := testManifestSigningPair(0x33)
	wantDTO, validDoc := signManifestV3WithDomain(t, validUnsignedManifestV3(), priv, testSigningDomainV3)

	gotDTO, ok := VerifyManifestV3(validDoc, pub)
	if !ok || gotDTO != wantDTO {
		t.Fatalf("VerifyManifestV3(valid) = (%+v, %v), want (%+v, true)", gotDTO, ok, wantDTO)
	}

	// Wrong public key: structure and framing are valid so parsed DTO is returned with false.
	if gotDTO, ok := VerifyManifestV3(validDoc, otherPub); ok || gotDTO != wantDTO {
		t.Fatalf("VerifyManifestV3(wrong key) = (%+v, %v), want (%+v, false)", gotDTO, ok, wantDTO)
	}

	// Domain separation checks: structure and framing are valid so parsed DTO is returned with false.
	for name, domain := range map[string]string{
		"no-domain":       "",
		"missing-nul":     strings.TrimSuffix(testSigningDomainV3, "\x00"),
		"wrong-domain-v2": "w8ro.google-gemini.client-presentation.v2\x00",
	} {
		t.Run("domain-"+name, func(t *testing.T) {
			wrongDomainDTO, wrongDomainDoc := signManifestV3WithDomain(t, validUnsignedManifestV3(), priv, domain)
			if gotDTO, ok := VerifyManifestV3(wrongDomainDoc, pub); ok || gotDTO != wrongDomainDTO {
				t.Fatalf("VerifyManifestV3(domain %q) = (%+v, %v), want (%+v, false)", domain, gotDTO, ok, wrongDomainDTO)
			}
		})
	}

	// Corrupted signature byte: valid strict base64 framing returns parsed DTO with false.
	t.Run("corrupted-signature", func(t *testing.T) {
		sigBytes, err := base64.StdEncoding.Strict().DecodeString(wantDTO.Signature)
		if err != nil {
			t.Fatal(err)
		}
		sigBytes[0] ^= 0x01
		badDTO := wantDTO
		badDTO.Signature = base64.StdEncoding.EncodeToString(sigBytes)
		badDoc, ok := CanonicalJSON(badDTO)
		if !ok {
			t.Fatal("failed to marshal bad signature manifest")
		}
		if gotDTO, ok := VerifyManifestV3(badDoc, pub); ok || gotDTO != badDTO {
			t.Fatalf("VerifyManifestV3(corrupted signature) = (%+v, %v), want (%+v, false)", gotDTO, ok, badDTO)
		}
	})

	// Non-canonical formatting & key order checks return zero DTO with false.
	t.Run("non-canonical-compact", func(t *testing.T) {
		compact, err := json.Marshal(wantDTO)
		if err != nil {
			t.Fatal(err)
		}
		if gotDTO, ok := VerifyManifestV3(append(compact, '\n'), pub); ok || gotDTO != (ManifestV3DTO{}) {
			t.Fatalf("VerifyManifestV3(compact) = (%+v, %v), want (zero, false)", gotDTO, ok)
		}
	})
	t.Run("non-canonical-no-trailing-lf", func(t *testing.T) {
		if gotDTO, ok := VerifyManifestV3(bytes.TrimSuffix(validDoc, []byte("\n")), pub); ok || gotDTO != (ManifestV3DTO{}) {
			t.Fatalf("VerifyManifestV3(no-lf) = (%+v, %v), want (zero, false)", gotDTO, ok)
		}
	})
	t.Run("non-canonical-extra-whitespace", func(t *testing.T) {
		extra := bytes.Replace(validDoc, []byte(`"revision": 1`), []byte(`"revision":  1`), 1)
		if gotDTO, ok := VerifyManifestV3(extra, pub); ok || gotDTO != (ManifestV3DTO{}) {
			t.Fatalf("VerifyManifestV3(extra-ws) = (%+v, %v), want (zero, false)", gotDTO, ok)
		}
	})
	t.Run("non-canonical-reordered-keys", func(t *testing.T) {
		reordered := struct {
			CompatibilityGeneration  uint64 `json:"compatibility_generation"`
			SchemaVersion            uint64 `json:"schema_version"`
			Revision                 uint64 `json:"revision"`
			IssuedAtUnix             int64  `json:"issued_at_unix"`
			ExpiresAtUnix            int64  `json:"expires_at_unix"`
			PersonalAPIVersion       string `json:"personal_api_version"`
			PersonalClientVersion    string `json:"personal_client_version"`
			PersonalClientChangelist string `json:"personal_client_changelist"`
			Signature                string `json:"signature"`
		}{
			CompatibilityGeneration:  wantDTO.CompatibilityGeneration,
			SchemaVersion:            wantDTO.SchemaVersion,
			Revision:                 wantDTO.Revision,
			IssuedAtUnix:             wantDTO.IssuedAtUnix,
			ExpiresAtUnix:            wantDTO.ExpiresAtUnix,
			PersonalAPIVersion:       wantDTO.PersonalAPIVersion,
			PersonalClientVersion:    wantDTO.PersonalClientVersion,
			PersonalClientChangelist: wantDTO.PersonalClientChangelist,
			Signature:                wantDTO.Signature,
		}
		doc, ok := CanonicalJSON(reordered)
		if !ok {
			t.Fatal("failed to marshal reordered manifest")
		}
		if _, ok := VerifyManifestV3(doc, pub); ok {
			t.Fatal("VerifyManifestV3 accepted reordered JSON keys")
		}
	})

	// Strict base64 signature encoding checks.
	t.Run("strict-base64-rejections", func(t *testing.T) {
		rawSig, err := base64.StdEncoding.Strict().DecodeString(wantDTO.Signature)
		if err != nil {
			t.Fatal(err)
		}
		// Flip an unused padding bit in the final non-'=' character of a 64-byte base64 encoding.
		nonCanonicalPad := []byte(wantDTO.Signature)
		if nonCanonicalPad[85] == 'A' {
			nonCanonicalPad[85] = 'B'
		} else {
			nonCanonicalPad[85] = 'A'
		}
		sigCases := map[string]string{
			"unpadded":         strings.TrimRight(wantDTO.Signature, "="),
			"noncanonical-bit": string(nonCanonicalPad),
			"embedded-newline": wantDTO.Signature[:40] + "\n" + wantDTO.Signature[40:],
			"short-signature":  base64.StdEncoding.EncodeToString(rawSig[:ed25519.SignatureSize-1]),
			"long-signature":   base64.StdEncoding.EncodeToString(append(bytes.Clone(rawSig), 0x00)),
			"invalid-alphabet": "!" + wantDTO.Signature[1:],
		}
		for name, sig := range sigCases {
			t.Run(name, func(t *testing.T) {
				badDTO := wantDTO
				badDTO.Signature = sig
				badDoc, ok := CanonicalJSON(badDTO)
				if !ok {
					t.Fatal("failed to marshal test manifest")
				}
				if gotDTO, ok := VerifyManifestV3(badDoc, pub); ok || gotDTO != (ManifestV3DTO{}) {
					t.Fatalf("VerifyManifestV3(%s signature) = (%+v, %v), want (zero, false)", name, gotDTO, ok)
				}
			})
		}
	})

	// Semantic constraint rejections even when validly signed.
	semanticMutators := map[string]func(*UnsignedManifestV3DTO){
		"schema-v2":          func(u *UnsignedManifestV3DTO) { u.SchemaVersion = 2 },
		"schema-v4":          func(u *UnsignedManifestV3DTO) { u.SchemaVersion = 4 },
		"generation-2":       func(u *UnsignedManifestV3DTO) { u.CompatibilityGeneration = 2 },
		"generation-4":       func(u *UnsignedManifestV3DTO) { u.CompatibilityGeneration = 4 },
		"revision-zero":      func(u *UnsignedManifestV3DTO) { u.Revision = 0 },
		"invalid-window":     func(u *UnsignedManifestV3DTO) { u.ExpiresAtUnix = u.IssuedAtUnix + testMaxValiditySecs + 1 },
		"invalid-api":        func(u *UnsignedManifestV3DTO) { u.PersonalAPIVersion = "v0internal" },
		"invalid-version":    func(u *UnsignedManifestV3DTO) { u.PersonalClientVersion = "01.2.3" },
		"invalid-changelist": func(u *UnsignedManifestV3DTO) { u.PersonalClientChangelist = "01" },
	}
	for name, mutate := range semanticMutators {
		t.Run("semantic-"+name, func(t *testing.T) {
			u := validUnsignedManifestV3()
			mutate(&u)
			_, doc := signManifestV3WithDomain(t, u, priv, testSigningDomainV3)
			if gotDTO, ok := VerifyManifestV3(doc, pub); ok || gotDTO != (ManifestV3DTO{}) {
				t.Fatalf("VerifyManifestV3(%s) = (%+v, %v), want (zero, false)", name, gotDTO, ok)
			}
		})
	}

	// Size limits.
	if _, ok := VerifyManifestV3(nil, pub); ok {
		t.Fatal("VerifyManifestV3 accepted empty document")
	}
	if _, ok := VerifyManifestV3(bytes.Repeat([]byte(" "), testManifestMaxBytes+1), pub); ok {
		t.Fatal("VerifyManifestV3 accepted oversized document")
	}
}

func FuzzVerifyManifestV3(f *testing.F) {
	priv, pub := testManifestSigningPair(0x44)
	validDTO, validDoc := signManifestV3WithDomain(f, validUnsignedManifestV3(), priv, testSigningDomainV3)
	compact, err := json.Marshal(validDTO)
	if err != nil {
		f.Fatal(err)
	}
	sigBytes, err := base64.StdEncoding.Strict().DecodeString(validDTO.Signature)
	if err != nil {
		f.Fatal(err)
	}
	sigBytes[0] ^= 0xff
	badDTO := validDTO
	badDTO.Signature = base64.StdEncoding.EncodeToString(sigBytes)
	badSig, ok := CanonicalJSON(badDTO)
	if !ok {
		f.Fatal("failed to marshal bad-signature seed")
	}
	if _, ok := VerifyManifestV3(validDoc, pub); !ok {
		f.Fatal("valid seed manifest was rejected")
	}
	if _, ok := VerifyManifestV3(badSig, pub); ok {
		f.Fatal("bad-signature seed manifest was accepted")
	}

	f.Add(validDoc)
	f.Add(append(compact, '\n'))
	f.Add(badSig)
	f.Add([]byte("{}"))
	f.Add([]byte("[]"))
	f.Add([]byte(""))
	f.Add(bytes.Repeat([]byte("a"), testManifestMaxBytes+1))

	f.Fuzz(func(t *testing.T, data []byte) {
		dto, ok := VerifyManifestV3(data, pub)
		if !ok {
			return
		}
		if len(data) == 0 || len(data) > testManifestMaxBytes {
			t.Fatalf("accepted out-of-bounds manifest length %d", len(data))
		}
		if !ScanManifestV3(data) {
			t.Fatal("accepted manifest failed ScanManifestV3")
		}
		canonical, canonOK := CanonicalJSON(dto)
		if !canonOK || !bytes.Equal(canonical, data) {
			t.Fatal("accepted non-canonical manifest")
		}
		if dto.SchemaVersion != 3 ||
			dto.CompatibilityGeneration != 3 ||
			dto.Revision == 0 ||
			dto.IssuedAtUnix < testMinPlausibleUnixSecs ||
			dto.IssuedAtUnix > testMaxPlausibleUnixSecs ||
			dto.ExpiresAtUnix < testMinPlausibleUnixSecs ||
			dto.ExpiresAtUnix > testMaxPlausibleUnixSecs ||
			dto.ExpiresAtUnix <= dto.IssuedAtUnix ||
			dto.ExpiresAtUnix-dto.IssuedAtUnix > testMaxValiditySecs ||
			len(dto.PersonalClientVersion) > testVersionMaxBytes ||
			!ValidValidityWindow(dto.IssuedAtUnix, dto.ExpiresAtUnix) ||
			!ValidPersonalAPIVersion(dto.PersonalAPIVersion) ||
			!ValidVersion(dto.PersonalClientVersion) ||
			!ValidChangelist(dto.PersonalClientChangelist) {
			t.Fatalf("accepted manifest violated invariants: %+v", dto)
		}
	})
}
