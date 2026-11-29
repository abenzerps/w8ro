package app

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/abenzerps/w8ro/internal/core/accounts"
)

const apiKeyCommitTimeout = 5 * time.Second

var (
	ErrCommitUncertain     = errors.New("commit_uncertain")
	ErrKeyCapacityExceeded = errors.New("generic_api_keys_capacity_exceeded")
	ErrResultDisposed      = errors.New("api_key_creation_result_disposed")
	ErrKeyManagementNil    = errors.New("api_key_management_nil_dependency")
)

type CreateAttemptError struct {
	cause error
	keyID GenericAPIKeyID
}

func (e CreateAttemptError) Error() string {
	if e.keyID.String() != "" {
		return "api_key_create_failed: attempt_key_id=" + e.keyID.String()
	}
	return "api_key_create_failed"
}

func (e CreateAttemptError) String() string {
	return e.Error()
}

func (e CreateAttemptError) GoString() string {
	return e.Error()
}

func (e CreateAttemptError) Format(f fmt.State, verb rune) {
	str := e.Error()
	switch verb {
	case 'q':
		fmt.Fprintf(f, "%q", str)
	default:
		_, _ = io.WriteString(f, str)
	}
}

func (e CreateAttemptError) Unwrap() error {
	return e.cause
}

func (e CreateAttemptError) As(target any) bool {
	if t, ok := target.(*CreateAttemptError); ok {
		*t = e
		return true
	}
	if t, ok := target.(**CreateAttemptError); ok {
		clone := e
		*t = &clone
		return true
	}
	return false
}

func (e CreateAttemptError) AttemptKeyID() GenericAPIKeyID {
	return e.keyID
}

func wrapAttemptError(keyID GenericAPIKeyID, err error) error {
	if err == nil {
		return nil
	}
	return &CreateAttemptError{cause: err, keyID: keyID}
}

type APIKeyFact struct {
	KeyID     GenericAPIKeyID
	Name      accounts.DisplayLabel
	CreatedAt accounts.Timestamp
}

type apiKeyCreationState struct {
	mu        sync.Mutex
	keyID     GenericAPIKeyID
	name      accounts.DisplayLabel
	createdAt accounts.Timestamp
	rawKey    []byte
	disposed  bool
}

type APIKeyCreationResult struct {
	state *apiKeyCreationState
}

func newAPIKeyCreationResult(
	keyID GenericAPIKeyID,
	name accounts.DisplayLabel,
	createdAt accounts.Timestamp,
	rawKey []byte,
) APIKeyCreationResult {
	return APIKeyCreationResult{
		state: &apiKeyCreationState{
			keyID:     keyID,
			name:      name,
			createdAt: createdAt,
			rawKey:    rawKey,
		},
	}
}

func (r APIKeyCreationResult) KeyID() GenericAPIKeyID {
	if r.state == nil {
		return GenericAPIKeyID{}
	}
	r.state.mu.Lock()
	defer r.state.mu.Unlock()
	return r.state.keyID
}

func (r APIKeyCreationResult) Name() accounts.DisplayLabel {
	if r.state == nil {
		return accounts.DisplayLabel{}
	}
	r.state.mu.Lock()
	defer r.state.mu.Unlock()
	return r.state.name
}

func (r APIKeyCreationResult) CreatedAt() accounts.Timestamp {
	if r.state == nil {
		return accounts.Timestamp{}
	}
	r.state.mu.Lock()
	defer r.state.mu.Unlock()
	return r.state.createdAt
}

func (r APIKeyCreationResult) UseRawKey(callback func([]byte) error) error {
	if r.state == nil {
		return ErrResultDisposed
	}
	if callback == nil {
		return invalidContract("key_callback", "must not be nil")
	}
	r.state.mu.Lock()
	if r.state.disposed || len(r.state.rawKey) == 0 {
		r.state.mu.Unlock()
		return ErrResultDisposed
	}
	temporary := bytes.Clone(r.state.rawKey)
	r.state.mu.Unlock()

	defer clear(temporary)
	if err := callback(temporary); err != nil {
		return sensitiveCallbackError{cause: err}
	}
	return nil
}

func (r APIKeyCreationResult) Dispose() {
	if r.state == nil {
		return
	}
	r.state.mu.Lock()
	defer r.state.mu.Unlock()
	if r.state.disposed {
		return
	}
	clear(r.state.rawKey)
	r.state.rawKey = nil
	r.state.disposed = true
}

func (r APIKeyCreationResult) String() string   { return redactedValue }
func (r APIKeyCreationResult) GoString() string { return redactedValue }

