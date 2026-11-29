package gateway

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/abenzerps/w8ro/internal/app"
)

type containerWithCredentials struct {
	Creds GatewayCredentials
	Label string
}

func TestGatewayCredentials_RedactionAndJSON(t *testing.T) {
	t.Parallel()
	v, _ := app.NewGenericAPIKeyVerifierFromRaw([]byte("raw_secret_key_12345678901234567890"))
	mgmtSecret := []byte("management_secret_1234567890123456") // 34 bytes
	creds, err := NewGatewayCredentials(
		[][]byte{[]byte("platform_secret_1234567890")},
		[]app.GenericAPIKeyVerifier{v},
		mgmtSecret,
	)
	if err != nil {
		t.Fatalf("NewGatewayCredentials() error = %v", err)
	}
	defer creds.Dispose()

	// Redacted format strings
	for _, format := range []string{"%v", "%+v", "%#v", "%s", "%q"} {
		output := fmt.Sprintf(format, creds)
		if strings.Contains(output, "platform_secret") ||
			strings.Contains(output, "management_secret") ||
			strings.Contains(output, "raw_secret") {
			t.Fatalf("format %s leaked secret: %s", format, output)
		}
		if output != "[REDACTED]" && !strings.Contains(output, "[REDACTED]") {
			t.Fatalf("format %s did not output [REDACTED]: %s", format, output)
		}
	}

	// Nested formatting (slice and struct)
	nestedSlice := fmt.Sprintf("%v", []GatewayCredentials{creds})
	if !strings.Contains(nestedSlice, "[REDACTED]") || strings.Contains(nestedSlice, "management_secret") {
		t.Fatalf("nested slice leaked secret or missed [REDACTED]: %s", nestedSlice)
	}
	nestedStruct := fmt.Sprintf("%+v", containerWithCredentials{Creds: creds, Label: "test"})
	if !strings.Contains(nestedStruct, "[REDACTED]") || strings.Contains(nestedStruct, "management_secret") {
		t.Fatalf("nested struct leaked secret or missed [REDACTED]: %s", nestedStruct)
	}

	// Fail-closed JSON
	if _, err := json.Marshal(creds); err == nil {
		t.Fatal("expected json.Marshal(GatewayCredentials) to fail")
	}
	if _, err := json.Marshal(containerWithCredentials{Creds: creds, Label: "test"}); err == nil {
		t.Fatal("expected json.Marshal(containerWithCredentials) to fail")
	}
}

