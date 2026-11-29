package state

import (
	"context"
	"crypto/rand"
	"errors"
	"math"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	"github.com/abenzerps/w8ro/internal/localfs"
)

type filesystem interface {
	Read(context.Context, int64) ([]byte, bool, error)
	WithExclusive(context.Context, int64, func([]byte, bool, func([]byte) error) error) error
}

type Repository struct {
	fs    filesystem
	codec *Codec
}

var (
	_ app.StateRepository = (*Repository)(nil)
	_ filesystem          = (*localfs.ScopedEntry)(nil)
)

func NewRepository(fs filesystem, resolver app.CredentialResolver) (*Repository, error) {
	if fs == nil {
		return nil, stateError(CodeStateInvalidValue, nil)
	}
	if scoped, ok := fs.(*localfs.ScopedEntry); ok && scoped == nil {
		return nil, stateError(CodeStateInvalidValue, nil)
	}
	codec, err := NewCodec(resolver)
	if err != nil {
		return nil, err
	}
	return &Repository{fs: fs, codec: codec}, nil
}

func (repository *Repository) Load(ctx context.Context) (app.StateSnapshot, error) {
	if repository == nil || repository.fs == nil || repository.codec == nil || ctx == nil {
		return app.StateSnapshot{}, stateError(CodeStateInvalidValue, nil)
	}
	raw, exists, err := repository.fs.Read(ctx, maxStateBytes)
	defer clear(raw)
	if err != nil {
		return app.StateSnapshot{}, mapReadFilesystemError(err)
	}
	if !exists {
		return emptySnapshot(), nil
	}
	return repository.codec.Decode(raw)
}

func (repository *Repository) MigrateToV2(ctx context.Context) (app.CommitResult, error) {
	if repository == nil || repository.fs == nil || repository.codec == nil || ctx == nil {
		return app.CommitResult{}, stateError(CodeStateInvalidValue, nil)
	}
	if _, ok := ctx.Deadline(); !ok {
		return app.CommitResult{}, stateError(CodeStateLockDeadlineRequired, nil)
	}
	if err := ctx.Err(); err != nil {
		return app.CommitResult{}, contextStateError(err)
	}

	snapshot, err := repository.Load(ctx)
	if err != nil {
		return app.CommitResult{}, err
	}
	if snapshot.Revision == 0 || snapshot.SchemaVersion == 2 {
		return app.CommitResult{Snapshot: snapshot, Changed: false}, nil
	}
	disposeSnapshotCredentials(&snapshot)

	var result app.CommitResult
	err = repository.fs.WithExclusive(ctx, maxStateBytes, func(
		current []byte,
		exists bool,
		replace func([]byte) error,
	) error {
		defer clear(current)
		if !exists {
			result = app.CommitResult{Snapshot: emptySnapshot(), Changed: false}
			return nil
		}
		currentSnapshot, decodeErr := repository.codec.Decode(current)
		if decodeErr != nil {
			return decodeErr
		}
		currentOwned := true
		defer func() {
			if currentOwned {
				disposeSnapshotCredentials(&currentSnapshot)
			}
		}()
		if currentSnapshot.SchemaVersion == 2 {
			result = app.CommitResult{Snapshot: cloneSnapshot(currentSnapshot), Changed: false}
			currentOwned = false
			return nil
		}
		if currentSnapshot.Revision == math.MaxUint64 {
			return stateError(CodeStateRevisionOverflow, nil)
		}
		committed, commitErr := repository.commitV2(
			currentSnapshot,
			currentSnapshot.Accounts,
			currentSnapshot.PlatformCredentials,
			[]app.GenericAPIKey{},
			replace,
		)
		if commitErr != nil {
			return commitErr
		}
		result = committed
		return nil
	})
	if err != nil {
		disposeSnapshotCredentials(&result.Snapshot)
		return app.CommitResult{}, mapFilesystemError(err)
	}
	return result, nil
}

