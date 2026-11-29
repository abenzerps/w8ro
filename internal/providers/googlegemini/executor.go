package googlegemini

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	"github.com/abenzerps/w8ro/internal/core/models"
)

const (
	personalExecutionEndpoint   = "https://daily-cloudcode-pa.googleapis.com/v1internal:streamGenerateContent?alt=sse"
	maxExecutionErrorBytes      = 64 << 10
	maxNonStreamEventBytes      = 16 << 20
	maxPersonalPostFinishChunks = 8
	maxPersonalPostFinishBytes  = 64 << 10

	publicCodeContinuationUnavailable = "continuation_unavailable"
	publicCodeContextLengthExceeded   = "context_length_exceeded"
	publicCodeInvalidImage            = "invalid_image"
	publicCodeImageURLUnsupported     = "image_url_unsupported"
)

var (
	errExecutionStopped         = errors.New("google_execution_stopped")
	errExecutionTranslation     = errors.New("google_execution_translation_failed")
	errExecutionCollectorLimit  = errors.New("google_execution_collector_limit")
	errExecutionPostFinishLimit = errors.New("google_execution_post_finish_limit")
)

// Executor is the single Google execution component. It borrows credentials
// synchronously and retains only bounded provider-private continuation signatures.
type Executor struct {
	credentials          app.CredentialUsePort
	transport            *HTTPTransport
	clock                func() time.Time
	continuations        *signatureStore
	observations         *executionObservationStore
	lastRequestUnixMilli atomic.Int64
}

var _ app.Executor = (*Executor)(nil)
var _ app.PreferredAccountAccessor = (*Executor)(nil)

func (executor *Executor) PreferredAccount(providerID accounts.ProviderID, callIDs []string) (accounts.AccountID, bool) {
	if executor == nil || providerID.String() != providerIDValue {
		return accounts.AccountID{}, false
	}
	return executor.continuations.preferredAccount(callIDs)
}

func NewExecutor(
	credentials app.CredentialUsePort,
	transport *HTTPTransport,
	clock func() time.Time,
) (*Executor, error) {
	store, err := newProductionSignatureStore(clock)
	if err != nil {
		return nil, executionFailureError()
	}
	return newExecutorWithStore(credentials, transport, clock, store)
}

func newExecutorWithStore(
	credentials app.CredentialUsePort,
	transport *HTTPTransport,
	clock func() time.Time,
	store *signatureStore,
) (*Executor, error) {
	executor := &Executor{
		credentials: credentials, transport: transport, clock: clock, continuations: store,
		observations: &executionObservationStore{},
	}
	if executor.validate() != nil {
		return nil, executionFailureError()
	}
	return executor, nil
}

func (executor *Executor) validate() error {
	if executor == nil || interfaceNil(executor.credentials) || executor.transport == nil ||
		executor.transport.client == nil || executor.transport.personalClient == nil ||
		executor.transport.executionClient == nil ||
		executor.clock == nil || executor.continuations == nil ||
		executor.observations == nil || executor.transport.clientPresentation == nil {
		return executionFailureError()
	}
	return nil
}

type executionState struct {
	started                bool
	finished               bool
	toolCalls              bool
	toolCallDelivered      bool
	terminalCommitted      bool
	postFinishObserved     bool
	postFinishBudgetHit    bool
	postFinishChunks       int
	postFinishBytes        int
	contentDelivered       bool
	suppressedThoughtParts int
}

// ExecutionObservations returns a detached, secret-free process-lifetime snapshot.
func (executor *Executor) ExecutionObservations() app.ExecutionObservationSnapshot {
	if executor == nil {
		return app.EmptyExecutionObservationSnapshot()
	}
	return executor.observations.snapshot()
}

