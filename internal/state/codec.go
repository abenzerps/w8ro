package state

import (
	"bytes"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math"
	"sort"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
)

func (codec *Codec) credentialsEqual(
	leftAccount accounts.Account,
	left app.ProviderCredential,
	rightAccount accounts.Account,
	right app.ProviderCredential,
) (bool, error) {
	leftCodec, err := codec.resolve(leftAccount.ProviderID)
	if err != nil {
		return false, err
	}
	rightCodec, err := codec.resolve(rightAccount.ProviderID)
	if err != nil {
		return false, err
	}
	if err := leftCodec.Validate(leftAccount, left); err != nil {
		return false, stateError(CodeStateCredentialInvalid, err)
	}
	if err := rightCodec.Validate(rightAccount, right); err != nil {
		return false, stateError(CodeStateCredentialInvalid, err)
	}
	leftEncoded, err := leftCodec.Encode(leftAccount, left)
	if leftEncoded != nil {
		defer leftEncoded.Dispose()
	}
	if err != nil || leftEncoded == nil || leftEncoded.Validate() != nil {
		return false, stateError(CodeStateCredentialInvalid, err)
	}
	rightEncoded, err := rightCodec.Encode(rightAccount, right)
	if rightEncoded != nil {
		defer rightEncoded.Dispose()
	}
	if err != nil || rightEncoded == nil || rightEncoded.Validate() != nil {
		return false, stateError(CodeStateCredentialInvalid, err)
	}

	var leftPayload, rightPayload []byte
	defer func() {
		clear(leftPayload)
		clear(rightPayload)
	}()
	var leftScanErr error
	if err := leftEncoded.UsePayload(func(value []byte) error {
		if scanErr := scanCredentialPayload(value); scanErr != nil {
			leftScanErr = scanErr
			return scanErr
		}
		leftPayload = bytes.Clone(value)
		return nil
	}); err != nil {
		if leftScanErr != nil {
			return false, credentialComparisonError(leftScanErr)
		}
		return false, credentialComparisonError(err)
	}
	var rightScanErr error
	if err := rightEncoded.UsePayload(func(value []byte) error {
		if scanErr := scanCredentialPayload(value); scanErr != nil {
			rightScanErr = scanErr
			return scanErr
		}
		rightPayload = bytes.Clone(value)
		return nil
	}); err != nil {
		if rightScanErr != nil {
			return false, credentialComparisonError(rightScanErr)
		}
		return false, credentialComparisonError(err)
	}
	leftDigest := sha256.Sum256(leftPayload)
	rightDigest := sha256.Sum256(rightPayload)
	equalPayload := subtle.ConstantTimeCompare(leftDigest[:], rightDigest[:]) == 1
	return leftAccount.ProviderID == rightAccount.ProviderID &&
		leftEncoded.Version() == rightEncoded.Version() && equalPayload, nil
}

func credentialComparisonError(err error) error {
	var classified *Error
	if errors.As(err, &classified) && classified.Code() == CodeStateTooLarge {
		return classified
	}
	return stateError(CodeStateCredentialInvalid, err)
}

type Codec struct {
	resolver        app.CredentialResolver
	onPlatformKey   func(*app.PlatformGatewayKey)
	onManagementKey func(*app.ManagementCredential)
}

func NewCodec(resolver app.CredentialResolver) (*Codec, error) {
	if resolver == nil {
		return nil, stateError(CodeStateCodecUnavailable, nil)
	}
	return &Codec{resolver: resolver}, nil
}