func (repository *Repository) Commit(
	ctx context.Context,
	request app.CommitRequest,
) (app.CommitResult, error) {
	if repository == nil || repository.fs == nil || repository.codec == nil || ctx == nil {
		return app.CommitResult{}, stateError(CodeStateInvalidValue, nil)
	}
	if _, ok := ctx.Deadline(); !ok {
		return app.CommitResult{}, stateError(CodeStateLockDeadlineRequired, nil)
	}
	if err := ctx.Err(); err != nil {
		return app.CommitResult{}, contextStateError(err)
	}
	if err := validateCommitRequest(request); err != nil {
		return app.CommitResult{}, err
	}

	var result app.CommitResult
	err := repository.fs.WithExclusive(ctx, maxStateBytes, func(
		current []byte,
		exists bool,
		replace func([]byte) error,
	) error {
		defer clear(current)
		currentSnapshot := emptySnapshot()
		currentOwned := false
		defer func() {
			if currentOwned {
				disposeSnapshotCredentials(&currentSnapshot)
			}
		}()
		if exists {
			decoded, err := repository.codec.Decode(current)
			if err != nil {
				return err
			}
			currentSnapshot = decoded
			currentOwned = true
		}
		if request.ExpectedRevision != currentSnapshot.Revision {
			return stateError(CodeStateStaleRevision, nil)
		}
		if err := checkAccountPreconditions(currentSnapshot, request.AccountGenerationPreconditions); err != nil {
			return err
		}
		if err := checkPlatformPreconditions(currentSnapshot, request.PlatformGenerationPreconditions); err != nil {
			return err
		}

		keyMutation := request.KeyMutation
		if keyMutation == nil {
			keyMutation = &app.KeyMutation{Type: app.KeyMutationNone}
		}
		if err := keyMutation.Validate(); err != nil {
			return stateError(CodeStateInvalidValue, err)
		}

		switch keyMutation.Type {
		case app.KeyMutationCreate:
			if len(request.AccountGenerationPreconditions) != 0 || len(request.PlatformGenerationPreconditions) != 0 {
				return stateError(CodeStateInvalidValue, nil)
			}
			comparison, err := repository.compare(currentSnapshot, request)
			if err != nil {
				return err
			}
			if comparison.changed {
				return stateError(CodeStateInvalidValue, nil)
			}
			if keyMutation.CreatedKey == nil {
				return stateError(CodeStateInvalidValue, nil)
			}
			if err := keyMutation.CreatedKey.Validate(); err != nil {
				return stateError(CodeStateInvalidValue, err)
			}
			if keyMutation.DeleteID != nil {
				return stateError(CodeStateInvalidValue, nil)
			}

			for _, existing := range currentSnapshot.GenericAPIKeys {
				if existing.ID.String() == keyMutation.CreatedKey.ID.String() {
					return stateError(CodeStateInvalidValue, nil)
				}
			}
			if len(currentSnapshot.GenericAPIKeys) >= maxGenericAPIKeys {
				return stateError(CodeStateTooLarge, nil)
			}
			if currentSnapshot.Revision == math.MaxUint64 {
				return stateError(CodeStateRevisionOverflow, nil)
			}
			nextKeys := append([]app.GenericAPIKey(nil), currentSnapshot.GenericAPIKeys...)
			nextKeys = append(nextKeys, *keyMutation.CreatedKey)

			committed, err := repository.commitV2(
				currentSnapshot,
				currentSnapshot.Accounts,
				currentSnapshot.PlatformCredentials,
				nextKeys,
				replace,
			)
			if err != nil {
				return err
			}
			result = committed
			return nil

		case app.KeyMutationDelete:
			if len(request.AccountGenerationPreconditions) != 0 || len(request.PlatformGenerationPreconditions) != 0 {
				return stateError(CodeStateInvalidValue, nil)
			}
			comparison, err := repository.compare(currentSnapshot, request)
			if err != nil {
				return err
			}
			if comparison.changed {
				return stateError(CodeStateInvalidValue, nil)
			}
			if keyMutation.DeleteID == nil {
				return stateError(CodeStateInvalidValue, nil)
			}
			if err := keyMutation.DeleteID.Validate(); err != nil {
				return stateError(CodeStateInvalidValue, err)
			}
			if keyMutation.CreatedKey != nil {
				return stateError(CodeStateInvalidValue, nil)
			}

			foundIndex := -1
			for i, existing := range currentSnapshot.GenericAPIKeys {
				if existing.ID.String() == keyMutation.DeleteID.String() {
					foundIndex = i
					break
				}
			}
			if foundIndex == -1 {
				result = app.CommitResult{Snapshot: cloneSnapshot(currentSnapshot), Changed: false}
				currentOwned = false
				return nil
			}
			if currentSnapshot.Revision == math.MaxUint64 {
				return stateError(CodeStateRevisionOverflow, nil)
			}
			nextKeys := make([]app.GenericAPIKey, 0, len(currentSnapshot.GenericAPIKeys)-1)
			for i, existing := range currentSnapshot.GenericAPIKeys {
				if i != foundIndex {
					nextKeys = append(nextKeys, existing)
				}
			}
			committed, err := repository.commitV2(
				currentSnapshot,
				currentSnapshot.Accounts,
				currentSnapshot.PlatformCredentials,
				nextKeys,
				replace,
			)
			if err != nil {
				return err
			}
			result = committed
			return nil

		case app.KeyMutationNone:
			if keyMutation.CreatedKey != nil || keyMutation.DeleteID != nil {
				return stateError(CodeStateInvalidValue, nil)
			}
			comparison, err := repository.compare(currentSnapshot, request)
			if err != nil {
				return err
			}
			if !sameStringSet(comparison.changedAccounts, accountPreconditionIDs(request.AccountGenerationPreconditions)) ||
				!sameStringSet(comparison.changedPlatforms, platformPreconditionIDs(request.PlatformGenerationPreconditions)) {
				return stateError(CodeStateInvalidValue, nil)
			}
			if err := validateAccountTransitions(currentSnapshot, request, comparison.accountCredentialChanged); err != nil {
				return err
			}
			if err := validatePlatformTransitions(currentSnapshot, request); err != nil {
				return err
			}
			if !comparison.changed {
				result = app.CommitResult{Snapshot: cloneSnapshot(currentSnapshot), Changed: false}
				currentOwned = false
				return nil
			}
			if currentSnapshot.Revision == math.MaxUint64 {
				return stateError(CodeStateRevisionOverflow, nil)
			}

			committed, err := repository.commitV2(
				currentSnapshot,
				request.Accounts,
				request.PlatformCredentials,
				currentSnapshot.GenericAPIKeys,
				replace,
			)
			if err != nil {
				return err
			}
			result = committed
			return nil

		default:
			return stateError(CodeStateInvalidValue, nil)
		}
	})
	if err != nil {
		disposeSnapshotCredentials(&result.Snapshot)
		return app.CommitResult{}, mapFilesystemError(err)
	}
	return result, nil
}

