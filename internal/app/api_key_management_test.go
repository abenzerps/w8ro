package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/core/accounts"
)

type memoryStateRepo struct {
	mu           sync.Mutex
	snapshot     StateSnapshot
	commitErr    error
	commitResult *CommitResult
	commitCalls  int
	lastRequest  CommitRequest
}

func cloneTestSnapshot(snapshot StateSnapshot) StateSnapshot {
	snapshot.Accounts = append([]StateAccount(nil), snapshot.Accounts...)
	clonedPlatforms := make([]PlatformCredential, len(snapshot.PlatformCredentials))
	for i, p := range snapshot.PlatformCredentials {
		clonedPlatforms[i] = p
		if p.GatewayKey != nil {
			_ = p.GatewayKey.UseBytes(func(b []byte) error {
				k, _ := NewPlatformGatewayKey(b)
				clonedPlatforms[i].GatewayKey = k
				return nil
			})
		}
	}
	snapshot.PlatformCredentials = clonedPlatforms
	snapshot.GenericAPIKeys = append([]GenericAPIKey(nil), snapshot.GenericAPIKeys...)
	if snapshot.ManagementCredential != nil {
		clone, _ := snapshot.ManagementCredential.Clone()
		snapshot.ManagementCredential = clone
	}
	return snapshot
}

func (r *memoryStateRepo) Load(ctx context.Context) (StateSnapshot, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return cloneTestSnapshot(r.snapshot), nil
}

func (r *memoryStateRepo) Commit(ctx context.Context, req CommitRequest) (CommitResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.commitCalls++
	r.lastRequest = req
	if r.commitErr != nil {
		return CommitResult{}, r.commitErr
	}
	if r.commitResult != nil {
		return *r.commitResult, nil
	}

	snap := cloneTestSnapshot(r.snapshot)
	snap.Revision++
	snap.SchemaVersion = 2
	if snap.ManagementCredential == nil {
		mgmt, err := NewManagementCredential(bytes.Repeat([]byte{0x61}, 32))
		if err != nil {
			return CommitResult{}, err
		}
		snap.ManagementCredential = mgmt
	}
	if req.KeyMutation != nil {
		switch req.KeyMutation.Type {
		case KeyMutationCreate:
			snap.GenericAPIKeys = append(snap.GenericAPIKeys, *req.KeyMutation.CreatedKey)
		case KeyMutationDelete:
			newKeys := make([]GenericAPIKey, 0, len(snap.GenericAPIKeys))
			found := false
			for _, k := range snap.GenericAPIKeys {
				if req.KeyMutation.DeleteID != nil && k.ID == *req.KeyMutation.DeleteID {
					found = true
				} else {
					newKeys = append(newKeys, k)
				}
			}
			snap.GenericAPIKeys = newKeys
			r.snapshot = snap
			return CommitResult{Changed: found, Snapshot: cloneTestSnapshot(snap)}, nil
		}
	}
	r.snapshot = snap
	return CommitResult{Changed: true, Snapshot: cloneTestSnapshot(snap)}, nil
}

type countingEntropyReader struct {
	mu    sync.Mutex
	reads int
}

func (r *countingEntropyReader) Read(p []byte) (n int, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reads++
	for i := range p {
		p[i] = byte(i + 1)
	}
	return len(p), nil
}

func testFixedClock() time.Time {
	t, _ := time.Parse(time.RFC3339Nano, "2026-10-10T12:00:00.123456789Z")
	return t
}

func TestAPIKeyManagementCreate_CommitBeforeDelivery(t *testing.T) {
	t.Parallel()
	repo := &memoryStateRepo{
		snapshot: StateSnapshot{
			SchemaVersion: 1,
			Revision:      1,
		},
	}
	m, err := NewAPIKeyManagement(repo, testFixedClock, nil)
	if err != nil {
		t.Fatalf("NewAPIKeyManagement() error = %v", err)
	}

	name, _ := accounts.ParseDisplayLabel("my-key")
	result, err := m.Create(context.Background(), name)
	if err != nil {
		t.Fatalf("Create() unexpected error = %v", err)
	}
	defer result.Dispose()

	if repo.commitCalls != 1 {
		t.Errorf("commit calls = %d, want 1", repo.commitCalls)
	}
	if result.Name() != name {
		t.Errorf("result Name = %v, want %v", result.Name(), name)
	}
	if len(result.KeyID().String()) != 32 {
		t.Errorf("invalid KeyID length = %d", len(result.KeyID().String()))
	}

	// Verify UseRawKey
	useCalled := false
	err = result.UseRawKey(func(raw []byte) error {
		useCalled = true
		if len(raw) != 43 {
			t.Errorf("borrowed raw key length = %d", len(raw))
		}
		expectedVerifier := sha256.Sum256(raw)
		if repo.lastRequest.KeyMutation.CreatedKey.Verifier.EqualDigest(expectedVerifier) != 1 {
			t.Error("verifier digest mismatch with raw key")
		}
		return nil
	})
	if err != nil || !useCalled {
		t.Fatalf("UseRawKey() error = %v", err)
	}

	if repo.snapshot.SchemaVersion != 2 || repo.snapshot.ManagementCredential == nil {
		t.Fatal("expected committed v2 state with management credential")
	}
}

func TestAPIKeyManagementCreate_CommitFailureNeverDeliversKey(t *testing.T) {
	t.Parallel()
	repo := &memoryStateRepo{
		snapshot: StateSnapshot{
			SchemaVersion: 1,
			Revision:      1,
		},
		commitErr: errors.New("simulated commit I/O error"),
	}
	m, _ := NewAPIKeyManagement(repo, testFixedClock, nil)
	name, _ := accounts.ParseDisplayLabel("failing-key")

	result, err := m.Create(context.Background(), name)
	if err == nil {
		t.Fatal("expected Create to fail on commit error")
	}
	if err := result.UseRawKey(func([]byte) error { return nil }); !errors.Is(err, ErrResultDisposed) {
		t.Errorf("expected ErrResultDisposed on failed result, got %v", err)
	}
}

func TestAPIKeyManagementCreate_CommitUncertain(t *testing.T) {
	t.Parallel()
	repo := &memoryStateRepo{
		snapshot: StateSnapshot{
			SchemaVersion: 1,
			Revision:      1,
		},
		commitResult: &CommitResult{
			Changed: false, // Changed = false -> uncertain
			Snapshot: StateSnapshot{
				SchemaVersion: 2,
				Revision:      2,
			},
		},
	}
	m, _ := NewAPIKeyManagement(repo, testFixedClock, nil)
	name, _ := accounts.ParseDisplayLabel("uncertain-key")

	result, err := m.Create(context.Background(), name)
	if !errors.Is(err, ErrCommitUncertain) {
		t.Fatalf("expected ErrCommitUncertain, got %v", err)
	}
	if err := result.UseRawKey(func([]byte) error { return nil }); !errors.Is(err, ErrResultDisposed) {
		t.Errorf("expected ErrResultDisposed on uncertain commit, got %v", err)
	}
}

