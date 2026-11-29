package googlegemini

import (
	"runtime"
	"sync/atomic"
	"time"

	"github.com/abenzerps/w8ro/internal/providers/googlegemini/clientpresentationtrust"
)

const (
	personalClientVersionValue           = "1.5.18"
	personalClientChangelistValue        = "1030252320"
	personalAuthMethodValue              = "consumer"
	baselineSupersededRevision    uint64 = 1
	maxClientVersionBytes                = clientpresentationtrust.ClientVersionMaxBytes
	baselinePersonalAPIVersion           = "v1internal"
	personalOrigin                       = "https://daily-cloudcode-pa.googleapis.com"
	minPlausibleUnixSeconds       int64  = clientpresentationtrust.MinPlausibleUnixSeconds
	maxPlausibleUnixSeconds       int64  = clientpresentationtrust.MaxPlausibleUnixSeconds
	maxValidityDurationSecs       int64  = clientpresentationtrust.MaxValidityDurationSecs
	maxFutureStartSecs            int64  = 5 * 60 // 5 minutes
)

var highestObservedWallClock atomic.Int64

func currentMonotonicWallClockUnix() int64 {
	now := time.Now().Unix()
	for {
		current := highestObservedWallClock.Load()
		if now <= current {
			return current
		}
		if highestObservedWallClock.CompareAndSwap(current, now) {
			return now
		}
	}
}

func validPersonalAPIVersion(value string) bool {
	return clientpresentationtrust.ValidPersonalAPIVersion(value)
}

func validValidityWindow(issuedAt, expiresAt int64) bool {
	return clientpresentationtrust.ValidValidityWindow(issuedAt, expiresAt)
}

type clientVersion struct {
	value string
}

func parseClientVersion(value string) (clientVersion, bool) {
	if !clientpresentationtrust.ValidClientVersion(value) {
		return clientVersion{}, false
	}
	return clientVersion{value: value}, true
}

func (version clientVersion) valid() bool {
	parsed, ok := parseClientVersion(version.value)
	return ok && parsed.value == version.value
}

type clientPresentationSurface uint8

const (
	clientPresentationPersonalLoad clientPresentationSurface = iota + 1
	clientPresentationPersonalDiscovery
	clientPresentationPersonalQuota
	clientPresentationPersonalExecution
)

type personalPresentationPhase uint8

const (
	personalPresentationPhaseBaseline personalPresentationPhase = iota
	personalPresentationPhaseFuture
	personalPresentationPhaseActive
	personalPresentationPhaseExpired
)

type personalPresentationContextKey struct {
	stateVersion   uint64
	storedRevision uint64
	phase          personalPresentationPhase
	version        string
	changelist     string
}

type clientPresentationSnapshot struct {
	stateVersion             uint64
	compatibilityGeneration  uint64
	personalClientChangelist string
	revision                 uint64
	issuedAtUnix             int64
	expiresAtUnix            int64
	personalAPIVersion       string

	personalLoad      clientVersion
	personalDiscovery clientVersion
	personalQuota     clientVersion
	personalExecution clientVersion
}

func baselineClientPresentation() (clientPresentationSnapshot, bool) {
	personal, personalOK := parseClientVersion(personalClientVersionValue)
	if !personalOK || !validClientChangelist(personalClientChangelistValue) {
		return clientPresentationSnapshot{}, false
	}
	return clientPresentationSnapshot{
		stateVersion:             1,
		personalClientChangelist: personalClientChangelistValue,
		revision:                 0,
		issuedAtUnix:             0,
		expiresAtUnix:            0,
		personalAPIVersion:       baselinePersonalAPIVersion,
		personalLoad:             personal,
		personalDiscovery:        personal,
		personalQuota:            personal,
		personalExecution:        personal,
	}, true
}

func (snapshot clientPresentationSnapshot) isActive(now int64) bool {
	if snapshot.revision == 0 {
		return true
	}
	if snapshot.issuedAtUnix > now+maxFutureStartSecs {
		return false
	}
	return now < snapshot.expiresAtUnix
}

func (snapshot clientPresentationSnapshot) endpoint(
	surface clientPresentationSurface,
) (string, bool) {
	if !validPersonalAPIVersion(snapshot.personalAPIVersion) {
		return "", false
	}
	switch surface {
	case clientPresentationPersonalLoad:
		return personalOrigin + "/" + snapshot.personalAPIVersion + ":loadCodeAssist", true
	case clientPresentationPersonalDiscovery:
		return personalOrigin + "/" + snapshot.personalAPIVersion + ":fetchAvailableModels", true
	case clientPresentationPersonalQuota:
		return personalOrigin + "/" + snapshot.personalAPIVersion + ":retrieveUserQuotaSummary", true
	case clientPresentationPersonalExecution:
		return personalOrigin + "/" + snapshot.personalAPIVersion + ":streamGenerateContent?alt=sse", true
	default:
		return "", false
	}
}