func (executor *Executor) Execute(
	ctx context.Context,
	account accounts.Account,
	request app.ExecutionRequest,
	consumer app.ExecutionEventConsumer,
) app.ExecutionFailure {
	state := &executionState{}
	if executor.validate() != nil || !validExecutionContext(ctx, account, request, consumer) {
		return newExecutionFailure(app.ExecutionFailureInvalidRequest)
	}
	if ctx.Err() != nil {
		return newExecutionFailure(app.ExecutionFailureCancellation)
	}
	callbackCount := 0
	failure := newExecutionFailure(app.ExecutionFailureAmbiguousTransport)
	err := executor.credentials.UseCredential(
		ctx,
		account.ID,
		func(
			borrowedContext context.Context,
			current accounts.Account,
			generation accounts.Generation,
			accessToken []byte,
		) error {
			callbackCount++
			if callbackCount != 1 || borrowedContext == nil ||
				!sameOrNewerExecutionAccount(account, current, generation) || !validOAuthToken(accessToken) {
				return errExecutionStopped
			}
			failure = executor.executeBorrowed(ctx, current, request, accessToken, consumer, state)
			if fact, present := failure.Fact(); present && fact == app.ExecutionFailureAccountRestricted {
				if restricted, err := app.NewAccountRestrictedExecutionFailure(current.CredentialGeneration); err == nil {
					failure = restricted
				}
			}
			if failure.RecoveryClass() == app.ExecutionRecoveryAuthRefresh {
				return app.ErrCredentialRejected
			}
			return nil
		},
	)
	var lifecycle app.ProviderLifecycleError
	if errors.As(err, &lifecycle) && lifecycle.Classification() == app.ProviderLifecycleClientUpdateRequired {
		return newExecutionFailure(app.ExecutionFailureClientUpdateRequired)
	}
	if isLifecycleReauth(err) {
		executor.observations.recordFailureClass("auth")
		return newExecutionFailure(app.ExecutionFailureDefinitiveAuthRejection)
	}
	if errors.Is(err, app.ErrCredentialRejected) && callbackCount == 1 {
		return failure
	}
	if err != nil || callbackCount != 1 {
		return state.contextFailure(ctx)
	}
	return failure
}

func validExecutionContext(
	ctx context.Context,
	account accounts.Account,
	request app.ExecutionRequest,
	consumer app.ExecutionEventConsumer,
) bool {
	if ctx == nil || consumer == nil || account.Validate() != nil || request.Validate() != nil ||
		account.ProviderID.String() != providerIDValue || request.Model().ProviderID() != account.ProviderID ||
		account.ManualInactive || account.AuthenticationState != accounts.AuthenticationReady ||
		account.SetupState != accounts.SetupReady {
		return false
	}
	if exact, present := request.ExactAccountConstraint(); present && exact != account.ID {
		return false
	}
	return account.Kind.String() == personalKind && account.ScopeKey.String() == personalScope
}

func sameOrNewerExecutionAccount(
	expected accounts.Account,
	current accounts.Account,
	generation accounts.Generation,
) bool {
	return current.Validate() == nil && current.ID == expected.ID && current.ProviderID == expected.ProviderID &&
		current.Kind == expected.Kind && current.ScopeKey == expected.ScopeKey &&
		current.CredentialGeneration.Uint64() >= expected.CredentialGeneration.Uint64() && generation == current.CredentialGeneration &&
		!current.ManualInactive && current.AuthenticationState == accounts.AuthenticationReady &&
		current.SetupState == accounts.SetupReady
}

