package productchannel

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
)

// RestoreFloor restores a baseline from a trusted, filesystem-safe local LKG.
// It does not authenticate network input or produce a Verified document. Old
// baselines survive expiration and pin rotation, so signatures are not rechecked.
func RestoreFloor(raw []byte, expected string) (Floor, error) {
	invalid := errors.New("invalid stored channel")
	if len(raw) > maxDocumentBytes || (expected != "stable" && expected != "rc") {
		return Floor{}, invalid
	}
	var dto document
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&dto) != nil || !bytes.Equal(canonicalJSON(dto), raw) || !validDocument(dto, expected) {
		return Floor{}, invalid
	}
	signature, err := base64.StdEncoding.Strict().DecodeString(dto.Signature)
	if err != nil || len(signature) != ed25519.SignatureSize || base64.StdEncoding.EncodeToString(signature) != dto.Signature {
		return Floor{}, invalid
	}
	return Floor{sequence: dto.Sequence, version: dto.Version, digest: sha256.Sum256(raw)}, nil
}
