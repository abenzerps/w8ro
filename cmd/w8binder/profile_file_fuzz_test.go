package main

import (
	"bytes"
	"testing"

	"github.com/abenzerps/w8ro/internal/providers"
)

func FuzzProfileFileDecoder(f *testing.F) {
	seed := sentinelProfileDocument(f)
	f.Add(seed)
	f.Add(bytes.Replace(seed, []byte(fileSentinelID), []byte(`\u0053ENTINEL_\"\\\/VALUE`), 1))
	f.Add([]byte(`{}`))
	f.Add([]byte(`{"schema_version":1,"values":{"client_id":"SENTINEL"}}`))
	f.Add(append(bytes.Clone(seed), '\n'))
	f.Add(bytes.Replace(seed, []byte(fileSentinelID), []byte{0xff}, 1))
	f.Add(bytes.Repeat([]byte("SENTINEL"), maxProfileFileBytes))
	spec := providers.Specs()[0]
	f.Fuzz(func(t *testing.T, document []byte) {
		profile, err := decodeProfileFile(document, spec.Provider+".json", spec)
		if err != nil {
			if profile != nil {
				profile.dispose()
				t.Fatal("rejected profile retained values")
			}
			if err.Error() != codeSourceInvalid {
				t.Fatal("decoder returned unsafe error")
			}
			return
		}
		defer profile.dispose()
		if len(document) > maxProfileFileBytes || len(profile.values) != len(spec.Values) {
			t.Fatal("accepted profile violates bounds")
		}
		for _, required := range spec.Values {
			value := profile.values[required.Name]
			if len(value) < required.MinBytes || len(value) > required.MaxBytes {
				t.Fatal("accepted value violates bounds")
			}
			for _, c := range value {
				if c < 0x21 || c > 0x7e {
					t.Fatal("accepted nonprintable value")
				}
			}
		}
	})
}
