package clientpresentationtrust

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"io"
	"strconv"
	"strings"
)

const (
	ManifestMaxBytes              = 4 * 1024
	ManifestSchemaVersionV3       = 3
	CompatibilityGenV3            = 3
	ClientVersionMaxBytes         = 62
	MinPlausibleUnixSeconds int64 = 1_700_000_000     // Nov 2023
	MaxPlausibleUnixSeconds int64 = 4_102_444_800     // Jan 2100
	MaxValidityDurationSecs int64 = 30 * 24 * 60 * 60 // 30 days
)

type ManifestV3DTO struct {
	SchemaVersion            uint64 `json:"schema_version"`
	CompatibilityGeneration  uint64 `json:"compatibility_generation"`
	Revision                 uint64 `json:"revision"`
	IssuedAtUnix             int64  `json:"issued_at_unix"`
	ExpiresAtUnix            int64  `json:"expires_at_unix"`
	PersonalAPIVersion       string `json:"personal_api_version"`
	PersonalClientVersion    string `json:"personal_client_version"`
	PersonalClientChangelist string `json:"personal_client_changelist"`
	Signature                string `json:"signature"`
}

type UnsignedManifestV3DTO struct {
	SchemaVersion            uint64 `json:"schema_version"`
	CompatibilityGeneration  uint64 `json:"compatibility_generation"`
	Revision                 uint64 `json:"revision"`
	IssuedAtUnix             int64  `json:"issued_at_unix"`
	ExpiresAtUnix            int64  `json:"expires_at_unix"`
	PersonalAPIVersion       string `json:"personal_api_version"`
	PersonalClientVersion    string `json:"personal_client_version"`
	PersonalClientChangelist string `json:"personal_client_changelist"`
}

func CanonicalJSON(value any) ([]byte, bool) {
	document, err := json.MarshalIndent(value, "", "  ")
	if err != nil || len(document)+1 > ManifestMaxBytes {
		return nil, false
	}
	return append(document, '\n'), true
}

func CanonicalUnsignedManifestV3(dto ManifestV3DTO) ([]byte, bool) {
	return CanonicalJSON(UnsignedManifestV3DTO{
		SchemaVersion:            dto.SchemaVersion,
		CompatibilityGeneration:  dto.CompatibilityGeneration,
		Revision:                 dto.Revision,
		IssuedAtUnix:             dto.IssuedAtUnix,
		ExpiresAtUnix:            dto.ExpiresAtUnix,
		PersonalAPIVersion:       dto.PersonalAPIVersion,
		PersonalClientVersion:    dto.PersonalClientVersion,
		PersonalClientChangelist: dto.PersonalClientChangelist,
	})
}

func ValidValidityWindow(issuedAt, expiresAt int64) bool {
	if issuedAt <= 0 || expiresAt <= 0 {
		return false
	}
	if issuedAt < MinPlausibleUnixSeconds || issuedAt > MaxPlausibleUnixSeconds {
		return false
	}
	if expiresAt < MinPlausibleUnixSeconds || expiresAt > MaxPlausibleUnixSeconds {
		return false
	}
	if issuedAt >= expiresAt {
		return false
	}
	duration := expiresAt - issuedAt
	if duration <= 0 || duration > MaxValidityDurationSecs {
		return false
	}
	return true
}

func ValidPersonalAPIVersion(value string) bool {
	// Bounded exact grammar: v[1-9][0-9]{0,2}internal
	if len(value) < 10 || len(value) > 12 {
		return false
	}
	if value[0] != 'v' || !strings.HasSuffix(value, "internal") {
		return false
	}
	digits := value[1 : len(value)-len("internal")]
	if len(digits) < 1 || len(digits) > 3 {
		return false
	}
	if digits[0] < '1' || digits[0] > '9' {
		return false
	}
	for i := 1; i < len(digits); i++ {
		if digits[i] < '0' || digits[i] > '9' {
			return false
		}
	}
	return true
}

func ValidClientVersion(value string) bool {
	if len(value) == 0 || len(value) > ClientVersionMaxBytes {
		return false
	}
	parts := strings.Split(value, ".")
	if len(parts) != 3 {
		return false
	}
	for _, part := range parts {
		if part == "" || len(part) > 1 && part[0] == '0' {
			return false
		}
		for index := range part {
			if part[index] < '0' || part[index] > '9' {
				return false
			}
		}
		if _, err := strconv.ParseUint(part, 10, 64); err != nil {
			return false
		}
	}
	return true
}

