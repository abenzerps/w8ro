package accounts

import (
	"fmt"
	"time"
	"unicode"
	"unicode/utf8"
)

type validationError struct {
	field string
	rule  string
}

func (e validationError) Error() string {
	return e.field + ": " + e.rule
}

func invalid(field, rule string) error {
	return validationError{field: field, rule: rule}
}

type AccountID struct{ value string }

func ParseAccountID(value string) (AccountID, error) {
	if err := validateBoundedASCIIID(value, 128, false); err != nil {
		return AccountID{}, invalid("account_id", err.Error())
	}
	return AccountID{value: value}, nil
}

func (id AccountID) String() string { return id.value }

func (id AccountID) Validate() error {
	_, err := ParseAccountID(id.value)
	return err
}

type ProviderID struct{ value string }

func ParseProviderID(value string) (ProviderID, error) {
	if err := validateBoundedASCIIID(value, 64, true); err != nil {
		return ProviderID{}, invalid("provider_id", err.Error())
	}
	return ProviderID{value: value}, nil
}

func (id ProviderID) String() string { return id.value }

func (id ProviderID) Validate() error {
	_, err := ParseProviderID(id.value)
	return err
}

type AccountKind struct{ value string }

func ParseAccountKind(value string) (AccountKind, error) {
	if err := validateBoundedASCIIID(value, 64, true); err != nil {
		return AccountKind{}, invalid("account_kind", err.Error())
	}
	return AccountKind{value: value}, nil
}

func (kind AccountKind) String() string { return kind.value }

func (kind AccountKind) Validate() error {
	_, err := ParseAccountKind(kind.value)
	return err
}

type ScopeKey struct{ value string }

func ParseScopeKey(value string) (ScopeKey, error) {
	if err := validateBoundedASCIIID(value, 256, false); err != nil {
		return ScopeKey{}, invalid("scope_key", err.Error())
	}
	return ScopeKey{value: value}, nil
}

func (key ScopeKey) String() string { return key.value }

func (key ScopeKey) Validate() error {
	_, err := ParseScopeKey(key.value)
	return err
}

func validateBoundedASCIIID(value string, maximum int, lowercase bool) error {
	if len(value) == 0 {
		return fmt.Errorf("must not be empty")
	}
	if len(value) > maximum {
		return fmt.Errorf("exceeds maximum length")
	}
	for index := 0; index < len(value); index++ {
		character := value[index]
		if character > unicode.MaxASCII {
			return fmt.Errorf("must contain only ASCII characters")
		}
		if index == 0 {
			if lowercase {
				if character < 'a' || character > 'z' {
					return fmt.Errorf("has invalid first character")
				}
			} else if !isASCIIAlphanumeric(character) {
				return fmt.Errorf("has invalid first character")
			}
			continue
		}
		if lowercase {
			if (character < 'a' || character > 'z') &&
				(character < '0' || character > '9') && character != '-' {
				return fmt.Errorf("has invalid character")
			}
			continue
		}
		if !isASCIIAlphanumeric(character) && character != '.' && character != '_' &&
			character != ':' && character != '@' && character != '-' {
			return fmt.Errorf("has invalid character")
		}
	}
	return nil
}

func isASCIIAlphanumeric(value byte) bool {
	return value >= 'A' && value <= 'Z' || value >= 'a' && value <= 'z' || value >= '0' && value <= '9'
}

type DisplayLabel struct{ value string }

func ParseDisplayLabel(value string) (DisplayLabel, error) {
	if len(value) == 0 {
		return DisplayLabel{}, invalid("display_label", "must not be empty")
	}
	if len(value) > 256 {
		return DisplayLabel{}, invalid("display_label", "exceeds maximum byte length")
	}
	if !utf8.ValidString(value) {
		return DisplayLabel{}, invalid("display_label", "must be valid UTF-8")
	}
	first, _ := utf8.DecodeRuneInString(value)
	last, _ := utf8.DecodeLastRuneInString(value)
	if unicode.IsSpace(first) || unicode.IsSpace(last) {
		return DisplayLabel{}, invalid("display_label", "must not have surrounding whitespace")
	}
	for _, character := range value {
		if unicode.IsControl(character) {
			return DisplayLabel{}, invalid("display_label", "must not contain control characters")
		}
	}
	return DisplayLabel{value: value}, nil
}

func (label DisplayLabel) String() string { return label.value }

func (label DisplayLabel) Validate() error {
	_, err := ParseDisplayLabel(label.value)
	return err
}

type AuthenticationState string

const (
	AuthenticationReady          AuthenticationState = "ready"
	AuthenticationReauthRequired AuthenticationState = "reauth_required"
)

func ParseAuthenticationState(value string) (AuthenticationState, error) {
	state := AuthenticationState(value)
	if err := state.Validate(); err != nil {
		return "", err
	}
	return state, nil
}