func (codec *Codec) Decode(input []byte) (app.StateSnapshot, error) {
	if codec == nil || codec.resolver == nil {
		return app.StateSnapshot{}, stateError(CodeStateCodecUnavailable, nil)
	}
	version, err := scanStateDocument(input)
	if err != nil {
		return app.StateSnapshot{}, err
	}

	var snapshot app.StateSnapshot
	var credentials []persistentCredential

	switch version {
	case 1:
		var persisted legacyV1State
		defer func() {
			zeroPersistentCredentialPayloads(persisted.Accounts)
		}()
		decoder := json.NewDecoder(bytes.NewReader(input))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&persisted); err != nil {
			return app.StateSnapshot{}, stateError(CodeStateInvalidValue, err)
		}
		if persisted.Revision == 0 {
			return app.StateSnapshot{}, stateError(CodeStateInvalidValue, nil)
		}
		s, creds, err := codec.decodeAccountsAndPlatforms(
			1,
			persisted.Revision,
			persisted.Accounts,
			persisted.PlatformCredentials,
		)
		if err != nil {
			return app.StateSnapshot{}, err
		}
		snapshot = s
		credentials = creds
	case 2:
		var persisted persistentStateV2
		defer func() {
			zeroPersistentCredentialPayloads(persisted.Accounts)
		}()
		decoder := json.NewDecoder(bytes.NewReader(input))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&persisted); err != nil {
			return app.StateSnapshot{}, stateError(CodeStateInvalidValue, err)
		}
		if persisted.Revision == 0 {
			return app.StateSnapshot{}, stateError(CodeStateInvalidValue, nil)
		}
		s, creds, err := codec.decodeDomainV2(persisted)
		if err != nil {
			return app.StateSnapshot{}, err
		}
		snapshot = s
		credentials = creds
	default:
		return app.StateSnapshot{}, stateError(CodeStateUnsupportedVersion, nil)
	}

	credentialsOwned := true
	defer func() {
		if credentialsOwned {
			disposeSnapshotCredentials(&snapshot)
		}
	}()
	for index := range snapshot.Accounts {
		account := snapshot.Accounts[index].Account
		providerID := account.ProviderID
		resolved, resolveErr := codec.resolve(providerID)
		if resolveErr != nil {
			return app.StateSnapshot{}, resolveErr
		}
		persistedCredential := credentials[index]
		if persistedCredential.Version == 0 || persistedCredential.Version > math.MaxUint32 {
			return app.StateSnapshot{}, stateError(CodeStateInvalidValue, nil)
		}
		encoded, encodedErr := app.NewEncodedCredential(
			uint32(persistedCredential.Version),
			persistedCredential.Payload,
		)
		if encodedErr != nil {
			return app.StateSnapshot{}, stateError(CodeStateCredentialInvalid, encodedErr)
		}
		credential, decodeErr := decodeOwnedCredential(resolved, account, encoded)
		if !nilInterface(credential) {
			snapshot.Accounts[index].Credential = credential
		}
		if decodeErr != nil || nilInterface(credential) {
			return app.StateSnapshot{}, stateError(CodeStateCredentialInvalid, decodeErr)
		}
		if validateErr := resolved.Validate(account, credential); validateErr != nil {
			return app.StateSnapshot{}, stateError(CodeStateCredentialInvalid, validateErr)
		}
	}
	if err := snapshot.Validate(); err != nil {
		return app.StateSnapshot{}, stateError(CodeStateInvalidValue, err)
	}
	normalizeSnapshot(&snapshot)
	credentialsOwned = false
	return snapshot, nil
}