func (snapshot clientPresentationSnapshot) version(
	surface clientPresentationSurface,
) (clientVersion, bool) {
	var version clientVersion
	switch surface {
	case clientPresentationPersonalLoad:
		version = snapshot.personalLoad
	case clientPresentationPersonalDiscovery:
		version = snapshot.personalDiscovery
	case clientPresentationPersonalQuota:
		version = snapshot.personalQuota
	case clientPresentationPersonalExecution:
		version = snapshot.personalExecution
	default:
		return clientVersion{}, false
	}
	if !version.valid() {
		return clientVersion{}, false
	}
	return version, true
}

func (snapshot clientPresentationSnapshot) userAgent(
	surface clientPresentationSurface,
) (string, bool) {
	version, ok := snapshot.version(surface)
	if !ok {
		return "", false
	}
	if !validClientChangelist(snapshot.personalClientChangelist) {
		return "", false
	}
	return "antigravity/cli/" + version.value +
		" (aidev_client; os_type=" + runtime.GOOS + "; arch=" + runtime.GOARCH +
		"; cl=" + snapshot.personalClientChangelist + "; auth_method=" + personalAuthMethodValue + ")", true
}

type clientPresentationStore struct {
	current atomic.Pointer[clientPresentationSnapshot]
}

func newClientPresentationStore() (*clientPresentationStore, bool) {
	baseline, ok := baselineClientPresentation()
	if !ok {
		return nil, false
	}
	store := &clientPresentationStore{}
	store.current.Store(&baseline)
	return store, true
}

func (store *clientPresentationStore) snapshotWithContext() (
	clientPresentationSnapshot,
	personalPresentationContextKey,
	bool,
) {
	if store == nil {
		return clientPresentationSnapshot{}, personalPresentationContextKey{}, false
	}
	current := store.current.Load()
	if current == nil {
		return clientPresentationSnapshot{}, personalPresentationContextKey{}, false
	}
	if current.revision == 0 {
		return *current, personalPresentationContextKey{
			stateVersion:   current.stateVersion,
			storedRevision: 0,
			phase:          personalPresentationPhaseBaseline,
			version:        current.personalDiscovery.value,
			changelist:     current.personalClientChangelist,
		}, true
	}
	now := currentMonotonicWallClockUnix()
	if current.issuedAtUnix > now+maxFutureStartSecs {
		baseline, ok := baselineClientPresentation()
		if !ok {
			return clientPresentationSnapshot{}, personalPresentationContextKey{}, false
		}
		return baseline, personalPresentationContextKey{
			stateVersion:   current.stateVersion,
			storedRevision: current.revision,
			phase:          personalPresentationPhaseFuture,
			version:        baseline.personalDiscovery.value,
			changelist:     baseline.personalClientChangelist,
		}, true
	}
	if now >= current.expiresAtUnix {
		baseline, ok := baselineClientPresentation()
		if !ok {
			return clientPresentationSnapshot{}, personalPresentationContextKey{}, false
		}
		return baseline, personalPresentationContextKey{
			stateVersion:   current.stateVersion,
			storedRevision: current.revision,
			phase:          personalPresentationPhaseExpired,
			version:        baseline.personalDiscovery.value,
			changelist:     baseline.personalClientChangelist,
		}, true
	}
	return *current, personalPresentationContextKey{
		stateVersion:   current.stateVersion,
		storedRevision: current.revision,
		phase:          personalPresentationPhaseActive,
		version:        current.personalDiscovery.value,
		changelist:     current.personalClientChangelist,
	}, true
}

func (store *clientPresentationStore) currentContextKey() (personalPresentationContextKey, bool) {
	_, key, ok := store.snapshotWithContext()
	return key, ok
}

func (store *clientPresentationStore) snapshot() (clientPresentationSnapshot, bool) {
	snapshot, _, ok := store.snapshotWithContext()
	return snapshot, ok
}

const (
	CompatibilityStateBaseline    = "baseline"
	CompatibilityStateActive      = "active"
	CompatibilityStateFallback    = "fallback"
	CompatibilityStateUnavailable = "unavailable"
)