func (state AuthenticationState) Validate() error {
	switch state {
	case AuthenticationReady, AuthenticationReauthRequired:
		return nil
	default:
		return invalid("authentication_state", "must be an allowed value")
	}
}

type SetupState string

const (
	SetupReady      SetupState = "ready"
	SetupIncomplete SetupState = "setup_incomplete"
)

func ParseSetupState(value string) (SetupState, error) {
	state := SetupState(value)
	if err := state.Validate(); err != nil {
		return "", err
	}
	return state, nil
}

func (state SetupState) Validate() error {
	switch state {
	case SetupReady, SetupIncomplete:
		return nil
	default:
		return invalid("setup_state", "must be an allowed value")
	}
}

type SetupReason string

const SetupReasonScopeUnavailable SetupReason = "scope_unavailable"

func ParseSetupReason(value string) (SetupReason, error) {
	reason := SetupReason(value)
	if reason != SetupReasonScopeUnavailable {
		return "", invalid("setup_reason", "must be an allowed value")
	}
	return reason, nil
}

type Generation uint64

func NewGeneration(value uint64) (Generation, error) {
	if value == 0 {
		return 0, invalid("generation", "must be at least one")
	}
	return Generation(value), nil
}

func (generation Generation) Uint64() uint64 { return uint64(generation) }

func (generation Generation) Validate() error {
	_, err := NewGeneration(uint64(generation))
	return err
}

type Timestamp struct {
	value time.Time
	valid bool
}

func ParseTimestamp(value string) (Timestamp, error) {
	if len(value) == 0 || value[len(value)-1] != 'Z' {
		return Timestamp{}, invalid("timestamp", "must use canonical UTC RFC3339Nano")
	}
	parsed, err := time.Parse(time.RFC3339Nano, value)
	if err != nil || parsed.Location() != time.UTC || parsed.Format(time.RFC3339Nano) != value {
		return Timestamp{}, invalid("timestamp", "must use canonical UTC RFC3339Nano")
	}
	return Timestamp{value: parsed.UTC().Round(0), valid: !parsed.IsZero()}, nil
}

func (timestamp Timestamp) String() string {
	if !timestamp.valid || timestamp.value.IsZero() {
		return ""
	}
	return timestamp.value.Format(time.RFC3339Nano)
}

func (timestamp Timestamp) Time() time.Time { return timestamp.value }

func (timestamp Timestamp) Validate() error {
	if timestamp.value.IsZero() {
		return invalid("timestamp", "must not be zero")
	}
	if !timestamp.valid || timestamp.value.Location() != time.UTC {
		return invalid("timestamp", "must use canonical UTC RFC3339Nano")
	}
	return nil
}

type Account struct {
	ID                   AccountID
	ProviderID           ProviderID
	Kind                 AccountKind
	ScopeKey             ScopeKey
	DisplayLabel         DisplayLabel
	ManualInactive       bool
	AuthenticationState  AuthenticationState
	SetupState           SetupState
	SetupReason          SetupReason
	CredentialGeneration Generation
	CreatedAt            Timestamp
	UpdatedAt            Timestamp
}

func (account Account) Validate() error {
	if err := account.ID.Validate(); err != nil {
		return err
	}
	if err := account.ProviderID.Validate(); err != nil {
		return err
	}
	if err := account.Kind.Validate(); err != nil {
		return err
	}
	if err := account.ScopeKey.Validate(); err != nil {
		return err
	}
	if err := account.DisplayLabel.Validate(); err != nil {
		return err
	}
	if err := account.AuthenticationState.Validate(); err != nil {
		return err
	}
	if err := account.SetupState.Validate(); err != nil {
		return err
	}
	if err := validateSetup(account.SetupState, account.SetupReason); err != nil {
		return err
	}
	if err := account.CredentialGeneration.Validate(); err != nil {
		return err
	}
	if err := account.CreatedAt.Validate(); err != nil {
		return invalid("created_at", "must be a canonical timestamp")
	}
	if err := account.UpdatedAt.Validate(); err != nil {
		return invalid("updated_at", "must be a canonical timestamp")
	}
	if account.CreatedAt.Time().After(account.UpdatedAt.Time()) {
		return invalid("timestamps", "created_at must not be after updated_at")
	}
	return nil
}

func validateSetup(state SetupState, reason SetupReason) error {
	switch state {
	case SetupReady:
		if reason != "" {
			return invalid("setup_reason", "must be absent when setup is ready")
		}
	case SetupIncomplete:
		if reason != SetupReasonScopeUnavailable {
			return invalid("setup_reason", "must be scope_unavailable when setup is incomplete")
		}
	default:
		return invalid("setup_state", "must be an allowed value")
	}
	return nil
}
