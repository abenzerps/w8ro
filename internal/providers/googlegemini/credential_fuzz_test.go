package googlegemini

import (
	"testing"

	"github.com/abenzerps/w8ro/internal/app"
)

func FuzzDecodeCredential(f *testing.F) {
	f.Add([]byte(`{"subject":"subject-123","profile_id":"antigravity-personal","profile_version":"` + profileVersion + `","refresh_token":"SENTINEL_FUZZ_REFRESH_TOKEN"}`))
	f.Fuzz(func(t *testing.T, payload []byte) {
		encoded, err := app.NewEncodedCredential(credentialVersion, payload)
		if err != nil {
			return
		}
		defer encoded.Dispose()
		kind := mustKind(t, personalKind)
		subject := mustSubject(t, "subject-123")
		account := testAccount(t, kind, subject, personalScope)
		codec := NewCredentialCodec()
		decoded, err := codec.Decode(account, encoded)
		if err != nil {
			if err.Error() != "google_credential_invalid" {
				t.Fatal("Decode returned an unsafe error")
			}
			return
		}
		if codec.Validate(account, decoded) != nil {
			t.Fatal("successful Decode returned an invalid credential")
		}
		defer decoded.Dispose()
		reencoded, err := codec.Encode(account, decoded)
		if err != nil {
			t.Fatal("successful Decode could not be encoded")
		}
		defer reencoded.Dispose()
		second, err := codec.Decode(account, reencoded)
		if err != nil || codec.Validate(account, second) != nil {
			t.Fatal("canonical credential round-trip failed")
		}
		second.Dispose()
	})
}
