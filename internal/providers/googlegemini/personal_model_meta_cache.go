package googlegemini

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	"github.com/abenzerps/w8ro/internal/core/models"
)

const (
	maxPersonalModelMetaAccounts         = 64
	maxPersonalModelMetaModelsPerAccount = 512
	maxPersonalModelMetaBytes            = 256 << 10
	personalModelMetaAccountOverhead     = 128
	personalModelMetaEntryOverhead       = 96
	personalModelMetaWarmTimeout         = 5 * time.Second
	personalModelMetaCooldown            = 60 * time.Second
)

type personalModelMeta struct {
	family           string
	supportsThinking bool
	thinkingLevel    uint8
	hasThinkingLevel bool
	modelEnum        string
}

type personalModelMetaSnapshot struct {
	models map[models.UpstreamExecutionModelID]personalModelMeta
	bytes  int
}

type personalModelMetaFlightKey struct {
	accountID       accounts.AccountID
	projectEntry    *executionProjectEntry
	presentationKey personalPresentationContextKey
}

type personalModelMetaFlight struct {
	done           chan struct{}
	compatRejected bool
	failedAttempt  bool
}

type personalModelMetaAccountEntry struct {
	accountID       accounts.AccountID
	projectEntry    *executionProjectEntry
	presentationKey personalPresentationContextKey
	models          map[models.UpstreamExecutionModelID]personalModelMeta
	bytes           int
	warmed          bool
	prev            *personalModelMetaAccountEntry
	next            *personalModelMetaAccountEntry
}

// personalModelMetaCache stores bounded per-account model discovery metadata
// keyed by upstream execution model ID. Lock order is strictly modelMeta.mu ->
// projects.mu; executionProjectCache never acquires modelMeta.mu.
type personalModelMetaCache struct {
	fetchSeq   atomic.Uint64
	mu         sync.Mutex
	accounts   map[accounts.AccountID]*personalModelMetaAccountEntry
	flights    map[personalModelMetaFlightKey]*personalModelMetaFlight
	lruHead    *personalModelMetaAccountEntry
	lruTail    *personalModelMetaAccountEntry
	totalBytes int
}

func (cache *personalModelMetaCache) nextFetchSeq() uint64 {
	return cache.fetchSeq.Add(1)
}

func personalModelMetaEntryBytes(id models.UpstreamExecutionModelID, meta personalModelMeta) int {
	return personalModelMetaEntryOverhead + len(id.String()) + len(meta.family) + len(meta.modelEnum)
}

func buildPersonalModelMetaSnapshot(
	selectorIDs []string,
	variantsByID map[string]models.ServingVariant,
	metaByID map[string]personalModelMeta,
) personalModelMetaSnapshot {
	limit := min(len(selectorIDs), len(variantsByID), maxPersonalModelMetaModelsPerAccount)
	out := make(map[models.UpstreamExecutionModelID]personalModelMeta, limit)
	total := personalModelMetaAccountOverhead
	for _, modelID := range selectorIDs {
		if len(out) >= maxPersonalModelMetaModelsPerAccount {
			break
		}
		variant, valid := variantsByID[modelID]
		if !valid {
			continue
		}
		execID := variant.UpstreamExecutionModelID()
		if _, dup := out[execID]; dup {
			continue
		}
		meta := metaByID[modelID]
		cost := personalModelMetaEntryBytes(execID, meta)
		if total+cost > maxPersonalModelMetaBytes {
			break
		}
		out[execID] = meta
		total += cost
	}
	return personalModelMetaSnapshot{models: out, bytes: total}
}

