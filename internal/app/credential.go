package app

import (
	"bytes"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"io"
	"strconv"
	"sync"

	"github.com/abenzerps/w8ro/internal/core/accounts"
)

const redactedValue = "[REDACTED]"

const maxEncodedCredentialPayload = 65_536

type sensitiveValueNotSerializableError struct{}

func (sensitiveValueNotSerializableError) Error() string {
	return "sensitive_value_not_serializable"
}

type contractError struct {
	field string
	rule  string
}

func (e contractError) Error() string { return e.field + ": " + e.rule }

func invalidContract(field, rule string) error {
	return contractError{field: field, rule: rule}
}

// ProviderCredential is implemented by provider-owned concrete credentials.
// Implementations must redact every formatting surface and reject generic JSON.
type ProviderCredential interface {
	// Usable reports whether the stored credential can be used by this build.
	Usable() bool
	String() string
	GoString() string
	Format(fmt.State, rune)
	MarshalJSON() ([]byte, error)
	Dispose()
}

// ProviderCredentialUsable is the provider-neutral, fail-closed usability query.
// Storage validation remains the contextual codec's responsibility.
func ProviderCredentialUsable(credential ProviderCredential) (usable bool) {
	defer func() {
		if recover() != nil {
			usable = false
		}
	}()
	return !nilProviderCredential(credential) && credential.Usable()
}

type CredentialCodec interface {
	Encode(accounts.Account, ProviderCredential) (*EncodedCredential, error)
	Decode(accounts.Account, *EncodedCredential) (ProviderCredential, error)
	Validate(accounts.Account, ProviderCredential) error
}

type CredentialResolver interface {
	ResolveCredentialCodec(accounts.ProviderID) (CredentialCodec, error)
}

type EncodedCredential struct {
	version uint32
	payload []byte
}

func NewEncodedCredential(version uint32, payload []byte) (*EncodedCredential, error) {
	if version == 0 {
		return nil, invalidContract("credential_version", "must be at least one")
	}
	if len(payload) > maxEncodedCredentialPayload {
		return nil, invalidContract("credential_payload", "exceeds maximum length")
	}
	return &EncodedCredential{
		version: version,
		payload: bytes.Clone(payload),
	}, nil
}

func (credential *EncodedCredential) Version() uint32 {
	if credential == nil {
		return 0
	}
	return credential.version
}

func (credential *EncodedCredential) Validate() error {
	if credential == nil {
		return invalidContract("encoded_credential", "must not be nil")
	}
	if credential.version == 0 {
		return invalidContract("credential_version", "must be at least one")
	}
	if len(credential.payload) > maxEncodedCredentialPayload {
		return invalidContract("credential_payload", "exceeds maximum length")
	}
	return nil
}

func (credential *EncodedCredential) UsePayload(callback func([]byte) error) error {
	if err := credential.Validate(); err != nil {
		return err
	}
	if callback == nil {
		return invalidContract("payload_callback", "must not be nil")
	}
	temporary := bytes.Clone(credential.payload)
	defer clear(temporary)
	if err := callback(temporary); err != nil {
		return sensitiveCallbackError{cause: err}
	}
	return nil
}

// Dispose releases the credential's application-owned sensitive payload.
// It is safe to call repeatedly.
func (credential *EncodedCredential) Dispose() {
	if credential == nil {
		return
	}
	clear(credential.payload)
	credential.payload = nil
	credential.version = 0
}

func (*EncodedCredential) String() string   { return redactedValue }
func (*EncodedCredential) GoString() string { return redactedValue }

func (*EncodedCredential) Format(state fmt.State, verb rune) {
	formatRedacted(state, verb)
}

func (*EncodedCredential) MarshalJSON() ([]byte, error) {
	return nil, sensitiveValueNotSerializableError{}
}

type PlatformGatewayKey struct {
	mu    sync.Mutex
	value []byte
}

func NewPlatformGatewayKey(value []byte) (*PlatformGatewayKey, error) {
	if len(value) < 16 || len(value) > 64 {
		return nil, invalidContract("platform_gateway_key", "must contain 16 to 64 bytes")
	}
	return &PlatformGatewayKey{value: bytes.Clone(value)}, nil
}

func (key *PlatformGatewayKey) Validate() error {
	if key == nil {
		return invalidContract("platform_gateway_key", "must not be nil")
	}
	key.mu.Lock()
	defer key.mu.Unlock()
	if len(key.value) < 16 || len(key.value) > 64 {
		return invalidContract("platform_gateway_key", "must contain 16 to 64 bytes")
	}
	return nil
}