func (repository *Repository) commitV2(
	current app.StateSnapshot,
	nextAccounts []app.StateAccount,
	nextPlatforms []app.PlatformCredential,
	nextKeys []app.GenericAPIKey,
	replace func([]byte) error,
) (app.CommitResult, error) {
	mgmt := current.ManagementCredential
	if mgmt == nil {
		generated, err := generateManagementCredential()
		if err != nil {
			return app.CommitResult{}, err
		}
		defer generated.Dispose()
		mgmt = generated
	}
	keysCopy := append([]app.GenericAPIKey(nil), nextKeys...)
	if keysCopy == nil {
		keysCopy = []app.GenericAPIKey{}
	}
	candidate := app.StateSnapshot{
		SchemaVersion:        2,
		Revision:             current.Revision + 1,
		Accounts:             append([]app.StateAccount(nil), nextAccounts...),
		PlatformCredentials:  append([]app.PlatformCredential(nil), nextPlatforms...),
		GenericAPIKeys:       keysCopy,
		ManagementCredential: mgmt,
	}
	encoded, err := repository.codec.Encode(candidate)
	if err != nil {
		return app.CommitResult{}, err
	}
	defer clear(encoded)
	verified, err := repository.codec.Decode(encoded)
	if err != nil {
		return app.CommitResult{}, err
	}
	verifiedOwned := true
	defer func() {
		if verifiedOwned {
			disposeSnapshotCredentials(&verified)
		}
	}()
	if err := replace(encoded); err != nil {
		return app.CommitResult{}, err
	}
	verifiedOwned = false
	return app.CommitResult{Snapshot: cloneSnapshot(verified), Changed: true}, nil
}

