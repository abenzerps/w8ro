package googlegemini

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

type continuationTestClock struct {
	mu  sync.Mutex
	now time.Time
}

func (clock *continuationTestClock) read() time.Time {
	clock.mu.Lock()
	defer clock.mu.Unlock()
	return clock.now
}

func (clock *continuationTestClock) advance(duration time.Duration) {
	clock.mu.Lock()
	clock.now = clock.now.Add(duration)
	clock.mu.Unlock()
}

type incrementingEntropy struct {
	mu      sync.Mutex
	counter uint64
}

func (entropy *incrementingEntropy) Read(value []byte) (int, error) {
	entropy.mu.Lock()
	defer entropy.mu.Unlock()
	entropy.counter++
	for index := range value {
		value[index] = byte(index * 17)
	}
	if len(value) >= 8 {
		binary.BigEndian.PutUint64(value[len(value)-8:], entropy.counter)
	}
	return len(value), nil
}

func TestSignatureStoreAcceptsAbsentAndRejectsInvalidPresentSignature(t *testing.T) {
	store, err := newSignatureStore(
		func() time.Time { return executionTestNow },
		&incrementingEntropy{},
	)
	if err != nil {
		t.Fatal(err)
	}
	binding := continuationTestBinding(t)
	publicIDs, err := store.putBatch([]continuationPut{{
		binding: binding, name: "lookup", arguments: []byte(`{}`),
	}})
	if err != nil || len(publicIDs) != 1 || store.totalBytes != 0 {
		t.Fatalf("absent signature store result: ids=%v bytes=%d err=%v", publicIDs, store.totalBytes, err)
	}
	snapshot, found := store.lookup(publicIDs[0])
	if !found || len(snapshot.signature) != 0 {
		snapshot.dispose()
		t.Fatalf("absent signature snapshot: signature=%q err=%v", snapshot.signature, err)
	}
	snapshot.dispose()
	if _, err := store.putBatch([]continuationPut{{
		binding: binding, name: "lookup", arguments: []byte(`{}`), signature: []byte(`""`),
	}}); !errors.Is(err, errContinuationUnavailable) {
		t.Fatalf("invalid present signature error = %v", err)
	}
}

// TestSignatureStoreUpstreamCallIDAcceptsAbsentRejectsInvalidAndBoundsOversize
// mirrors TestSignatureStoreAcceptsAbsentAndRejectsInvalidPresentSignature for
// the provider-private upstream call ID field: absent is accepted with
// no byte cost, an invalid present value is rejected at the store boundary
// (independent of any decode-time validation the caller may already have
// done), and a value over maxContinuationUpstreamIDBytes is rejected as
// oversize rather than merely invalid.
func TestSignatureStoreUpstreamCallIDAcceptsAbsentRejectsInvalidAndBoundsOversize(t *testing.T) {
	store, err := newSignatureStore(
		func() time.Time { return executionTestNow },
		&incrementingEntropy{},
	)
	if err != nil {
		t.Fatal(err)
	}
	binding := continuationTestBinding(t)
	publicIDs, err := store.putBatch([]continuationPut{{
		binding: binding, name: "lookup", arguments: []byte(`{}`),
	}})
	if err != nil || len(publicIDs) != 1 || store.totalBytes != 0 {
		t.Fatalf("absent upstream id store result: ids=%v bytes=%d err=%v", publicIDs, store.totalBytes, err)
	}
	snapshot, found := store.lookup(publicIDs[0])
	if !found || len(snapshot.upstreamCallID) != 0 {
		snapshot.dispose()
		t.Fatalf("absent upstream id snapshot: upstreamCallID=%q err=%v", snapshot.upstreamCallID, err)
	}
	snapshot.dispose()
	if _, err := store.putBatch([]continuationPut{{
		binding: binding, name: "lookup", arguments: []byte(`{}`), upstreamCallID: []byte(`""`),
	}}); !errors.Is(err, errContinuationUnavailable) {
		t.Fatalf("invalid present upstream id error = %v", err)
	}
	oversize := append([]byte{'"'}, bytes.Repeat([]byte{'x'}, maxContinuationUpstreamIDBytes)...)
	oversize = append(oversize, '"')
	if _, err := store.putBatch([]continuationPut{{
		binding: binding, name: "lookup", arguments: []byte(`{}`), upstreamCallID: oversize,
	}}); !errors.Is(err, errContinuationTooLarge) {
		t.Fatalf("oversize upstream id error = %v", err)
	}
	// putBatch is the authoritative store-boundary validation, so a
	// well-formed-but-not-marshal-stable value (Go's default json.Marshal
	// would HTML-escape the embedded '<') must be independently rejected
	// here too, not only at decode time.
	if _, err := store.putBatch([]continuationPut{{
		binding: binding, name: "lookup", arguments: []byte(`{}`),
		upstreamCallID: []byte(`"toolu_vrtx_<unsafe>"`),
	}}); !errors.Is(err, errContinuationUnavailable) {
		t.Fatalf("non-marshal-stable upstream id error = %v", err)
	}
}