func TestAPIKeyManagementCreate_CapacityLimit(t *testing.T) {
	t.Parallel()
	keys := make([]GenericAPIKey, 64)
	validVerifier, _ := NewGenericAPIKeyVerifierFromRaw([]byte("raw_key_sentinel_12345678901234567890"))
	for i := 0; i < 64; i++ {
		id, _ := ParseGenericAPIKeyID(fmt.Sprintf("%032x", i+1))
		label, _ := accounts.ParseDisplayLabel(fmt.Sprintf("key-%d", i+1))
		ts, _ := accounts.ParseTimestamp("2026-10-10T10:00:00Z")
		keys[i] = GenericAPIKey{
			ID:        id,
			Name:      label,
			CreatedAt: ts,
			Verifier:  validVerifier,
		}
	}
	mgmt, _ := NewManagementCredential(bytes.Repeat([]byte{1}, 32))
	repo := &memoryStateRepo{
		snapshot: StateSnapshot{
			SchemaVersion:        2,
			Revision:             10,
			GenericAPIKeys:       keys,
			ManagementCredential: mgmt,
		},
	}
	m, _ := NewAPIKeyManagement(repo, testFixedClock, nil)

	name, _ := accounts.ParseDisplayLabel("65th-key")
	_, err := m.Create(context.Background(), name)
	if !errors.Is(err, ErrKeyCapacityExceeded) {
		t.Fatalf("expected ErrKeyCapacityExceeded, got %v", err)
	}
	if repo.commitCalls != 0 {
		t.Errorf("commit should not be called when capacity exceeded")
	}
}

func TestAPIKeyManagementCreate_OnExistingV2State(t *testing.T) {
	t.Parallel()
	mgmtRaw := bytes.Repeat([]byte{2}, 32)
	mgmt, _ := NewManagementCredential(mgmtRaw)
	repo := &memoryStateRepo{
		snapshot: StateSnapshot{
			SchemaVersion:        2,
			Revision:             5,
			ManagementCredential: mgmt,
		},
	}
	m, _ := NewAPIKeyManagement(repo, testFixedClock, nil)
	name, _ := accounts.ParseDisplayLabel("key-on-v2")

	res, err := m.Create(context.Background(), name)
	if err != nil {
		t.Fatalf("unexpected error = %v", err)
	}
	defer res.Dispose()

	if err := repo.snapshot.ManagementCredential.UseBytes(func(got []byte) error {
		if !bytes.Equal(got, mgmtRaw) {
			t.Fatalf("existing management credential changed")
		}
		return nil
	}); err != nil {
		t.Fatalf("UseBytes() error = %v", err)
	}
}

