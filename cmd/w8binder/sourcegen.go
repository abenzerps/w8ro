package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"go/format"
	"strconv"

	"github.com/abenzerps/w8ro/internal/providers"
)

func generateBoundProfileSource(artifact *profileArtifact) ([]byte, error) {
	profiles, err := artifact.decode()
	if err != nil {
		return nil, err
	}
	defer disposeProfiles(profiles)
	for attempt := 0; attempt < maxArtifactAttempts; attempt++ {
		var source bytes.Buffer
		source.WriteString("package main\n\nfunc boundProviderProfiles() []boundProviderProfile {\nreturn []boundProviderProfile{\n")
		for _, spec := range providers.Specs() {
			fmt.Fprintf(&source, "{Provider:%s, ProfileID:%s, ProfileVersion:%s, Values: []boundProviderValue{\n", strconv.Quote(spec.Provider), strconv.Quote(spec.ProfileID), strconv.Quote(spec.ProfileVersion))
			for _, required := range spec.Values {
				value := deterministicSourceEncoding(profiles, spec, required.Name, attempt)
				fmt.Fprintf(&source, "{Name:%s, Mask:[]byte{", strconv.Quote(required.Name))
				writeByteList(&source, value.Mask)
				source.WriteString("}, Cipher:[]byte{")
				writeByteList(&source, value.Cipher)
				source.WriteString("}},\n")
				clear(value.Mask)
				clear(value.Cipher)
			}
			source.WriteString("}},\n")
		}
		source.WriteString("}\n}\n")
		formatted, err := format.Source(source.Bytes())
		clear(source.Bytes())
		if err != nil {
			clear(formatted)
			return nil, errors.New(codeArtifactInvalid)
		}
		leaks, scanErr := countLiteralLeaks(profileLiterals(profiles), nil, formatted)
		if scanErr == nil && leaks == 0 {
			return formatted, nil
		}
		clear(formatted)
	}
	return nil, errors.New(codeArtifactInvalid)
}

// Deterministic length-delimited SHA-256 masks stay inside the compile seam.
// They are never projected into evidence or diagnostics.
func deterministicSourceEncoding(profiles map[string]*decodedProfile, spec providers.ProfileSpec, name string, attempt int) providers.EncodedProfileValue {
	value := profiles[spec.Provider].values[name]
	mask := make([]byte, len(value))
	for offset, block := 0, uint32(0); offset < len(mask); block++ {
		digest := sha256.New()
		field := func(value []byte) {
			var length [8]byte
			binary.BigEndian.PutUint64(length[:], uint64(len(value)))
			_, _ = digest.Write(length[:])
			_, _ = digest.Write(value)
		}
		for _, metadata := range []string{"w8binder-generated-source-mask-v1", spec.Provider, spec.ProfileID, spec.ProfileVersion, name} {
			field([]byte(metadata))
		}
		for _, required := range spec.Values {
			field([]byte(required.Name))
			field(profiles[spec.Provider].values[required.Name])
		}
		var counters [8]byte
		binary.BigEndian.PutUint32(counters[:4], uint32(attempt)) //nolint:gosec // The encoding retry index is bounded by maxArtifactAttempts before this conversion.
		binary.BigEndian.PutUint32(counters[4:], block)
		_, _ = digest.Write(counters[:])
		sum := digest.Sum(nil)
		offset += copy(mask[offset:], sum)
		clear(sum)
	}
	cipher := make([]byte, len(value))
	for i := range value {
		cipher[i] = mask[i] ^ value[i]
	}
	return providers.EncodedProfileValue{Name: name, Mask: mask, Cipher: cipher}
}

func writeByteList(source *bytes.Buffer, value []byte) {
	for index, item := range value {
		if index > 0 {
			source.WriteByte(',')
		}
		source.WriteString(strconv.Itoa(int(item)))
	}
}

func writeRejectionOverlay(path string) error {
	return writePrivateFile(path, []byte("package main\nfunc boundProviderProfiles() []boundProviderProfile { return w8binderProfileArtifactRejected }\n"), 0o600)
}
