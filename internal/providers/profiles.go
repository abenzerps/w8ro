package providers

import (
	"errors"
	"fmt"
	"io"

	"github.com/abenzerps/w8ro/internal/providers/googlegemini"
)

// EncodedProfile is compile-time data, never a runtime configuration surface.
type EncodedProfile struct {
	Provider       string
	ProfileID      string
	ProfileVersion string
	Values         []EncodedProfileValue
}
type EncodedProfileValue struct {
	Name   string
	Mask   []byte
	Cipher []byte
}

// profileValues are borrowed only during validation and provider construction.
// newBoundProfiles never retains their buffers.
type profileValues struct {
	Provider       string
	ProfileID      string
	ProfileVersion string
	Values         map[string][]byte
}

// BoundProfiles owns validated provider bindings, without exposing concrete types.
type BoundProfiles struct{ google *googlegemini.BoundProfiles }

func profileError() error { return errors.New("provider_profiles_unavailable") }
func (profiles *BoundProfiles) Validate() error {
	if profiles == nil || profiles.google == nil {
		return profileError()
	}
	return profiles.google.Validate()
}
func (profiles *BoundProfiles) Dispose() {
	if profiles != nil {
		profiles.google.Dispose()
		profiles.google = nil
	}
}
func (BoundProfiles) String() string                 { return "[REDACTED]" }
func (BoundProfiles) GoString() string               { return "[REDACTED]" }
func (BoundProfiles) Format(state fmt.State, _ rune) { _, _ = io.WriteString(state, "[REDACTED]") }
func (BoundProfiles) MarshalJSON() ([]byte, error)   { return nil, profileError() }

// newBoundProfiles accepts the entire exact spec set or no bindings at all.
func newBoundProfiles(values []profileValues) (*BoundProfiles, error) {
	specs := Specs()
	if len(values) != len(specs) {
		return nil, profileError()
	}
	matched := make(map[string]profileValues, len(values))
	for _, value := range values {
		if _, exists := matched[value.Provider]; exists {
			return nil, profileError()
		}
		matched[value.Provider] = value
	}
	for _, spec := range specs {
		value, exists := matched[spec.Provider]
		if !exists || value.ProfileID != spec.ProfileID || value.ProfileVersion != spec.ProfileVersion || len(value.Values) != len(spec.Values) {
			return nil, profileError()
		}
		for _, required := range spec.Values {
			bytes, exists := value.Values[required.Name]
			if !exists || len(bytes) < required.MinBytes || len(bytes) > required.MaxBytes {
				return nil, profileError()
			}
			for _, b := range bytes {
				if b < 0x21 || b > 0x7e {
					return nil, profileError()
				}
			}
		}
	}
	// The explicit compile-time catalog is the only concrete dispatch point.
	googleSpec := googlegemini.CompatibilityProfileSpec()
	value := matched[googleSpec.Provider]
	google, err := googlegemini.NewBoundProfiles(value.ProfileID, value.ProfileVersion, value.Values)
	if err != nil {
		return nil, profileError()
	}
	return &BoundProfiles{google: google}, nil
}

func ResolveProfiles(table []EncodedProfile) (*BoundProfiles, bool) {
	return resolveProfiles(table, newBoundProfiles)
}

// This function is the sole owner of decoded buffers, on every return path.
// The per-call constructor seam lets tests observe their lifetime without globals.
func resolveProfiles(table []EncodedProfile, construct func([]profileValues) (*BoundProfiles, error)) (*BoundProfiles, bool) {
	var values []profileValues
	defer func() {
		for _, profile := range values {
			for _, value := range profile.Values {
				clear(value)
			}
		}
		for _, profile := range table {
			for _, value := range profile.Values {
				clear(value.Mask)
				clear(value.Cipher)
			}
		}
	}()
	if len(table) != len(Specs()) {
		return nil, false
	}
	for _, row := range table {
		profile := profileValues{Provider: row.Provider, ProfileID: row.ProfileID, ProfileVersion: row.ProfileVersion, Values: make(map[string][]byte)}
		values = append(values, profile)
		for _, encoded := range row.Values {
			if _, exists := profile.Values[encoded.Name]; exists || len(encoded.Mask) == 0 || len(encoded.Mask) != len(encoded.Cipher) || len(encoded.Mask) > 4096 {
				return nil, false
			}
			value := make([]byte, len(encoded.Mask))
			profile.Values[encoded.Name] = value
			for i := range value {
				value[i] = encoded.Mask[i] ^ encoded.Cipher[i]
			}
		}
	}
	profiles, err := construct(values)
	if err != nil || profiles.Validate() != nil {
		profiles.Dispose()
		return nil, false
	}
	return profiles, true
}
