package googlegemini

import (
	"bytes"
	"container/list"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"sync"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	"github.com/abenzerps/w8ro/internal/core/models"
)

const (
	maxContinuationRecords        = 2048
	maxContinuationSignatureBytes = maxSSEExecutionEventBytes
	// maxContinuationUpstreamIDBytes bounds a single Google Personal upstream
	// functionCall.id. Observed real values (e.g. Claude-backend
	// "toolu_vrtx_..." identifiers) are well under 100 bytes; 512 leaves
	// generous headroom while staying negligible against the shared
	// maxContinuationStoreBytes budget below, which it counts against
	// alongside signature bytes rather than a separate total.
	maxContinuationUpstreamIDBytes = 512
	maxContinuationStoreBytes      = 16 << 20
	continuationIdleTTL            = 24 * time.Hour
	toolCallIDRandomBytes          = 16
	toolCallIDAttempts             = 8
)

type continuationError string

const (
	errContinuationUnavailable continuationError = "continuation_unavailable"
	errContinuationTooLarge    continuationError = "continuation_too_large"
	errContinuationInternal    continuationError = "continuation_internal"
)

func (failure continuationError) Error() string { return string(failure) }

type personalContinuationIdentity struct {
	sessionID    string
	cascadeID    string
	trajectoryID string
	turn         int
}

type continuationBatchState struct {
	continued bool
}

type continuationBinding struct {
	accountID accounts.AccountID
	upstream  models.UpstreamExecutionModelID
	identity  personalContinuationIdentity
}

type continuationPut struct {
	binding        continuationBinding
	name           string
	arguments      []byte
	signature      []byte
	upstreamCallID []byte
}

type continuationRecord struct {
	publicID       string
	binding        continuationBinding
	name           string
	arguments      [sha256.Size]byte
	signature      []byte
	upstreamCallID []byte
	batch          *continuationBatchState
	lastUsed       time.Time
	element        *list.Element
}

type continuationSnapshot struct {
	publicID       string
	binding        continuationBinding
	name           string
	arguments      [sha256.Size]byte
	signature      []byte
	upstreamCallID []byte
	batch          *continuationBatchState
}

func (snapshot *continuationSnapshot) dispose() {
	if snapshot == nil {
		return
	}
	clear(snapshot.arguments[:])
	clear(snapshot.signature)
	clear(snapshot.upstreamCallID)
	*snapshot = continuationSnapshot{}
}

// signatureStore is Google-owned bounded continuation memory. It has no
// serialization surface and performs cleanup lazily without workers/tickers.
type signatureStore struct {
	mu         sync.Mutex
	clock      func() time.Time
	entropy    io.Reader
	records    map[string]*continuationRecord
	lru        *list.List
	totalBytes int
}

func newSignatureStore(clock func() time.Time, entropy io.Reader) (*signatureStore, error) {
	if clock == nil || interfaceNil(entropy) {
		return nil, errContinuationInternal
	}
	return &signatureStore{
		clock: clock, entropy: entropy, records: make(map[string]*continuationRecord), lru: list.New(),
	}, nil
}

func newProductionSignatureStore(clock func() time.Time) (*signatureStore, error) {
	return newSignatureStore(clock, rand.Reader)
}