func (codec *Codec) Encode(snapshot app.StateSnapshot) ([]byte, error) {
	if codec == nil || codec.resolver == nil {
		return nil, stateError(CodeStateCodecUnavailable, nil)
	}
	if err := validateRuntimeDomain(snapshot); err != nil {
		return nil, err
	}

	accountsCopy := append([]app.StateAccount(nil), snapshot.Accounts...)
	platformCopy := append([]app.PlatformCredential(nil), snapshot.PlatformCredentials...)
	sort.Slice(accountsCopy, func(left, right int) bool {
		return accountsCopy[left].Account.ID.String() < accountsCopy[right].Account.ID.String()
	})
	sort.Slice(platformCopy, func(left, right int) bool {
		return platformCopy[left].PlatformID.String() < platformCopy[right].PlatformID.String()
	})

	persistedAccounts := make([]persistentAccount, 0, len(accountsCopy))
	payloadsOwned := true
	defer func() {
		if payloadsOwned {
			zeroPersistentCredentialPayloads(persistedAccounts)
		}
	}()

	for _, stateAccount := range accountsCopy {
		resolved, err := codec.resolve(stateAccount.Account.ProviderID)
		if err != nil {
			return nil, err
		}
		if err := resolved.Validate(stateAccount.Account, stateAccount.Credential); err != nil {
			return nil, stateError(CodeStateCredentialInvalid, err)
		}
		encoded, err := resolved.Encode(stateAccount.Account, stateAccount.Credential)
		if err != nil || encoded == nil {
			if encoded != nil {
				encoded.Dispose()
			}
			return nil, stateError(CodeStateCredentialInvalid, err)
		}
		credentialVersion := encoded.Version()
		payload, payloadErr := consumeEncodedCredential(encoded)
		if payloadErr != nil {
			var classified *Error
			if errors.As(payloadErr, &classified) && classified.Code() == CodeStateTooLarge {
				return nil, classified
			}
			return nil, stateError(CodeStateCredentialInvalid, payloadErr)
		}

		account := stateAccount.Account
		var setupReason *string
		if account.SetupReason != "" {
			value := string(account.SetupReason)
			setupReason = &value
		}
		persistedAccounts = append(persistedAccounts, persistentAccount{
			AccountID:            account.ID.String(),
			ProviderID:           account.ProviderID.String(),
			AccountKind:          account.Kind.String(),
			ScopeKey:             account.ScopeKey.String(),
			DisplayLabel:         account.DisplayLabel.String(),
			ManualInactive:       account.ManualInactive,
			AuthenticationState:  string(account.AuthenticationState),
			SetupState:           string(account.SetupState),
			SetupReason:          setupReason,
			CreatedAt:            account.CreatedAt.String(),
			UpdatedAt:            account.UpdatedAt.String(),
			CredentialGeneration: account.CredentialGeneration.Uint64(),
			Credential: persistentCredential{
				Version: uint64(credentialVersion),
				Payload: json.RawMessage(payload),
			},
		})
	}

	persistedPlatforms := make([]persistentPlatformCredential, 0, len(platformCopy))
	for _, credential := range platformCopy {
		gatewayKey, err := encodeGatewayKey(credential.GatewayKey)
		if err != nil {
			return nil, err
		}
		persistedPlatforms = append(persistedPlatforms, persistentPlatformCredential{
			PlatformID: credential.PlatformID.String(),
			Generation: credential.Generation.Uint64(),
			GatewayKey: gatewayKey,
		})
	}

	keysCopy := append([]app.GenericAPIKey(nil), snapshot.GenericAPIKeys...)
	sort.Slice(keysCopy, func(left, right int) bool {
		return keysCopy[left].ID.String() < keysCopy[right].ID.String()
	})
	persistedKeys := make([]persistentGenericAPIKey, 0, len(keysCopy))
	for _, key := range keysCopy {
		persistedKeys = append(persistedKeys, persistentGenericAPIKey{
			KeyID:     key.ID.String(),
			Name:      key.Name.String(),
			CreatedAt: key.CreatedAt.String(),
			Verifier:  key.Verifier.PersistedHex(),
		})
	}
	mgmtKey, err := encodeManagementGatewayKey(snapshot.ManagementCredential)
	if err != nil {
		return nil, err
	}
	persisted := persistentStateV2{
		SchemaVersion:        2,
		Revision:             snapshot.Revision,
		Accounts:             persistedAccounts,
		PlatformCredentials:  persistedPlatforms,
		GenericAPIKeys:       persistedKeys,
		ManagementCredential: persistentManagementCredential{GatewayKey: mgmtKey},
	}
	payloadsOwned = false
	return marshalPersistentStateV2(&persisted)
}

func marshalPersistentStateV2(persisted *persistentStateV2) ([]byte, error) {
	defer zeroPersistentCredentialPayloads(persisted.Accounts)
	raw, err := json.MarshalIndent(persisted, "", "  ")
	if err != nil {
		clear(raw)
		return nil, stateError(CodeStateInvalidValue, err)
	}
	rawOwned := true
	defer func() {
		if rawOwned {
			clear(raw)
		}
	}()
	if len(raw)+1 > maxStateBytes {
		return nil, stateError(CodeStateTooLarge, nil)
	}
	output := appendFinalNewline(raw)
	rawOwned = false
	outputOwned := true
	defer func() {
		if outputOwned {
			clear(output)
		}
	}()
	if _, err := scanStateDocument(output); err != nil {
		return nil, err
	}
	outputOwned = false
	return output, nil
}