// TestSignatureStorePutBatchClonesUpstreamCallIDIndependently proves putBatch
// does not alias the caller-owned continuationPut.upstreamCallID slice: the
// store's record must survive the caller wiping its own copy after the call
// returns, exactly as it already does for signature.
func TestSignatureStorePutBatchClonesUpstreamCallIDIndependently(t *testing.T) {
	store, err := newSignatureStore(
		func() time.Time { return executionTestNow },
		&incrementingEntropy{},
	)
	if err != nil {
		t.Fatal(err)
	}
	binding := continuationTestBinding(t)
	callerOwned := []byte(`"toolu_vrtx_CALLER_OWNED"`)
	publicIDs, err := store.putBatch([]continuationPut{{
		binding: binding, name: "lookup", arguments: []byte(`{}`), upstreamCallID: callerOwned,
	}})
	if err != nil || len(publicIDs) != 1 {
		t.Fatalf("upstream id store insert mismatch: ids=%v err=%v", publicIDs, err)
	}
	clear(callerOwned)
	snapshot, found := store.lookup(publicIDs[0])
	if !found || !bytes.Equal(snapshot.upstreamCallID, []byte(`"toolu_vrtx_CALLER_OWNED"`)) {
		snapshot.dispose()
		t.Fatalf("store aliased caller-owned upstream id bytes: got=%q err=%v", snapshot.upstreamCallID, err)
	}
	snapshot.dispose()
}

