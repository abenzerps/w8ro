package router

import (
	"time"

	"github.com/abenzerps/w8ro/internal/core/accounts"
)

type catalogOwnerState struct {
	revision          uint64
	stamp             [32]byte
	fetchedAtUnixNano int64
	hasFetchedAt      bool
}

// CandidateEntitled rechecks a previously resolved candidate without doing I/O.
// An attempt already admitted before a concurrent rejection may still finish.
func (router *Router) CandidateEntitled(candidate Candidate) bool {
	if !router.valid() || candidate.Validate() != nil {
		return false
	}
	router.mu.Lock()
	defer router.mu.Unlock()
	_, excluded := router.excluded[candidate.lockKey()]
	return !excluded
}

// ObserveCatalogOwner accepts only a validated fresh owner stamp from composition.
// Unchanged stamps cannot prove that an external owner refresh succeeded.
func (router *Router) ObserveCatalogOwner(account accounts.AccountID, revision uint64, stamp [32]byte) {
	router.observeCatalogOwner(account, revision, stamp, 0, false, false)
}

// ObserveCatalogOwnerAt accepts a validated fresh owner stamp together with its
// snapshot fetch timestamp so catalog rebuilds can advance past a lower or
// equal document revision without weakening delayed-snapshot rejection.
func (router *Router) ObserveCatalogOwnerAt(account accounts.AccountID, revision uint64, stamp [32]byte, fetchedAt time.Time) {
	fetchedAtUnixNano, hasFetchedAt := normalizeCatalogFetchedAt(fetchedAt)
	router.observeCatalogOwner(account, revision, stamp, fetchedAtUnixNano, hasFetchedAt, false)
}

// ApplyCatalogCommit records a successful authoritative commit, including an
// unchanged or empty snapshot. It never modifies quota locks.
func (router *Router) ApplyCatalogCommit(account accounts.AccountID, revision uint64, stamp [32]byte) {
	router.observeCatalogOwner(account, revision, stamp, 0, false, true)
}

// ApplyCatalogCommitAt records a successful authoritative commit together with
// its snapshot fetch timestamp so rebuilds can advance past a lower or equal
// document revision without accepting delayed older commit callbacks.
func (router *Router) ApplyCatalogCommitAt(account accounts.AccountID, revision uint64, stamp [32]byte, fetchedAt time.Time) {
	fetchedAtUnixNano, hasFetchedAt := normalizeCatalogFetchedAt(fetchedAt)
	router.observeCatalogOwner(account, revision, stamp, fetchedAtUnixNano, hasFetchedAt, true)
}

func normalizeCatalogFetchedAt(fetchedAt time.Time) (int64, bool) {
	if fetchedAt.IsZero() {
		return 0, false
	}
	return fetchedAt.UTC().UnixNano(), true
}

func (router *Router) clearExcludedLocked(account accounts.AccountID) {
	for key := range router.excluded {
		if key.accountID == account {
			delete(router.excluded, key)
		}
	}
}

func (router *Router) observeCatalogOwner(
	account accounts.AccountID,
	revision uint64,
	stamp [32]byte,
	fetchedAtUnixNano int64,
	hasFetchedAt bool,
	committed bool,
) {
	if !router.valid() || account.Validate() != nil {
		return
	}
	router.mu.Lock()
	defer router.mu.Unlock()
	previous, known := router.catalogOwners[account]
	if known && revision <= previous.revision && hasFetchedAt && previous.hasFetchedAt &&
		fetchedAtUnixNano < previous.fetchedAtUnixNano {
		return
	}
	newerEpoch := known && revision <= previous.revision &&
		stamp != previous.stamp &&
		hasFetchedAt && previous.hasFetchedAt &&
		fetchedAtUnixNano > previous.fetchedAtUnixNano
	// An unrelated document commit may be observed before this owner's commit
	// callback. Its identical owner stamp must not hide the known success.
	if known && revision < previous.revision && !newerEpoch && (!committed || stamp != previous.stamp) {
		return
	}
	if committed || newerEpoch || (known && revision > previous.revision && stamp != previous.stamp) {
		router.clearExcludedLocked(account)
	}
	if !known || newerEpoch || revision > previous.revision || (committed && revision == previous.revision) {
		router.catalogOwners[account] = catalogOwnerState{
			revision:          revision,
			stamp:             stamp,
			fetchedAtUnixNano: fetchedAtUnixNano,
			hasFetchedAt:      hasFetchedAt,
		}
	}
}