func ValidClientChangelist(value string) bool {
	if len(value) < 1 || len(value) > 19 || (len(value) > 1 && value[0] == '0') {
		return false
	}
	for i := range value {
		if value[i] < '0' || value[i] > '9' {
			return false
		}
	}
	_, err := strconv.ParseUint(value, 10, 64)
	return err == nil
}

func ScanManifestV3(document []byte) bool {
	decoder := json.NewDecoder(bytes.NewReader(document))
	decoder.UseNumber()
	token, err := decoder.Token()
	if err != nil || token != json.Delim('{') {
		return false
	}
	allowed := map[string]struct{}{
		"schema_version":             {},
		"compatibility_generation":   {},
		"revision":                   {},
		"issued_at_unix":             {},
		"expires_at_unix":            {},
		"personal_api_version":       {},
		"personal_client_version":    {},
		"personal_client_changelist": {},
		"signature":                  {},
	}
	seen := make(map[string]struct{}, len(allowed))
	for decoder.More() {
		if len(seen) >= len(allowed) {
			return false
		}
		keyToken, keyErr := decoder.Token()
		key, keyOK := keyToken.(string)
		if keyErr != nil || !keyOK {
			return false
		}
		if _, present := allowed[key]; !present {
			return false
		}
		if _, duplicate := seen[key]; duplicate {
			return false
		}
		seen[key] = struct{}{}
		value, valueErr := decoder.Token()
		if valueErr != nil {
			return false
		}
		if _, composite := value.(json.Delim); composite {
			return false
		}
	}
	closing, err := decoder.Token()
	if err != nil || closing != json.Delim('}') || len(seen) != len(allowed) {
		return false
	}
	_, err = decoder.Token()
	return err == io.EOF
}

// VerifyManifestV3 validates structure, schema fields, canonical encoding,
// strict base64 signature framing, and Ed25519 authenticity. Any pre-signature
// failure returns a zero DTO, nil canonical bytes, and false. When structure
// and encoding are valid but Ed25519 verification fails, it returns the parsed
// DTO, nil canonical bytes, and false so callers can distinguish key mismatch
// from malformed input.
func VerifyManifestV3(
	document []byte,
	publicKey [ed25519.PublicKeySize]byte,
) (ManifestV3DTO, []byte, bool) {
	if len(document) == 0 || len(document) > ManifestMaxBytes || !ScanManifestV3(document) {
		return ManifestV3DTO{}, nil, false
	}
	decoder := json.NewDecoder(bytes.NewReader(document))
	decoder.DisallowUnknownFields()
	var dto ManifestV3DTO
	if err := decoder.Decode(&dto); err != nil {
		return ManifestV3DTO{}, nil, false
	}
	var trailing any
	if decoder.Decode(&trailing) != io.EOF {
		return ManifestV3DTO{}, nil, false
	}
	canonical, ok := CanonicalJSON(dto)
	if !ok || !bytes.Equal(canonical, document) {
		return ManifestV3DTO{}, nil, false
	}
	if dto.SchemaVersion != ManifestSchemaVersionV3 ||
		dto.CompatibilityGeneration != CompatibilityGenV3 ||
		dto.Revision == 0 ||
		!ValidValidityWindow(dto.IssuedAtUnix, dto.ExpiresAtUnix) ||
		!ValidPersonalAPIVersion(dto.PersonalAPIVersion) ||
		!ValidClientVersion(dto.PersonalClientVersion) ||
		!ValidClientChangelist(dto.PersonalClientChangelist) {
		return ManifestV3DTO{}, nil, false
	}
	signature, err := base64.StdEncoding.Strict().DecodeString(dto.Signature)
	if err != nil || len(signature) != ed25519.SignatureSize ||
		base64.StdEncoding.EncodeToString(signature) != dto.Signature {
		return ManifestV3DTO{}, nil, false
	}
	unsigned, ok := CanonicalUnsignedManifestV3(dto)
	if !ok {
		return ManifestV3DTO{}, nil, false
	}
	message := make([]byte, 0, len(SigningDomainV3)+len(unsigned))
	message = append(message, SigningDomainV3...)
	message = append(message, unsigned...)
	verified := ed25519.Verify(publicKey[:], message, signature)
	clear(message)
	clear(signature)
	if !verified {
		return dto, nil, false
	}
	return dto, canonical, true
}
