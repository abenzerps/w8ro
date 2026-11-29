package state

import (
	"bytes"
	"testing"
)

func FuzzDecodeState(f *testing.F) {
	codec, err := NewCodec(&testResolver{codec: &testCredentialCodec{behavior: &testCodecBehavior{}}})
	if err != nil {
		f.Fatalf("NewCodec() error = %v", err)
	}
	f.Add([]byte(minimumStateDocument))
	f.Add([]byte(`{"schema_version":2,"revision":1,"accounts":[],"platform_credentials":[],"generic_api_keys":[{"key_id":"k1","name":"Key One","created_at":"2026-10-10T00:00:00Z","verifier":"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"}],"management_credential":{"gateway_key":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"}}`))
	f.Fuzz(func(t *testing.T, input []byte) {
		original := bytes.Clone(input)
		snapshot, decodeErr := codec.Decode(input)
		if !bytes.Equal(input, original) {
			t.Fatal("Decode mutated fuzz input")
		}
		if decodeErr != nil {
			code := stateCode(decodeErr)
			if code == "" || decodeErr.Error() != string(code) {
				t.Fatal("Decode returned an unsafe or unclassified error")
			}
			return
		}
		if err := snapshot.Validate(); err != nil {
			t.Fatal("successful Decode returned an invalid snapshot")
		}
		defer disposeSnapshotCredentials(&snapshot)
		if snapshot.SchemaVersion != 2 {
			if _, err := codec.Encode(snapshot); stateCode(err) != CodeStateInvalidValue {
				t.Fatalf("legacy schema %d Encode() error = %v, want %s", snapshot.SchemaVersion, err, CodeStateInvalidValue)
			}
			return
		}
		encoded, err := codec.Encode(snapshot)
		if err != nil {
			t.Fatal("successful Decode could not be canonically encoded")
		}
		second, err := codec.Decode(encoded)
		if err != nil || second.Validate() != nil {
			t.Fatal("canonical fuzz round-trip failed")
		}
		disposeSnapshotCredentials(&second)
	})
}