func TestSignatureStoreBoundsLRUEvictionCollisionAndWipe(t *testing.T) {
	clock := &continuationTestClock{now: executionTestNow}
	store, err := newSignatureStore(clock.read, &incrementingEntropy{})
	if err != nil {
		t.Fatal(err)
	}
	binding := continuationTestBinding(t)
	ids := make([]string, 0, maxContinuationRecords)
	for index := 0; index < maxContinuationRecords; index++ {
		inserted, insertErr := store.putBatch([]continuationPut{{
			binding: binding, name: "tool", arguments: []byte(`{}`), signature: []byte(`"s"`),
			upstreamCallID: []byte(`"id"`),
		}})
		if insertErr != nil {
			t.Fatal(insertErr)
		}
		ids = append(ids, inserted[0])
	}
	touched, found := store.lookup(ids[0])
	if !found {
		t.Fatal("touched record missing")
	}
	touched.dispose()
	oldestRecord := store.records[ids[1]]
	oldestSignature := oldestRecord.signature
	oldestArguments := oldestRecord.arguments[:]
	oldestUpstreamCallID := oldestRecord.upstreamCallID
	inserted, err := store.putBatch([]continuationPut{{
		binding: binding, name: "tool", arguments: []byte(`{}`), signature: []byte(`"n"`),
		upstreamCallID: []byte(`"id"`),
	}})
	if err != nil || len(inserted) != 1 {
		t.Fatal(err)
	}
	if snapshot, found := store.lookup(ids[0]); !found {
		snapshot.dispose()
		t.Fatal("recently used record was evicted")
	} else {
		snapshot.dispose()
	}
	if snapshot, found := store.lookup(ids[1]); found {
		snapshot.dispose()
		t.Fatal("least-recently-used record was retained")
	}
	if !bytes.Equal(oldestArguments, make([]byte, len(oldestArguments))) {
		t.Fatal("evicted argument digest was not wiped")
	}
	if !bytes.Equal(oldestSignature, make([]byte, len(oldestSignature))) {
		t.Fatal("evicted signature bytes were not wiped")
	}
	if !bytes.Equal(oldestUpstreamCallID, make([]byte, len(oldestUpstreamCallID))) {
		t.Fatal("evicted upstream call ID bytes were not wiped")
	}

	retained := store.records[inserted[0]].signature
	retainedUpstreamCallID := store.records[inserted[0]].upstreamCallID
	store.reset()
	if len(store.records) != 0 || store.totalBytes != 0 || store.lru.Len() != 0 ||
		!bytes.Equal(retained, make([]byte, len(retained))) ||
		!bytes.Equal(retainedUpstreamCallID, make([]byte, len(retainedUpstreamCallID))) {
		t.Fatal("reset did not clear and wipe the store")
	}

	tooLargeSignature := append([]byte{'"'}, bytes.Repeat([]byte{'x'}, maxContinuationSignatureBytes)...)
	tooLargeSignature = append(tooLargeSignature, '"')
	oversizeIDs, err := store.putBatch([]continuationPut{{binding: binding, name: "tool", arguments: []byte(`{}`), signature: tooLargeSignature}})
	if err != nil {
		t.Fatalf("oversize signature rejected response: %v", err)
	}
	snapshot, found := store.lookup(oversizeIDs[0])
	defer snapshot.dispose()
	if !found || len(snapshot.signature) != 0 {
		t.Fatal("oversize signature was retained")
	}

	collisionStore, err := newSignatureStore(clock.read, bytes.NewReader(make([]byte, toolCallIDRandomBytes*(toolCallIDAttempts+1))))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := collisionStore.putBatch([]continuationPut{{
		binding: binding, name: "tool", arguments: []byte(`{}`), signature: []byte(`"a"`),
	}}); err != nil {
		t.Fatal(err)
	}
	if _, err := collisionStore.putBatch([]continuationPut{{
		binding: binding, name: "tool", arguments: []byte(`{}`), signature: []byte(`"b"`),
	}}); !errors.Is(err, errContinuationInternal) {
		t.Fatalf("eight collisions did not fail safely: %v", err)
	}
}

func TestSignatureStoreTotalSensitiveByteBound(t *testing.T) {
	clock := &continuationTestClock{now: executionTestNow}
	store, err := newSignatureStore(clock.read, &incrementingEntropy{})
	if err != nil {
		t.Fatal(err)
	}
	binding := continuationTestBinding(t)
	maxSignature := append([]byte{'"'}, bytes.Repeat([]byte{'x'}, maxContinuationSignatureBytes-2)...)
	maxSignature = append(maxSignature, '"')
	for range maxContinuationStoreBytes / maxContinuationSignatureBytes {
		if _, err := store.putBatch([]continuationPut{{
			binding: binding, name: "tool", arguments: []byte(`{}`), signature: maxSignature,
		}}); err != nil {
			t.Fatal(err)
		}
	}
	if store.totalBytes != maxContinuationStoreBytes || len(store.records) != maxContinuationStoreBytes/maxContinuationSignatureBytes {
		t.Fatalf("store byte bound mismatch: bytes=%d records=%d", store.totalBytes, len(store.records))
	}
	oldestID := store.lru.Back().Value.(string)
	oldestSignature := store.records[oldestID].signature
	if _, err := store.putBatch([]continuationPut{{
		binding: binding, name: "tool", arguments: []byte(`{}`), signature: []byte(`"next"`),
	}}); err != nil {
		t.Fatal(err)
	}
	if store.totalBytes > maxContinuationStoreBytes || store.records[oldestID] != nil ||
		!bytes.Equal(oldestSignature, make([]byte, len(oldestSignature))) {
		t.Fatal("total-byte LRU eviction did not preserve the bound and wipe sensitive bytes")
	}
}

