package googlegemini

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"strconv"
	"unicode/utf8"

	"github.com/abenzerps/w8ro/internal/core/accounts"
)

const (
	providerIDValue  = "google-gemini"
	personalKind     = "personal"
	personalScope    = "personal"
	personalProfile  = "antigravity-personal"
	profileVersion   = "53c9069f175f373fcaa32b2814508c0e569252b2:7f039227486c7294c3da93377c33030cef716dea"
	maxRefreshToken  = 65_536
	redactedValue    = "[REDACTED]"
	serializationErr = "sensitive_value_not_serializable"
)

type Credential struct {
	subject        accounts.ProviderIdentityKey
	profileID      string
	profileVersion string
	refreshToken   []byte
}

func NewCredential(
	kind accounts.AccountKind,
	subject accounts.ProviderIdentityKey,
	refreshToken []byte,
) (*Credential, error) {
	profileID, ok := profileForKind(kind)
	if !ok || subject.Validate() != nil || !validRefreshToken(refreshToken) {
		return nil, credentialError()
	}
	credential := &Credential{
		subject:        subject,
		profileID:      profileID,
		profileVersion: profileVersion,
		refreshToken:   bytes.Clone(refreshToken),
	}
	if credential.validateStored() != nil {
		credential.clear()
		return nil, credentialError()
	}
	return credential, nil
}

func (credential *Credential) Subject() accounts.ProviderIdentityKey {
	if credential == nil {
		return accounts.ProviderIdentityKey{}
	}
	return credential.subject
}

func (credential *Credential) ProfileID() string {
	if credential == nil {
		return ""
	}
	return credential.profileID
}

func (credential *Credential) ProfileVersion() string {
	if credential == nil {
		return ""
	}
	return credential.profileVersion
}

// Usable distinguishes a valid stored credential from one usable by this build.
func (credential *Credential) Usable() bool {
	return credential != nil && credential.validateStored() == nil && credential.profileVersion == profileVersion
}

func (credential *Credential) UseRefreshToken(callback func([]byte) error) error {
	if callback == nil {
		return credentialError()
	}
	return credential.withRefreshToken(func(value []byte) error {
		if callback(value) != nil {
			return callbackError{}
		}
		return nil
	})
}

func (credential *Credential) withRefreshToken(callback func([]byte) error) error {
	if !credential.Usable() || callback == nil {
		return credentialError()
	}
	temporary := bytes.Clone(credential.refreshToken)
	defer clear(temporary)
	return callback(temporary)
}

func (*Credential) String() string   { return redactedValue }
func (*Credential) GoString() string { return redactedValue }

func (*Credential) Format(state fmt.State, verb rune) {
	value := redactedValue
	if verb == 'q' {
		value = strconv.Quote(value)
	}
	_, _ = io.WriteString(state, value)
}

func (*Credential) MarshalJSON() ([]byte, error) {
	return nil, errors.New(serializationErr)
}

// Dispose releases the provider-owned refresh token. It is idempotent.
func (credential *Credential) Dispose() { credential.clear() }

func (credential *Credential) validateStored() error {
	if credential.validateStoredBase() != nil {
		return credentialError()
	}
	payload, err := marshalCredential(credential)
	clear(payload)
	if err != nil {
		return credentialError()
	}
	return nil
}

func (credential *Credential) validateStoredBase() error {
	if credential == nil || credential.subject.Validate() != nil ||
		!validRefreshToken(credential.refreshToken) {
		return credentialError()
	}
	if !validProfileVersion(credential.profileVersion) || credential.profileID != personalProfile {
		return credentialError()
	}
	return nil
}

func (credential *Credential) clear() {
	if credential == nil {
		return
	}
	clear(credential.refreshToken)
	credential.refreshToken = nil
}

func validRefreshToken(value []byte) bool {
	return len(value) > 0 && len(value) <= maxRefreshToken && utf8.Valid(value)
}

// profileForKind is the runtime kind mapping and is Personal-only: a legacy record
// has no runtime profile and is refused before any credential is materialized.
func profileForKind(kind accounts.AccountKind) (string, bool) {
	if kind.String() == personalKind {
		return personalProfile, true
	}
	return "", false
}

type safeCredentialError struct{}

func (safeCredentialError) Error() string { return "google_credential_invalid" }

func credentialError() error { return safeCredentialError{} }

type callbackError struct{}

func (callbackError) Error() string { return "refresh_token_callback_failed" }

func validProfileVersion(value string) bool {
	if len(value) == 0 || len(value) > 128 {
		return false
	}
	for index := range len(value) {
		ch := value[index]
		if !((ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9') || ch == ':' || ch == '.' || ch == '-') {
			return false
		}
	}
	return true
}