func (key *PlatformGatewayKey) UseBytes(callback func([]byte) error) error {
	if key == nil {
		return invalidContract("platform_gateway_key", "must not be nil")
	}
	if callback == nil {
		return invalidContract("key_callback", "must not be nil")
	}
	key.mu.Lock()
	if len(key.value) < 16 || len(key.value) > 64 {
		key.mu.Unlock()
		return invalidContract("platform_gateway_key", "must contain 16 to 64 bytes")
	}
	temporary := bytes.Clone(key.value)
	key.mu.Unlock()
	defer clear(temporary)
	if err := callback(temporary); err != nil {
		return sensitiveCallbackError{cause: err}
	}
	return nil
}

func (key *PlatformGatewayKey) Equal(other *PlatformGatewayKey) bool {
	left, leftOK := key.snapshot()
	right, rightOK := other.snapshot()
	defer clear(left)
	defer clear(right)
	if !leftOK || !rightOK {
		return false
	}
	leftDigest := sha256.Sum256(left)
	rightDigest := sha256.Sum256(right)
	return subtle.ConstantTimeCompare(leftDigest[:], rightDigest[:]) == 1
}

// Dispose releases the application-owned key bytes. It is concurrency-safe
// and idempotent; subsequent validation and borrowing fail closed.
func (key *PlatformGatewayKey) Dispose() {
	if key == nil {
		return
	}
	key.mu.Lock()
	clear(key.value)
	key.value = nil
	key.mu.Unlock()
}

func (key *PlatformGatewayKey) snapshot() ([]byte, bool) {
	if key == nil {
		return nil, false
	}
	key.mu.Lock()
	defer key.mu.Unlock()
	if len(key.value) < 16 || len(key.value) > 64 {
		return nil, false
	}
	return bytes.Clone(key.value), true
}

func (*PlatformGatewayKey) String() string   { return redactedValue }
func (*PlatformGatewayKey) GoString() string { return redactedValue }

func (*PlatformGatewayKey) Format(state fmt.State, verb rune) {
	formatRedacted(state, verb)
}

func (*PlatformGatewayKey) MarshalJSON() ([]byte, error) {
	return nil, sensitiveValueNotSerializableError{}
}

type sensitiveCallbackError struct{ cause error }

func (sensitiveCallbackError) Error() string { return "sensitive_value_callback_failed" }

func (err sensitiveCallbackError) Unwrap() error { return err.cause }

func formatRedacted(state fmt.State, verb rune) {
	value := redactedValue
	if verb == 'q' {
		value = strconv.Quote(value)
	}
	_, _ = io.WriteString(state, value)
}

type GenericAPIKeyVerifier struct {
	value [32]byte
}

func NewGenericAPIKeyVerifierFromRaw(rawKey []byte) (GenericAPIKeyVerifier, error) {
	if len(rawKey) < 16 || len(rawKey) > 256 {
		return GenericAPIKeyVerifier{}, invalidContract("generic_api_key", "must contain 16 to 256 bytes")
	}
	for _, b := range rawKey {
		if b > 127 {
			return GenericAPIKeyVerifier{}, invalidContract("generic_api_key", "must contain only ASCII bytes")
		}
	}
	return GenericAPIKeyVerifier{value: sha256.Sum256(rawKey)}, nil
}

func ParseGenericAPIKeyVerifierHex(value string) (GenericAPIKeyVerifier, error) {
	if len(value) != 64 {
		return GenericAPIKeyVerifier{}, invalidContract("generic_api_key_verifier", "must contain exactly 64 lowercase hex characters")
	}
	for i := 0; i < len(value); i++ {
		ch := value[i]
		if !((ch >= '0' && ch <= '9') || (ch >= 'a' && ch <= 'f')) {
			return GenericAPIKeyVerifier{}, invalidContract("generic_api_key_verifier", "must contain only lowercase hex characters")
		}
	}
	decoded, err := hex.DecodeString(value)
	if decoded != nil {
		defer clear(decoded)
	}
	if err != nil || len(decoded) != 32 {
		return GenericAPIKeyVerifier{}, invalidContract("generic_api_key_verifier", "invalid hex encoding")
	}
	var digest [32]byte
	copy(digest[:], decoded)
	return GenericAPIKeyVerifier{value: digest}, nil
}

func (v GenericAPIKeyVerifier) PersistedHex() string {
	return hex.EncodeToString(v.value[:])
}

func (v GenericAPIKeyVerifier) EqualRaw(rawKey []byte) bool {
	if len(rawKey) < 16 || len(rawKey) > 256 {
		return false
	}
	for _, b := range rawKey {
		if b > 127 {
			return false
		}
	}
	digest := sha256.Sum256(rawKey)
	return subtle.ConstantTimeCompare(v.value[:], digest[:]) == 1
}

func (v GenericAPIKeyVerifier) Equal(other GenericAPIKeyVerifier) bool {
	return subtle.ConstantTimeCompare(v.value[:], other.value[:]) == 1
}

