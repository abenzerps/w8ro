// Package productchannel verifies signed product channels and makes update decisions.
// It performs no network, filesystem, or state operations.
package productchannel

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/url"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/abenzerps/w8ro/internal/semver"
)

const (
	maxDocumentBytes = 16 << 10
	maxArtifactBytes = 128 << 20
	signingDomain    = "w8ro.product-channel.v1\x00"
)

// Rejection is empty on success, or one of the closed channel rejection reasons.
type Rejection string

const (
	Invalid   Rejection = "invalid"
	Expired   Rejection = "expired"
	ClockSkew Rejection = "clock_skew"
)

// Floor is an opaque rollback baseline derived only from a verified document.
// Its zero value means no baseline. Persistence is owned by the caller.
type Floor struct {
	sequence uint64
	version  string
	digest   [sha256.Size]byte
}

type wireArtifact struct {
	URL    string `json:"url"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

type wireArtifacts struct {
	DarwinARM64 wireArtifact `json:"darwin-arm64"`
	LinuxAMD64  wireArtifact `json:"linux-amd64"`
}

type unsignedDocument struct {
	Schema         uint64        `json:"schema"`
	Channel        string        `json:"channel"`
	Sequence       uint64        `json:"sequence"`
	Issued         int64         `json:"issued"`
	Expires        int64         `json:"expires"`
	Version        string        `json:"version"`
	MinimumVersion string        `json:"minimum_version"`
	Artifacts      wireArtifacts `json:"artifacts"`
	Notices        []string      `json:"notices"`
	NotesURL       string        `json:"notes_url"`
}

type document struct {
	unsignedDocument
	Signature string `json:"signature"`
}

// Artifact is the signed artifact description for one supported platform.
type Artifact struct {
	URL    string
	SHA256 [sha256.Size]byte
	Size   int64
}

// Verified is an immutable verified channel value; its zero value is invalid.
type Verified struct {
	document  document
	canonical string
}

// Canonical returns a copy of the complete signed canonical document.
func (v Verified) Canonical() []byte { return []byte(v.canonical) }

// Floor returns the rollback baseline to persist after a successful apply.
func (v Verified) Floor() Floor {
	if v.canonical == "" {
		return Floor{}
	}
	return Floor{sequence: v.document.Sequence, version: v.document.Version, digest: sha256.Sum256([]byte(v.canonical))}
}

// Version returns the channel's release version.
func (v Verified) Version() string { return v.document.Version }

// MinimumVersion returns the advisory minimum release version.
func (v Verified) MinimumVersion() string { return v.document.MinimumVersion }

// Notices returns a copy of the signed notices.
func (v Verified) Notices() []string { return append([]string{}, v.document.Notices...) }

// NotesURL returns the signed release-notes URL.
func (v Verified) NotesURL() string { return v.document.NotesURL }

// Artifact returns the artifact for an exact supported platform.
func (v Verified) Artifact(platform string) (Artifact, bool) {
	if v.canonical == "" {
		return Artifact{}, false
	}
	var wire wireArtifact
	switch platform {
	case "darwin-arm64":
		wire = v.document.Artifacts.DarwinARM64
	case "linux-amd64":
		wire = v.document.Artifacts.LinuxAMD64
	default:
		return Artifact{}, false
	}
	digest, err := hex.DecodeString(wire.SHA256)
	if err != nil || len(digest) != sha256.Size {
		return Artifact{}, false
	}
	artifact := Artifact{URL: wire.URL, Size: wire.Size}
	copy(artifact.SHA256[:], digest)
	return artifact, true
}

func canonicalJSON(value any) []byte {
	// All callers use fixed DTOs with only JSON-encodable scalar fields.
	raw, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return nil
	}
	return append(raw, '\n')
}

// Verify accepts only a canonical, valid signed channel above its persistent floor.
// Expiration never resets the floor, and an old floor does not depend on current pins.
func Verify(raw []byte, expected string, floor Floor, now time.Time, pins [][32]byte) (Verified, Rejection) {
	if len(raw) > maxDocumentBytes || (expected != "stable" && expected != "rc") || len(pins) == 0 || len(pins) > 2 {
		return Verified{}, Invalid
	}
	if len(pins) == 2 && pins[0] == pins[1] {
		return Verified{}, Invalid
	}
	if floor != (Floor{}) && (floor.sequence == 0 || !semver.IsRelease(floor.version)) {
		return Verified{}, Invalid
	}
	var dto document
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&dto) != nil || !bytes.Equal(canonicalJSON(dto), raw) || !validDocument(dto, expected) {
		return Verified{}, Invalid
	}
	signature, err := base64.StdEncoding.Strict().DecodeString(dto.Signature)
	if err != nil || len(signature) != ed25519.SignatureSize || base64.StdEncoding.EncodeToString(signature) != dto.Signature {
		return Verified{}, Invalid
	}
	message := append([]byte(signingDomain), canonicalJSON(dto.unsignedDocument)...)
	signed := false
	for _, pin := range pins {
		if ed25519.Verify(ed25519.PublicKey(pin[:]), message, signature) {
			signed = true
			break
		}
	}
	if !signed {
		return Verified{}, Invalid
	}
	if floor != (Floor{}) {
		if dto.Sequence < floor.sequence || (dto.Sequence == floor.sequence && sha256.Sum256(raw) != floor.digest) {
			return Verified{}, Invalid
		}
		candidate, _ := semver.Parse(dto.Version)
		baseline, _ := semver.Parse(floor.version)
		if dto.Sequence > floor.sequence && semver.Compare(candidate, baseline) < 0 {
			return Verified{}, Invalid
		}
	}
	// With nonnegative timestamps and issued < expires, subtraction cannot overflow.
	// issued-300 is safe even at the minimum admitted issued value (zero).
	current := now.Unix()
	if dto.Issued-300 > current {
		return Verified{}, ClockSkew
	}
	if current >= dto.Expires {
		return Verified{}, Expired
	}
	return Verified{document: dto, canonical: string(raw)}, ""
}

func validDocument(dto document, expected string) bool {
	if dto.Schema != 1 || dto.Channel != expected || dto.Sequence == 0 || dto.Issued < 0 || dto.Expires <= dto.Issued || dto.Expires-dto.Issued > 30*24*60*60 {
		return false
	}
	if !semver.IsRelease(dto.Version) || !semver.IsRelease(dto.MinimumVersion) {
		return false
	}
	version, _ := semver.Parse(dto.Version)
	minimum, _ := semver.Parse(dto.MinimumVersion)
	if semver.Compare(minimum, version) > 0 {
		return false
	}
	if !validArtifact(dto.Artifacts.DarwinARM64, dto.Version) || !validArtifact(dto.Artifacts.LinuxAMD64, dto.Version) || !validHTTPS(dto.NotesURL) {
		return false
	}
	if dto.Notices == nil || len(dto.Notices) > 3 {
		return false
	}
	for _, notice := range dto.Notices {
		if !utf8.ValidString(notice) || utf8.RuneCountInString(notice) > 200 {
			return false
		}
		for _, r := range notice {
			if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == '\u2028' || r == '\u2029' {
				return false
			}
		}
	}
	return true
}

func validHTTPS(value string) bool {
	parsed, err := url.Parse(value)
	return err == nil && parsed.Scheme == "https" && parsed.Hostname() != "" && parsed.User == nil && parsed.Fragment == "" && !strings.Contains(value, "#") && parsed.Opaque == ""
}

func validArtifact(artifact wireArtifact, version string) bool {
	if !validHTTPS(artifact.URL) || artifact.Size < 1 || artifact.Size > maxArtifactBytes || len(artifact.SHA256) != 64 {
		return false
	}
	for _, c := range artifact.SHA256 {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	parsed, err := url.Parse(artifact.URL)
	if err != nil || parsed.RawQuery != "" || parsed.ForceQuery || parsed.RawPath != "" || strings.Contains(parsed.EscapedPath(), "%") {
		return false
	}
	found := false
	for _, segment := range strings.Split(parsed.Path, "/") {
		if segment == "." || segment == ".." {
			return false
		}
		if segment == version {
			found = true
		}
	}
	return found
}