func (store *clientPresentationStore) diagnostics() (uint64, string) {
	if store == nil {
		return 0, CompatibilityStateUnavailable
	}
	current := store.current.Load()
	if current == nil {
		return 0, CompatibilityStateUnavailable
	}
	if current.revision == 0 {
		return 0, CompatibilityStateBaseline
	}
	now := currentMonotonicWallClockUnix()
	if current.isActive(now) {
		return current.revision, CompatibilityStateActive
	}
	return current.revision, CompatibilityStateFallback
}

func (store *clientPresentationStore) revision() uint64 {
	if store == nil {
		return 0
	}
	current := store.current.Load()
	if current == nil {
		return 0
	}
	return current.revision
}

func (store *clientPresentationStore) effectiveFloor() uint64 {
	return max(store.revision(), baselineSupersededRevision)
}

func (store *clientPresentationStore) setInitialLKG(snapshot clientPresentationSnapshot) bool {
	if store == nil || !snapshot.validV3() || snapshot.revision <= baselineSupersededRevision {
		return false
	}
	for {
		current := store.current.Load()
		floor := baselineSupersededRevision
		if current != nil && current.revision > floor {
			floor = current.revision
		}
		if snapshot.revision <= floor {
			return false
		}
		next := snapshot
		if current != nil {
			next.stateVersion = current.stateVersion + 1
		} else {
			next.stateVersion = 2
		}
		if store.current.CompareAndSwap(current, &next) {
			return true
		}
	}
}

func validClientChangelist(value string) bool {
	return clientpresentationtrust.ValidClientChangelist(value)
}

type personalPresentationV3 struct {
	compatibilityGeneration uint64
	revision                uint64
	issuedAtUnix            int64
	expiresAtUnix           int64
	personalAPIVersion      string
	clientVersion           clientVersion
	clientChangelist        string
}

func (candidate personalPresentationV3) valid() bool {
	return candidate.compatibilityGeneration == 3 && candidate.revision > 0 &&
		validValidityWindow(candidate.issuedAtUnix, candidate.expiresAtUnix) &&
		validPersonalAPIVersion(candidate.personalAPIVersion) && candidate.clientVersion.valid() && validClientChangelist(candidate.clientChangelist)
}
func (candidate personalPresentationV3) isActive(now int64) bool {
	return candidate.valid() && candidate.issuedAtUnix <= now+maxFutureStartSecs && now < candidate.expiresAtUnix
}
func (candidate personalPresentationV3) isExpired(now int64) bool {
	return now >= candidate.expiresAtUnix
}
func (candidate personalPresentationV3) snapshot() (clientPresentationSnapshot, bool) {
	if !candidate.valid() {
		return clientPresentationSnapshot{}, false
	}
	return clientPresentationSnapshot{
		compatibilityGeneration: 3, revision: candidate.revision, issuedAtUnix: candidate.issuedAtUnix, expiresAtUnix: candidate.expiresAtUnix,
		personalAPIVersion: candidate.personalAPIVersion, personalClientChangelist: candidate.clientChangelist,
		personalLoad: candidate.clientVersion, personalDiscovery: candidate.clientVersion, personalQuota: candidate.clientVersion, personalExecution: candidate.clientVersion,
	}, true
}
func (snapshot clientPresentationSnapshot) personalV3() personalPresentationV3 {
	return personalPresentationV3{compatibilityGeneration: snapshot.compatibilityGeneration, revision: snapshot.revision,
		issuedAtUnix: snapshot.issuedAtUnix, expiresAtUnix: snapshot.expiresAtUnix, personalAPIVersion: snapshot.personalAPIVersion,
		clientVersion: snapshot.personalDiscovery, clientChangelist: snapshot.personalClientChangelist}
}
func (snapshot clientPresentationSnapshot) validV3() bool {
	return snapshot.personalV3().valid() && snapshot.personalLoad == snapshot.personalDiscovery &&
		snapshot.personalQuota == snapshot.personalDiscovery && snapshot.personalExecution == snapshot.personalDiscovery
}
func (store *clientPresentationStore) applyPersonalV3(candidate personalPresentationV3) bool {
	if store == nil || candidate.revision <= baselineSupersededRevision {
		return false
	}
	candidateSnapshot, ok := candidate.snapshot()
	if !ok {
		return false
	}
	for {
		current := store.current.Load()
		if current == nil || candidate.revision <= max(current.revision, baselineSupersededRevision) {
			return false
		}
		next := candidateSnapshot
		next.stateVersion = current.stateVersion + 1
		if store.current.CompareAndSwap(current, &next) {
			return true
		}
	}
}
