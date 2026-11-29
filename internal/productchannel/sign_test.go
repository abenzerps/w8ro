package productchannel

import (
	"bytes"
	"crypto/ed25519"
	"strings"
	"testing"
)

func signingFixture(t *testing.T) SigningInput {
	t.Helper()
	dto := fixtureDocument()
	verified := mustVerify(t, dto)
	darwin, _ := verified.Artifact("darwin-arm64")
	linux, _ := verified.Artifact("linux-amd64")
	return SigningInput{
		Channel: dto.Channel, Sequence: dto.Sequence, Issued: dto.Issued, Expires: dto.Expires,
		Version: dto.Version, MinimumVersion: dto.MinimumVersion, DarwinARM64: darwin, LinuxAMD64: linux,
		Notices: []string{}, NotesURL: dto.NotesURL,
	}
}

func TestSignUsesVerifierCanonicalEncodingAndDomain(t *testing.T) {
	key, _ := sentinelKey(sentinelTestSeedLabel)
	defer clear(key)
	before := bytes.Clone(key)
	defer clear(before)
	raw, err := Sign(signingFixture(t), key)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(raw, signed(fixtureDocument())) {
		t.Fatal("signer diverged from canonical fixture")
	}
	verified, reason := Verify(raw, "stable", Floor{}, testNow, testPins())
	if reason != "" || verified.Sequence() != 10 || (Verified{}).Sequence() != 0 {
		t.Fatal("signing roundtrip or sequence accessor failed")
	}
	if !bytes.Equal(key, before) {
		t.Fatal("signer modified the caller-owned key")
	}
}

func TestSignRejectsInvalidInputsWithoutPanicking(t *testing.T) {
	key, _ := sentinelKey(sentinelTestSeedLabel)
	defer clear(key)
	for _, name := range []string{"key", "channel", "sequence", "artifact", "notices", "size limit"} {
		t.Run(name, func(t *testing.T) {
			input, candidate := signingFixture(t), key
			switch name {
			case "key":
				candidate = make(ed25519.PrivateKey, 3)
			case "channel":
				input.Channel = "other"
			case "sequence":
				input.Sequence = 0
			case "artifact":
				input.LinuxAMD64.Size = 0
			case "notices":
				input.Notices = nil
			case "size limit":
				input.NotesURL = "https://w8ro.com/" + strings.Repeat("n", 17000)
			}
			if raw, err := Sign(input, candidate); err == nil || raw != nil {
				t.Fatal("invalid signing input accepted")
			}
		})
	}
}
