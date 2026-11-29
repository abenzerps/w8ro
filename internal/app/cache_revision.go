package app

import (
	"crypto/rand"
	"encoding/binary"
)

const (
	// CacheRebuildRevisionMin is the inclusive lower bound (2^51) for revisions
	// assigned when initializing a missing cache document or rebuilding a
	// corrupt cache document from revision 0. Drawing from [2^51, 2^52) prevents
	// ABA reuse across deletions, corruptions, and prior rebuilds, stays
	// non-zero, fits exact IEEE-754 integers, and leaves wide headroom below
	// math.MaxUint64.
	CacheRebuildRevisionMin  uint64 = 1 << 51
	cacheRebuildRevisionMask uint64 = (1 << 51) - 1
)

// NextCacheRebuildRevision returns a CSPRNG revision in [2^51, 2^52) for a
// cache document initialized from absent state or rebuilt from corrupt content.
func NextCacheRebuildRevision() (uint64, error) {
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return 0, err
	}
	return CacheRebuildRevisionMin | (binary.BigEndian.Uint64(raw[:]) & cacheRebuildRevisionMask), nil
}