func TestAPIKeyManagementList_DeterministicSorting(t *testing.T) {
	t.Parallel()
	t.Run("v1 or absent returns empty", func(t *testing.T) {
		repo := &memoryStateRepo{snapshot: StateSnapshot{SchemaVersion: 1, Revision: 1}}
		m, _ := NewAPIKeyManagement(repo, testFixedClock, nil)
		facts, err := m.List(context.Background())
		if err != nil {
			t.Fatalf("List() error = %v", err)
		}
		if len(facts) != 0 {
			t.Errorf("expected 0 facts for v1 state, got %d", len(facts))
		}
	})

	t.Run("sorted by CreatedAt then KeyID", func(t *testing.T) {
		ts1, _ := accounts.ParseTimestamp("2026-10-10T09:00:00Z")
		ts2, _ := accounts.ParseTimestamp("2026-10-10T10:00:00Z")
		idB, _ := ParseGenericAPIKeyID("bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")
		idA, _ := ParseGenericAPIKeyID("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
		idC, _ := ParseGenericAPIKeyID("cccccccccccccccccccccccccccccccc")

		name1, _ := accounts.ParseDisplayLabel("key-1")
		name2, _ := accounts.ParseDisplayLabel("key-2")
		name3, _ := accounts.ParseDisplayLabel("key-3")

		validVerifier, _ := NewGenericAPIKeyVerifierFromRaw([]byte("raw_key_sentinel_12345678901234567890"))
		mgmt, _ := NewManagementCredential(bytes.Repeat([]byte{3}, 32))
		repo := &memoryStateRepo{
			snapshot: StateSnapshot{
				SchemaVersion:        2,
				Revision:             3,
				ManagementCredential: mgmt,
				GenericAPIKeys: []GenericAPIKey{
					{ID: idC, Name: name3, CreatedAt: ts2, Verifier: validVerifier},
					{ID: idB, Name: name2, CreatedAt: ts1, Verifier: validVerifier},
					{ID: idA, Name: name1, CreatedAt: ts1, Verifier: validVerifier},
				},
			},
		}
		m, _ := NewAPIKeyManagement(repo, testFixedClock, nil)
		facts, err := m.List(context.Background())
		if err != nil {
			t.Fatalf("List() error = %v", err)
		}
		if len(facts) != 3 {
			t.Fatalf("got %d facts, want 3", len(facts))
		}
		// Expect order: idA (ts1), idB (ts1), idC (ts2)
		if facts[0].KeyID != idA {
			t.Errorf("facts[0].KeyID = %v, want %v", facts[0].KeyID, idA)
		}
		if facts[1].KeyID != idB {
			t.Errorf("facts[1].KeyID = %v, want %v", facts[1].KeyID, idB)
		}
		if facts[2].KeyID != idC {
			t.Errorf("facts[2].KeyID = %v, want %v", facts[2].KeyID, idC)
		}
	})
}

func TestAPIKeyManagementDelete(t *testing.T) {
	t.Parallel()
	id1, _ := ParseGenericAPIKeyID("11111111111111111111111111111111")
	id2, _ := ParseGenericAPIKeyID("22222222222222222222222222222222")
	name, _ := accounts.ParseDisplayLabel("key-1")
	ts, _ := accounts.ParseTimestamp("2026-10-10T10:00:00Z")
	validVerifier, _ := NewGenericAPIKeyVerifierFromRaw([]byte("raw_key_sentinel_12345678901234567890"))
	mgmt, _ := NewManagementCredential(bytes.Repeat([]byte{4}, 32))

	repo := &memoryStateRepo{
		snapshot: StateSnapshot{
			SchemaVersion:        2,
			Revision:             2,
			ManagementCredential: mgmt,
			GenericAPIKeys: []GenericAPIKey{
				{ID: id1, Name: name, CreatedAt: ts, Verifier: validVerifier},
			},
		},
	}
	m, _ := NewAPIKeyManagement(repo, testFixedClock, nil)

	// Delete existing
	deleted, err := m.Delete(context.Background(), id1)
	if err != nil || !deleted {
		t.Fatalf("Delete(id1) = (%v, %v), want (true, nil)", deleted, err)
	}
	if len(repo.snapshot.GenericAPIKeys) != 0 {
		t.Errorf("expected generic keys to be empty after delete")
	}
	if repo.snapshot.ManagementCredential == nil {
		t.Errorf("management credential must be preserved after key delete")
	}

	// Delete missing (idempotent no-op)
	deleted2, err := m.Delete(context.Background(), id2)
	if err != nil || deleted2 {
		t.Fatalf("Delete(id2) = (%v, %v), want (false, nil)", deleted2, err)
	}
}

func TestAPIKeyCreationResult_SecurityAndRedaction(t *testing.T) {
	t.Parallel()
	id, _ := ParseGenericAPIKeyID("1234567890abcdef1234567890abcdef")
	name, _ := accounts.ParseDisplayLabel("secret-key")
	ts, _ := accounts.ParseTimestamp("2026-10-10T10:00:00Z")
	raw := []byte("secret_api_key_payload_bytes_1234567890")

	res := newAPIKeyCreationResult(id, name, ts, raw)

	// Formatting checks
	for _, format := range []string{"%v", "%+v", "%#v", "%s", "%q"} {
		output := fmt.Sprintf(format, res)
		if strings.Contains(output, "secret_api_key") {
			t.Fatalf("format %s leaked secret: %s", format, output)
		}
		if output != "[REDACTED]" && !strings.Contains(output, "[REDACTED]") {
			t.Fatalf("format %s did not contain [REDACTED]: %s", format, output)
		}
	}

	// JSON check
	_, err := json.Marshal(res)
	if err == nil {
		t.Fatal("expected json.Marshal(APIKeyCreationResult) to fail")
	}

	// UseRawKey callback error handling
	err = res.UseRawKey(func(buf []byte) error {
		return errors.New("callback failed")
	})
	if err == nil {
		t.Fatal("expected UseRawKey to return callback error")
	}

	// Value copy / concurrent dispose
	resCopy := res
	res.Dispose()
	if err := res.UseRawKey(func([]byte) error { return nil }); !errors.Is(err, ErrResultDisposed) {
		t.Fatalf("expected ErrResultDisposed after Dispose, got %v", err)
	}
	if err := resCopy.UseRawKey(func([]byte) error { return nil }); !errors.Is(err, ErrResultDisposed) {
		t.Fatalf("expected ErrResultDisposed on copy, got %v", err)
	}
}

func TestAPIKeyManagement_CreateAttemptError_CarriesKeyID(t *testing.T) {
	t.Parallel()
	name, _ := accounts.ParseDisplayLabel("attempt-key")
	repoErr := errors.New("sentinel_commit_disk_io_error")

	t.Run("commit error wraps CreateAttemptError with key ID", func(t *testing.T) {
		repo := &memoryStateRepo{
			snapshot:  StateSnapshot{SchemaVersion: 1, Revision: 1},
			commitErr: repoErr,
		}
		m, _ := NewAPIKeyManagement(repo, testFixedClock, nil)

		res, err := m.Create(context.Background(), name)
		if useErr := res.UseRawKey(func([]byte) error { return nil }); !errors.Is(useErr, ErrResultDisposed) {
			t.Errorf("raw key must not be delivered on commit failure: %v", useErr)
		}
		if !errors.Is(err, repoErr) {
			t.Fatalf("expected errors.Is(err, repoErr), got %v", err)
		}
		var attemptErr *CreateAttemptError
		if !errors.As(err, &attemptErr) {
			t.Fatalf("expected errors.As CreateAttemptError, got %T: %v", err, err)
		}
		if attemptErr.AttemptKeyID().String() == "" {
			t.Fatal("expected non-empty AttemptKeyID on commit failure")
		}
		if strings.Contains(err.Error(), "raw_") || strings.Contains(err.Error(), "verifier") {
			t.Fatalf("error message leaked secret or verifier: %v", err)
		}
	})

	t.Run("secret-bearing dependency cause never leaked in Error or Format output", func(t *testing.T) {
		sensitiveSecret := "super_secret_management_entropy_raw_key_1234567890"
		sensitiveErr := fmt.Errorf("underlying failure with secret: %s", sensitiveSecret)
		repo := &memoryStateRepo{
			snapshot:  StateSnapshot{SchemaVersion: 1, Revision: 1},
			commitErr: sensitiveErr,
		}
		m, _ := NewAPIKeyManagement(repo, testFixedClock, nil)

		res, err := m.Create(context.Background(), name)
		if useErr := res.UseRawKey(func([]byte) error { return nil }); !errors.Is(useErr, ErrResultDisposed) {
			t.Errorf("raw key must not be delivered on commit failure: %v", useErr)
		}
		if !errors.Is(err, sensitiveErr) {
			t.Fatalf("expected errors.Is(err, sensitiveErr), got %v", err)
		}
		var attemptErr *CreateAttemptError
		if !errors.As(err, &attemptErr) {
			t.Fatalf("expected errors.As CreateAttemptError, got %T: %v", err, err)
		}
		if attemptErr.AttemptKeyID().String() == "" {
			t.Fatal("expected non-empty AttemptKeyID on commit failure")
		}
		errStr := err.Error()
		if strings.Contains(errStr, sensitiveSecret) || strings.Contains(errStr, "underlying failure") {
			t.Fatalf("err.Error() leaked secret or cause string: %s", errStr)
		}

		valErr := *attemptErr
		if valErr.Error() != attemptErr.Error() {
			t.Fatalf("value Error() %q != pointer Error() %q", valErr.Error(), attemptErr.Error())
		}
		if valErr.AttemptKeyID() != attemptErr.AttemptKeyID() {
			t.Fatalf("value AttemptKeyID() != pointer AttemptKeyID()")
		}
		if !errors.Is(valErr, sensitiveErr) {
			t.Fatalf("expected errors.Is(valErr, sensitiveErr)")
		}

		var asValTarget CreateAttemptError
		if !errors.As(err, &asValTarget) || asValTarget.AttemptKeyID() != attemptErr.AttemptKeyID() {
			t.Fatalf("errors.As(err, &asValTarget) failed or key ID mismatch")
		}

		type nestedVal struct {
			Err CreateAttemptError
		}
		type nestedPtr struct {
			Err *CreateAttemptError
		}
		type nestedAny struct {
			Err any
		}

		formats := []string{"%s", "%q", "%v", "%+v", "%#v"}
		targets := []struct {
			label string
			obj   any
		}{
			{"pointer", attemptErr},
			{"value", valErr},
			{"nested_val", nestedVal{Err: valErr}},
			{"nested_ptr", nestedPtr{Err: attemptErr}},
			{"nested_any_ptr", nestedAny{Err: attemptErr}},
			{"nested_any_val", nestedAny{Err: valErr}},
			{"nil_pointer", (*CreateAttemptError)(nil)},
		}

		for _, tgt := range targets {
			for _, f := range formats {
				out := fmt.Sprintf(f, tgt.obj)
				if strings.Contains(out, sensitiveSecret) {
					t.Fatalf("format %s of %s leaked secret: %s", f, tgt.label, out)
				}
				if strings.Contains(out, "underlying failure") {
					t.Fatalf("format %s of %s leaked cause text: %s", f, tgt.label, out)
				}
				if tgt.label != "nil_pointer" {
					if !strings.Contains(out, "api_key_create_failed") {
						t.Fatalf("format %s of %s missing stable code: %s", f, tgt.label, out)
					}
					if !strings.Contains(out, attemptErr.AttemptKeyID().String()) {
						t.Fatalf("format %s of %s missing attempt key ID: %s", f, tgt.label, out)
					}
				}
			}
		}
	})

	dummyID, _ := ParseGenericAPIKeyID("0123456789abcdef0123456789abcdef")
	dummyVerifier, _ := NewGenericAPIKeyVerifierFromRaw([]byte("dummy_raw_verifier_token_1234567890123"))
	nowTS, _ := accounts.ParseTimestamp("2026-10-10T12:00:00Z")

	for _, tc := range []struct {
		name                   string
		expectValidatePasses   bool
		expectReachedKeyChecks bool
		mutateRes              func(res *CommitResult, targetID GenericAPIKeyID, targetVerifier GenericAPIKeyVerifier)
	}{
		{
			name:                 "delivery negative: Changed is false",
			expectValidatePasses: true,
			mutateRes: func(res *CommitResult, targetID GenericAPIKeyID, targetVerifier GenericAPIKeyVerifier) {
				res.Changed = false
			},
		},
		{
			name:                 "delivery negative: SchemaVersion is 1 (not 2)",
			expectValidatePasses: true,
			mutateRes: func(res *CommitResult, targetID GenericAPIKeyID, targetVerifier GenericAPIKeyVerifier) {
				res.Snapshot.SchemaVersion = 1
				res.Snapshot.GenericAPIKeys = nil
				if res.Snapshot.ManagementCredential != nil {
					res.Snapshot.ManagementCredential.Dispose()
					res.Snapshot.ManagementCredential = nil
				}
			},
		},
		{
			name:                 "delivery negative: Snapshot.Validate() fails",
			expectValidatePasses: false,
			mutateRes: func(res *CommitResult, targetID GenericAPIKeyID, targetVerifier GenericAPIKeyVerifier) {
				res.Snapshot.Revision = 0 // Revision 0 is invalid for non-empty state
			},
		},
		{
			name:                   "delivery negative: GenericAPIKeys does not contain keyID",
			expectValidatePasses:   true,
			expectReachedKeyChecks: true,
			mutateRes: func(res *CommitResult, targetID GenericAPIKeyID, targetVerifier GenericAPIKeyVerifier) {
				res.Snapshot.GenericAPIKeys = []GenericAPIKey{
					{ID: dummyID, Name: name, CreatedAt: nowTS, Verifier: dummyVerifier},
				}
			},
		},
		{
			name:                   "delivery negative: GenericAPIKeys contains keyID but verifier mismatch",
			expectValidatePasses:   true,
			expectReachedKeyChecks: true,
			mutateRes: func(res *CommitResult, targetID GenericAPIKeyID, targetVerifier GenericAPIKeyVerifier) {
				res.Snapshot.GenericAPIKeys = []GenericAPIKey{
					{ID: targetID, Name: name, CreatedAt: nowTS, Verifier: dummyVerifier},
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var committedReq CommitRequest
			var validatedPassesInCommit bool
			repo := &customCommitRepo{
				snapshot: StateSnapshot{SchemaVersion: 1, Revision: 1},
				commitFunc: func(req CommitRequest) (CommitResult, error) {
					committedReq = req
					createdKey := *req.KeyMutation.CreatedKey
					freshMgmt, err := NewManagementCredential(bytes.Repeat([]byte{0x77}, 32))
					if err != nil {
						return CommitResult{}, err
					}
					baseSnap := StateSnapshot{
						SchemaVersion:        2,
						Revision:             2,
						ManagementCredential: freshMgmt,
						GenericAPIKeys:       []GenericAPIKey{createdKey},
					}
					result := CommitResult{
						Changed:  true,
						Snapshot: baseSnap,
					}
					tc.mutateRes(&result, createdKey.ID, createdKey.Verifier)
					if result.Snapshot.Validate() == nil {
						validatedPassesInCommit = true
					}
					return result, nil
				},
			}
			m, _ := NewAPIKeyManagement(repo, testFixedClock, nil)

			res, err := m.Create(context.Background(), name)
			if useErr := res.UseRawKey(func([]byte) error { return nil }); !errors.Is(useErr, ErrResultDisposed) {
				t.Fatalf("raw key must not be delivered on delivery verification failure (%s): %v", tc.name, useErr)
			}
			if !errors.Is(err, ErrCommitUncertain) {
				t.Fatalf("expected errors.Is(err, ErrCommitUncertain), got %v", err)
			}
			var attemptErr *CreateAttemptError
			if !errors.As(err, &attemptErr) {
				t.Fatalf("expected errors.As CreateAttemptError, got %T: %v", err, err)
			}
			if attemptErr.AttemptKeyID().String() == "" {
				t.Fatalf("expected non-empty AttemptKeyID on delivery verification failure: %s", tc.name)
			}
			if attemptErr.AttemptKeyID() != committedReq.KeyMutation.CreatedKey.ID {
				t.Fatalf("AttemptKeyID %v did not match attempted key ID %v", attemptErr.AttemptKeyID(), committedReq.KeyMutation.CreatedKey.ID)
			}
			if tc.expectValidatePasses && !validatedPassesInCommit {
				t.Fatalf("expected Snapshot.Validate() to pass in test case %s to ensure invariant isolation", tc.name)
			}
			if tc.expectReachedKeyChecks && !validatedPassesInCommit {
				t.Fatalf("expected ID/verifier checks to be reached in test case %s", tc.name)
			}
		})
	}
}

type customCommitRepo struct {
	mu         sync.Mutex
	snapshot   StateSnapshot
	commitFunc func(CommitRequest) (CommitResult, error)
}

func (r *customCommitRepo) Load(ctx context.Context) (StateSnapshot, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return cloneTestSnapshot(r.snapshot), nil
}

func (r *customCommitRepo) Commit(ctx context.Context, req CommitRequest) (CommitResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.commitFunc != nil {
		return r.commitFunc(req)
	}
	return CommitResult{}, errors.New("no_commit_func")
}

func TestAPIKeyManagement_ConcurrentCreateCASRace(t *testing.T) {
	t.Parallel()
	casErr := errors.New("state_cas_revision_conflict")
	nameA, _ := accounts.ParseDisplayLabel("concurrent-key-a")
	nameB, _ := accounts.ParseDisplayLabel("concurrent-key-b")

	for _, tc := range []struct {
		name     string
		snapshot StateSnapshot
	}{
		{"absent state", StateSnapshot{}},
		{"v1 state", StateSnapshot{SchemaVersion: 1, Revision: 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var loadBarrier sync.WaitGroup
			loadBarrier.Add(2)
			casRepo := &casRaceRepo{
				snapshot:    tc.snapshot,
				casErr:      casErr,
				loadBarrier: &loadBarrier,
			}
			m, _ := NewAPIKeyManagement(casRepo, testFixedClock, nil)

			var wg sync.WaitGroup
			var resA APIKeyCreationResult
			var errA error
			var resB APIKeyCreationResult
			var errB error

			wg.Add(2)
			go func() {
				defer wg.Done()
				resA, errA = m.Create(context.Background(), nameA)
			}()
			go func() {
				defer wg.Done()
				resB, errB = m.Create(context.Background(), nameB)
			}()
			wg.Wait()

			hasRawKey := func(res APIKeyCreationResult) bool {
				present := false
				err := res.UseRawKey(func(raw []byte) error {
					present = len(raw) > 0
					return nil
				})
				return err == nil && present
			}

			succeeded := 0
			failed := 0
			if errA == nil && hasRawKey(resA) {
				succeeded++
				resA.Dispose()
			} else if errors.Is(errA, casErr) {
				failed++
				var att *CreateAttemptError
				if !errors.As(errA, &att) || att.AttemptKeyID().String() == "" {
					t.Fatalf("expected loser errA to carry AttemptKeyID: %v", errA)
				}
			}

			if errB == nil && hasRawKey(resB) {
				succeeded++
				resB.Dispose()
			} else if errors.Is(errB, casErr) {
				failed++
				var att *CreateAttemptError
				if !errors.As(errB, &att) || att.AttemptKeyID().String() == "" {
					t.Fatalf("expected loser errB to carry AttemptKeyID: %v", errB)
				}
			}

			if succeeded != 1 || failed != 1 {
				t.Fatalf("expected exactly 1 success and 1 failure: succeeded=%d, failed=%d, errA=%v, errB=%v", succeeded, failed, errA, errB)
			}
			if casRepo.commitAttempts != 2 {
				t.Fatalf("expected exactly 2 commit attempts (no automatic retry), got %d", casRepo.commitAttempts)
			}
		})
	}
}

type casRaceRepo struct {
	mu             sync.Mutex
	snapshot       StateSnapshot
	casErr         error
	commitAttempts int
	loadBarrier    *sync.WaitGroup
}

func (r *casRaceRepo) Load(ctx context.Context) (StateSnapshot, error) {
	r.mu.Lock()
	snap := cloneTestSnapshot(r.snapshot)
	r.mu.Unlock()
	if r.loadBarrier != nil {
		r.loadBarrier.Done()
		r.loadBarrier.Wait()
	}
	return snap, nil
}

func (r *casRaceRepo) Commit(ctx context.Context, req CommitRequest) (CommitResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.commitAttempts++
	if req.ExpectedRevision != r.snapshot.Revision {
		return CommitResult{}, r.casErr
	}
	snap := cloneTestSnapshot(r.snapshot)
	snap.Revision++
	snap.SchemaVersion = 2
	if snap.ManagementCredential == nil {
		mgmt, err := NewManagementCredential(bytes.Repeat([]byte{0x62}, 32))
		if err != nil {
			return CommitResult{}, err
		}
		snap.ManagementCredential = mgmt
	}
	if req.KeyMutation != nil && req.KeyMutation.CreatedKey != nil {
		snap.GenericAPIKeys = append(snap.GenericAPIKeys, *req.KeyMutation.CreatedKey)
	}
	r.snapshot = snap
	return CommitResult{Changed: true, Snapshot: cloneTestSnapshot(snap)}, nil
}

func TestAPIKeyManagement_ListZeroSideEffects(t *testing.T) {
	t.Parallel()
	validMgmt, _ := NewManagementCredential(bytes.Repeat([]byte{1}, 32))
	for _, tc := range []struct {
		name     string
		snapshot StateSnapshot
	}{
		{"absent (empty repo)", StateSnapshot{}},
		{"v1 state", StateSnapshot{SchemaVersion: 1, Revision: 1}},
		{"v2 state", StateSnapshot{SchemaVersion: 2, Revision: 2, ManagementCredential: validMgmt}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := &memoryStateRepo{snapshot: tc.snapshot}
			countingRng := &countingEntropyReader{}
			m, err := NewAPIKeyManagement(repo, testFixedClock, countingRng)
			if err != nil {
				t.Fatal(err)
			}

			facts, err := m.List(context.Background())
			if err != nil {
				t.Fatalf("List() error = %v", err)
			}
			_ = facts
			// Commit must be 0
			if repo.commitCalls != 0 {
				t.Fatalf("List() made %d Commit calls, want 0", repo.commitCalls)
			}
			// Entropy reads must be 0
			if countingRng.reads != 0 {
				t.Fatalf("List() made %d entropy reader calls, want 0", countingRng.reads)
			}
		})
	}
}

type retainingPartialFailReader struct {
	mu          sync.Mutex
	failOnCall  int
	callIndex   int
	retainedBuf []byte
	panicOnCall bool
}

func (r *retainingPartialFailReader) Read(p []byte) (n int, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.callIndex++
	if r.callIndex == r.failOnCall {
		half := len(p) / 2
		if half == 0 {
			half = 1
		}
		for i := 0; i < half; i++ {
			p[i] = byte(0x5a + i)
		}
		r.retainedBuf = p
		if r.panicOnCall {
			panic("csprng_panic_injected")
		}
		return half, errors.New("csprng_partial_read_failure")
	}
	for i := range p {
		p[i] = byte(i + 1)
	}
	return len(p), nil
}

func TestAPIKeyManagement_EntropyPartialFailureZeroesBuffers(t *testing.T) {
	t.Parallel()
	name, _ := accounts.ParseDisplayLabel("partial-entropy-key")
	validMgmt, err := NewManagementCredential(bytes.Repeat([]byte{0x77}, 32))
	if err != nil {
		t.Fatal(err)
	}

	t.Run("partial raw key read zeroes buffer", func(t *testing.T) {
		repo := &memoryStateRepo{snapshot: StateSnapshot{SchemaVersion: 2, Revision: 2, ManagementCredential: validMgmt}}

		// Call 1: 16-byte key ID (succeeds)
		// Call 2: 32-byte raw key (fails midway, retains buffer)
		csprng := &retainingPartialFailReader{failOnCall: 2}
		m, err := NewAPIKeyManagement(repo, testFixedClock, csprng)
		if err != nil {
			t.Fatal(err)
		}

		res, err := m.Create(context.Background(), name)
		if err == nil {
			res.Dispose()
			t.Fatal("expected Create to fail on partial CSPRNG read")
		}
		if useErr := res.UseRawKey(func([]byte) error { return nil }); !errors.Is(useErr, ErrResultDisposed) {
			t.Fatalf("raw key delivered on partial entropy failure: %v", useErr)
		}
		if len(csprng.retainedBuf) == 0 {
			t.Fatal("expected retained raw buffer reference")
		}
		for i, b := range csprng.retainedBuf {
			if b != 0 {
				t.Fatalf("retained raw buffer byte at index %d was not zeroed: %x", i, b)
			}
		}
	})

	t.Run("panic during CSPRNG read zeroes buffer", func(t *testing.T) {
		repo := &memoryStateRepo{snapshot: StateSnapshot{SchemaVersion: 2, Revision: 2, ManagementCredential: validMgmt}}

		csprng := &retainingPartialFailReader{failOnCall: 2, panicOnCall: true}
		m, err := NewAPIKeyManagement(repo, testFixedClock, csprng)
		if err != nil {
			t.Fatal(err)
		}

		func() {
			defer func() {
				r := recover()
				if r == nil {
					t.Fatal("expected panic from CSPRNG")
				}
			}()
			_, _ = m.Create(context.Background(), name)
		}()

		if len(csprng.retainedBuf) == 0 {
			t.Fatal("expected retained raw buffer reference on panic")
		}
		for i, b := range csprng.retainedBuf {
			if b != 0 {
				t.Fatalf("retained raw buffer byte at index %d was not zeroed on panic: %x", i, b)
			}
		}
	})

	t.Run("cancellation after buffer allocation zeroes buffers", func(t *testing.T) {
		freshMgmt, _ := NewManagementCredential(bytes.Repeat([]byte{0x88}, 32))
		defer freshMgmt.Dispose()
		var commitReached bool
		var committedKey GenericAPIKey

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		csprng := &retainingEntropyReader{entropyByte: 0x42}

		repo := &customCommitRepo{
			snapshot: StateSnapshot{SchemaVersion: 2, Revision: 2, ManagementCredential: freshMgmt},
			commitFunc: func(req CommitRequest) (CommitResult, error) {
				commitReached = true
				if req.KeyMutation != nil && req.KeyMutation.CreatedKey != nil {
					committedKey = *req.KeyMutation.CreatedKey
				}
				cancel()
				return CommitResult{}, ctx.Err()
			},
		}

		m, err := NewAPIKeyManagement(repo, testFixedClock, csprng)
		if err != nil {
			t.Fatal(err)
		}

		res, err := m.Create(ctx, name)
		if !commitReached {
			t.Fatal("expected commit to be reached (proving allocation occurred before cancellation)")
		}
		if committedKey.ID.String() == "" {
			t.Fatal("expected commit request to carry non-empty created key ID")
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
		if useErr := res.UseRawKey(func([]byte) error { return nil }); !errors.Is(useErr, ErrResultDisposed) {
			t.Fatalf("raw key delivered on canceled context: %v", useErr)
		}
		var attemptErr *CreateAttemptError
		if !errors.As(err, &attemptErr) || attemptErr.AttemptKeyID() != committedKey.ID {
			t.Fatalf("expected CreateAttemptError carrying attempted key ID %v, got %v", committedKey.ID, err)
		}
		if len(csprng.retainedRawBytes) == 0 {
			t.Fatal("expected retained entropy buffer to be recorded")
		}
		for i, b := range csprng.retainedRawBytes {
			if b != 0 {
				t.Fatalf("entropy byte at index %d was not zeroed after cancellation: %x", i, b)
			}
		}
	})

	t.Run("cancellation before execution returns context.Canceled without allocation", func(t *testing.T) {
		repo := &memoryStateRepo{snapshot: StateSnapshot{SchemaVersion: 2, Revision: 2, ManagementCredential: validMgmt}}

		ctx, cancel := context.WithCancel(context.Background())
		cancel() // already canceled

		m, err := NewAPIKeyManagement(repo, testFixedClock, nil)
		if err != nil {
			t.Fatal(err)
		}

		res, err := m.Create(ctx, name)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
		if useErr := res.UseRawKey(func([]byte) error { return nil }); !errors.Is(useErr, ErrResultDisposed) {
			t.Fatalf("raw key delivered on canceled context: %v", useErr)
		}
	})
}

type retainingEntropyReader struct {
	mu               sync.Mutex
	callCount        int
	entropyByte      byte
	retainedRawBytes []byte
}

func (r *retainingEntropyReader) Read(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.callCount++
	for i := range p {
		p[i] = r.entropyByte + byte(i)
	}
	if r.callCount == 2 {
		r.retainedRawBytes = p
	}
	return len(p), nil
}

func TestAPIKeyCreationResult_ConcurrentDisposeAndBorrow(t *testing.T) {
	t.Parallel()
	keyID, _ := ParseGenericAPIKeyID("0123456789abcdef0123456789abcdef")
	name, _ := accounts.ParseDisplayLabel("result-alias-key")
	now, _ := accounts.ParseTimestamp("2026-10-10T12:00:00Z")
	rawKeyBytes := []byte("raw_key_secret_12345678901234567890123")

	result := newAPIKeyCreationResult(keyID, name, now, rawKeyBytes)

	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(alias APIKeyCreationResult) {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				_ = alias.UseRawKey(func(b []byte) error { return nil })
				_ = alias.KeyID()
				_ = alias.Name()
			}
		}(result)
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		result.Dispose()
	}()

	wg.Wait()
	if err := result.UseRawKey(func([]byte) error { return nil }); !errors.Is(err, ErrResultDisposed) {
		t.Fatalf("expected ErrResultDisposed, got %v", err)
	}

	t.Run("callback panic zeroes borrowed copy", func(t *testing.T) {
		res := newAPIKeyCreationResult(keyID, name, now, []byte("raw_key_panic_test_1234567890123456"))
		var borrowedRef []byte
		func() {
			defer func() {
				_ = recover()
			}()
			_ = res.UseRawKey(func(b []byte) error {
				borrowedRef = b
				panic("simulated_callback_panic")
			})
		}()
		if len(borrowedRef) == 0 {
			t.Fatal("expected borrowedRef to be captured")
		}
		for i, b := range borrowedRef {
			if b != 0 {
				t.Fatalf("borrowed byte at index %d was not zeroed after panic: %x", i, b)
			}
		}
	})
}

