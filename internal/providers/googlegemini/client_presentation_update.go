package googlegemini

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"path"
	"strings"
	"sync"
	"time"
)

const (
	clientPresentationRequestTimeout    = 5 * time.Second
	clientPresentationRepositoryTimeout = 5 * time.Second
	maxClientPresentationTargetBytes    = 2 * 1024
)

type clientPresentationUpdateState uint8

const (
	clientPresentationUpdateApplied clientPresentationUpdateState = iota + 1
	clientPresentationUpdateNoChange
	clientPresentationUpdateRejected
	clientPresentationUpdateUncertain
)

type clientPresentationUpdateFailure uint8

const (
	clientPresentationUpdateFailureNone clientPresentationUpdateFailure = iota
	clientPresentationUpdateFailureInvalid
	clientPresentationUpdateFailureFetchTransport
	clientPresentationUpdateFailureFetchTimeout
	clientPresentationUpdateFailureFetchCanceled
	clientPresentationUpdateFailureFetchStatus
	clientPresentationUpdateFailureFetchOversize
	clientPresentationUpdateFailureManifestInvalid
	clientPresentationUpdateFailureRepositoryUnavailable
	clientPresentationUpdateFailureRepositoryInvalid
	clientPresentationUpdateFailureCommitUncertain
	clientPresentationUpdateFailureApplyInvariant
)

type clientPresentationUpdateResult struct {
	state    clientPresentationUpdateState
	failure  clientPresentationUpdateFailure
	revision uint64
}

type clientPresentationFetchTarget struct {
	value string
}

func newClientPresentationFetchTarget(value string) (clientPresentationFetchTarget, bool) {
	if len(value) == 0 || len(value) > maxClientPresentationTargetBytes {
		return clientPresentationFetchTarget{}, false
	}
	for index := range len(value) {
		if value[index] < 0x21 || value[index] > 0x7e {
			return clientPresentationFetchTarget{}, false
		}
	}
	parsed, err := url.Parse(value)
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" ||
		parsed.User != nil || parsed.Opaque != "" || parsed.RawQuery != "" ||
		parsed.ForceQuery || parsed.Fragment != "" || parsed.RawPath != "" ||
		parsed.Path == "" || parsed.Path[0] != '/' || path.Clean(parsed.Path) != parsed.Path ||
		parsed.Host != strings.ToLower(parsed.Host) || parsed.String() != value {
		return clientPresentationFetchTarget{}, false
	}
	return clientPresentationFetchTarget{value: value}, true
}

func (target clientPresentationFetchTarget) valid() bool {
	parsed, ok := newClientPresentationFetchTarget(target.value)
	return ok && parsed.value == target.value
}

type clientPresentationFetcher struct {
	target   clientPresentationFetchTarget
	client   *http.Client
	verifier *clientPresentationVerifier
}