func (executor *Executor) executeBorrowed(
	ctx context.Context,
	account accounts.Account,
	request app.ExecutionRequest,
	accessToken []byte,
	consumer app.ExecutionEventConsumer,
	state *executionState,
) app.ExecutionFailure {
	presentation, presentationKey, ok := executor.transport.clientPresentation.snapshotWithContext()
	if !ok {
		return newExecutionFailure(app.ExecutionFailureAmbiguousTransport)
	}
	translated, continuation, err := prepareExecutionRequest(
		request,
		account,
		executor.continuations,
		executor.observations,
	)
	if err != nil {
		failure := requestContinuationInputFailure(err)
		if _, present := failure.Fact(); present {
			stage := executionInternalFailureContinuation
			var rejection continuationRejectionError
			if errors.As(err, &rejection) {
				stage = rejection.stage
			}
			executor.recordFailure(failure, stage)
		}
		return failure
	}
	defer func() { clearGoogleRequestSignatures(translated) }()
	project, projectEntry, projectFailure := executor.transport.projects.get(ctx, account, executor.clock, executor.observations, func() ([]byte, app.ExecutionFailure) {
		return executor.loadPersonalExecutionProject(ctx, accessToken, state, presentation)
	})
	if _, present := projectFailure.Fact(); present {
		return projectFailure
	}
	defer clear(project)
	upstreamModelID := request.Model().Variant().UpstreamExecutionModelID()
	meta, metaFound, warmFailure := executor.transport.warmPersonalModelMeta(
		ctx,
		account,
		accessToken,
		project,
		projectEntry,
		presentation,
		presentationKey,
		upstreamModelID,
		executor.clock,
	)
	if _, present := warmFailure.Fact(); present {
		return warmFailure
	}
	identity, err := executor.resolvePersonalContinuationIdentity(continuation)
	if err != nil {
		return continuationInputFailure(err)
	}
	applyPersonalThinkingConfig(translated, meta, metaFound)
	var (
		requestID string
		labels    *personalExecutionLabels
	)
	if metaFound && meta.modelEnum != "" {
		unixMS, err := executor.nextRequestUnixMilli()
		if err != nil {
			return continuationInputFailure(err)
		}
		requestID = fmt.Sprintf(
			"%s%s/%d/%s/%d",
			personalExecutionRequestIDPrefix,
			identity.cascadeID,
			unixMS,
			identity.trajectoryID,
			2*identity.turn+1,
		)
		labels = buildPersonalExecutionLabels(identity, meta)
	} else {
		requestID, err = executor.newPersonalExecutionRequestID()
		if err != nil {
			return continuationInputFailure(err)
		}
	}
	accountProject := account.ScopeKey.String()
	if accountProject == personalScope {
		accountProject = ""
	}
	endpoint, ok := presentation.endpoint(clientPresentationPersonalExecution)
	if !ok {
		return newExecutionFailure(app.ExecutionFailureInvalidRequest)
	}
	body, err := personalExecutionEnvelope(request, project, accountProject,
		personalExecutionIdentity{requestID: requestID, sessionID: identity.sessionID, labels: labels}, translated)
	if err != nil {
		failure := newExecutionFailure(app.ExecutionFailureInvalidRequest)
		var rejection continuationRejectionError
		if errors.As(err, &rejection) {
			executor.recordFailure(failure, rejection.stage)
		}
		return failure
	}
	defer func() { clear(body) }()
	clear(project)
	clearGoogleRequestSignatures(translated)
	translated = nil

	ctx, cancelExecution := context.WithCancelCause(ctx)
	defer cancelExecution(nil)
	watchdog := newExecutionWatchdog(cancelExecution, providerExecutionIdleTimeout)
	defer watchdog.stop()

	outboundBody := body
	body = nil
	response, requestErr := executor.postExecution(
		ctx,
		endpoint,
		outboundBody,
		accessToken,
		true,
		presentation,
		clientPresentationPersonalExecution,
	)
	if requestErr != nil {
		failure := state.contextFailure(ctx)
		if ctx.Err() == nil && response == nil && transientConnectionFailure(requestErr) {
			executor.observations.recordFailureClass("transient")
			failure = executor.recoverableFailure(app.ExecutionRecoveryTransient, nil)
		}
		failure = executor.recordContextFailure(ctx, state, failure, executionInternalFailureExecutionPostTransport)
		return failure
	}
	if response == nil || response.Body == nil {
		failure := state.failure(app.ExecutionFailureAmbiguousTransport)
		failure = executor.recordContextFailure(ctx, state, failure, executionInternalFailureExecutionPostTransport)
		return failure
	}
	response.Body = executionActivityReader{ReadCloser: response.Body, watchdog: watchdog}
	defer func() { _ = response.Body.Close() }()
	if invalidatesExecutionProject(response.StatusCode) && response.StatusCode != http.StatusUnauthorized {
		executor.transport.projects.invalidate(account.ID, projectEntry, executor.observations)
	}
	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		failure, fields := executor.classifyHTTPFailure(ctx, response, state, &request)
		if (invalidatesExecutionProject(response.StatusCode) || invalidatesStructuredExecutionProject(fields)) && (!isExecutionUnauthorized(response.StatusCode, fields) || request.CredentialRetryUsed()) {
			executor.transport.projects.invalidate(account.ID, projectEntry, executor.observations)
		}
		failure = executor.recordContextFailure(ctx, state, failure, executionInternalFailureExecutionHTTPFailure)
		return failure
	}
	return executor.consumeSSE(
		ctx,
		response,
		account,
		request,
		identity,
		projectEntry,
		consumer,
		state,
	)
}