func (store *signatureStore) putBatch(values []continuationPut) ([]string, error) {
	if store == nil || len(values) == 0 {
		return nil, errContinuationTooLarge
	}
	digests := make([][sha256.Size]byte, 0, len(values))
	defer func() {
		for index := range digests {
			clear(digests[index][:])
		}
	}()
	for _, value := range values {
		if len(value.upstreamCallID) > maxContinuationUpstreamIDBytes {
			return nil, errContinuationTooLarge
		}
		name, nameErr := app.ParseToolName(value.name)
		arguments, argumentsErr := app.NewToolArguments(value.arguments)
		canonicalArguments := arguments.JSON()
		validArguments := argumentsErr == nil && bytes.Equal(canonicalArguments, value.arguments)
		clear(canonicalArguments)
		if !validContinuationBinding(value.binding) || nameErr != nil || name.String() != value.name ||
			!validArguments ||
			len(value.signature) != 0 && len(value.signature) <= maxContinuationSignatureBytes && !validThoughtSignature(value.signature) ||
			len(value.upstreamCallID) != 0 && !validUpstreamFunctionCallID(value.upstreamCallID) {
			return nil, errContinuationUnavailable
		}
		digest, digestOK := arguments.CanonicalDigest()
		if !digestOK {
			return nil, errContinuationUnavailable
		}
		digests = append(digests, digest)
	}

	store.mu.Lock()
	defer store.mu.Unlock()
	now, err := store.nowLocked()
	if err != nil {
		return nil, err
	}
	store.purgeExpiredLocked(now)

	publicIDs := make([]string, 0, len(values))
	reserved := make(map[string]struct{}, len(values))
	for range values {
		publicID, idErr := store.uniqueIDLocked(reserved)
		if idErr != nil {
			return nil, idErr
		}
		publicIDs = append(publicIDs, publicID)
		reserved[publicID] = struct{}{}
	}

	batch := &continuationBatchState{}
	for index, value := range values {
		// Cache pressure never prevents publication. Oversize signatures are hints
		// we cannot retain; the bounded ID/account metadata remains useful.
		signature := value.signature
		if len(signature) > maxContinuationSignatureBytes {
			signature = nil
		}
		itemBytes := continuationRecordBytes(signature, value.upstreamCallID, value.binding)
		for len(store.records) >= maxContinuationRecords || store.totalBytes+itemBytes > maxContinuationStoreBytes {
			oldest := store.lru.Back()
			if oldest == nil {
				break
			}
			store.removeLocked(oldest)
		}
		// A missing eviction candidate must not turn cache pressure into an
		// infinite loop or a response failure. Publish the ID without caching.
		if len(store.records) >= maxContinuationRecords || store.totalBytes+itemBytes > maxContinuationStoreBytes {
			continue
		}
		record := &continuationRecord{
			publicID: publicIDs[index], binding: value.binding, name: value.name,
			arguments: digests[index], signature: bytes.Clone(signature),
			upstreamCallID: bytes.Clone(value.upstreamCallID), batch: batch, lastUsed: now,
		}
		record.element = store.lru.PushFront(record.publicID)
		store.records[record.publicID] = record
		store.totalBytes += continuationRecordBytes(record.signature, record.upstreamCallID, record.binding)
	}
	return publicIDs, nil
}

func continuationRecordBytes(signature, upstreamID []byte, binding continuationBinding) int {
	return len(signature) + len(upstreamID) +
		len(binding.identity.sessionID) +
		len(binding.identity.cascadeID) +
		len(binding.identity.trajectoryID)
}