// A rejected create input must not even load stored state.
type rejectCreateReadRepo struct{ memoryStateRepo }

func (*rejectCreateReadRepo) Load(context.Context) (StateSnapshot, error) {
	panic("create read before input validation")
}
func TestAPIKeyCreateNamePolicyDoesNotChangeStoredLabels(t *testing.T) {
	name, err := accounts.ParseDisplayLabel("-existing-label")
	if err != nil {
		t.Fatal(err)
	}
	if name.Validate() != nil {
		t.Fatal("shared label grammar changed")
	}
	m, err := NewAPIKeyManagement(&rejectCreateReadRepo{}, testFixedClock, nil)
	if err != nil {
		t.Fatal(err)
	}
	result, err := m.Create(context.Background(), name)
	defer result.Dispose()
	if err == nil || err.Error() != "invalid_api_key_name" {
		t.Fatalf("create validation = %v", err)
	}
	id, _ := ParseGenericAPIKeyID("00000000000000000000000000000001")
	at, _ := accounts.ParseTimestamp("2026-10-10T10:00:00Z")
	verifier, _ := NewGenericAPIKeyVerifierFromRaw([]byte("0123456789012345678901234567890123456789012"))
	if err := (GenericAPIKey{ID: id, Name: name, CreatedAt: at, Verifier: verifier}).Validate(); err != nil {
		t.Fatalf("stored record policy changed: %v", err)
	}
	for _, text := range []string{"alpha", "a-b", "—unicode", " space"} {
		label, e := accounts.ParseDisplayLabel(text)
		if e == nil && ValidateAPIKeyCreateName(label) != nil {
			t.Fatalf("allowed label rejected: %q", text)
		}
	}
}