func (r APIKeyCreationResult) Format(state fmt.State, verb rune) {
	formatRedacted(state, verb)
}

func (r APIKeyCreationResult) MarshalJSON() ([]byte, error) {
	return nil, sensitiveValueNotSerializableError{}
}

type APIKeyManagement struct {
	repository StateRepository
	clock      func() time.Time
	csprng     io.Reader
}

func NewAPIKeyManagement(
	repository StateRepository,
	clock func() time.Time,
	csprng io.Reader,
) (*APIKeyManagement, error) {
	if nilStateRepository(repository) || clock == nil {
		return nil, ErrKeyManagementNil
	}
	rng := csprng
	if rng == nil {
		rng = rand.Reader
	}
	return &APIKeyManagement{
		repository: repository,
		clock:      clock,
		csprng:     rng,
	}, nil
}

func (m *APIKeyManagement) Create(
	ctx context.Context,
	name accounts.DisplayLabel,
) (result APIKeyCreationResult, err error) {
	if m == nil || nilStateRepository(m.repository) || m.clock == nil || m.csprng == nil {
		return APIKeyCreationResult{}, ErrKeyManagementNil
	}
	if ctx == nil {
		return APIKeyCreationResult{}, invalidContract("context", "must not be nil")
	}
	if err := ValidateAPIKeyCreateName(name); err != nil {
		return APIKeyCreationResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return APIKeyCreationResult{}, err
	}

	snapshot, loadErr := m.repository.Load(ctx)
	defer disposeStateCredentials(&snapshot)
	if loadErr != nil {
		return APIKeyCreationResult{}, loadErr
	}
	if err := snapshot.Validate(); err != nil {
		return APIKeyCreationResult{}, err
	}

	if len(snapshot.GenericAPIKeys) >= 64 {
		return APIKeyCreationResult{}, ErrKeyCapacityExceeded
	}

	// 1. Generate key_id (16 CSPRNG bytes hex-encoded = 32 lowercase hex characters)
	existingIDs := make(map[string]struct{}, len(snapshot.GenericAPIKeys))
	for _, k := range snapshot.GenericAPIKeys {
		existingIDs[k.ID.String()] = struct{}{}
	}

	const maxKeyIDGenerationAttempts = 32
	var keyID GenericAPIKeyID
	var idBytes [16]byte
	for attempt := 0; attempt < maxKeyIDGenerationAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return APIKeyCreationResult{}, err
		}
		if _, err := io.ReadFull(m.csprng, idBytes[:]); err != nil {
			return APIKeyCreationResult{}, err
		}
		candidateIDStr := hex.EncodeToString(idBytes[:])
		parsedID, err := ParseGenericAPIKeyID(candidateIDStr)
		if err != nil {
			return APIKeyCreationResult{}, err
		}
		if _, exists := existingIDs[parsedID.String()]; !exists {
			keyID = parsedID
			break
		}
	}
	if keyID.String() == "" {
		return APIKeyCreationResult{}, errors.New("key_id_collision_limit_exceeded")
	}

	// 2. Generate pre-commit raw key into mutable owned buffer
	rawKeyBuf := make([]byte, 43)
	rawKeyTransferred := false
	defer func() {
		if !rawKeyTransferred {
			clear(rawKeyBuf)
		}
	}()

	var randomBytes [32]byte
	defer clear(randomBytes[:])
	if _, err := io.ReadFull(m.csprng, randomBytes[:]); err != nil {
		return APIKeyCreationResult{}, wrapAttemptError(keyID, err)
	}
	base64.RawURLEncoding.Encode(rawKeyBuf, randomBytes[:])

	verifier, err := NewGenericAPIKeyVerifierFromRaw(rawKeyBuf)
	if err != nil {
		return APIKeyCreationResult{}, wrapAttemptError(keyID, err)
	}

	now, err := accounts.ParseTimestamp(m.clock().UTC().Format(time.RFC3339Nano))
	if err != nil {
		return APIKeyCreationResult{}, wrapAttemptError(keyID, err)
	}
	createdKey := GenericAPIKey{
		ID:        keyID,
		Name:      name,
		CreatedAt: now,
		Verifier:  verifier,
	}

	commitReq := CommitRequest{
		ExpectedRevision:    snapshot.Revision,
		Accounts:            snapshot.Accounts,
		PlatformCredentials: snapshot.PlatformCredentials,
		KeyMutation: &KeyMutation{
			Type:       KeyMutationCreate,
			CreatedKey: &createdKey,
		},
		AccountGenerationPreconditions:  nil,
		PlatformGenerationPreconditions: nil,
	}

	commitResult, commitErr := m.commit(ctx, commitReq)
	defer disposeStateCredentials(&commitResult.Snapshot)
	if commitErr != nil {
		return APIKeyCreationResult{}, wrapAttemptError(keyID, commitErr)
	}

	// 3. Verification of definitive delivery conditions
	if !commitResult.Changed ||
		commitResult.Snapshot.Validate() != nil ||
		commitResult.Snapshot.SchemaVersion != 2 {
		return APIKeyCreationResult{}, wrapAttemptError(keyID, ErrCommitUncertain)
	}

	found := false
	for _, k := range commitResult.Snapshot.GenericAPIKeys {
		if k.ID == keyID && k.Verifier.Equal(verifier) {
			found = true
			break
		}
	}
	if !found {
		return APIKeyCreationResult{}, wrapAttemptError(keyID, ErrCommitUncertain)
	}

	// Dispose state snapshots before transferring rawKeyBuf ownership so a panic
	// during credential cleanup still clears rawKeyBuf via its deferred handler.
	disposeStateCredentials(&commitResult.Snapshot)
	disposeStateCredentials(&snapshot)

	// Transfer raw buffer ownership to APIKeyCreationResult
	rawKeyTransferred = true
	return newAPIKeyCreationResult(keyID, name, now, rawKeyBuf), nil
}