func continuationTestBinding(t *testing.T) continuationBinding {
	t.Helper()
	account := executionTestAccount(t, personalKind, personalScope)
	base := executionTestRequest(t, "gemini", account, "gemini-continuation-store", true, nil)
	return continuationBinding{accountID: account.ID, upstream: base.Model().Variant().UpstreamExecutionModelID()}
}

func TestPublicToolCallIDFormatValidation(t *testing.T) {
	re := regexp.MustCompile(`^call[0-9a-f]{32}$`)

	validCases := []string{
		"call00000000000000000000000000000000",
		"callffffffffffffffffffffffffffffffff",
		"call0123456789abcdef0123456789abcdef",
		"calla1b2c3d4e5f60718293a4b5c6d7e8f90",
	}
	for _, tc := range validCases {
		if !validPublicToolCallID(tc) {
			t.Errorf("validPublicToolCallID(%q) = false, want true", tc)
		}
		if !re.MatchString(tc) {
			t.Errorf("valid case %q does not match regex ^call[0-9a-f]{32}$", tc)
		}
		if len(tc) != 36 {
			t.Errorf("len(%q) = %d, want 36", tc, len(tc))
		}
	}

	invalidCases := []struct {
		id     string
		reason string
	}{
		{"", "empty string"},
		{"call", "prefix only"},
		{"call0123456789abcdef0123456789abcde", "35 bytes (too short)"},
		{"call0123456789abcdef0123456789abcdef0", "37 bytes (too long)"},
		{"call_0123456789abcdef0123456789abcdef", "historical format with underscore (len 37)"},
		{"call_0123456789abcdef0123456789abcde", "historical prefix but 36 bytes (underscore inside hex)"},
		{"CALL0123456789abcdef0123456789abcdef", "uppercase prefix"},
		{"cal10123456789abcdef0123456789abcdef", "prefix typo"},
		{"toll0123456789abcdef0123456789abcdef", "wrong prefix"},
		{"call0123456789ABCDEF0123456789abcdef", "uppercase hex characters"},
		{"call0123456789abcdef0123456789abcdeg", "non-hex letter g"},
		{"call0123456789abcdef-123456789abcdef", "dash instead of hex"},
		{"call0123456789abcdef:123456789abcdef", "colon instead of hex"},
		{"call0123456789abcdef 123456789abcdef", "space instead of hex"},
	}
	for _, tc := range invalidCases {
		if validPublicToolCallID(tc.id) {
			t.Errorf("validPublicToolCallID(%q) = true, want false (reason: %s)", tc.id, tc.reason)
		}
	}
}

