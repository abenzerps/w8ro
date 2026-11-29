package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"

	"github.com/abenzerps/w8ro/internal/providers"
)

const (
	maxClientValueBytes = 4096
	maxArtifactBytes    = 32 << 10
	maxArtifactAttempts = 32
)

type profileArtifact struct {
	Profiles []providers.EncodedProfile `json:"profiles"`
}

func (artifact *profileArtifact) dispose() {
	if artifact != nil {
		for _, profile := range artifact.Profiles {
			for _, value := range profile.Values {
				clear(value.Mask)
				clear(value.Cipher)
			}
		}
	}
}

func encodeValue(value []byte, entropy io.Reader) (providers.EncodedProfileValue, error) {
	mask := make([]byte, len(value))
	if _, err := io.ReadFull(entropy, mask); err != nil {
		clear(mask)
		return providers.EncodedProfileValue{}, err
	}
	cipher := make([]byte, len(value))
	for index := range value {
		cipher[index] = mask[index] ^ value[index]
	}
	return providers.EncodedProfileValue{Mask: mask, Cipher: cipher}, nil
}

func newEncodedArtifact(profiles map[string]*decodedProfile, entropy io.Reader) (*profileArtifact, error) {
	if entropy == nil {
		return nil, errors.New(codeArtifactInvalid)
	}
	for attempt := 0; attempt < maxArtifactAttempts; attempt++ {
		artifact := &profileArtifact{}
		for _, spec := range providers.Specs() {
			profile := profiles[spec.Provider]
			if profile == nil {
				artifact.dispose()
				return nil, errors.New(codeArtifactInvalid)
			}
			row := providers.EncodedProfile{Provider: spec.Provider, ProfileID: spec.ProfileID, ProfileVersion: spec.ProfileVersion}
			artifact.Profiles = append(artifact.Profiles, row)
			current := &artifact.Profiles[len(artifact.Profiles)-1]
			for _, required := range spec.Values {
				encoded, err := encodeValue(profile.values[required.Name], entropy)
				if err != nil {
					artifact.dispose()
					return nil, errors.New(codeArtifactInvalid)
				}
				encoded.Name = required.Name
				current.Values = append(current.Values, encoded)
			}
		}
		payload, err := artifact.marshal()
		if err == nil {
			leaks, scanErr := countLiteralLeaks(profileLiterals(profiles), nil, payload)
			clear(payload)
			if scanErr == nil && leaks == 0 {
				return artifact, nil
			}
		}
		artifact.dispose()
	}
	return nil, errors.New(codeArtifactInvalid)
}

func (artifact *profileArtifact) decode() (profiles map[string]*decodedProfile, err error) {
	profiles = make(map[string]*decodedProfile)
	defer func() {
		if err != nil {
			disposeProfiles(profiles)
			profiles = nil
		}
	}()
	specs := providers.Specs()
	if artifact == nil || len(artifact.Profiles) != len(specs) {
		return nil, errors.New(codeArtifactInvalid)
	}
	for _, row := range artifact.Profiles {
		var spec *providers.ProfileSpec
		for i := range specs {
			if specs[i].Provider == row.Provider {
				spec = &specs[i]
				break
			}
		}
		if spec == nil || profiles[row.Provider] != nil || row.ProfileID != spec.ProfileID || row.ProfileVersion != spec.ProfileVersion || len(row.Values) != len(spec.Values) {
			return profiles, errors.New(codeArtifactInvalid)
		}
		profile := &decodedProfile{values: make(map[string][]byte)}
		profiles[row.Provider] = profile
		for _, encoded := range row.Values {
			var required *providers.ProfileValueSpec
			for i := range spec.Values {
				if spec.Values[i].Name == encoded.Name {
					required = &spec.Values[i]
					break
				}
			}
			if required == nil || profile.values[encoded.Name] != nil || len(encoded.Mask) != len(encoded.Cipher) || len(encoded.Mask) < required.MinBytes || len(encoded.Mask) > required.MaxBytes {
				return profiles, errors.New(codeArtifactInvalid)
			}
			value := make([]byte, len(encoded.Mask))
			profile.values[encoded.Name] = value
			for i := range value {
				value[i] = encoded.Mask[i] ^ encoded.Cipher[i]
				if value[i] < 0x21 || value[i] > 0x7e {
					return profiles, errors.New(codeArtifactInvalid)
				}
			}
		}
	}
	return profiles, nil
}

func (artifact *profileArtifact) marshal() ([]byte, error) {
	profiles, err := artifact.decode()
	if err != nil {
		return nil, err
	}
	defer disposeProfiles(profiles)
	payload, err := json.Marshal(artifact)
	if err != nil || len(payload) > maxArtifactBytes {
		clear(payload)
		return nil, errors.New(codeArtifactInvalid)
	}
	return payload, nil
}

func unmarshalArtifact(value []byte) (*profileArtifact, error) {
	if len(value) == 0 || len(value) > maxArtifactBytes {
		return nil, errors.New(codeArtifactInvalid)
	}
	artifact := &profileArtifact{}
	decoder := json.NewDecoder(bytes.NewReader(value))
	decoder.DisallowUnknownFields()
	if decoder.Decode(artifact) != nil || decoder.InputOffset() != int64(len(value)) {
		artifact.dispose()
		return nil, errors.New(codeArtifactInvalid)
	}
	canonical, marshalErr := json.Marshal(artifact)
	matches := marshalErr == nil && bytes.Equal(canonical, value)
	clear(canonical)
	if !matches {
		artifact.dispose()
		return nil, errors.New(codeArtifactInvalid)
	}
	profiles, err := artifact.decode()
	if err != nil {
		artifact.dispose()
		return nil, err
	}
	disposeProfiles(profiles)
	return artifact, nil
}

func readArtifactFile(path string) (*profileArtifact, error) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm() != 0o600 || info.Size() <= 0 || info.Size() > maxArtifactBytes {
		return nil, errors.New(codeArtifactInvalid)
	}
	value, err := os.ReadFile(path)
	if err != nil {
		return nil, errors.New(codeArtifactInvalid)
	}
	defer clear(value)
	return unmarshalArtifact(value)
}
