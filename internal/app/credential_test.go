package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
)

const credentialSentinel = "SENTINEL_PROVIDER_CREDENTIAL_DO_NOT_ECHO"

var (
	_ ProviderCredential = (*testProviderCredential)(nil)
	_ fmt.Stringer       = (*EncodedCredential)(nil)
	_ fmt.GoStringer     = (*EncodedCredential)(nil)
	_ fmt.Formatter      = (*EncodedCredential)(nil)
	_ json.Marshaler     = (*EncodedCredential)(nil)
	_ fmt.Stringer       = (*PlatformGatewayKey)(nil)
	_ fmt.GoStringer     = (*PlatformGatewayKey)(nil)
	_ fmt.Formatter      = (*PlatformGatewayKey)(nil)
	_ json.Marshaler     = (*PlatformGatewayKey)(nil)
)

type testProviderCredential struct{ secret []byte }

func (*testProviderCredential) String() string   { return redactedValue }
func (*testProviderCredential) GoString() string { return redactedValue }
func (*testProviderCredential) Format(state fmt.State, verb rune) {
	formatRedacted(state, verb)
}
func (*testProviderCredential) MarshalJSON() ([]byte, error) {
	return nil, sensitiveValueNotSerializableError{}
}
func (credential *testProviderCredential) Dispose() {
	if credential != nil {
		clear(credential.secret)
		credential.secret = nil
	}
}

func TestProviderCredentialRequiredFormattingContract(t *testing.T) {
	t.Parallel()
	credential := &testProviderCredential{secret: []byte(credentialSentinel)}
	assertRedactedFormatting(t, credential)
	assertJSONRejectedWithoutLeak(t, credential)
}

func TestEncodedCredentialOwnershipAndCallbackIsolation(t *testing.T) {
	t.Parallel()
	input := []byte(credentialSentinel)
	original := append([]byte(nil), input...)
	credential, err := NewEncodedCredential(1, input)
	if err != nil {
		t.Fatalf("NewEncodedCredential() error = %v", err)
	}
	input[0] ^= 0xff

	var retained []byte
	if err := credential.UsePayload(func(payload []byte) error {
		if !equalBytes(payload, original) {
			t.Fatal("constructor did not own an independent copy")
		}
		retained = payload
		payload[0] ^= 0xff
		return nil
	}); err != nil {
		t.Fatalf("UsePayload() error = %v", err)
	}
	if !allZero(retained) {
		t.Fatal("callback copy was not zeroed")
	}

	if err := credential.UsePayload(func(payload []byte) error {
		if !equalBytes(payload, original) {
			t.Fatal("callback mutation changed internal payload")
		}
		return nil
	}); err != nil {
		t.Fatalf("UsePayload() second error = %v", err)
	}
	if credential.Version() != 1 || credential.Validate() != nil {
		t.Fatal("valid credential metadata rejected")
	}
}

func TestEncodedCredentialVersionBounds(t *testing.T) {
	t.Parallel()
	if _, err := NewEncodedCredential(0, nil); err == nil {
		t.Fatal("zero credential version accepted")
	}
	credential, err := NewEncodedCredential(^uint32(0), nil)
	if err != nil || credential.Version() != ^uint32(0) || credential.Validate() != nil {
		t.Fatal("maximum credential version rejected")
	}
	zero := &EncodedCredential{}
	if zero.Validate() == nil {
		t.Fatal("zero value credential accepted")
	}
	var nilCredential *EncodedCredential
	mustNotPanic(t, func() {
		if nilCredential.Version() != 0 || nilCredential.Validate() == nil {
			t.Fatal("nil credential validation mismatch")
		}
		if err := nilCredential.UsePayload(func([]byte) error { return nil }); err == nil {
			t.Fatal("nil credential callback accepted")
		}
		assertRedactedFormatting(t, nilCredential)
		assertDirectJSONRejected(t, nilCredential)
	})
}

