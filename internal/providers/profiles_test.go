package providers

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
)

func sentinelTable() []EncodedProfile {
	spec := Specs()[0]
	row := EncodedProfile{Provider: spec.Provider, ProfileID: spec.ProfileID, ProfileVersion: spec.ProfileVersion}
	for _, required := range spec.Values {
		value := []byte("SENTINEL_TABLE_" + required.Name)
		mask := bytes.Repeat([]byte{0x91}, len(value))
		cipher := make([]byte, len(value))
		for i := range value {
			cipher[i] = value[i] ^ mask[i]
		}
		row.Values = append(row.Values, EncodedProfileValue{Name: required.Name, Mask: mask, Cipher: cipher})
	}
	return []EncodedProfile{row}
}

func TestEncodedProfilesRequireExactSpecSetAndClearEveryBuffer(t *testing.T) {
	for _, test := range []struct {
		name   string
		mutate func([]EncodedProfile) []EncodedProfile
	}{
		{"valid", func(v []EncodedProfile) []EncodedProfile { return v }},
		{"missing-row", func(v []EncodedProfile) []EncodedProfile { return nil }},
		{"duplicate-row", func(v []EncodedProfile) []EncodedProfile { return append(v, v[0]) }},
		{"extra-row", func(v []EncodedProfile) []EncodedProfile {
			return append(v, EncodedProfile{Provider: "sentinel-extra"})
		}},
		{"provider", func(v []EncodedProfile) []EncodedProfile { v[0].Provider = "sentinel-unknown"; return v }},
		{"profile-id", func(v []EncodedProfile) []EncodedProfile { v[0].ProfileID = "sentinel-unknown"; return v }},
		{"version", func(v []EncodedProfile) []EncodedProfile { v[0].ProfileVersion = "sentinel-version"; return v }},
		{"missing-value", func(v []EncodedProfile) []EncodedProfile { v[0].Values = v[0].Values[:1]; return v }},
		{"extra-value", func(v []EncodedProfile) []EncodedProfile {
			v[0].Values = append(v[0].Values, EncodedProfileValue{Name: "sentinel-extra", Mask: []byte{1}, Cipher: []byte{2}})
			return v
		}},
		{"duplicate-value", func(v []EncodedProfile) []EncodedProfile { v[0].Values[1].Name = v[0].Values[0].Name; return v }},
		{"unknown-value", func(v []EncodedProfile) []EncodedProfile { v[0].Values[0].Name = "sentinel-unknown"; return v }},
		{"mask-length", func(v []EncodedProfile) []EncodedProfile { v[0].Values[0].Cipher = nil; return v }},
		{"empty-value", func(v []EncodedProfile) []EncodedProfile {
			v[0].Values[0].Mask = nil
			v[0].Values[0].Cipher = nil
			return v
		}},
		{"invalid-bytes", func(v []EncodedProfile) []EncodedProfile { v[0].Values[0].Cipher[0] = v[0].Values[0].Mask[0]; return v }},
	} {
		t.Run(test.name, func(t *testing.T) {
			table := test.mutate(sentinelTable())
			var borrowed [][]byte
			profiles, present := resolveProfiles(table, func(values []profileValues) (*BoundProfiles, error) {
				for _, profile := range values {
					for _, value := range profile.Values {
						borrowed = append(borrowed, value)
					}
				}
				return newBoundProfiles(values)
			})
			if test.name == "valid" {
				if !present || profiles.Validate() != nil {
					t.Fatal("valid table rejected")
				}
			} else if present || profiles != nil {
				t.Fatal("mismatched table partially accepted")
			}
			if profiles != nil {
				defer profiles.Dispose()
			}
			for _, value := range borrowed {
				if !bytes.Equal(value, make([]byte, len(value))) {
					t.Fatal("decoded bytes retained")
				}
			}
			for _, profile := range table {
				for _, value := range profile.Values {
					if !bytes.Equal(value.Mask, make([]byte, len(value.Mask))) || !bytes.Equal(value.Cipher, make([]byte, len(value.Cipher))) {
						t.Fatal("encoded bytes retained")
					}
				}
			}
		})
	}
}

func TestProfileConstructorFailureClearsDecodedValues(t *testing.T) {
	var borrowed [][]byte
	profiles, present := resolveProfiles(sentinelTable(), func(values []profileValues) (*BoundProfiles, error) {
		for _, profile := range values {
			for _, value := range profile.Values {
				borrowed = append(borrowed, value)
			}
		}
		return nil, errors.New("SENTINEL_PROVIDER_REJECTION")
	})
	if present || profiles != nil || len(borrowed) == 0 {
		t.Fatal("provider rejection was accepted or not exercised")
	}
	for _, value := range borrowed {
		if !bytes.Equal(value, make([]byte, len(value))) {
			t.Fatal("provider failure retained bytes")
		}
	}
}

func TestCatalogProfilesOpaqueAndCleanup(t *testing.T) {
	profiles, present := ResolveProfiles(sentinelTable())
	if !present {
		t.Fatal("sentinel table rejected")
	}
	for _, value := range []any{profiles, *profiles} {
		for _, format := range []string{"%v", "%+v", "%#v", "%s", "%q"} {
			if fmt.Sprintf(format, value) != "[REDACTED]" {
				t.Fatal("catalog profile formatting exposed values")
			}
		}
		if _, err := json.Marshal(value); err == nil {
			t.Fatal("catalog profile serialized")
		}
	}
	profiles.Dispose()
	profiles.Dispose()
	if profiles.Validate() == nil {
		t.Fatal("disposed catalog binding valid")
	}
}
