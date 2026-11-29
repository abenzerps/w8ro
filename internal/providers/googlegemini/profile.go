package googlegemini

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"strconv"
	"sync"

	"github.com/abenzerps/w8ro/internal/core/accounts"
)

const maxOAuthClientValueBytes = 4_096

// OAuthProfile is a cleanup-owned compatibility client profile. Client values
// are never exposed directly and are borrowed only through UseClientValues.
type OAuthProfile struct {
	mu           sync.Mutex
	kind         accounts.AccountKind
	profileID    string
	version      string
	clientID     []byte
	clientSecret []byte
}

func NewOAuthProfile(
	kind accounts.AccountKind,
	profileID string,
	version string,
	clientID []byte,
	clientSecret []byte,
) (*OAuthProfile, error) {
	value := &OAuthProfile{
		kind:         kind,
		profileID:    profileID,
		version:      version,
		clientID:     bytes.Clone(clientID),
		clientSecret: bytes.Clone(clientSecret),
	}
	if value.Validate() != nil {
		value.Dispose()
		return nil, profileError()
	}
	return value, nil
}

func (profile *OAuthProfile) Kind() accounts.AccountKind {
	if profile == nil {
		return accounts.AccountKind{}
	}
	return profile.kind
}

func (profile *OAuthProfile) ProfileID() string {
	if profile == nil {
		return ""
	}
	return profile.profileID
}

func (profile *OAuthProfile) Version() string {
	if profile == nil {
		return ""
	}
	return profile.version
}

func (profile *OAuthProfile) Validate() error {
	if profile == nil || profile.kind.Validate() != nil || profile.version != profileVersion {
		return profileError()
	}
	expectedID, ok := profileForKind(profile.kind)
	if !ok || profile.profileID != expectedID {
		return profileError()
	}
	profile.mu.Lock()
	defer profile.mu.Unlock()
	if !validOAuthClientValue(profile.clientID) || !validOAuthClientValue(profile.clientSecret) {
		return profileError()
	}
	return nil
}

func (profile *OAuthProfile) UseClientValues(
	callback func(clientID, clientSecret []byte) error,
) error {
	if profile == nil || callback == nil {
		return profileError()
	}
	profile.mu.Lock()
	if !validOAuthClientValue(profile.clientID) || !validOAuthClientValue(profile.clientSecret) {
		profile.mu.Unlock()
		return profileError()
	}
	clientID := bytes.Clone(profile.clientID)
	clientSecret := bytes.Clone(profile.clientSecret)
	profile.mu.Unlock()
	defer clear(clientID)
	defer clear(clientSecret)
	if callbackErr := callback(clientID, clientSecret); callbackErr != nil {
		return profileCallbackError{}
	}
	return nil
}

func (profile *OAuthProfile) clone() (*OAuthProfile, error) {
	if profile == nil {
		return nil, profileError()
	}
	var clone *OAuthProfile
	err := profile.UseClientValues(func(clientID, clientSecret []byte) error {
		var cloneErr error
		clone, cloneErr = NewOAuthProfile(
			profile.kind, profile.profileID, profile.version, clientID, clientSecret,
		)
		return cloneErr
	})
	if err != nil || clone == nil {
		return nil, profileError()
	}
	return clone, nil
}

func (profile *OAuthProfile) Dispose() {
	if profile == nil {
		return
	}
	profile.mu.Lock()
	clear(profile.clientID)
	clear(profile.clientSecret)
	profile.clientID = nil
	profile.clientSecret = nil
	profile.mu.Unlock()
}

func (*OAuthProfile) String() string   { return redactedValue }
func (*OAuthProfile) GoString() string { return redactedValue }

func (*OAuthProfile) Format(state fmt.State, verb rune) {
	value := redactedValue
	if verb == 'q' {
		value = strconv.Quote(value)
	}
	_, _ = io.WriteString(state, value)
}

func (*OAuthProfile) MarshalJSON() ([]byte, error) {
	return nil, errors.New(serializationErr)
}

// PersonalProfileBinding is the singular bound Personal OAuth profile used by the
// provider connector. It never mutates or disposes caller-owned profiles; it owns
// and cleans up only its own clone.
type PersonalProfileBinding struct {
	personal *OAuthProfile
}

func NewPersonalProfileBinding(profile *OAuthProfile) (*PersonalProfileBinding, error) {
	if profile == nil || profile.Validate() != nil || profile.kind.String() != personalKind {
		return nil, profileError()
	}
	clone, err := profile.clone()
	if err != nil {
		return nil, profileError()
	}
	binding := &PersonalProfileBinding{personal: clone}
	if binding.Validate() != nil {
		binding.Dispose()
		return nil, profileError()
	}
	return binding, nil
}

func (binding *PersonalProfileBinding) Validate() error {
	if binding == nil || binding.personal == nil || binding.personal.Validate() != nil ||
		binding.personal.kind.String() != personalKind {
		return profileError()
	}
	return nil
}

func (binding *PersonalProfileBinding) profile() (*OAuthProfile, error) {
	if binding.Validate() != nil {
		return nil, profileError()
	}
	return binding.personal, nil
}

func (binding *PersonalProfileBinding) clone() (*PersonalProfileBinding, error) {
	if binding == nil || binding.Validate() != nil {
		return nil, profileError()
	}
	return NewPersonalProfileBinding(binding.personal)
}

func (binding *PersonalProfileBinding) Dispose() {
	if binding == nil {
		return
	}
	binding.personal.Dispose()
	binding.personal = nil
}

func validPrintableASCII(value []byte) bool {
	for _, b := range value {
		if b < 0x21 || b > 0x7e {
			return false
		}
	}
	return true
}

func validOAuthClientValue(value []byte) bool {
	return len(value) > 0 && len(value) <= maxOAuthClientValueBytes && validPrintableASCII(value)
}

type safeProfileError struct{}

func (safeProfileError) Error() string { return "google_profile_invalid" }

func profileError() error { return safeProfileError{} }

type profileCallbackError struct{}

func (profileCallbackError) Error() string { return "google_profile_callback_failed" }