func TestSensitiveCallbackErrorIsSafeAndPreservesCause(t *testing.T) {
	t.Parallel()
	credential, err := NewEncodedCredential(1, []byte(credentialSentinel))
	if err != nil {
		t.Fatalf("NewEncodedCredential() error = %v", err)
	}
	cause := errors.New("callback failed: " + credentialSentinel)
	err = credential.UsePayload(func([]byte) error { return cause })
	assertSensitiveCallbackCause(t, err, cause)
	if err := credential.UsePayload(nil); err == nil {
		t.Fatal("nil callback accepted")
	}

	key, err := NewPlatformGatewayKey([]byte("0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	err = key.UseBytes(func([]byte) error { return cause })
	assertSensitiveCallbackCause(t, err, cause)
}

func TestEncodedCredentialDisposeIsIdempotent(t *testing.T) {
	t.Parallel()
	credential, err := NewEncodedCredential(1, []byte(credentialSentinel))
	if err != nil {
		t.Fatal(err)
	}
	credential.Dispose()
	credential.Dispose()
	if credential.Version() != 0 || credential.Validate() == nil ||
		credential.UsePayload(func([]byte) error { return nil }) == nil {
		t.Fatal("disposed encoded credential remained usable")
	}
	var nilCredential *EncodedCredential
	nilCredential.Dispose()
}

func TestEncodedCredentialRedactionAndJSONRejection(t *testing.T) {
	t.Parallel()
	credential, err := NewEncodedCredential(1, []byte(credentialSentinel))
	if err != nil {
		t.Fatalf("NewEncodedCredential() error = %v", err)
	}
	assertRedactedFormatting(t, credential)
	assertJSONRejectedWithoutLeak(t, credential)
}

func TestPlatformGatewayKeyBoundsAndOwnership(t *testing.T) {
	t.Parallel()
	for _, size := range []int{0, 15, 65} {
		if _, err := NewPlatformGatewayKey(make([]byte, size)); err == nil {
			t.Fatalf("key length %d accepted", size)
		}
	}
	for _, size := range []int{16, 64} {
		key, err := NewPlatformGatewayKey(bytesOf(size, byte(size)))
		if err != nil || key.Validate() != nil {
			t.Fatalf("key length %d rejected", size)
		}
	}

	input := []byte("0123456789abcdef")
	original := append([]byte(nil), input...)
	key, err := NewPlatformGatewayKey(input)
	if err != nil {
		t.Fatalf("NewPlatformGatewayKey() error = %v", err)
	}
	input[0] ^= 0xff
	var retained []byte
	if err := key.UseBytes(func(value []byte) error {
		if !equalBytes(value, original) {
			t.Fatal("constructor did not copy key input")
		}
		retained = value
		value[0] ^= 0xff
		return nil
	}); err != nil {
		t.Fatalf("UseBytes() error = %v", err)
	}
	if !allZero(retained) {
		t.Fatal("callback key copy was not zeroed")
	}
	if err := key.UseBytes(func(value []byte) error {
		if !equalBytes(value, original) {
			t.Fatal("callback mutation changed internal key")
		}
		return nil
	}); err != nil {
		t.Fatalf("UseBytes() second error = %v", err)
	}
	if err := key.UseBytes(nil); err == nil {
		t.Fatal("nil key callback accepted")
	}
}

func TestPlatformGatewayKeyEquality(t *testing.T) {
	t.Parallel()
	equalLeft, _ := NewPlatformGatewayKey([]byte("0123456789abcdef"))
	equalRight, _ := NewPlatformGatewayKey([]byte("0123456789abcdef"))
	unequal, _ := NewPlatformGatewayKey([]byte("fedcba9876543210"))
	differentLength, _ := NewPlatformGatewayKey([]byte("0123456789abcdef0"))
	if !equalLeft.Equal(equalRight) {
		t.Fatal("equal keys were not equal")
	}
	if equalLeft.Equal(unequal) || equalLeft.Equal(differentLength) {
		t.Fatal("unequal valid keys were equal")
	}
	var nilKey *PlatformGatewayKey
	if equalLeft.Equal(nilKey) || nilKey.Equal(equalLeft) || (&PlatformGatewayKey{}).Equal(equalLeft) {
		t.Fatal("nil or invalid key compared equal")
	}
}

func TestPlatformGatewayKeyRedactionJSONAndNilSafety(t *testing.T) {
	t.Parallel()
	key, err := NewPlatformGatewayKey([]byte("0123456789abcdef"))
	if err != nil {
		t.Fatalf("NewPlatformGatewayKey() error = %v", err)
	}
	assertRedactedFormatting(t, key)
	assertJSONRejectedWithoutLeak(t, key)
	var nilKey *PlatformGatewayKey
	mustNotPanic(t, func() {
		if nilKey.Validate() == nil || nilKey.UseBytes(func([]byte) error { return nil }) == nil {
			t.Fatal("nil key accepted")
		}
		assertRedactedFormatting(t, nilKey)
		assertDirectJSONRejected(t, nilKey)
	})
}

func TestPlatformGatewayKeyConcurrentDisposeIsIdempotentAndZeroesOwnedBytes(t *testing.T) {
	key, err := NewPlatformGatewayKey([]byte("SENTINEL_KEY_123"))
	if err != nil {
		t.Fatal(err)
	}
	retained := key.value
	var wait sync.WaitGroup
	for count := 0; count < 16; count++ {
		wait.Add(1)
		go func() {
			defer wait.Done()
			key.Dispose()
		}()
	}
	wait.Wait()
	if !allZero(retained) || key.Validate() == nil || key.UseBytes(func([]byte) error { return nil }) == nil ||
		key.Equal(key) {
		t.Fatal("disposed platform key remained present or retained non-zero bytes")
	}
	key.Dispose()
	var nilKey *PlatformGatewayKey
	nilKey.Dispose()
}

func assertRedactedFormatting(t *testing.T, value any) {
	t.Helper()
	tests := []struct {
		format string
		want   string
	}{
		{format: "%s", want: redactedValue},
		{format: "%v", want: redactedValue},
		{format: "%+v", want: redactedValue},
		{format: "%#v", want: redactedValue},
		{format: "%q", want: `"[REDACTED]"`},
		{format: "%x", want: redactedValue},
	}
	for _, test := range tests {
		got := fmt.Sprintf(test.format, value)
		if got != test.want {
			t.Fatalf("format %q = %q, want %q", test.format, got, test.want)
		}
		if strings.Contains(got, credentialSentinel) {
			t.Fatal("formatting leaked sentinel")
		}
	}
}

func assertSensitiveCallbackCause(t *testing.T, err, cause error) {
	t.Helper()
	if !errors.Is(err, cause) || errors.Unwrap(err) != cause {
		t.Fatal("callback cause was not preserved")
	}
	if err.Error() != "sensitive_value_callback_failed" || strings.Contains(err.Error(), credentialSentinel) ||
		strings.Contains(err.Error(), cause.Error()) {
		t.Fatal("callback error text was not safely classified")
	}
}

func assertJSONRejectedWithoutLeak(t *testing.T, value any) {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err == nil || encoded != nil {
		t.Fatal("generic JSON serialization succeeded")
	}
	if !strings.Contains(err.Error(), "sensitive_value_not_serializable") {
		t.Fatal("JSON error does not preserve the safe reason")
	}
	if strings.Contains(err.Error(), credentialSentinel) {
		t.Fatal("JSON error leaked sentinel")
	}
}

func assertDirectJSONRejected(t *testing.T, value json.Marshaler) {
	t.Helper()
	encoded, err := value.MarshalJSON()
	if err == nil || encoded != nil || err.Error() != "sensitive_value_not_serializable" {
		t.Fatal("direct generic JSON serialization did not fail safely")
	}
}

func bytesOf(size int, value byte) []byte {
	result := make([]byte, size)
	for index := range result {
		result[index] = value
	}
	return result
}

func equalBytes(left, right []byte) bool {
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		if left[index] != right[index] {
			return false
		}
	}
	return true
}

func allZero(value []byte) bool {
	for _, item := range value {
		if item != 0 {
			return false
		}
	}
	return true
}

func mustNotPanic(t *testing.T, action func()) {
	t.Helper()
	defer func() {
		if recovered := recover(); recovered != nil {
			t.Fatal("operation panicked")
		}
	}()
	action()
}

func (*testProviderCredential) Usable() bool { return true }

type usabilityCredential struct {
	ProviderCredential
	usable bool
	panics bool
}

func (credential *usabilityCredential) Usable() bool {
	if credential.panics {
		panic("SENTINEL_PRIVATE")
	}
	return credential.usable
}

func TestProviderCredentialUsableFailsClosed(t *testing.T) {
	var typedNil *usabilityCredential
	for _, credential := range []ProviderCredential{nil, typedNil, &usabilityCredential{}, &usabilityCredential{panics: true}} {
		if ProviderCredentialUsable(credential) {
			t.Fatal("unusable credential accepted")
		}
	}
	if !ProviderCredentialUsable(&usabilityCredential{usable: true}) {
		t.Fatal("usable credential rejected")
	}
}