func (cache *personalModelMetaCache) publish(
	accountID accounts.AccountID,
	projectEntry *executionProjectEntry,
	capturedKey personalPresentationContextKey,
	seq uint64,
	snapshot personalModelMetaSnapshot,
	projects *executionProjectCache,
	presentation *clientPresentationStore,
) bool {
	if cache == nil || projectEntry == nil || projects == nil || presentation == nil || seq == 0 {
		return false
	}
	if snapshot.bytes < personalModelMetaAccountOverhead {
		snapshot.bytes = personalModelMetaAccountOverhead
	}
	if snapshot.bytes > maxPersonalModelMetaBytes {
		return false
	}
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if !projects.isCurrent(accountID, projectEntry) {
		return false
	}
	currentKey, ok := presentation.currentContextKey()
	if !ok || currentKey != capturedKey {
		return false
	}
	if seq <= projectEntry.metaPublishedSeq {
		return false
	}
	projectEntry.metaPublishedSeq = seq
	projectEntry.metaCooldownUntil = time.Time{}
	projectEntry.metaCooldownPresentation = personalPresentationContextKey{}
	if cache.accounts == nil {
		cache.accounts = make(map[accounts.AccountID]*personalModelMetaAccountEntry)
	}
	if _, exists := cache.accounts[accountID]; exists {
		cache.removeAccountLocked(accountID)
	}
	for (len(cache.accounts) >= maxPersonalModelMetaAccounts ||
		cache.totalBytes+snapshot.bytes > maxPersonalModelMetaBytes) && cache.lruTail != nil {
		cache.removeAccountLocked(cache.lruTail.accountID)
	}
	entry := &personalModelMetaAccountEntry{
		accountID:       accountID,
		projectEntry:    projectEntry,
		presentationKey: capturedKey,
		models:          snapshot.models,
		bytes:           snapshot.bytes,
		warmed:          true,
	}
	cache.accounts[accountID] = entry
	cache.insertFrontLocked(entry)
	cache.totalBytes += entry.bytes
	return true
}

func (cache *personalModelMetaCache) recordCooldown(
	accountID accounts.AccountID,
	projectEntry *executionProjectEntry,
	capturedKey personalPresentationContextKey,
	seq uint64,
	until time.Time,
	projects *executionProjectCache,
	presentation *clientPresentationStore,
) bool {
	if cache == nil || projectEntry == nil || projects == nil || presentation == nil || seq == 0 {
		return false
	}
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if !projects.isCurrent(accountID, projectEntry) {
		return false
	}
	currentKey, ok := presentation.currentContextKey()
	if !ok || currentKey != capturedKey {
		return false
	}
	if seq < projectEntry.metaPublishedSeq {
		return false
	}
	projectEntry.metaCooldownUntil = until
	projectEntry.metaCooldownPresentation = capturedKey
	return true
}

func (cache *personalModelMetaCache) lookupLocked(
	accountID accounts.AccountID,
	projectEntry *executionProjectEntry,
	presentationKey personalPresentationContextKey,
	modelID models.UpstreamExecutionModelID,
	now time.Time,
) (personalModelMeta, bool, bool, bool) {
	if existing := cache.accounts[accountID]; existing != nil && existing.warmed &&
		existing.projectEntry == projectEntry && existing.presentationKey == presentationKey {
		cache.moveToFrontLocked(existing)
		meta, found := existing.models[modelID]
		return meta, found, true, false
	}
	if projectEntry != nil && projectEntry.metaCooldownPresentation == presentationKey &&
		!projectEntry.metaCooldownUntil.IsZero() && now.Before(projectEntry.metaCooldownUntil) {
		return personalModelMeta{}, false, false, true
	}
	return personalModelMeta{}, false, false, false
}