func TestSignatureStoreCollisionHandling(t *testing.T) {
	clock := &continuationTestClock{now: executionTestNow}
	collidingEntropy := &staticEntropyReader{
		sequence: [][]byte{
			// First attempt produces a seed that will collide with pre-populated record
			bytes.Repeat([]byte{0xaa}, toolCallIDRandomBytes),
			// Second attempt produces an ID that will collide with reserved set
			bytes.Repeat([]byte{0xbb}, toolCallIDRandomBytes),
			// Third attempt produces a unique ID
			bytes.Repeat([]byte{0xcc}, toolCallIDRandomBytes),
		},
	}
	store, err := newSignatureStore(clock.read, collidingEntropy)
	if err != nil {
		t.Fatal(err)
	}

	// Pre-populate store with ID generated by 0xaa seed
	idAA := publicToolCallIDPrefix + strings.Repeat("aa", toolCallIDRandomBytes)
	store.records[idAA] = &continuationRecord{publicID: idAA}

	// Reserve ID generated by 0xbb seed
	idBB := publicToolCallIDPrefix + strings.Repeat("bb", toolCallIDRandomBytes)
	reserved := map[string]struct{}{
		idBB: {},
	}

	// uniqueIDLocked should skip AA (exists in records) and BB (exists in reserved), returning CC
	store.mu.Lock()
	allocatedID, err := store.uniqueIDLocked(reserved)
	store.mu.Unlock()
	if err != nil {
		t.Fatalf("uniqueIDLocked failed after collisions: %v", err)
	}
	idCC := publicToolCallIDPrefix + strings.Repeat("cc", toolCallIDRandomBytes)
	if allocatedID != idCC {
		t.Fatalf("allocatedID = %q, want %q", allocatedID, idCC)
	}

	// Now test complete collision exhaustion (toolCallIDAttempts = 8)
	exhaustingEntropy := &staticEntropyReader{
		sequence: make([][]byte, toolCallIDAttempts+1),
	}
	for i := range exhaustingEntropy.sequence {
		exhaustingEntropy.sequence[i] = bytes.Repeat([]byte{0xaa}, toolCallIDRandomBytes)
	}
	exhaustingStore, err := newSignatureStore(clock.read, exhaustingEntropy)
	if err != nil {
		t.Fatal(err)
	}
	exhaustingStore.records[idAA] = &continuationRecord{publicID: idAA}

	exhaustingStore.mu.Lock()
	_, err = exhaustingStore.uniqueIDLocked(nil)
	exhaustingStore.mu.Unlock()
	if !errors.Is(err, errContinuationInternal) {
		t.Fatalf("uniqueIDLocked exhaustion err = %v, want errContinuationInternal", err)
	}
}

type staticEntropyReader struct {
	mu       sync.Mutex
	sequence [][]byte
	index    int
}

func (r *staticEntropyReader) Read(p []byte) (n int, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.index >= len(r.sequence) {
		return 0, io.EOF
	}
	item := r.sequence[r.index]
	r.index++
	copy(p, item)
	return len(p), nil
}

func TestPublicToolCallIDOpenClawSanitizerFixedPoint(t *testing.T) {
	clock := &continuationTestClock{now: executionTestNow}
	store, err := newSignatureStore(clock.read, &incrementingEntropy{})
	if err != nil {
		t.Fatal(err)
	}
	binding := continuationTestBinding(t)
	publicIDs, err := store.putBatch([]continuationPut{
		{binding: binding, name: "tool1", arguments: []byte(`{}`), signature: []byte(`"sig1"`)},
		{binding: binding, name: "tool2", arguments: []byte(`{}`), signature: []byte(`"sig2"`)},
	})
	if err != nil || len(publicIDs) != 2 {
		t.Fatalf("putBatch failed: ids=%v err=%v", publicIDs, err)
	}

	// OpenClaw 2026.7.1-2 mode: "strict" sanitizer regex:
	// id.replace(/[^a-zA-Z0-9]/g, "")
	openclawStrictSanitizer := func(id string) string {
		var b strings.Builder
		for _, r := range id {
			if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
				b.WriteRune(r)
			}
		}
		return b.String()
	}

	for _, id := range publicIDs {
		sanitized := openclawStrictSanitizer(id)
		if sanitized != id {
			t.Fatalf("OpenClaw sanitizer mutated new public tool-call ID: before=%q after=%q", id, sanitized)
		}
		if len(sanitized) != 36 {
			t.Fatalf("sanitized ID len = %d, want 36", len(sanitized))
		}
	}

	// Historical format: "call_" + 32-hex
	historicalID := "call_0123456789abcdef0123456789abcdef"
	historicalSanitized := openclawStrictSanitizer(historicalID)
	if historicalSanitized == historicalID {
		t.Fatalf("historical ID was unexpectedly preserved by OpenClaw sanitizer: %q", historicalID)
	}
	if historicalSanitized != "call0123456789abcdef0123456789abcdef" {
		t.Fatalf("historicalSanitized = %q, want call0123456789abcdef0123456789abcdef", historicalSanitized)
	}
}