// claimContinuation marks every parent batch as continued under the store lock
// and reports whether any batch was already continued by an earlier request.
// Callers perform any follow-up entropy generation outside the lock.
func (store *signatureStore) claimContinuation(batches []*continuationBatchState) bool {
	if store == nil || len(batches) == 0 {
		return false
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	forked := false
	for _, batch := range batches {
		if batch != nil && batch.continued {
			forked = true
			break
		}
	}
	for _, batch := range batches {
		if batch != nil {
			batch.continued = true
		}
	}
	return forked
}

func (store *signatureStore) lookup(publicID string) (continuationSnapshot, bool) {
	if store == nil || !validPublicToolCallID(publicID) {
		return continuationSnapshot{}, false
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	now, err := store.nowLocked()
	if err != nil {
		return continuationSnapshot{}, false
	}
	store.purgeExpiredLocked(now)
	record := store.records[publicID]
	if record == nil {
		return continuationSnapshot{}, false
	}
	record.lastUsed = now
	store.lru.MoveToFront(record.element)
	return snapshotContinuationRecord(record), true
}

// preferredAccount reads identity only, under one lock, without cloning secrets
// or changing LRU order, lastUsed, or the store's contents.
func (store *signatureStore) preferredAccount(publicIDs []string) (accounts.AccountID, bool) {
	if store == nil || len(publicIDs) == 0 {
		return accounts.AccountID{}, false
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	now, err := store.nowLocked()
	if err != nil {
		return accounts.AccountID{}, false
	}
	var preferred accounts.AccountID
	found := false
	for _, publicID := range publicIDs {
		if !validPublicToolCallID(publicID) {
			continue
		}
		record := store.records[publicID]
		if record == nil || record.lastUsed.IsZero() || !now.Before(record.lastUsed.Add(continuationIdleTTL)) {
			continue
		}
		if record.binding.accountID.Validate() != nil || found && preferred != record.binding.accountID {
			return accounts.AccountID{}, false
		}
		preferred, found = record.binding.accountID, true
	}
	return preferred, found
}

func (store *signatureStore) nowLocked() (time.Time, error) {
	if store.clock == nil {
		return time.Time{}, errContinuationInternal
	}
	now := store.clock().UTC()
	if now.IsZero() {
		return time.Time{}, errContinuationInternal
	}
	return now, nil
}

func (store *signatureStore) purgeExpiredLocked(now time.Time) {
	for element := store.lru.Back(); element != nil; {
		previous := element.Prev()
		record := store.records[element.Value.(string)]
		if record != nil && now.Before(record.lastUsed.Add(continuationIdleTTL)) {
			return
		}
		store.removeLocked(element)
		element = previous
	}
}

func (store *signatureStore) removeLocked(element *list.Element) {
	if element == nil {
		return
	}
	publicID, ok := element.Value.(string)
	if !ok {
		store.lru.Remove(element)
		return
	}
	record := store.records[publicID]
	if record != nil {
		store.totalBytes -= continuationRecordBytes(record.signature, record.upstreamCallID, record.binding)
		clear(record.arguments[:])
		clear(record.signature)
		clear(record.upstreamCallID)
		delete(store.records, publicID)
	}
	store.lru.Remove(element)
}

const publicToolCallIDPrefix = "call"

func (store *signatureStore) uniqueIDLocked(reserved map[string]struct{}) (string, error) {
	random := make([]byte, toolCallIDRandomBytes)
	defer clear(random)
	for range toolCallIDAttempts {
		clear(random)
		if _, err := io.ReadFull(store.entropy, random); err != nil {
			return "", errContinuationInternal
		}
		publicID := publicToolCallIDPrefix + hex.EncodeToString(random)
		if _, exists := store.records[publicID]; exists {
			continue
		}
		if _, exists := reserved[publicID]; exists {
			continue
		}
		return publicID, nil
	}
	return "", errContinuationInternal
}

func snapshotContinuationRecord(record *continuationRecord) continuationSnapshot {
	return continuationSnapshot{
		publicID: record.publicID, binding: record.binding, name: record.name,
		arguments: record.arguments, signature: bytes.Clone(record.signature),
		upstreamCallID: bytes.Clone(record.upstreamCallID), batch: record.batch,
	}
}

func validContinuationBinding(binding continuationBinding) bool {
	if binding.accountID.Validate() != nil || binding.upstream.Validate() != nil {
		return false
	}
	if binding.identity == (personalContinuationIdentity{}) {
		return true
	}
	return validPersonalContinuationIdentity(binding.identity)
}

func validPublicToolCallID(value string) bool {
	if len(value) != len(publicToolCallIDPrefix)+toolCallIDRandomBytes*2 || value[:len(publicToolCallIDPrefix)] != publicToolCallIDPrefix {
		return false
	}
	for index := len(publicToolCallIDPrefix); index < len(value); index++ {
		character := value[index]
		if character < '0' || character > '9' {
			if character < 'a' || character > 'f' {
				return false
			}
		}
	}
	return true
}
