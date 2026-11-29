package state

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"testing"

	"github.com/abenzerps/w8ro/internal/app"
)

func TestGatewayKeyEncodersPreserveCanonicalBytesAndOwnership(t *testing.T) {
	for _, size := range []int{16, 31, 32, 33, 63, 64} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			value := bytes.Repeat([]byte("SENTINEL_GATEWAY_KEY_BYTES_"), 3)[:size]
			want := base64.RawURLEncoding.EncodeToString(value)
			key, err := app.NewPlatformGatewayKey(value)
			if err != nil {
				t.Fatal(err)
			}
			defer key.Dispose()
			encoded, err := encodeGatewayKey(key)
			if err != nil || encoded != want || key.Validate() != nil {
				t.Fatal("platform encoder changed canonical bytes or disposed its input")
			}
			decoded, err := decodeGatewayKey(encoded)
			if err != nil || !key.Equal(decoded) {
				t.Fatal("platform encoding did not round trip")
			}
			defer decoded.Dispose()
			if size < 32 {
				return
			}
			credential, err := app.NewManagementCredential(value)
			if err != nil {
				t.Fatal(err)
			}
			defer credential.Dispose()
			managementEncoded, err := encodeManagementGatewayKey(credential)
			if err != nil || managementEncoded != encoded || credential.Validate() != nil {
				t.Fatal("management encoder differs for the same bytes or disposed its input")
			}
			managementDecoded, err := decodeManagementGatewayKey(managementEncoded)
			if err != nil || !credential.Equal(managementDecoded) {
				t.Fatal("management encoding did not round trip")
			}
			defer managementDecoded.Dispose()
			if err := key.UseBytes(func(borrowed []byte) error {
				if !bytes.Equal(borrowed, value) {
					t.Fatal("platform encoder mutated input bytes")
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if err := credential.UseBytes(func(borrowed []byte) error {
				if !bytes.Equal(borrowed, value) {
					t.Fatal("management encoder mutated input bytes")
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestGatewayKeyEncodersRejectNilZeroAndDisposedValues(t *testing.T) {
	disposedKey, err := app.NewPlatformGatewayKey([]byte("SENTINEL_DISPOSED_GATEWAY_KEY_BYTES"))
	if err != nil {
		t.Fatal(err)
	}
	disposedKey.Dispose()
	disposedCredential, err := app.NewManagementCredential([]byte("SENTINEL_DISPOSED_GATEWAY_KEY_BYTES"))
	if err != nil {
		t.Fatal(err)
	}
	disposedCredential.Dispose()
	for _, test := range []struct {
		name   string
		encode func() (string, error)
	}{
		{"nil platform", func() (string, error) { return encodeGatewayKey(nil) }},
		{"zero platform", func() (string, error) { return encodeGatewayKey(&app.PlatformGatewayKey{}) }},
		{"disposed platform", func() (string, error) { return encodeGatewayKey(disposedKey) }},
		{"nil management", func() (string, error) { return encodeManagementGatewayKey(nil) }},
		{"zero management", func() (string, error) { return encodeManagementGatewayKey(&app.ManagementCredential{}) }},
		{"disposed management", func() (string, error) { return encodeManagementGatewayKey(disposedCredential) }},
	} {
		t.Run(test.name, func(t *testing.T) {
			encoded, err := test.encode()
			if encoded != "" || stateCode(err) != CodeStateInvalidValue || err.Error() != string(CodeStateInvalidValue) || errors.Unwrap(err) != nil {
				t.Fatalf("invalid key encoding error = %v, want an empty result and unwrapped invalid value", err)
			}
		})
	}
}