// apiKeyCommitContextRepository checks only the application's context ownership;
// CLI persistence coverage uses the real repository.
type apiKeyCommitContextRepository struct {
	StateRepository
	check func(context.Context)
}

func (r *apiKeyCommitContextRepository) Commit(ctx context.Context, request CommitRequest) (CommitResult, error) {
	r.check(ctx)
	if err := ctx.Err(); err != nil {
		return CommitResult{}, err
	}
	return CommitResult{}, nil
}

func TestAPIKeyManagementCommitContextOwnership(t *testing.T) {
	t.Parallel()
	for _, operation := range []string{"create", "delete"} {
		for _, parentKind := range []string{"background", "earlier-deadline", "cancel-at-commit", "expired"} {
			t.Run(operation+"/"+parentKind, func(t *testing.T) {
				parent := context.Background()
				cancel := func() {}
				var expectedDeadline time.Time
				switch parentKind {
				case "earlier-deadline":
					expectedDeadline = time.Now().Add(time.Second)
					parent, cancel = context.WithDeadline(parent, expectedDeadline)
				case "cancel-at-commit":
					parent, cancel = context.WithCancel(parent)
				case "expired":
					expectedDeadline = time.Now().Add(-time.Second)
					parent, cancel = context.WithDeadline(parent, expectedDeadline)
				}
				defer cancel()
				repository := &apiKeyCommitContextRepository{
					StateRepository: &memoryStateRepo{},
				}
				started := time.Now()
				var seen context.Context
				repository.check = func(ctx context.Context) {
					seen = ctx
					deadline, ok := ctx.Deadline()
					if !ok {
						t.Fatal("commit received an unbounded context")
					}
					if !expectedDeadline.IsZero() {
						if !deadline.Equal(expectedDeadline) {
							t.Fatal("parent deadline changed")
						}
					} else if deadline.Before(started.Add(apiKeyCommitTimeout)) || deadline.After(time.Now().Add(apiKeyCommitTimeout)) {
						t.Fatal("commit deadline exceeds the application budget")
					}
					if parentKind == "cancel-at-commit" {
						cancel()
						if !errors.Is(ctx.Err(), context.Canceled) {
							t.Fatal("parent cancellation did not reach commit")
						}
					}
				}
				management := &APIKeyManagement{repository: repository}
				mutation := KeyMutationCreate
				if operation == "delete" {
					mutation = KeyMutationDelete
				}
				// Test the shared commit boundary directly, including an already
				// expired parent that public Create/Delete reject before I/O.
				_, err := management.commit(parent, CommitRequest{KeyMutation: &KeyMutation{Type: mutation}})
				if (parentKind == "background" || parentKind == "earlier-deadline") && err != nil {
					t.Fatal("valid commit context rejected")
				}
				if parentKind == "cancel-at-commit" && !errors.Is(err, context.Canceled) {
					t.Fatal("commit cancellation cause lost")
				}
				if parentKind == "expired" && !errors.Is(err, context.DeadlineExceeded) {
					t.Fatal("commit deadline cause lost")
				}
				if seen == nil || !errors.Is(seen.Err(), context.Canceled) &&
					!errors.Is(seen.Err(), context.DeadlineExceeded) {
					t.Fatal("owned commit context was not released")
				}
			})
		}
	}
}