func TestSignatureStorePurgeStopsAtFirstUnexpiredRecord(t *testing.T) {
	clock := &continuationTestClock{now: executionTestNow}
	store, err := newSignatureStore(clock.read, &incrementingEntropy{})
	if err != nil {
		t.Fatal(err)
	}
	binding := continuationTestBinding(t)
	ids, err := store.putBatch([]continuationPut{
		{binding: binding, name: "tool", arguments: []byte(`{}`)},
		{binding: binding, name: "tool", arguments: []byte(`{}`)},
		{binding: binding, name: "tool", arguments: []byte(`{}`)},
	})
	if err != nil || len(ids) != 3 {
		t.Fatalf("insert = %v/%v", ids, err)
	}

	clock.advance(continuationIdleTTL + time.Minute)
	clock.mu.Lock()
	now := clock.now
	clock.mu.Unlock()
	expiredFront, fresh, expiredBack := ids[2], ids[1], ids[0]
	store.mu.Lock()
	store.records[fresh].lastUsed = now
	if store.records[expiredFront].lastUsed.Add(continuationIdleTTL).After(now) ||
		store.records[expiredBack].lastUsed.Add(continuationIdleTTL).After(now) ||
		!now.Before(store.records[fresh].lastUsed.Add(continuationIdleTTL)) {
		store.mu.Unlock()
		t.Fatal("test records do not have the intended expiry order")
	}
	// A clock rollback can leave an expired record ahead of the first unexpired
	// record: expiredFront, fresh, expiredBack. Purge must remove the expired
	// back record, stop at the fresh record, and leave the expired record ahead
	// of it untouched instead of scanning the whole list.
	store.purgeExpiredLocked(now)
	store.mu.Unlock()

	if store.records[expiredBack] != nil || store.lru.Len() != 2 {
		t.Fatal("expired record at the LRU back was not purged")
	}
	if store.records[fresh] == nil {
		t.Fatal("purge removed the first unexpired record")
	}
	if store.records[expiredFront] == nil {
		t.Fatal("purge scanned past the first unexpired record")
	}
}

func TestSignatureStoreMissingEvictionCandidateSkipsCache(t *testing.T) {
	store, err := newSignatureStore(func() time.Time { return executionTestNow }, &incrementingEntropy{})
	if err != nil {
		t.Fatal(err)
	}
	// Defensive coverage for a full byte budget with no eviction candidate.
	// The request still receives all public IDs, without growing the cache.
	store.totalBytes = maxContinuationStoreBytes
	binding := continuationTestBinding(t)
	ids, err := store.putBatch([]continuationPut{
		{binding: binding, name: "tool", arguments: []byte(`{}`), signature: []byte(`"SENTINEL"`)},
		{binding: binding, name: "tool", arguments: []byte(`{}`), signature: []byte(`"SENTINEL"`)},
	})
	if err != nil || len(ids) != 2 || ids[0] == ids[1] || !validPublicToolCallID(ids[0]) || !validPublicToolCallID(ids[1]) {
		t.Fatalf("cache pressure prevented publication: %v", err)
	}
	if len(store.records) != 0 || store.lru.Len() != 0 || store.totalBytes != maxContinuationStoreBytes {
		t.Fatal("cache grew without space or an eviction candidate")
	}
}