func appendFinalNewline(raw []byte) []byte {
	if cap(raw) > len(raw) {
		return append(raw, '\n')
	}
	output := make([]byte, len(raw)+1)
	copy(output, raw)
	output[len(raw)] = '\n'
	clear(raw)
	return output
}

func zeroPersistentCredentialPayloads(accounts []persistentAccount) {
	for index := range accounts {
		clear(accounts[index].Credential.Payload)
		accounts[index].Credential.Payload = nil
	}
}

func (codec *Codec) decodeAccountsAndPlatforms(
	schemaVersion uint64,
	revision uint64,
	persistedAccounts []persistentAccount,
	persistedPlatforms []persistentPlatformCredential,
) (app.StateSnapshot, []persistentCredential, error) {
	var intermediate app.StateSnapshot
	cleanup := true
	defer func() {
		if cleanup {
			disposeSnapshotCredentials(&intermediate)
		}
	}()
	if len(persistedAccounts) > maxAccounts ||
		len(persistedPlatforms) > maxPlatformCredentials {
		return app.StateSnapshot{}, nil, stateError(CodeStateTooLarge, nil)
	}

	intermediate = app.StateSnapshot{
		SchemaVersion:       schemaVersion,
		Revision:            revision,
		Accounts:            make([]app.StateAccount, 0, len(persistedAccounts)),
		PlatformCredentials: make([]app.PlatformCredential, 0, len(persistedPlatforms)),
	}
	credentials := make([]persistentCredential, 0, len(persistedAccounts))
	accountByID := make(map[string]accounts.Account, len(persistedAccounts))
	for _, item := range persistedAccounts {
		account, err := decodeAccountMetadata(item)
		if err != nil {
			return app.StateSnapshot{}, nil, err
		}
		if _, exists := accountByID[account.ID.String()]; exists {
			return app.StateSnapshot{}, nil, stateError(CodeStateInvalidValue, nil)
		}
		accountByID[account.ID.String()] = account
		intermediate.Accounts = append(intermediate.Accounts, app.StateAccount{Account: account})
		credentials = append(credentials, item.Credential)
	}

	platforms := make(map[string]struct{}, len(persistedPlatforms))
	for _, item := range persistedPlatforms {
		platformID, err := app.ParsePlatformID(item.PlatformID)
		if err != nil {
			return app.StateSnapshot{}, nil, stateError(CodeStateInvalidValue, err)
		}
		if _, exists := platforms[platformID.String()]; exists {
			return app.StateSnapshot{}, nil, stateError(CodeStateInvalidValue, nil)
		}
		platforms[platformID.String()] = struct{}{}
		generation, err := accounts.NewGeneration(item.Generation)
		if err != nil {
			return app.StateSnapshot{}, nil, stateError(CodeStateInvalidValue, err)
		}
		gatewayKey, err := decodeGatewayKey(item.GatewayKey)
		if err != nil {
			return app.StateSnapshot{}, nil, err
		}
		intermediate.PlatformCredentials = append(intermediate.PlatformCredentials, app.PlatformCredential{
			PlatformID: platformID,
			Generation: generation,
			GatewayKey: gatewayKey,
		})
		if codec != nil && codec.onPlatformKey != nil {
			codec.onPlatformKey(gatewayKey)
		}
	}
	cleanup = false
	return intermediate, credentials, nil
}