func (m *APIKeyManagement) List(ctx context.Context) ([]APIKeyFact, error) {
	if m == nil || nilStateRepository(m.repository) {
		return nil, ErrKeyManagementNil
	}
	if ctx == nil {
		return nil, invalidContract("context", "must not be nil")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	snapshot, loadErr := m.repository.Load(ctx)
	defer disposeStateCredentials(&snapshot)
	if loadErr != nil {
		return nil, loadErr
	}
	if err := snapshot.Validate(); err != nil {
		return nil, err
	}

	if len(snapshot.GenericAPIKeys) == 0 {
		return []APIKeyFact{}, nil
	}

	facts := make([]APIKeyFact, len(snapshot.GenericAPIKeys))
	for i, k := range snapshot.GenericAPIKeys {
		facts[i] = APIKeyFact{
			KeyID:     k.ID,
			Name:      k.Name,
			CreatedAt: k.CreatedAt,
		}
	}

	sort.Slice(facts, func(i, j int) bool {
		if facts[i].CreatedAt.Time().Before(facts[j].CreatedAt.Time()) {
			return true
		}
		if facts[j].CreatedAt.Time().Before(facts[i].CreatedAt.Time()) {
			return false
		}
		return facts[i].KeyID.String() < facts[j].KeyID.String()
	})

	return facts, nil
}

func (m *APIKeyManagement) Delete(ctx context.Context, id GenericAPIKeyID) (bool, error) {
	if m == nil || nilStateRepository(m.repository) {
		return false, ErrKeyManagementNil
	}
	if ctx == nil {
		return false, invalidContract("context", "must not be nil")
	}
	if err := id.Validate(); err != nil {
		return false, err
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}

	snapshot, loadErr := m.repository.Load(ctx)
	defer disposeStateCredentials(&snapshot)
	if loadErr != nil {
		return false, loadErr
	}
	if err := snapshot.Validate(); err != nil {
		return false, err
	}

	commitReq := CommitRequest{
		ExpectedRevision:    snapshot.Revision,
		Accounts:            snapshot.Accounts,
		PlatformCredentials: snapshot.PlatformCredentials,
		KeyMutation: &KeyMutation{
			Type:     KeyMutationDelete,
			DeleteID: &id,
		},
		AccountGenerationPreconditions:  nil,
		PlatformGenerationPreconditions: nil,
	}

	result, err := m.commit(ctx, commitReq)
	defer disposeStateCredentials(&result.Snapshot)
	if err != nil {
		return false, err
	}
	return result.Changed, nil
}

func (m *APIKeyManagement) commit(ctx context.Context, request CommitRequest) (CommitResult, error) {
	commitContext, cancel := context.WithTimeout(ctx, apiKeyCommitTimeout)
	defer cancel()
	return m.repository.Commit(commitContext, request)
}

// ValidateAPIKeyCreateName is create-input policy shared by CLI and TUI. It
// deliberately does not change DisplayLabel or validation of stored records.
func ValidateAPIKeyCreateName(name accounts.DisplayLabel) error {
	if err := name.Validate(); err != nil {
		return err
	}
	if strings.HasPrefix(name.String(), "-") {
		return errors.New("invalid_api_key_name")
	}
	return nil
}