func (executor *Executor) resolvePersonalContinuationIdentity(
	continuation continuationRequestState,
) (personalContinuationIdentity, error) {
	if continuation.hasIdentity &&
		validPersonalContinuationIdentity(continuation.identity) &&
		continuation.identity.turn < maxPersonalContinuationTurn {
		forked := executor.continuations.claimContinuation(continuation.batches)
		identity := continuation.identity
		identity.turn++
		if forked {
			trajectoryID, err := executor.newPersonalExecutionUUID()
			if err != nil {
				return personalContinuationIdentity{}, err
			}
			identity.trajectoryID = trajectoryID
		}
		return identity, nil
	}
	sessionID, err := executor.newPersonalExecutionSessionID()
	if err != nil {
		return personalContinuationIdentity{}, err
	}
	cascadeID, err := executor.newPersonalExecutionUUID()
	if err != nil {
		return personalContinuationIdentity{}, err
	}
	trajectoryID, err := executor.newPersonalExecutionUUID()
	if err != nil {
		return personalContinuationIdentity{}, err
	}
	return personalContinuationIdentity{
		sessionID:    sessionID,
		cascadeID:    cascadeID,
		trajectoryID: trajectoryID,
		turn:         0,
	}, nil
}

func (executor *Executor) nextRequestUnixMilli() (int64, error) {
	if executor == nil || executor.clock == nil {
		return 0, errContinuationInternal
	}
	now := executor.clock().UTC()
	if now.IsZero() {
		return 0, errContinuationInternal
	}
	ms := now.UnixMilli()
	if ms <= 0 {
		return 0, errContinuationInternal
	}
	for {
		prev := executor.lastRequestUnixMilli.Load()
		if prev == math.MaxInt64 {
			return 0, errContinuationInternal
		}
		next := ms
		if prev >= next {
			next = prev + 1
		}
		if executor.lastRequestUnixMilli.CompareAndSwap(prev, next) {
			return next, nil
		}
	}
}

func (executor *Executor) newPersonalExecutionRequestID() (string, error) {
	uuid, err := executor.newPersonalExecutionUUID()
	if err != nil {
		return "", err
	}
	return personalExecutionRequestIDPrefix + uuid, nil
}

func (executor *Executor) readEntropy(dst []byte) error {
	executor.continuations.mu.Lock()
	defer executor.continuations.mu.Unlock()
	_, err := io.ReadFull(executor.continuations.entropy, dst)
	return err
}

func (executor *Executor) newPersonalExecutionUUID() (string, error) {
	if executor == nil || executor.continuations == nil ||
		executor.continuations.entropy == nil {
		return "", errContinuationInternal
	}
	random := make([]byte, personalExecutionRequestIDRandomBytes)
	defer clear(random)
	if err := executor.readEntropy(random); err != nil {
		return "", errContinuationInternal
	}
	random[6] = random[6]&0x0f | 0x40
	random[8] = random[8]&0x3f | 0x80
	return fmt.Sprintf(
		"%x-%x-%x-%x-%x",
		random[0:4],
		random[4:6],
		random[6:8],
		random[8:10],
		random[10:16],
	), nil
}

func (executor *Executor) newPersonalExecutionSessionID() (string, error) {
	if executor == nil || executor.continuations == nil || executor.continuations.entropy == nil {
		return "", errContinuationInternal
	}
	random := make([]byte, personalExecutionSessionIDRandomBytes)
	defer clear(random)
	if err := executor.readEntropy(random); err != nil {
		return "", errContinuationInternal
	}
	magnitude := binary.BigEndian.Uint64(random) & math.MaxInt64
	value := int64(magnitude)
	if random[0]&0x80 != 0 {
		value = -value - 1
	}
	sessionID := strconv.FormatInt(value, 10)
	if !validPersonalExecutionSessionID(sessionID) {
		return "", errContinuationInternal
	}
	return sessionID, nil
}