func (v GenericAPIKeyVerifier) EqualDigest(providedDigest [32]byte) int {
	cmp := subtle.ConstantTimeCompare(v.value[:], providedDigest[:])
	var zeroDigest [32]byte
	isNonZero := 1 - subtle.ConstantTimeCompare(v.value[:], zeroDigest[:])
	return cmp & isNonZero
}

func (v GenericAPIKeyVerifier) Validate() error {
	if v.value == [32]byte{} {
		return invalidContract("generic_api_key_verifier", "must not be zero")
	}
	return nil
}

func (GenericAPIKeyVerifier) String() string   { return redactedValue }
func (GenericAPIKeyVerifier) GoString() string { return redactedValue }

func (GenericAPIKeyVerifier) Format(state fmt.State, verb rune) {
	formatRedacted(state, verb)
}

func (GenericAPIKeyVerifier) MarshalJSON() ([]byte, error) {
	return nil, sensitiveValueNotSerializableError{}
}

type managementSecret struct {
	mu    sync.Mutex
	value []byte
}

type ManagementCredential struct {
	secret *managementSecret
}

func NewManagementCredential(value []byte) (*ManagementCredential, error) {
	if len(value) < 32 || len(value) > 64 {
		return nil, invalidContract("management_credential", "must contain 32 to 64 bytes")
	}
	return &ManagementCredential{
		secret: &managementSecret{value: bytes.Clone(value)},
	}, nil
}

func (c *ManagementCredential) Validate() error {
	if c == nil || c.secret == nil {
		return invalidContract("management_credential", "must not be nil")
	}
	c.secret.mu.Lock()
	defer c.secret.mu.Unlock()
	if len(c.secret.value) == 0 {
		return invalidContract("management_credential", "disposed")
	}
	if len(c.secret.value) < 32 || len(c.secret.value) > 64 {
		return invalidContract("management_credential", "must contain 32 to 64 bytes")
	}
	return nil
}

func (c *ManagementCredential) UseBytes(callback func([]byte) error) error {
	if c == nil || c.secret == nil {
		return invalidContract("management_credential", "must not be nil")
	}
	if callback == nil {
		return invalidContract("credential_callback", "must not be nil")
	}
	c.secret.mu.Lock()
	if len(c.secret.value) < 32 || len(c.secret.value) > 64 {
		c.secret.mu.Unlock()
		return invalidContract("management_credential", "must contain 32 to 64 bytes")
	}
	temporary := bytes.Clone(c.secret.value)
	c.secret.mu.Unlock()
	defer clear(temporary)
	if err := callback(temporary); err != nil {
		return sensitiveCallbackError{cause: err}
	}
	return nil
}

func (c *ManagementCredential) Clone() (*ManagementCredential, error) {
	if c == nil || c.secret == nil {
		return nil, invalidContract("management_credential", "must not be nil")
	}
	c.secret.mu.Lock()
	defer c.secret.mu.Unlock()
	if len(c.secret.value) == 0 {
		return nil, invalidContract("management_credential", "disposed")
	}
	if len(c.secret.value) < 32 || len(c.secret.value) > 64 {
		return nil, invalidContract("management_credential", "must contain 32 to 64 bytes")
	}
	return &ManagementCredential{
		secret: &managementSecret{value: bytes.Clone(c.secret.value)},
	}, nil
}

func (c *ManagementCredential) Dispose() {
	if c == nil || c.secret == nil {
		return
	}
	c.secret.mu.Lock()
	defer c.secret.mu.Unlock()
	clear(c.secret.value)
	c.secret.value = nil
}

func (c *ManagementCredential) Equal(other *ManagementCredential) bool {
	if c == nil || other == nil {
		return c == nil && other == nil
	}
	left, leftOK := c.snapshot()
	right, rightOK := other.snapshot()
	defer clear(left)
	defer clear(right)
	if !leftOK || !rightOK {
		return false
	}
	leftDigest := sha256.Sum256(left)
	rightDigest := sha256.Sum256(right)
	return subtle.ConstantTimeCompare(leftDigest[:], rightDigest[:]) == 1
}

func (c *ManagementCredential) snapshot() ([]byte, bool) {
	if c == nil || c.secret == nil {
		return nil, false
	}
	c.secret.mu.Lock()
	defer c.secret.mu.Unlock()
	if len(c.secret.value) < 32 || len(c.secret.value) > 64 {
		return nil, false
	}
	return bytes.Clone(c.secret.value), true
}

func (ManagementCredential) String() string   { return redactedValue }
func (ManagementCredential) GoString() string { return redactedValue }

func (ManagementCredential) Format(state fmt.State, verb rune) {
	formatRedacted(state, verb)
}

func (ManagementCredential) MarshalJSON() ([]byte, error) {
	return nil, sensitiveValueNotSerializableError{}
}