func generateManagementCredential() (*app.ManagementCredential, error) {
	var raw [32]byte
	defer clear(raw[:])
	if _, err := rand.Read(raw[:]); err != nil {
		return nil, stateError(CodeStateIOUnavailable, err)
	}
	cred, err := app.NewManagementCredential(raw[:])
	if err != nil {
		return nil, stateError(CodeStateInvalidValue, err)
	}
	return cred, nil
}

type commitComparison struct {
	changed                  bool
	changedAccounts          map[string]struct{}
	changedPlatforms         map[string]struct{}
	accountCredentialChanged map[string]bool
}

func (repository *Repository) compare(current app.StateSnapshot, request app.CommitRequest) (commitComparison, error) {
	result := commitComparison{
		changedAccounts:          make(map[string]struct{}),
		changedPlatforms:         make(map[string]struct{}),
		accountCredentialChanged: make(map[string]bool),
	}
	currentAccounts := accountMap(current.Accounts)
	nextAccounts := accountMap(request.Accounts)
	for id, value := range currentAccounts {
		next, exists := nextAccounts[id]
		if !exists {
			result.changedAccounts[id] = struct{}{}
			continue
		}
		credentialEqual, err := repository.codec.credentialsEqual(
			value.Account, value.Credential,
			next.Account, next.Credential,
		)
		if err != nil {
			return commitComparison{}, err
		}
		result.accountCredentialChanged[id] = !credentialEqual
		if !accountMetadataEqual(value.Account, next.Account) || !credentialEqual {
			result.changedAccounts[id] = struct{}{}
		}
	}
	for id := range nextAccounts {
		if _, exists := currentAccounts[id]; !exists {
			result.changedAccounts[id] = struct{}{}
		}
	}

	currentPlatforms := platformMap(current.PlatformCredentials)
	nextPlatforms := platformMap(request.PlatformCredentials)
	for id, value := range currentPlatforms {
		next, exists := nextPlatforms[id]
		if !exists || value.Generation != next.Generation || !value.GatewayKey.Equal(next.GatewayKey) {
			result.changedPlatforms[id] = struct{}{}
		}
	}
	for id := range nextPlatforms {
		if _, exists := currentPlatforms[id]; !exists {
			result.changedPlatforms[id] = struct{}{}
		}
	}
	result.changed = len(result.changedAccounts) != 0 || len(result.changedPlatforms) != 0
	return result, nil
}

func validateCommitRequest(request app.CommitRequest) error {
	if len(request.Accounts) > maxAccounts ||
		len(request.PlatformCredentials) > maxPlatformCredentials ||
		len(request.AccountGenerationPreconditions) > maxAccounts ||
		len(request.PlatformGenerationPreconditions) > maxPlatformCredentials {
		return stateError(CodeStateTooLarge, nil)
	}
	if err := request.Validate(); err != nil {
		return stateError(CodeStateInvalidValue, err)
	}
	if hasDuplicateAccounts(request.Accounts) ||
		hasDuplicatePlatforms(request.PlatformCredentials) ||
		hasDuplicateAccountPreconditions(request.AccountGenerationPreconditions) ||
		hasDuplicatePlatformPreconditions(request.PlatformGenerationPreconditions) {
		return stateError(CodeStateInvalidValue, nil)
	}
	return validateAccountsAndPlatforms(request.Accounts, request.PlatformCredentials)
}

func checkAccountPreconditions(current app.StateSnapshot, values []app.AccountGenerationPrecondition) error {
	byID := accountMap(current.Accounts)
	for _, precondition := range values {
		value, exists := byID[precondition.AccountID.String()]
		if exists != precondition.ExpectedPresence {
			return stateError(CodeStateStaleGeneration, nil)
		}
		if exists && value.Account.CredentialGeneration != *precondition.ExpectedGeneration {
			return stateError(CodeStateStaleGeneration, nil)
		}
	}
	return nil
}