func TestAPIKeyManagement_NilContextAndPartialLoadDisposal(t *testing.T) {
	t.Parallel()
	name, _ := accounts.ParseDisplayLabel("nil-ctx-key")
	keyID, _ := ParseGenericAPIKeyID("0123456789abcdef0123456789abcdef")

	t.Run("nil context fails closed without panicking or touching repo", func(t *testing.T) {
		repo := &partialStateRepo{}
		m, err := NewAPIKeyManagement(repo, testFixedClock, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := m.Create(nil, name); err == nil {
			t.Fatal("Create(nil) succeeded")
		}
		if _, err := m.List(nil); err == nil {
			t.Fatal("List(nil) succeeded")
		}
		if _, err := m.Delete(nil, keyID); err == nil {
			t.Fatal("Delete(nil) succeeded")
		}
		if repo.loads != 0 {
			t.Fatalf("nil context touched state repository %d times", repo.loads)
		}
	})

	t.Run("Create and Delete dispose partial snapshot on load error", func(t *testing.T) {
		buildPartial := func(t *testing.T) (StateSnapshot, *trackingDisposeCredential, *ManagementCredential) {
			t.Helper()
			cred := &trackingDisposeCredential{secret: []byte("SENTINEL_PARTIAL_CRED")}
			mgmt, err := NewManagementCredential(bytes.Repeat([]byte("m"), 32))
			if err != nil {
				t.Fatal(err)
			}
			return StateSnapshot{
				SchemaVersion:        2,
				Revision:             1,
				Accounts:             []StateAccount{{Credential: cred}},
				ManagementCredential: mgmt,
			}, cred, mgmt
		}

		loadErr := errors.New("partial_state_load_failed")

		snapCreate, credCreate, mgmtCreate := buildPartial(t)
		mCreate, err := NewAPIKeyManagement(&partialStateRepo{snapshot: snapCreate, loadErr: loadErr}, testFixedClock, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := mCreate.Create(context.Background(), name); !errors.Is(err, loadErr) {
			t.Fatalf("Create() err = %v, want %v", err, loadErr)
		}
		if !credCreate.disposed {
			t.Fatal("Create() did not dispose partial provider credential on load error")
		}
		if err := mgmtCreate.UseBytes(func([]byte) error { return nil }); err == nil {
			t.Fatal("Create() did not dispose partial management credential on load error")
		}

		snapDelete, credDelete, mgmtDelete := buildPartial(t)
		mDelete, err := NewAPIKeyManagement(&partialStateRepo{snapshot: snapDelete, loadErr: loadErr}, testFixedClock, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := mDelete.Delete(context.Background(), keyID); !errors.Is(err, loadErr) {
			t.Fatalf("Delete() err = %v, want %v", err, loadErr)
		}
		if !credDelete.disposed {
			t.Fatal("Delete() did not dispose partial provider credential on load error")
		}
		if err := mgmtDelete.UseBytes(func([]byte) error { return nil }); err == nil {
			t.Fatal("Delete() did not dispose partial management credential on load error")
		}
	})

	t.Run("Create cleanup panic zeroes buffers and disposes siblings without returning result", func(t *testing.T) {
		for _, panicTarget := range []string{"commit_snapshot", "load_snapshot"} {
			t.Run(panicTarget, func(t *testing.T) {
				loadSibling := &trackingDisposeCredential{secret: []byte("SENTINEL_LOAD_SIBLING")}
				loadPanicker := &trackingDisposeCredential{
					secret:         []byte("SENTINEL_LOAD_PANIC"),
					panicOnDispose: panicTarget == "load_snapshot",
				}
				commitSibling := &trackingDisposeCredential{secret: []byte("SENTINEL_COMMIT_SIBLING")}
				commitPanicker := &trackingDisposeCredential{
					secret:         []byte("SENTINEL_COMMIT_PANIC"),
					panicOnDispose: panicTarget == "commit_snapshot",
				}
				validAccount := validStateSnapshot(t).Accounts[0].Account
				loadAcc1 := StateAccount{Account: validAccount, Credential: loadSibling}
				loadAcc2 := StateAccount{Account: validAccount, Credential: loadPanicker}
				loadAcc2.Account.ID, _ = accounts.ParseAccountID("account-2")
				commitAcc1 := StateAccount{Account: validAccount, Credential: commitSibling}
				commitAcc2 := StateAccount{Account: validAccount, Credential: commitPanicker}
				commitAcc2.Account.ID, _ = accounts.ParseAccountID("account-2")

				loadMgmt, err := NewManagementCredential(bytes.Repeat([]byte("a"), 32))
				if err != nil {
					t.Fatal(err)
				}
				commitMgmt, err := NewManagementCredential(bytes.Repeat([]byte("b"), 32))
				if err != nil {
					t.Fatal(err)
				}
				csprng := &retainingEntropyReader{entropyByte: 0x33}
				repo := &customCommitRepo{
					snapshot: StateSnapshot{
						SchemaVersion:        2,
						Revision:             1,
						Accounts:             []StateAccount{loadAcc1, loadAcc2},
						ManagementCredential: loadMgmt,
					},
					commitFunc: func(req CommitRequest) (CommitResult, error) {
						return CommitResult{
							Changed: true,
							Snapshot: StateSnapshot{
								SchemaVersion:        2,
								Revision:             2,
								Accounts:             []StateAccount{commitAcc1, commitAcc2},
								GenericAPIKeys:       []GenericAPIKey{*req.KeyMutation.CreatedKey},
								ManagementCredential: commitMgmt,
							},
						}, nil
					},
				}
				m, err := NewAPIKeyManagement(repo, testFixedClock, csprng)
				if err != nil {
					t.Fatal(err)
				}

				var result APIKeyCreationResult
				panicked := false
				func() {
					defer func() {
						if recover() != nil {
							panicked = true
						}
					}()
					result, _ = m.Create(context.Background(), name)
				}()
				if !panicked {
					t.Fatal("expected credential dispose panic to propagate")
				}
				if useErr := result.UseRawKey(func([]byte) error { return nil }); !errors.Is(useErr, ErrResultDisposed) {
					t.Fatalf("panicking Create returned usable raw key result: %v", useErr)
				}
				if !loadSibling.disposed || !loadPanicker.disposed || !commitSibling.disposed || !commitPanicker.disposed {
					t.Fatalf(
						"credentials not disposed on cleanup panic: load=(%v,%v) commit=(%v,%v)",
						loadSibling.disposed, loadPanicker.disposed, commitSibling.disposed, commitPanicker.disposed,
					)
				}
				for i, b := range csprng.retainedRawBytes {
					if b != 0 {
						t.Fatalf("entropy byte %d not zeroed on cleanup panic: %x", i, b)
					}
				}
			})
		}
	})
}