func TestGatewayCredentials_ValidationInvariants(t *testing.T) {
	t.Parallel()
	v, _ := app.NewGenericAPIKeyVerifierFromRaw([]byte("raw_secret_key_12345678901234567890"))
	validMgmt32 := bytes.Repeat([]byte("m"), 32)
	validMgmt64 := bytes.Repeat([]byte("m"), 64)
	shortMgmt31 := bytes.Repeat([]byte("m"), 31)

	validPlatformKey := []byte("platform_key_valid_1234567890")
	shortPlatformKey15 := []byte("0123456789abcde")
	oversizedPlatformKey65 := bytes.Repeat([]byte("p"), 65)
	zeroVerifier := app.GenericAPIKeyVerifier{}

	// Platform key length invariants (16..64 bytes)
	if _, err := NewGatewayCredentials([][]byte{[]byte("k")}, nil, validMgmt32); !errors.Is(err, ErrInvalidCredentials) {
		t.Errorf("expected ErrInvalidCredentials for 1-byte platform key, got %v", err)
	}
	if _, err := NewGatewayCredentials([][]byte{shortPlatformKey15}, nil, validMgmt32); !errors.Is(err, ErrInvalidCredentials) {
		t.Errorf("expected ErrInvalidCredentials for 15-byte platform key, got %v", err)
	}
	if _, err := NewGatewayCredentials([][]byte{oversizedPlatformKey65}, nil, validMgmt32); !errors.Is(err, ErrInvalidCredentials) {
		t.Errorf("expected ErrInvalidCredentials for 65-byte platform key, got %v", err)
	}

	// Nil unconfigured platform slot is allowed
	cNilSlot, err := NewGatewayCredentials([][]byte{nil, validPlatformKey}, nil, validMgmt32)
	if err != nil || cNilSlot.Validate() != nil {
		t.Errorf("valid credentials with unconfigured nil slot failed: %v", err)
	}
	cNilSlot.Dispose()

	// Management key and generic verifier invariants
	if _, err := NewGatewayCredentials([][]byte{validPlatformKey}, nil, nil); !errors.Is(err, ErrInvalidCredentials) {
		t.Errorf("expected ErrInvalidCredentials for nil management key, got %v", err)
	}
	if _, err := NewGatewayCredentials([][]byte{validPlatformKey}, nil, shortMgmt31); !errors.Is(err, ErrInvalidCredentials) {
		t.Errorf("expected ErrInvalidCredentials for 31-byte management key, got %v", err)
	}
	if _, err := NewGatewayCredentials([][]byte{validPlatformKey}, []app.GenericAPIKeyVerifier{zeroVerifier}, validMgmt32); !errors.Is(err, ErrInvalidCredentials) {
		t.Errorf("expected ErrInvalidCredentials for zero verifier, got %v", err)
	}
	c2a, err := NewGatewayCredentials([][]byte{validPlatformKey}, []app.GenericAPIKeyVerifier{v}, validMgmt32)
	if err != nil || c2a.Validate() != nil {
		t.Errorf("32-byte management key failed: %v", err)
	}
	c2a.Dispose()

	c2b, err := NewGatewayCredentials([][]byte{validPlatformKey}, []app.GenericAPIKeyVerifier{v}, validMgmt64)
	if err != nil || c2b.Validate() != nil {
		t.Errorf("64-byte management key failed: %v", err)
	}
	c2b.Dispose()
}

func TestGatewayCredentials_DisposalAndBorrowing(t *testing.T) {
	t.Parallel()
	platformKey := []byte("platform_secret_key_1234567890")
	mgmtKey := []byte("management_secret_key_1234567890") // 33 bytes
	v, _ := app.NewGenericAPIKeyVerifierFromRaw([]byte("raw_generic_key_12345678901234567890"))

	creds, err := NewGatewayCredentials(
		[][]byte{platformKey},
		[]app.GenericAPIKeyVerifier{v},
		mgmtKey,
	)
	if err != nil {
		t.Fatalf("NewGatewayCredentials() error = %v", err)
	}

	// UsePlatformKey
	platformBorrowCalled := false
	err = creds.UsePlatformKey(0, func(k []byte) error {
		platformBorrowCalled = true
		if !bytes.Equal(k, platformKey) {
			t.Errorf("borrowed platform key mismatch")
		}
		return nil
	})
	if err != nil || !platformBorrowCalled {
		t.Fatalf("UsePlatformKey() error = %v", err)
	}

	// Callback error wrapping ensures no secret leak in Error()
	err = creds.UseManagementKey(func(k []byte) error {
		return fmt.Errorf("sensitive error containing key: %s", string(k))
	})
	if !errors.Is(err, ErrCredentialCallbackFailed) {
		t.Fatalf("expected ErrCredentialCallbackFailed, got %v", err)
	}
	if strings.Contains(err.Error(), "management_secret") {
		t.Fatalf("callback error leaked borrowed secret bytes: %v", err)
	}

	// UseManagementKey
	mgmtBorrowCalled := false
	err = creds.UseManagementKey(func(k []byte) error {
		mgmtBorrowCalled = true
		if !bytes.Equal(k, mgmtKey) {
			t.Errorf("borrowed management key mismatch")
		}
		return nil
	})
	if err != nil || !mgmtBorrowCalled {
		t.Fatalf("UseManagementKey() error = %v", err)
	}

	// GenericVerifiers returns independent copy
	verifiers := creds.GenericVerifiers()
	if len(verifiers) != 1 {
		t.Fatalf("expected 1 verifier, got %d", len(verifiers))
	}
	verifiers[0] = app.GenericAPIKeyVerifier{} // mutate returned slice
	if len(creds.GenericVerifiers()) != 1 || !creds.GenericVerifiers()[0].Equal(v) {
		t.Error("internal generic verifiers slice was mutated through returned copy")
	}

	// Value copy before dispose
	credsCopy := creds

	// Dispose
	creds.Dispose()

	// Calling borrowing methods after dispose must fail closed
	if err := creds.UsePlatformKey(0, func([]byte) error { return nil }); !errors.Is(err, ErrCredentialsDisposed) {
		t.Fatalf("expected ErrCredentialsDisposed, got %v", err)
	}
	if err := creds.UseManagementKey(func([]byte) error { return nil }); !errors.Is(err, ErrCredentialsDisposed) {
		t.Fatalf("expected ErrCredentialsDisposed, got %v", err)
	}

	// Copy must also be disposed since they share the pointer wrapper
	if err := credsCopy.UsePlatformKey(0, func([]byte) error { return nil }); !errors.Is(err, ErrCredentialsDisposed) {
		t.Fatalf("expected ErrCredentialsDisposed on copy, got %v", err)
	}
}