func requestContinuationInputFailure(err error) app.ExecutionFailure {
	if errors.Is(err, errContinuationUnavailable) {
		failure, failureErr := app.NewPublicCodeExecutionFailure(
			app.ExecutionFailureInvalidRequest,
			publicCodeContinuationUnavailable,
		)
		if failureErr == nil {
			return failure
		}
		return newExecutionFailure(app.ExecutionFailureAmbiguousTransport)
	}
	return continuationInputFailure(err)
}

func continuationInputFailure(err error) app.ExecutionFailure {
	var schemaRejection toolSchemaRejectionError
	if errors.As(err, &schemaRejection) {
		return schemaRejection.failure
	}
	if errors.Is(err, errContinuationInternal) {
		return newExecutionFailure(app.ExecutionFailureAmbiguousTransport)
	}
	return newExecutionFailure(app.ExecutionFailureInvalidRequest)
}

func invalidRequestPublicCodeFailure(code string) app.ExecutionFailure {
	failure, err := app.NewPublicCodeExecutionFailure(app.ExecutionFailureInvalidRequest, code)
	if err != nil {
		return newExecutionFailure(app.ExecutionFailureAmbiguousTransport)
	}
	return failure
}

func (executor *Executor) recordFailure(
	failure app.ExecutionFailure,
	stage executionInternalFailureStage,
) {
	fact, present := failure.Fact()
	if !present {
		return
	}
	executor.observations.recordInternalFailure(fact, stage)
	if code, present := failure.PublicCode(); present {
		if publicStage, ok := executionPublicCodeStage(code); ok {
			executor.observations.recordInternalFailure(fact, publicStage)
		}
	}
}

// An execution-owned timeout replaces the I/O stage rather than adding a
// second observation. Success paths never call this recorder.
func (executor *Executor) recordContextFailure(ctx context.Context, state *executionState, failure app.ExecutionFailure, stage executionInternalFailureStage) app.ExecutionFailure {
	if timeoutStage, ownTimeout := executionTimeoutStage(ctx); ownTimeout {
		failure, stage = state.contextFailure(ctx), timeoutStage
	}
	executor.recordFailure(failure, stage)
	return failure
}

func executionPublicCodeStage(code string) (executionInternalFailureStage, bool) {
	switch code {
	case publicCodeContinuationUnavailable:
		return executionInternalFailureContinuationUnavailable, true
	case publicCodeContextLengthExceeded:
		return executionInternalFailureContextLengthExceeded, true
	case publicCodeInvalidImage:
		return executionInternalFailureInvalidImage, true
	case publicCodeImageURLUnsupported:
		return executionInternalFailureImageURLUnsupported, true
	default:
		return 0, false
	}
}