func (codec *Codec) decodeDomainV2(
	persisted persistentStateV2,
) (app.StateSnapshot, []persistentCredential, error) {
	var intermediate app.StateSnapshot
	cleanup := true
	defer func() {
		if cleanup {
			disposeSnapshotCredentials(&intermediate)
		}
	}()
	if len(persisted.Accounts) > maxAccounts ||
		len(persisted.PlatformCredentials) > maxPlatformCredentials ||
		len(persisted.GenericAPIKeys) > maxGenericAPIKeys {
		return app.StateSnapshot{}, nil, stateError(CodeStateTooLarge, nil)
	}

	s, creds, err := codec.decodeAccountsAndPlatforms(
		2,
		persisted.Revision,
		persisted.Accounts,
		persisted.PlatformCredentials,
	)
	if err != nil {
		return app.StateSnapshot{}, nil, err
	}
	intermediate = s

	intermediate.GenericAPIKeys = make([]app.GenericAPIKey, 0, len(persisted.GenericAPIKeys))
	seenKeys := make(map[string]struct{}, len(persisted.GenericAPIKeys))
	for _, item := range persisted.GenericAPIKeys {
		key, err := decodeGenericAPIKey(item)
		if err != nil {
			return app.StateSnapshot{}, nil, err
		}
		if _, exists := seenKeys[key.ID.String()]; exists {
			return app.StateSnapshot{}, nil, stateError(CodeStateInvalidValue, nil)
		}
		seenKeys[key.ID.String()] = struct{}{}
		intermediate.GenericAPIKeys = append(intermediate.GenericAPIKeys, key)
	}

	mgmt, err := decodeManagementGatewayKey(persisted.ManagementCredential.GatewayKey)
	if err != nil {
		return app.StateSnapshot{}, nil, err
	}
	intermediate.ManagementCredential = mgmt
	if codec != nil && codec.onManagementKey != nil {
		codec.onManagementKey(mgmt)
	}

	cleanup = false
	return intermediate, creds, nil
}

func decodeGenericAPIKey(item persistentGenericAPIKey) (app.GenericAPIKey, error) {
	keyID, err := app.ParseGenericAPIKeyID(item.KeyID)
	if err != nil {
		return app.GenericAPIKey{}, stateError(CodeStateInvalidValue, err)
	}
	name, err := accounts.ParseDisplayLabel(item.Name)
	if err != nil {
		return app.GenericAPIKey{}, stateError(CodeStateInvalidValue, err)
	}
	createdAt, err := accounts.ParseTimestamp(item.CreatedAt)
	if err != nil {
		return app.GenericAPIKey{}, stateError(CodeStateInvalidValue, err)
	}
	verifier, err := app.ParseGenericAPIKeyVerifierHex(item.Verifier)
	if err != nil {
		return app.GenericAPIKey{}, stateError(CodeStateInvalidValue, err)
	}
	key := app.GenericAPIKey{
		ID:        keyID,
		Name:      name,
		CreatedAt: createdAt,
		Verifier:  verifier,
	}
	if err := key.Validate(); err != nil {
		return app.GenericAPIKey{}, stateError(CodeStateInvalidValue, err)
	}
	return key, nil
}

func decodeManagementGatewayKey(value string) (*app.ManagementCredential, error) {
	if len(value) < 43 || len(value) > 86 {
		return nil, stateError(CodeStateInvalidValue, nil)
	}
	decoded, err := base64.RawURLEncoding.DecodeString(value)
	if decoded != nil {
		defer clear(decoded)
	}
	if err != nil {
		return nil, stateError(CodeStateInvalidValue, err)
	}
	if base64.RawURLEncoding.EncodeToString(decoded) != value {
		return nil, stateError(CodeStateInvalidValue, nil)
	}
	if len(decoded) < 32 || len(decoded) > 64 {
		return nil, stateError(CodeStateInvalidValue, nil)
	}
	key, err := app.NewManagementCredential(decoded)
	if err != nil {
		return nil, stateError(CodeStateInvalidValue, err)
	}
	return key, nil
}

func encodeManagementGatewayKey(cred *app.ManagementCredential) (string, error) {
	return encodeGatewayKeyBytes(cred.Validate, cred.UseBytes)
}