func checkPlatformPreconditions(current app.StateSnapshot, values []app.PlatformGenerationPrecondition) error {
	byID := platformMap(current.PlatformCredentials)
	for _, precondition := range values {
		value, exists := byID[precondition.PlatformID.String()]
		if exists != precondition.ExpectedPresence {
			return stateError(CodeStateStaleGeneration, nil)
		}
		if exists && value.Generation != *precondition.ExpectedGeneration {
			return stateError(CodeStateStaleGeneration, nil)
		}
	}
	return nil
}

func validateAccountTransitions(current app.StateSnapshot, request app.CommitRequest, credentialChanged map[string]bool) error {
	currentByID := accountMap(current.Accounts)
	for id, next := range accountMap(request.Accounts) {
		previous, exists := currentByID[id]
		if !exists {
			if next.Account.CredentialGeneration.Uint64() != 1 || next.Account.CreatedAt != next.Account.UpdatedAt {
				return stateError(CodeStateInvalidValue, nil)
			}
			continue
		}
		if previous.Account.CreatedAt != next.Account.CreatedAt {
			return stateError(CodeStateInvalidValue, nil)
		}
		credentialChange := credentialChanged[id]
		currentGeneration := previous.Account.CredentialGeneration.Uint64()
		nextGeneration := next.Account.CredentialGeneration.Uint64()
		if credentialChange {
			if currentGeneration == math.MaxUint64 {
				return stateError(CodeStateGenerationOverflow, nil)
			}
			if nextGeneration != currentGeneration+1 {
				return stateError(CodeStateInvalidValue, nil)
			}
		} else if nextGeneration != currentGeneration {
			return stateError(CodeStateInvalidValue, nil)
		}
		substantive := credentialChange || accountSubstantiveMetadataChanged(previous.Account, next.Account)
		if substantive {
			if !next.Account.UpdatedAt.Time().After(previous.Account.UpdatedAt.Time()) {
				return stateError(CodeStateInvalidValue, nil)
			}
		} else if previous.Account.UpdatedAt != next.Account.UpdatedAt {
			return stateError(CodeStateInvalidValue, nil)
		}
	}
	return nil
}

func validatePlatformTransitions(current app.StateSnapshot, request app.CommitRequest) error {
	currentByID := platformMap(current.PlatformCredentials)
	for id, next := range platformMap(request.PlatformCredentials) {
		previous, exists := currentByID[id]
		if !exists {
			if next.Generation.Uint64() != 1 {
				return stateError(CodeStateInvalidValue, nil)
			}
			continue
		}
		if previous.GatewayKey.Equal(next.GatewayKey) {
			if previous.Generation != next.Generation {
				return stateError(CodeStateInvalidValue, nil)
			}
			continue
		}
		if previous.Generation.Uint64() == math.MaxUint64 {
			return stateError(CodeStateGenerationOverflow, nil)
		}
		if next.Generation.Uint64() != previous.Generation.Uint64()+1 {
			return stateError(CodeStateInvalidValue, nil)
		}
	}
	return nil
}

func emptySnapshot() app.StateSnapshot {
	return app.StateSnapshot{
		SchemaVersion:        0,
		Revision:             0,
		Accounts:             make([]app.StateAccount, 0),
		PlatformCredentials:  make([]app.PlatformCredential, 0),
		GenericAPIKeys:       make([]app.GenericAPIKey, 0),
		ManagementCredential: nil,
	}
}

func cloneSnapshot(snapshot app.StateSnapshot) app.StateSnapshot {
	snapshot.Accounts = append([]app.StateAccount(nil), snapshot.Accounts...)
	snapshot.PlatformCredentials = append([]app.PlatformCredential(nil), snapshot.PlatformCredentials...)
	snapshot.GenericAPIKeys = append([]app.GenericAPIKey(nil), snapshot.GenericAPIKeys...)
	return snapshot
}

func disposeSnapshotCredentials(snapshot *app.StateSnapshot) {
	if snapshot == nil {
		return
	}
	snapshot.Dispose()
}

func accountMap(values []app.StateAccount) map[string]app.StateAccount {
	result := make(map[string]app.StateAccount, len(values))
	for _, value := range values {
		result[value.Account.ID.String()] = value
	}
	return result
}

func platformMap(values []app.PlatformCredential) map[string]app.PlatformCredential {
	result := make(map[string]app.PlatformCredential, len(values))
	for _, value := range values {
		result[value.PlatformID.String()] = value
	}
	return result
}