func (cache *personalModelMetaCache) claimOrLookup(
	accountID accounts.AccountID,
	projectEntry *executionProjectEntry,
	presentationKey personalPresentationContextKey,
	modelID models.UpstreamExecutionModelID,
	flightKey personalModelMetaFlightKey,
	now time.Time,
	canStartFlight bool,
) (
	meta personalModelMeta,
	found bool,
	warmed bool,
	inCooldown bool,
	waitFlight *personalModelMetaFlight,
	ownFlight *personalModelMetaFlight,
	seq uint64,
) {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	meta, found, warmed, inCooldown = cache.lookupLocked(
		accountID, projectEntry, presentationKey, modelID, now,
	)
	if warmed || inCooldown {
		return meta, found, warmed, inCooldown, nil, nil, 0
	}
	if existing := cache.flights[flightKey]; existing != nil {
		return personalModelMeta{}, false, false, false, existing, nil, 0
	}
	if canStartFlight {
		if cache.flights == nil {
			cache.flights = make(map[personalModelMetaFlightKey]*personalModelMetaFlight)
		}
		ownFlight = &personalModelMetaFlight{done: make(chan struct{})}
		cache.flights[flightKey] = ownFlight
		seq = cache.nextFetchSeq()
	}
	return personalModelMeta{}, false, false, false, nil, ownFlight, seq
}

func (cache *personalModelMetaCache) insertFrontLocked(entry *personalModelMetaAccountEntry) {
	entry.prev = nil
	entry.next = cache.lruHead
	if cache.lruHead != nil {
		cache.lruHead.prev = entry
	} else {
		cache.lruTail = entry
	}
	cache.lruHead = entry
}

func (cache *personalModelMetaCache) unlinkLocked(entry *personalModelMetaAccountEntry) {
	if entry.prev != nil {
		entry.prev.next = entry.next
	} else {
		cache.lruHead = entry.next
	}
	if entry.next != nil {
		entry.next.prev = entry.prev
	} else {
		cache.lruTail = entry.prev
	}
	entry.prev = nil
	entry.next = nil
}

func (cache *personalModelMetaCache) moveToFrontLocked(entry *personalModelMetaAccountEntry) {
	if cache.lruHead == entry {
		return
	}
	cache.unlinkLocked(entry)
	cache.insertFrontLocked(entry)
}

func (cache *personalModelMetaCache) removeAccountLocked(accountID accounts.AccountID) {
	entry, ok := cache.accounts[accountID]
	if !ok {
		return
	}
	cache.unlinkLocked(entry)
	delete(cache.accounts, accountID)
	cache.totalBytes -= entry.bytes
	if cache.totalBytes < 0 {
		cache.totalBytes = 0
	}
}