func (store *signatureStore) reset() {
	if store == nil {
		return
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	for store.lru.Len() > 0 {
		store.removeLocked(store.lru.Back())
	}
}

func TestSignatureStore16MiBPeakAccountingAndFullEviction(t *testing.T) {
	clock := &continuationTestClock{now: executionTestNow}
	store, err := newSignatureStore(clock.read, &incrementingEntropy{})
	if err != nil {
		t.Fatal(err)
	}
	binding := continuationTestBinding(t)
	binding.identity = fixedPersonalContinuationIdentity()
	upstreamID := []byte(`"SENTINEL_UPSTREAM_CALL_ID_0123456789"`)
	identityBytes := len(binding.identity.sessionID) + len(binding.identity.cascadeID) + len(binding.identity.trajectoryID)
	// Size each signature so the record + identity + upstreamID fills close to 1 MiB.
	sigLen := maxContinuationSignatureBytes - len(upstreamID) - identityBytes
	sig := append([]byte{'"'}, bytes.Repeat([]byte{'s'}, sigLen-2)...)
	sig = append(sig, '"')

	for i := range 24 {
		if _, err := store.putBatch([]continuationPut{{
			binding:        binding,
			name:           "tool",
			arguments:      []byte(`{}`),
			signature:      sig,
			upstreamCallID: upstreamID,
		}}); err != nil {
			t.Fatalf("putBatch %d: %v", i, err)
		}
		if store.totalBytes > maxContinuationStoreBytes {
			t.Fatalf("step %d exceeded 16 MiB bound: totalBytes=%d > %d", i, store.totalBytes, maxContinuationStoreBytes)
		}
		computed := 0
		for _, rec := range store.records {
			computed += continuationRecordBytes(rec.signature, rec.upstreamCallID, rec.binding)
		}
		if store.totalBytes != computed {
			t.Fatalf("step %d accounting drift: totalBytes=%d computed=%d", i, store.totalBytes, computed)
		}
	}
	// Expire all records and verify totalBytes returns strictly to 0.
	clock.advance(continuationIdleTTL + time.Second)
	store.mu.Lock()
	store.purgeExpiredLocked(clock.read())
	totalAfter := store.totalBytes
	recordsAfter := len(store.records)
	store.mu.Unlock()
	if totalAfter != 0 || recordsAfter != 0 {
		t.Fatalf("full eviction left residue: totalBytes=%d records=%d", totalAfter, recordsAfter)
	}
}

func TestSignatureStoreEvictionSafeSharedBatchFork(t *testing.T) {
	clock := &continuationTestClock{now: executionTestNow}
	store, err := newSignatureStore(clock.read, &incrementingEntropy{})
	if err != nil {
		t.Fatal(err)
	}
	binding := continuationTestBinding(t)
	binding.identity = fixedPersonalContinuationIdentity()
	ids, err := store.putBatch([]continuationPut{
		{binding: binding, name: "tool_a", arguments: []byte(`{"k":"a"}`), signature: []byte(`"SIG_A"`)},
		{binding: binding, name: "tool_b", arguments: []byte(`{"k":"b"}`), signature: []byte(`"SIG_B"`)},
	})
	if err != nil {
		t.Fatal(err)
	}
	snapA, okA := store.lookup(ids[0])
	snapB, okB := store.lookup(ids[1])
	if !okA || !okB || snapA.batch == nil || snapA.batch != snapB.batch {
		t.Fatalf("parallel records did not share batch pointer: okA=%t okB=%t same=%t", okA, okB, snapA.batch == snapB.batch)
	}
	batchA, batchB := snapA.batch, snapB.batch
	snapA.dispose()
	snapB.dispose()

	// Evict both records via LRU before claiming continuation.
	store.reset()
	if _, stillPresent := store.lookup(ids[0]); stillPresent {
		t.Fatal("record A survived eviction")
	}
	if _, stillPresent := store.lookup(ids[1]); stillPresent {
		t.Fatal("record B survived eviction")
	}

	// Parallel claim of two references to the same batch must NOT self-fork.
	if forked := store.claimContinuation([]*continuationBatchState{batchA, batchB}); forked {
		t.Fatal("initial parallel claim of same batch falsely forked")
	}
	// A subsequent claim on the same evicted batch MUST detect a fork.
	if forked := store.claimContinuation([]*continuationBatchState{batchB}); !forked {
		t.Fatal("second continuation of evicted shared batch failed to detect fork")
	}
}
