package accounts

import (
	"crypto/sha256"
	"encoding/base64"
)

type ProviderIdentityKey struct{ value string }

func ParseProviderIdentityKey(value string) (ProviderIdentityKey, error) {
	if len(value) == 0 {
		return ProviderIdentityKey{}, invalid("provider_identity_key", "must not be empty")
	}
	if len(value) > 255 {
		return ProviderIdentityKey{}, invalid("provider_identity_key", "exceeds maximum length")
	}
	for index := 0; index < len(value); index++ {
		if value[index] < 0x21 || value[index] > 0x7e {
			return ProviderIdentityKey{}, invalid("provider_identity_key", "must contain only printable non-space ASCII")
		}
	}
	return ProviderIdentityKey{value: value}, nil
}

func (key ProviderIdentityKey) String() string { return key.value }

func (key ProviderIdentityKey) Validate() error {
	_, err := ParseProviderIdentityKey(key.value)
	return err
}

func DeriveAccountID(
	providerID ProviderID,
	kind AccountKind,
	identity ProviderIdentityKey,
	scope ScopeKey,
) (AccountID, error) {
	if err := providerID.Validate(); err != nil {
		return AccountID{}, err
	}
	if err := kind.Validate(); err != nil {
		return AccountID{}, err
	}
	if err := identity.Validate(); err != nil {
		return AccountID{}, err
	}
	if err := scope.Validate(); err != nil {
		return AccountID{}, err
	}

	hash := sha256.New()
	_, _ = hash.Write([]byte(providerID.String()))
	_, _ = hash.Write([]byte{0})
	_, _ = hash.Write([]byte(kind.String()))
	_, _ = hash.Write([]byte{0})
	_, _ = hash.Write([]byte(identity.String()))
	_, _ = hash.Write([]byte{0})
	_, _ = hash.Write([]byte(scope.String()))
	derived := "acct_" + base64.RawURLEncoding.EncodeToString(hash.Sum(nil))
	return ParseAccountID(derived)
}