// warmPersonalModelMeta performs bounded inline singleflight discovery warming
// for one account, project entry, and presentation context. No detached
// goroutine is started; the flight leader runs inside its own caller context.
func (transport *HTTPTransport) warmPersonalModelMeta(
	ctx context.Context,
	account accounts.Account,
	accessToken []byte,
	project []byte,
	projectEntry *executionProjectEntry,
	presentation clientPresentationSnapshot,
	presentationKey personalPresentationContextKey,
	modelID models.UpstreamExecutionModelID,
	now func() time.Time,
) (personalModelMeta, bool, app.ExecutionFailure) {
	if ctx != nil && ctx.Err() != nil {
		return personalModelMeta{}, false, newExecutionFailure(app.ExecutionFailureCancellation)
	}
	if transport == nil || transport.personalClient == nil || transport.clientPresentation == nil ||
		ctx == nil || projectEntry == nil || len(project) == 0 || !validOAuthToken(accessToken) {
		return personalModelMeta{}, false, app.NoExecutionFailure()
	}
	clock := now
	if clock == nil {
		clock = transport.now
	}
	warmCtx, warmCancel := context.WithTimeout(ctx, personalModelMetaWarmTimeout)
	defer warmCancel()

	flightKey := personalModelMetaFlightKey{
		accountID:       account.ID,
		projectEntry:    projectEntry,
		presentationKey: presentationKey,
	}
	for {
		if ctx.Err() != nil {
			return personalModelMeta{}, false, newExecutionFailure(app.ExecutionFailureCancellation)
		}
		currentTime := clock()
		meta, found, warmed, inCooldown, waitFlight, ownFlight, seq := transport.modelMeta.claimOrLookup(
			account.ID,
			projectEntry,
			presentationKey,
			modelID,
			flightKey,
			currentTime,
			warmCtx.Err() == nil,
		)
		if warmed {
			return meta, found, app.NoExecutionFailure()
		}
		if inCooldown {
			return personalModelMeta{}, false, app.NoExecutionFailure()
		}

		if waitFlight != nil {
			select {
			case <-ctx.Done():
				return personalModelMeta{}, false, newExecutionFailure(app.ExecutionFailureCancellation)
			case <-waitFlight.done:
				if ctx.Err() != nil {
					return personalModelMeta{}, false, newExecutionFailure(app.ExecutionFailureCancellation)
				}
				if waitFlight.compatRejected {
					return personalModelMeta{}, false, newExecutionFailure(app.ExecutionFailureCompatibilityUpdateRequired)
				}
				if waitFlight.failedAttempt {
					return personalModelMeta{}, false, app.NoExecutionFailure()
				}
				continue
			case <-warmCtx.Done():
				if ctx.Err() != nil {
					return personalModelMeta{}, false, newExecutionFailure(app.ExecutionFailureCancellation)
				}
				select {
				case <-waitFlight.done:
					if waitFlight.compatRejected {
						return personalModelMeta{}, false, newExecutionFailure(app.ExecutionFailureCompatibilityUpdateRequired)
					}
					if waitFlight.failedAttempt {
						return personalModelMeta{}, false, app.NoExecutionFailure()
					}
					continue
				default:
				}
				return personalModelMeta{}, false, app.NoExecutionFailure()
			}
		}
		if ownFlight == nil {
			if ctx.Err() != nil {
				return personalModelMeta{}, false, newExecutionFailure(app.ExecutionFailureCancellation)
			}
			return personalModelMeta{}, false, app.NoExecutionFailure()
		}
		return transport.runWarmPersonalModelMetaLeader(
			ctx, warmCtx, account, accessToken, project, projectEntry,
			presentation, presentationKey, modelID, seq, clock, flightKey, ownFlight,
		)
	}
}