func accountMetadataEqual(left, right accounts.Account) bool { return left == right }

func accountSubstantiveMetadataChanged(left, right accounts.Account) bool {
	return left.ProviderID != right.ProviderID || left.Kind != right.Kind || left.ScopeKey != right.ScopeKey ||
		left.DisplayLabel != right.DisplayLabel || left.ManualInactive != right.ManualInactive ||
		left.AuthenticationState != right.AuthenticationState || left.SetupState != right.SetupState ||
		left.SetupReason != right.SetupReason
}

func hasDuplicateAccounts(values []app.StateAccount) bool {
	seen := make(map[string]struct{}, len(values))
	for _, value := range values {
		if _, exists := seen[value.Account.ID.String()]; exists {
			return true
		}
		seen[value.Account.ID.String()] = struct{}{}
	}
	return false
}

func hasDuplicatePlatforms(values []app.PlatformCredential) bool {
	seen := make(map[string]struct{}, len(values))
	for _, value := range values {
		if _, exists := seen[value.PlatformID.String()]; exists {
			return true
		}
		seen[value.PlatformID.String()] = struct{}{}
	}
	return false
}

func hasDuplicateAccountPreconditions(values []app.AccountGenerationPrecondition) bool {
	seen := make(map[string]struct{}, len(values))
	for _, value := range values {
		if _, exists := seen[value.AccountID.String()]; exists {
			return true
		}
		seen[value.AccountID.String()] = struct{}{}
	}
	return false
}

func hasDuplicatePlatformPreconditions(values []app.PlatformGenerationPrecondition) bool {
	seen := make(map[string]struct{}, len(values))
	for _, value := range values {
		if _, exists := seen[value.PlatformID.String()]; exists {
			return true
		}
		seen[value.PlatformID.String()] = struct{}{}
	}
	return false
}

func accountPreconditionIDs(values []app.AccountGenerationPrecondition) map[string]struct{} {
	result := make(map[string]struct{}, len(values))
	for _, value := range values {
		result[value.AccountID.String()] = struct{}{}
	}
	return result
}

func platformPreconditionIDs(values []app.PlatformGenerationPrecondition) map[string]struct{} {
	result := make(map[string]struct{}, len(values))
	for _, value := range values {
		result[value.PlatformID.String()] = struct{}{}
	}
	return result
}

func sameStringSet(left, right map[string]struct{}) bool {
	if len(left) != len(right) {
		return false
	}
	for value := range left {
		if _, exists := right[value]; !exists {
			return false
		}
	}
	return true
}

func contextStateError(err error) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return stateError(CodeStateLockTimeout, context.DeadlineExceeded)
	}
	return stateError(CodeStateLockCanceled, context.Canceled)
}

func mapFilesystemError(err error) error {
	if err == nil {
		return nil
	}
	var localErr interface{ Code() localfs.Code }
	if errors.As(err, &localErr) {
		switch localErr.Code() {
		case localfs.CodeTooLarge:
			return stateError(CodeStateTooLarge, err)
		case localfs.CodeDurability:
			return stateError(CodeStateCommitUncertain, err)
		case localfs.CodeCanceled:
			if errors.Is(err, context.DeadlineExceeded) {
				return stateError(CodeStateLockTimeout, context.DeadlineExceeded)
			}
			if errors.Is(err, context.Canceled) {
				return stateError(CodeStateLockCanceled, context.Canceled)
			}
		}
		return stateError(CodeStateIOUnavailable, err)
	}
	var stateErr *Error
	if errors.As(err, &stateErr) {
		return stateErr
	}
	return stateError(CodeStateIOUnavailable, err)
}

func mapReadFilesystemError(err error) error {
	if err == nil {
		return nil
	}
	var localErr interface{ Code() localfs.Code }
	if errors.As(err, &localErr) && localErr.Code() == localfs.CodeTooLarge {
		return stateError(CodeStateTooLarge, err)
	}
	var stateErr *Error
	if errors.As(err, &stateErr) {
		return stateErr
	}
	return stateError(CodeStateIOUnavailable, err)
}