func decodeAccountMetadata(item persistentAccount) (accounts.Account, error) {
	accountID, err := accounts.ParseAccountID(item.AccountID)
	if err != nil {
		return accounts.Account{}, stateError(CodeStateInvalidValue, err)
	}
	providerID, err := accounts.ParseProviderID(item.ProviderID)
	if err != nil {
		return accounts.Account{}, stateError(CodeStateInvalidValue, err)
	}
	kind, err := accounts.ParseAccountKind(item.AccountKind)
	if err != nil {
		return accounts.Account{}, stateError(CodeStateInvalidValue, err)
	}
	scope, err := accounts.ParseScopeKey(item.ScopeKey)
	if err != nil {
		return accounts.Account{}, stateError(CodeStateInvalidValue, err)
	}
	label, err := accounts.ParseDisplayLabel(item.DisplayLabel)
	if err != nil {
		return accounts.Account{}, stateError(CodeStateInvalidValue, err)
	}
	authentication, err := accounts.ParseAuthenticationState(item.AuthenticationState)
	if err != nil {
		return accounts.Account{}, stateError(CodeStateInvalidValue, err)
	}
	setup, err := accounts.ParseSetupState(item.SetupState)
	if err != nil {
		return accounts.Account{}, stateError(CodeStateInvalidValue, err)
	}
	var reason accounts.SetupReason
	if item.SetupReason != nil {
		reason, err = accounts.ParseSetupReason(*item.SetupReason)
		if err != nil {
			return accounts.Account{}, stateError(CodeStateInvalidValue, err)
		}
	}
	createdAt, err := accounts.ParseTimestamp(item.CreatedAt)
	if err != nil {
		return accounts.Account{}, stateError(CodeStateInvalidValue, err)
	}
	updatedAt, err := accounts.ParseTimestamp(item.UpdatedAt)
	if err != nil {
		return accounts.Account{}, stateError(CodeStateInvalidValue, err)
	}
	generation, err := accounts.NewGeneration(item.CredentialGeneration)
	if err != nil {
		return accounts.Account{}, stateError(CodeStateInvalidValue, err)
	}
	account := accounts.Account{
		ID:                   accountID,
		ProviderID:           providerID,
		Kind:                 kind,
		ScopeKey:             scope,
		DisplayLabel:         label,
		ManualInactive:       item.ManualInactive,
		AuthenticationState:  authentication,
		SetupState:           setup,
		SetupReason:          reason,
		CredentialGeneration: generation,
		CreatedAt:            createdAt,
		UpdatedAt:            updatedAt,
	}
	if err := account.Validate(); err != nil {
		return accounts.Account{}, stateError(CodeStateInvalidValue, err)
	}
	return account, nil
}

func validateRuntimeDomain(snapshot app.StateSnapshot) error {
	if snapshot.Revision == 0 || snapshot.SchemaVersion != 2 {
		return stateError(CodeStateInvalidValue, nil)
	}
	if len(snapshot.Accounts) > maxAccounts ||
		len(snapshot.PlatformCredentials) > maxPlatformCredentials ||
		len(snapshot.GenericAPIKeys) > maxGenericAPIKeys {
		return stateError(CodeStateTooLarge, nil)
	}
	if snapshot.ManagementCredential == nil {
		return stateError(CodeStateInvalidValue, nil)
	}
	if err := snapshot.ManagementCredential.Validate(); err != nil {
		return stateError(CodeStateInvalidValue, err)
	}
	keyByID := make(map[string]struct{}, len(snapshot.GenericAPIKeys))
	for _, key := range snapshot.GenericAPIKeys {
		if err := key.Validate(); err != nil {
			return stateError(CodeStateInvalidValue, err)
		}
		if _, exists := keyByID[key.ID.String()]; exists {
			return stateError(CodeStateInvalidValue, nil)
		}
		keyByID[key.ID.String()] = struct{}{}
	}
	return validateAccountsAndPlatforms(snapshot.Accounts, snapshot.PlatformCredentials)
}