// postExecution takes ownership of body. The transport may still be reading
// it when Do returns an early response, so the request body owns its cleanup.
func (executor *Executor) postExecution(
	ctx context.Context,
	endpoint string,
	body []byte,
	accessToken []byte,
	sse bool,
	presentation clientPresentationSnapshot,
	surface clientPresentationSurface,
) (*http.Response, error) {
	userAgent, ok := presentation.userAgent(surface)
	if !ok {
		clear(body)
		return nil, errExecutionTranslation
	}
	request, err := takeBodyRequest(ctx, http.MethodPost, endpoint, body)
	if err != nil {
		return nil, errExecutionTranslation
	}
	completed := false
	defer func() {
		if !completed {
			_ = request.Body.Close()
		}
	}()
	client := executor.transport.personalClient
	if sse {
		client = executor.transport.executionClient
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("User-Agent", userAgent)
	setBearerAuthorization(request, accessToken)
	response, err := client.Do(request)
	completed = true
	if err != nil {
		closeResponseBody(response)
	}
	return response, err
}

func (executor *Executor) loadPersonalExecutionProject(
	ctx context.Context,
	accessToken []byte,
	state *executionState,
	presentation clientPresentationSnapshot,
) ([]byte, app.ExecutionFailure) {
	loadEndpoint, ok := presentation.endpoint(clientPresentationPersonalLoad)
	if !ok {
		return nil, state.failure(app.ExecutionFailureInvalidRequest)
	}
	response, err := executor.postExecution(
		ctx,
		loadEndpoint,
		[]byte(`{"metadata":{"ideType":"ANTIGRAVITY"}}`),
		accessToken,
		false,
		presentation,
		clientPresentationPersonalLoad,
	)
	if err != nil {
		failure := state.contextFailure(ctx)
		if ctx.Err() == nil && response == nil && transientConnectionFailure(err) {
			executor.observations.recordFailureClass("transient")
			failure = executor.recoverableFailure(app.ExecutionRecoveryTransient, nil)
		}
		executor.recordFailure(failure, executionInternalFailureProjectLoadTransport)
		return nil, failure
	}
	if response == nil || response.Body == nil {
		failure := state.failure(app.ExecutionFailureAmbiguousTransport)
		executor.recordFailure(failure, executionInternalFailureProjectLoadTransport)
		return nil, failure
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		failure, _ := executor.classifyHTTPFailure(ctx, response, state, nil)
		executor.recordFailure(failure, executionInternalFailureProjectLoadHTTPFailure)
		return nil, failure
	}
	projectBody, oversized, readErr := readBoundedExecutionBody(ctx, response.Body)
	if readErr != nil || oversized {
		clear(projectBody)
		var failure app.ExecutionFailure
		if readErr != nil && ctx != nil && ctx.Err() != nil {
			failure = state.contextFailure(ctx)
		} else {
			failure = state.failure(app.ExecutionFailureAmbiguousTransport)
		}
		executor.recordFailure(failure, executionInternalFailureProjectLoadReadOverflow)
		return nil, failure
	}
	defer clear(projectBody)
	if fields, valid := decodeGoogleExecutionError(projectBody); valid && fields.compatibilityUpdateRequired() {
		return nil, state.projectFailure(executor.compatibilityFailure())
	}
	project, decodeErr := decodePersonalProject(projectBody)
	if decodeErr != nil {
		clear(project)
		failure := state.failure(app.ExecutionFailureAmbiguousTransport)
		executor.recordFailure(failure, executionInternalFailureProjectLoadDecode)
		return nil, failure
	}
	return project, app.NoExecutionFailure()
}

func (executor *Executor) consumeSSE(
	ctx context.Context,
	response *http.Response,
	account accounts.Account,
	request app.ExecutionRequest,
	identity personalContinuationIdentity,
	projectEntry *executionProjectEntry,
	consumer app.ExecutionEventConsumer,
	state *executionState,
) app.ExecutionFailure {
	execution := &sseExecution{
		executor: executor, response: response, account: account, request: request,
		identity: identity, projectEntry: projectEntry,
		consumer: consumer, state: state, pending: &pendingExecutionTools{},
	}
	if !request.Stream() {
		execution.collector = &executionCollector{}
	}
	defer execution.pending.clear()
	err := parseSSEExecution(ctx, response.Body, func(data []byte) error {
		return execution.consume(ctx, data)
	})
	return execution.complete(ctx, err)
}

func responseContinuationBinding(
	account accounts.Account,
	upstream models.UpstreamExecutionModelID,
	identity personalContinuationIdentity,
) (continuationBinding, error) {
	if upstream.Validate() != nil || !validPersonalContinuationIdentity(identity) {
		return continuationBinding{}, errContinuationInternal
	}
	return continuationBinding{accountID: account.ID, upstream: upstream, identity: identity}, nil
}

func (executor *Executor) classifyHTTPFailure(
	ctx context.Context,
	response *http.Response,
	state *executionState,
	request *app.ExecutionRequest,
) (app.ExecutionFailure, googleExecutionError) {
	body, oversized, err := readBoundedExecutionBody(ctx, response.Body)
	if err != nil {
		clear(body)
		if ctx.Err() == nil && transientHTTPStatus(response.StatusCode) {
			return state.projectFailure(executor.classifyProviderFailure(response.StatusCode, "", googleExecutionError{})), googleExecutionError{}
		}
		return state.contextFailure(ctx), googleExecutionError{}
	}
	defer clear(body)
	fields := googleExecutionError{}
	if !oversized {
		fields, _ = decodeGoogleExecutionError(body)
	}
	if request == nil && fields.compatibilityUpdateRequired() {
		return state.projectFailure(executor.compatibilityFailure()), fields
	}
	var failure app.ExecutionFailure
	if request != nil {
		failure = executor.classifyModelExecutionFailure(response.StatusCode, response.Header, fields, state.started, *request)
	} else {
		failure = executor.classifyProviderFailure(response.StatusCode, exactRetryAfter(response.Header), fields)
		if fact, _ := failure.Fact(); fact == app.ExecutionFailureModelNotEntitled {
			failure = newExecutionFailure(app.ExecutionFailureInvalidRequest)
		}
	}
	return state.projectFailure(failure), fields
}

func exactRetryAfter(header http.Header) string {
	values := header.Values("Retry-After")
	if len(values) != 1 {
		return ""
	}
	return values[0]
}

// containsContextLengthPhrase recognizes only the closed, review-approved
// context-length phrases. Payload-size and output-token-limit messages are
// deliberately excluded so they never trigger client context compression.
func containsContextLengthPhrase(message string) bool {
	return strings.Contains(message, "input token count") ||
		strings.Contains(message, "prompt is too long") ||
		strings.Contains(message, "input is too long") ||
		strings.Contains(message, "exceeds the context window")
}

func containsRateLimitPhrase(message string) bool {
	return strings.Contains(message, "quota exceeded") || strings.Contains(message, "rate limit") ||
		strings.Contains(message, "resource exhausted")
}

func readBoundedExecutionBody(ctx context.Context, body io.Reader) ([]byte, bool, error) {
	if body == nil {
		return nil, false, errExecutionTranslation
	}
	value, err := io.ReadAll(io.LimitReader(body, maxExecutionErrorBytes+1))
	if err != nil {
		return value, false, err
	}
	if ctx != nil && ctx.Err() != nil {
		return value, false, ctx.Err()
	}
	if len(value) > maxExecutionErrorBytes {
		return value, true, nil
	}
	return value, false, nil
}

type executionCollector struct {
	events []app.ExecutionEvent
	bytes  int
}

func eventCharge(event app.ExecutionEvent) int {
	// The fixed charge conservatively covers the event value and slice growth;
	// retained text bytes are charged exactly.
	additional := 256
	if text, ok := event.Content(); ok {
		additional += len(text)
	}
	if call, ok := event.ToolCall(); ok {
		arguments := call.Arguments().JSON()
		additional += len(call.ID()) + len(call.Name().String()) + len(arguments)
		clear(arguments)
	}
	return additional
}

func (collector *executionCollector) append(event app.ExecutionEvent) error {
	additional := eventCharge(event)
	if additional > maxNonStreamEventBytes-collector.bytes {
		return errExecutionCollectorLimit
	}
	collector.bytes += additional
	collector.events = append(collector.events, event)
	return nil
}

func (state *executionState) failure(fact app.ExecutionFailureFact) app.ExecutionFailure {
	return state.projectFailure(newExecutionFailure(fact))
}

func (state *executionState) projectFailure(failure app.ExecutionFailure) app.ExecutionFailure {
	if state.started {
		return newExecutionFailure(app.ExecutionFailureResponseStarted)
	}
	return failure
}

func (state *executionState) contextFailure(ctx context.Context) app.ExecutionFailure {
	if state.started {
		return newExecutionFailure(app.ExecutionFailureResponseStarted)
	}
	if ctx != nil && ctx.Err() != nil {
		if _, timeout := executionTimeoutStage(ctx); timeout {
			return newExecutionFailure(app.ExecutionFailureAmbiguousTransport)
		}
		return newExecutionFailure(app.ExecutionFailureCancellation)
	}
	return newExecutionFailure(app.ExecutionFailureAmbiguousTransport)
}

func newExecutionFailure(fact app.ExecutionFailureFact) app.ExecutionFailure {
	failure, err := app.NewExecutionFailure(fact)
	if err != nil {
		fallback, _ := app.NewExecutionFailure(app.ExecutionFailureAmbiguousTransport)
		return fallback
	}
	return failure
}

type safeExecutionFailureError struct{}

func (safeExecutionFailureError) Error() string { return "google_execution_invalid" }

func executionFailureError() error { return safeExecutionFailureError{} }