func TestGatewayCredentials_ConcurrentDisposeAndBorrow(t *testing.T) {
	t.Parallel()
	v, _ := app.NewGenericAPIKeyVerifierFromRaw([]byte("raw_generic_key_12345678901234567890"))
	mgmtKey := bytes.Repeat([]byte("m"), 32)
	platformKey := []byte("platform_test_key_1234567890")

	creds, err := NewGatewayCredentials([][]byte{platformKey}, []app.GenericAPIKeyVerifier{v}, mgmtKey)
	if err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(alias GatewayCredentials) {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				_ = alias.UsePlatformKey(0, func(k []byte) error { return nil })
				_ = alias.UseManagementKey(func(k []byte) error { return nil })
				_ = alias.GenericVerifiers()
			}
		}(creds)
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		creds.Dispose()
	}()

	wg.Wait()
	if err := creds.Validate(); !errors.Is(err, ErrCredentialsDisposed) {
		t.Fatalf("expected ErrCredentialsDisposed after concurrent Dispose, got %v", err)
	}
}

func TestGatewayCredentials_CapacityEnforcement(t *testing.T) {
	t.Parallel()
	oversizedPlatforms := make([][]byte, maxGatewayKeySlots+1)
	for i := range oversizedPlatforms {
		oversizedPlatforms[i] = []byte("platform-key-valid-16b")
	}
	validMgmt32 := bytes.Repeat([]byte("m"), 32)
	_, err := NewGatewayCredentials(oversizedPlatforms, nil, validMgmt32)
	if !errors.Is(err, ErrCredentialsCapacity) {
		t.Fatalf("expected ErrCredentialsCapacity for platform keys, got %v", err)
	}

	oversizedVerifiers := make([]app.GenericAPIKeyVerifier, 65)
	_, err = NewGatewayCredentials(nil, oversizedVerifiers, validMgmt32)
	if !errors.Is(err, ErrCredentialsCapacity) {
		t.Fatalf("expected ErrCredentialsCapacity for generic verifiers, got %v", err)
	}

	oversizedMgmt := bytes.Repeat([]byte("m"), 65)
	_, err = NewGatewayCredentials(nil, nil, oversizedMgmt)
	if !errors.Is(err, ErrCredentialsCapacity) {
		t.Fatalf("expected ErrCredentialsCapacity for management key > 64, got %v", err)
	}
}

func TestGatewayCredentials_UninitializedSentinelIsDistinct(t *testing.T) {
	t.Parallel()
	if ErrCredentialsUninitialized == nil || ErrCredentialsUninitialized.Error() != "gateway_credentials_uninitialized" {
		t.Fatalf("ErrCredentialsUninitialized = %v, want gateway_credentials_uninitialized", ErrCredentialsUninitialized)
	}
	for _, other := range []error{
		ErrCredentialsDisposed,
		ErrCredentialsCapacity,
		ErrCredentialsNil,
		ErrInvalidCredentials,
		ErrCredentialCallbackFailed,
	} {
		if errors.Is(ErrCredentialsUninitialized, other) {
			t.Fatalf("ErrCredentialsUninitialized unexpectedly matches %v", other)
		}
	}
}