func newClientPresentationFetcher(
	target clientPresentationFetchTarget,
	roundTripper http.RoundTripper,
	verifier *clientPresentationVerifier,
) (*clientPresentationFetcher, bool) {
	if !target.valid() || interfaceNil(roundTripper) || verifier == nil {
		return nil, false
	}
	ownedVerifier, ok := newClientPresentationVerifier(verifier.publicKey)
	if !ok {
		return nil, false
	}
	return &clientPresentationFetcher{
		target: target,
		client: &http.Client{
			Transport: roundTripper,
			Timeout:   clientPresentationRequestTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		verifier: ownedVerifier,
	}, true
}

type fetchedCandidate struct {
	v3 *verifiedPersonalPresentationV3
}

func (c fetchedCandidate) revision() uint64 {
	if c.v3 != nil {
		return c.v3.presentation.revision
	}
	return 0
}

func (fetcher *clientPresentationFetcher) fetch(
	ctx context.Context,
	now int64,
) (fetchedCandidate, clientPresentationUpdateFailure) {
	if fetcher == nil || fetcher.client == nil || fetcher.verifier == nil ||
		!fetcher.target.valid() || ctx == nil {
		return fetchedCandidate{}, clientPresentationUpdateFailureInvalid
	}
	fetchContext, cancel := context.WithTimeout(ctx, clientPresentationRequestTimeout)
	defer cancel()
	request, err := http.NewRequestWithContext(
		fetchContext,
		http.MethodGet,
		fetcher.target.value,
		nil,
	)
	if err != nil {
		return fetchedCandidate{}, clientPresentationUpdateFailureInvalid
	}
	// Suppress net/http's implicit wire User-Agent without adding a header value.
	request.Header["User-Agent"] = []string{""}
	request.Header.Set("Accept-Encoding", "identity")
	response, err := fetcher.client.Do(request)
	if err != nil {
		closeResponseBody(response)
		return fetchedCandidate{}, classifyClientPresentationFetchError(ctx, fetchContext, err)
	}
	if response == nil || response.Body == nil {
		return fetchedCandidate{}, clientPresentationUpdateFailureFetchTransport
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK ||
		hasUnsupportedClientPresentationContentEncoding(response.Header) {
		return fetchedCandidate{}, clientPresentationUpdateFailureFetchStatus
	}
	if response.ContentLength > maxClientPresentationManifestBytes {
		return fetchedCandidate{}, clientPresentationUpdateFailureFetchOversize
	}
	document, err := io.ReadAll(io.LimitReader(
		response.Body,
		int64(maxClientPresentationManifestBytes)+1,
	))
	if err != nil {
		clear(document)
		return fetchedCandidate{}, classifyClientPresentationFetchError(ctx, fetchContext, err)
	}
	defer clear(document)
	if len(document) > maxClientPresentationManifestBytes {
		return fetchedCandidate{}, clientPresentationUpdateFailureFetchOversize
	}
	verified, ok := fetcher.verifier.verifyV3(document)
	if !ok || !verified.presentation.isActive(now) {
		return fetchedCandidate{}, clientPresentationUpdateFailureManifestInvalid
	}
	return fetchedCandidate{v3: &verified}, clientPresentationUpdateFailureNone
}

func hasUnsupportedClientPresentationContentEncoding(header http.Header) bool {
	for _, value := range header.Values("Content-Encoding") {
		if value != "" && !strings.EqualFold(strings.TrimSpace(value), "identity") {
			return true
		}
	}
	return false
}

func classifyClientPresentationFetchError(
	parent context.Context,
	fetchContext context.Context,
	err error,
) clientPresentationUpdateFailure {
	if parent != nil && errors.Is(parent.Err(), context.DeadlineExceeded) {
		return clientPresentationUpdateFailureFetchTimeout
	}
	if (fetchContext != nil && errors.Is(fetchContext.Err(), context.DeadlineExceeded)) ||
		errors.Is(err, context.DeadlineExceeded) {
		return clientPresentationUpdateFailureFetchTimeout
	}
	if (parent != nil && parent.Err() != nil) || errors.Is(err, context.Canceled) {
		return clientPresentationUpdateFailureFetchCanceled
	}
	return clientPresentationUpdateFailureFetchTransport
}

type clientPresentationUpdater struct {
	fetcher               *clientPresentationFetcher
	repository            *clientPresentationRepository
	store                 *clientPresentationStore
	nowFunc               func() int64
	beforeApplyReconciled func()
	transaction           sync.Mutex
}

func (updater *clientPresentationUpdater) currentUnix() int64 {
	if updater != nil && updater.nowFunc != nil {
		return updater.nowFunc()
	}
	return currentMonotonicWallClockUnix()
}

func newClientPresentationUpdater(
	fetcher *clientPresentationFetcher,
	repository *clientPresentationRepository,
	store *clientPresentationStore,
) (*clientPresentationUpdater, bool) {
	if fetcher == nil || fetcher.client == nil || fetcher.verifier == nil ||
		!fetcher.target.valid() || repository == nil || repository.entry == nil ||
		repository.verifier == nil || store == nil ||
		!bytes.Equal(fetcher.verifier.publicKey, repository.verifier.publicKey) {
		return nil, false
	}
	return &clientPresentationUpdater{
		fetcher:    fetcher,
		repository: repository,
		store:      store,
	}, true
}

func (updater *clientPresentationUpdater) update(
	ctx context.Context,
) clientPresentationUpdateResult {
	if updater == nil || updater.fetcher == nil || updater.repository == nil ||
		updater.store == nil || ctx == nil {
		return rejectedClientPresentationUpdate(clientPresentationUpdateFailureInvalid)
	}
	if ctx.Err() != nil {
		return rejectedClientPresentationUpdate(mapClientPresentationContextFailure(ctx))
	}
	now := updater.currentUnix()
	fetchContext, fetchCancel := context.WithTimeout(ctx, clientPresentationRequestTimeout)
	candidate, failure := updater.fetcher.fetch(fetchContext, now)
	fetchCancel()
	if failure != clientPresentationUpdateFailureNone {
		if ctx.Err() == nil {
			updater.transaction.Lock()
			defer updater.transaction.Unlock()
			if ctx.Err() == nil {
				repoContext, repoCancel := context.WithTimeout(ctx, clientPresentationRepositoryTimeout)
				reconciled, applied := updater.reconcileLocalLKG(repoContext)
				repoCancel()
				if applied {
					return reconciled
				}
			}
		}
		return rejectedClientPresentationUpdate(failure)
	}

	updater.transaction.Lock()
	defer updater.transaction.Unlock()
	if ctx.Err() != nil {
		return rejectedClientPresentationUpdate(mapClientPresentationContextFailure(ctx))
	}
	repoContext, repoCancel := context.WithTimeout(ctx, clientPresentationRepositoryTimeout)
	defer repoCancel()
	effectiveFloor := updater.store.effectiveFloor()
	loaded := updater.repository.load(repoContext)
	var expectedRevision uint64
	switch loaded.state {
	case clientPresentationSignedLKG:
		expectedRevision = loaded.snapshot.revision
	case clientPresentationBaselineMissing, clientPresentationBaselineInvalid:
		expectedRevision = 0
	default:
		return rejectedClientPresentationUpdate(clientPresentationUpdateFailureRepositoryUnavailable)
	}
	candidateRevision := candidate.revision()
	if candidateRevision <= effectiveFloor {
		if loaded.state == clientPresentationSignedLKG && loaded.snapshot.revision > effectiveFloor {
			if loaded.snapshot.isActive(updater.currentUnix()) {
				return updater.applyCandidateV3(loaded.snapshot.personalV3())
			}
			updater.store.setInitialLKG(loaded.snapshot)
		}
		return clientPresentationUpdateResult{state: clientPresentationUpdateNoChange}
	}
	if candidateRevision <= expectedRevision {
		if loaded.state == clientPresentationSignedLKG && loaded.snapshot.revision > effectiveFloor {
			if loaded.snapshot.isActive(updater.currentUnix()) {
				return updater.applyCandidateV3(loaded.snapshot.personalV3())
			}
			updater.store.setInitialLKG(loaded.snapshot)
		}
		return clientPresentationUpdateResult{state: clientPresentationUpdateNoChange}
	}
	if candidate.v3 == nil {
		return rejectedClientPresentationUpdate(clientPresentationUpdateFailureInvalid)
	}
	committed, err := updater.repository.commitV3(repoContext, expectedRevision, *candidate.v3)
	return updater.handleCommitV3Result(ctx, repoContext, *candidate.v3, committed, err)
}

func (updater *clientPresentationUpdater) handleCommitV3Result(
	parentCtx context.Context,
	repoContext context.Context,
	candidate verifiedPersonalPresentationV3,
	committed clientPresentationCommitResult,
	err error,
) clientPresentationUpdateResult {
	if errors.Is(err, errClientPresentationStale) {
		if parentCtx.Err() == nil {
			if reconciled, applied := updater.reconcileLocalLKG(repoContext); applied {
				return reconciled
			}
		}
		return clientPresentationUpdateResult{state: clientPresentationUpdateNoChange}
	}
	return updater.publishCommittedV3(candidate, committed, err)
}

func (updater *clientPresentationUpdater) reconcileLocalLKG(
	ctx context.Context,
) (clientPresentationUpdateResult, bool) {
	loaded := updater.repository.load(ctx)
	if loaded.state != clientPresentationSignedLKG {
		return clientPresentationUpdateResult{}, false
	}
	if loaded.snapshot.revision <= updater.store.effectiveFloor() {
		return clientPresentationUpdateResult{}, false
	}
	if !loaded.snapshot.isActive(updater.currentUnix()) {
		updater.store.setInitialLKG(loaded.snapshot)
		return clientPresentationUpdateResult{}, false
	}
	if updater.beforeApplyReconciled != nil {
		updater.beforeApplyReconciled()
	}
	result := updater.applyCandidateV3(loaded.snapshot.personalV3())
	if result.state == clientPresentationUpdateApplied {
		return result, true
	}
	return clientPresentationUpdateResult{}, false
}

func (updater *clientPresentationUpdater) applyCandidateV3(
	candidate personalPresentationV3,
) clientPresentationUpdateResult {
	if updater.store.applyPersonalV3(candidate) {
		return clientPresentationUpdateResult{
			state:    clientPresentationUpdateApplied,
			revision: candidate.revision,
		}
	}
	if updater.store.effectiveFloor() >= candidate.revision {
		return clientPresentationUpdateResult{state: clientPresentationUpdateNoChange}
	}
	return rejectedClientPresentationUpdate(clientPresentationUpdateFailureApplyInvariant)
}

func rejectedClientPresentationUpdate(
	failure clientPresentationUpdateFailure,
) clientPresentationUpdateResult {
	return clientPresentationUpdateResult{
		state:   clientPresentationUpdateRejected,
		failure: failure,
	}
}

func mapClientPresentationContextFailure(ctx context.Context) clientPresentationUpdateFailure {
	if ctx != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return clientPresentationUpdateFailureFetchTimeout
	}
	return clientPresentationUpdateFailureFetchCanceled
}

func (updater *clientPresentationUpdater) publishCommittedV3(
	candidate verifiedPersonalPresentationV3,
	committed clientPresentationCommitResult,
	err error,
) clientPresentationUpdateResult {
	if updater == nil || updater.store == nil {
		return rejectedClientPresentationUpdate(clientPresentationUpdateFailureApplyInvariant)
	}
	if err != nil {
		switch {
		case errors.Is(err, errClientPresentationStale):
			return clientPresentationUpdateResult{state: clientPresentationUpdateNoChange}
		case errors.Is(err, errClientPresentationUncertain):
			return clientPresentationUpdateResult{
				state:   clientPresentationUpdateUncertain,
				failure: clientPresentationUpdateFailureCommitUncertain,
			}
		case errors.Is(err, errClientPresentationInvalid):
			return rejectedClientPresentationUpdate(clientPresentationUpdateFailureRepositoryInvalid)
		default:
			return rejectedClientPresentationUpdate(clientPresentationUpdateFailureRepositoryUnavailable)
		}
	}
	if !committed.changed || committed.revision == 0 ||
		committed.revision != candidate.presentation.revision {
		return rejectedClientPresentationUpdate(clientPresentationUpdateFailureApplyInvariant)
	}
	return updater.applyCandidateV3(candidate.presentation)
}
