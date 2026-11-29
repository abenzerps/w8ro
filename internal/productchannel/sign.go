package productchannel

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"errors"
)

// SigningInput describes a channel for the offline owner signer. Timestamps are
// Unix seconds; the caller must verify the result against its current floor/time.
type SigningInput struct {
	Channel        string
	Sequence       uint64
	Issued         int64
	Expires        int64
	Version        string
	MinimumVersion string
	DarwinARM64    Artifact
	LinuxAMD64     Artifact
	Notices        []string
	NotesURL       string
}

// Sequence returns the verified sequence, or zero for an invalid zero value.
func (v Verified) Sequence() uint64 { return v.document.Sequence }

// Sign encodes and signs a structurally valid channel using the verifier's exact
// DTO, canonical encoding and domain. It does not retain or clear the caller's key.
// Trust-anchor membership, rollback and current time remain Verify's responsibility.
func Sign(input SigningInput, key ed25519.PrivateKey) ([]byte, error) {
	artifact := func(a Artifact) wireArtifact {
		return wireArtifact{URL: a.URL, SHA256: hex.EncodeToString(a.SHA256[:]), Size: a.Size}
	}
	dto := document{unsignedDocument: unsignedDocument{
		Schema: 1, Channel: input.Channel, Sequence: input.Sequence,
		Issued: input.Issued, Expires: input.Expires, Version: input.Version,
		MinimumVersion: input.MinimumVersion,
		Artifacts:      wireArtifacts{DarwinARM64: artifact(input.DarwinARM64), LinuxAMD64: artifact(input.LinuxAMD64)},
		Notices:        input.Notices, NotesURL: input.NotesURL,
	}}
	if len(key) != ed25519.PrivateKeySize || !validDocument(dto, input.Channel) ||
		(input.Channel != "stable" && input.Channel != "rc") {
		return nil, errors.New("invalid signing input")
	}
	message := append([]byte(signingDomain), canonicalJSON(dto.unsignedDocument)...)
	dto.Signature = base64.StdEncoding.EncodeToString(ed25519.Sign(key, message))
	raw := canonicalJSON(dto)
	if len(raw) > maxDocumentBytes {
		return nil, errors.New("channel exceeds size limit")
	}
	return raw, nil
}