func validateAccountsAndPlatforms(
	stateAccounts []app.StateAccount,
	platformCredentials []app.PlatformCredential,
) error {
	accountByID := make(map[string]accounts.Account, len(stateAccounts))
	for _, stateAccount := range stateAccounts {
		if err := stateAccount.Validate(); err != nil {
			return stateError(CodeStateInvalidValue, err)
		}
		if _, exists := accountByID[stateAccount.Account.ID.String()]; exists {
			return stateError(CodeStateInvalidValue, nil)
		}
		accountByID[stateAccount.Account.ID.String()] = stateAccount.Account
	}
	platforms := make(map[string]struct{}, len(platformCredentials))
	for _, credential := range platformCredentials {
		if err := credential.Validate(); err != nil {
			return stateError(CodeStateInvalidValue, err)
		}
		if _, exists := platforms[credential.PlatformID.String()]; exists {
			return stateError(CodeStateInvalidValue, nil)
		}
		platforms[credential.PlatformID.String()] = struct{}{}
	}
	return nil
}

func (codec *Codec) resolve(providerID accounts.ProviderID) (app.CredentialCodec, error) {
	if codec == nil || codec.resolver == nil {
		return nil, stateError(CodeStateCodecUnavailable, nil)
	}
	resolved, cause := codec.resolver.ResolveCredentialCodec(providerID)
	if cause != nil || resolved == nil {
		return nil, stateError(CodeStateCodecUnavailable, cause)
	}
	return resolved, nil
}

func decodeOwnedCredential(
	codec app.CredentialCodec,
	account accounts.Account,
	encoded *app.EncodedCredential,
) (app.ProviderCredential, error) {
	defer encoded.Dispose()
	return codec.Decode(account, encoded)
}

func consumeEncodedCredential(encoded *app.EncodedCredential) ([]byte, error) {
	if encoded == nil {
		return nil, stateError(CodeStateCredentialInvalid, nil)
	}
	defer encoded.Dispose()
	if err := encoded.Validate(); err != nil {
		return nil, err
	}
	var payload []byte
	var scanErr error
	err := encoded.UsePayload(func(value []byte) error {
		if cause := scanCredentialPayload(value); cause != nil {
			scanErr = cause
			return cause
		}
		payload = bytes.Clone(value)
		return nil
	})
	if err != nil {
		clear(payload)
		if scanErr != nil {
			return nil, scanErr
		}
		return nil, err
	}
	return payload, nil
}

func decodeGatewayKey(value string) (*app.PlatformGatewayKey, error) {
	if len(value) < 22 || len(value) > 86 {
		return nil, stateError(CodeStateInvalidValue, nil)
	}
	decoded, err := base64.RawURLEncoding.DecodeString(value)
	if decoded != nil {
		defer clear(decoded)
	}
	if err != nil {
		return nil, stateError(CodeStateInvalidValue, err)
	}
	if base64.RawURLEncoding.EncodeToString(decoded) != value {
		return nil, stateError(CodeStateInvalidValue, nil)
	}
	key, err := app.NewPlatformGatewayKey(decoded)
	if err != nil {
		return nil, stateError(CodeStateInvalidValue, err)
	}
	return key, nil
}

func encodeGatewayKey(key *app.PlatformGatewayKey) (string, error) {
	return encodeGatewayKeyBytes(key.Validate, key.UseBytes)
}

func encodeGatewayKeyBytes(
	validate func() error, useBytes func(func([]byte) error) error,
) (string, error) {
	if validate() != nil {
		return "", stateError(CodeStateInvalidValue, nil)
	}

	var encoded string
	err := useBytes(func(value []byte) error {
		encoded = base64.RawURLEncoding.EncodeToString(value)
		return nil
	})
	if err != nil {
		return "", stateError(CodeStateInvalidValue, err)
	}
	return encoded, nil
}

func normalizeSnapshot(snapshot *app.StateSnapshot) {
	sort.Slice(snapshot.Accounts, func(left, right int) bool {
		return snapshot.Accounts[left].Account.ID.String() < snapshot.Accounts[right].Account.ID.String()
	})
	sort.Slice(snapshot.PlatformCredentials, func(left, right int) bool {
		return snapshot.PlatformCredentials[left].PlatformID.String() < snapshot.PlatformCredentials[right].PlatformID.String()
	})
	sort.Slice(snapshot.GenericAPIKeys, func(left, right int) bool {
		return snapshot.GenericAPIKeys[left].ID.String() < snapshot.GenericAPIKeys[right].ID.String()
	})
}