func (transport *HTTPTransport) runWarmPersonalModelMetaLeader(
	ctx context.Context,
	warmCtx context.Context,
	account accounts.Account,
	accessToken []byte,
	project []byte,
	projectEntry *executionProjectEntry,
	presentation clientPresentationSnapshot,
	presentationKey personalPresentationContextKey,
	modelID models.UpstreamExecutionModelID,
	seq uint64,
	clock func() time.Time,
	flightKey personalModelMetaFlightKey,
	flight *personalModelMetaFlight,
) (personalModelMeta, bool, app.ExecutionFailure) {
	compatRejected := false
	failedAttempt := false
	defer func() {
		transport.modelMeta.mu.Lock()
		flight.compatRejected = compatRejected
		flight.failedAttempt = failedAttempt
		delete(transport.modelMeta.flights, flightKey)
		close(flight.done)
		transport.modelMeta.mu.Unlock()
	}()

	recordFailureCooldown := func() {
		transport.modelMeta.recordCooldown(
			account.ID, projectEntry, presentationKey, seq,
			clock().Add(personalModelMetaCooldown),
			&transport.projects, transport.clientPresentation,
		)
	}

	userAgent, ok := presentation.userAgent(clientPresentationPersonalDiscovery)
	if !ok {
		if ctx.Err() != nil {
			return personalModelMeta{}, false, newExecutionFailure(app.ExecutionFailureCancellation)
		}
		failedAttempt = true
		recordFailureCooldown()
		return personalModelMeta{}, false, app.NoExecutionFailure()
	}
	discoveryEndpoint, ok := presentation.endpoint(clientPresentationPersonalDiscovery)
	if !ok {
		if ctx.Err() != nil {
			return personalModelMeta{}, false, newExecutionFailure(app.ExecutionFailureCancellation)
		}
		failedAttempt = true
		recordFailureCooldown()
		return personalModelMeta{}, false, app.NoExecutionFailure()
	}
	body := buildPersonalProjectJSONBody(project)
	defer clear(body)
	request, err := newOwnedBodyRequest(warmCtx, http.MethodPost, discoveryEndpoint, body)
	if err != nil {
		if ctx.Err() != nil {
			return personalModelMeta{}, false, newExecutionFailure(app.ExecutionFailureCancellation)
		}
		failedAttempt = true
		recordFailureCooldown()
		return personalModelMeta{}, false, app.NoExecutionFailure()
	}
	completed := false
	defer func() {
		if !completed {
			_ = request.Body.Close()
		}
	}()
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("User-Agent", userAgent)
	setBearerAuthorization(request, accessToken)
	response, reqErr := transport.personalClient.Do(request)
	completed = true
	if reqErr != nil {
		closeResponseBody(response)
		if ctx.Err() != nil {
			return personalModelMeta{}, false, newExecutionFailure(app.ExecutionFailureCancellation)
		}
		failedAttempt = true
		recordFailureCooldown()
		return personalModelMeta{}, false, app.NoExecutionFailure()
	}
	rawStatus := 0
	if response != nil {
		rawStatus = response.StatusCode
	}
	if rawStatus == http.StatusForbidden || rawStatus == http.StatusNotFound {
		transport.projects.invalidate(account.ID, projectEntry, nil)
	}
	responseBody, responseBytes, oversized, respErr := transport.boundedPersonalResponse(
		warmCtx,
		response,
		maxModelDiscoveryResponseBytes,
	)
	if respErr != nil {
		if oversized && rawStatus >= http.StatusOK && rawStatus < http.StatusMultipleChoices {
			diagnostics := newPersonalDiscoveryDiagnostics(responseBytes)
			diagnostics.failureReason = PersonalDiscoveryFailureResponseOversize
			transport.observePersonalDiscoveryDiagnostics(diagnostics)
		}
		if ctx.Err() != nil {
			return personalModelMeta{}, false, newExecutionFailure(app.ExecutionFailureCancellation)
		}
		var lifecycle app.ProviderLifecycleError
		if errors.As(respErr, &lifecycle) &&
			lifecycle.Classification() == app.ProviderLifecycleCompatibilityUpdateRequired {
			compatRejected = true
			return personalModelMeta{}, false, newExecutionFailure(app.ExecutionFailureCompatibilityUpdateRequired)
		}
		if rawStatus == http.StatusUnauthorized {
			failedAttempt = true
			return personalModelMeta{}, false, app.NoExecutionFailure()
		}
		failedAttempt = true
		recordFailureCooldown()
		return personalModelMeta{}, false, app.NoExecutionFailure()
	}
	defer clear(responseBody)
	_, snapshot, diagnostics, decodeErr := decodePersonalModelsWithMetaAndDiagnostics(responseBody)
	transport.observePersonalDiscoveryDiagnostics(diagnostics)
	if ctx.Err() != nil {
		return personalModelMeta{}, false, newExecutionFailure(app.ExecutionFailureCancellation)
	}
	if decodeErr == nil {
		transport.modelMeta.publish(
			account.ID, projectEntry, presentationKey, seq, snapshot,
			&transport.projects, transport.clientPresentation,
		)
		meta, found := snapshot.models[modelID]
		return meta, found, app.NoExecutionFailure()
	}
	failedAttempt = true
	recordFailureCooldown()
	return personalModelMeta{}, false, app.NoExecutionFailure()
}

func buildPersonalProjectJSONBody(project []byte) []byte {
	body := make([]byte, 0, len(project)+len(`{"project":""}`))
	body = append(body, `{"project":"`...)
	body = append(body, project...)
	body = append(body, `"}`...)
	return body
}
