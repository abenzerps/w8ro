package router

import (
	"reflect"
	"sort"
	"sync"
	"time"

	"github.com/abenzerps/w8ro/internal/core/accounts"
	"github.com/abenzerps/w8ro/internal/core/models"
)

const (
	knownResetGrace     = time.Minute
	unknownResetLock    = 15 * time.Minute
	accountExclusionTTL = 15 * time.Minute
	maxResetHorizon     = 32 * 24 * time.Hour
)

type OfferingKey struct {
	providerID       accounts.ProviderID
	providerModelID  models.ProviderModelID
	preferredAccount accounts.AccountID
	requirements     RequestRequirements
}

// RequestRequirements filter candidate variants without changing offering identity.
type RequestRequirements struct {
	ImageInput bool
}

func NewOfferingKey(
	providerID accounts.ProviderID,
	providerModelID models.ProviderModelID,
) (OfferingKey, error) {
	key := OfferingKey{providerID: providerID, providerModelID: providerModelID}
	if key.Validate() != nil {
		return OfferingKey{}, routerError("router_invalid")
	}
	return key, nil
}

func (key OfferingKey) ProviderID() accounts.ProviderID         { return key.providerID }
func (key OfferingKey) ProviderModelID() models.ProviderModelID { return key.providerModelID }

func (key OfferingKey) WithRequirements(requirements RequestRequirements) OfferingKey {
	key.requirements = requirements
	return key
}

// WithPreferredAccount returns a request-local ordering hint. Invalid or
// cross-provider preferences are ignored; eligibility is still resolved normally.
func (key OfferingKey) WithPreferredAccount(providerID accounts.ProviderID, accountID accounts.AccountID) OfferingKey {
	key.preferredAccount = accounts.AccountID{}
	if providerID == key.providerID && accountID.Validate() == nil {
		key.preferredAccount = accountID
	}
	return key
}

func (key OfferingKey) Validate() error {
	if key.providerID.Validate() != nil || key.providerModelID.Validate() != nil ||
		key.preferredAccount != (accounts.AccountID{}) && key.preferredAccount.Validate() != nil {
		return routerError("router_invalid")
	}
	return nil
}

// VariantAccessor is a request-scoped, consumer-owned view of validated
// account catalog facts. Implementations must not perform network or durable
// mutation from these methods.
type VariantAccessor interface {
	HostModelID() models.HostModelID
	Variants(accounts.AccountID) models.ServingVariants
}

type Candidate struct {
	account accounts.Account
	variant models.ServingVariant
	probe   bool
}

// Probe reports whether this candidate holds the hourly early-renewal permission.
func (candidate Candidate) Probe() bool { return candidate.probe }

func (candidate Candidate) Account() accounts.Account      { return candidate.account }
func (candidate Candidate) Variant() models.ServingVariant { return candidate.variant }
func (candidate Candidate) WithCredentialGeneration(generation accounts.Generation) Candidate {
	if generation.Validate() == nil && generation.Uint64() > candidate.account.CredentialGeneration.Uint64() {
		candidate.account.CredentialGeneration = generation
	}
	return candidate
}
func (candidate Candidate) Validate() error {
	if candidate.account.Validate() != nil || candidate.variant.Validate() != nil {
		return routerError("router_invalid")
	}
	return nil
}

// ResolutionKind describes why a request has no open candidate. These are
// internal routing facts; the application owns their public error mapping.
type ResolutionKind string

const (
	ResolutionBriefLimit            ResolutionKind = "C"
	ResolutionAccountAction         ResolutionKind = "E"
	ResolutionUnknownReset          ResolutionKind = "H"
	ResolutionAllLimited            ResolutionKind = "B"
	ResolutionAccountRestricted     ResolutionKind = "R"
	ResolutionNoAccount             ResolutionKind = "D"
	ResolutionModelNotEntitled      ResolutionKind = "M"
	ResolutionImageInputUnsupported ResolutionKind = "image_input_unsupported"
)

// ResolutionError contains no account identity or upstream error details.
// EmptyAccounts preserves the existing distinction between no accounts and
// accounts which are all manually inactive until the public mapping changes.
type ResolutionError struct {
	Kind                ResolutionKind
	EarliestEligibleUTC time.Time
	EmptyAccounts       bool
}

func (err *ResolutionError) Error() string { return "account_unavailable" }

type ExecutionFailureFact string

const (
	ExecutionFailureModelNotEntitled                  ExecutionFailureFact = "model_not_entitled"
	ExecutionFailureAccountRestricted                 ExecutionFailureFact = "account_restricted"
	ExecutionFailureRateLimited                       ExecutionFailureFact = "rate_limited"
	ExecutionFailureUpstreamRefused                   ExecutionFailureFact = "upstream_refused"
	ExecutionFailureDefinitiveAuthRejection           ExecutionFailureFact = "definitive_auth_rejection"
	ExecutionFailureDefinitivePreExecutionUnavailable ExecutionFailureFact = "definitive_pre_execution_unavailable"
	ExecutionFailurePermissionDenied                  ExecutionFailureFact = "permission_denied"
	ExecutionFailureInvalidRequest                    ExecutionFailureFact = "invalid_request"
	ExecutionFailureUnsupportedModel                  ExecutionFailureFact = "unsupported_model"
	ExecutionFailureAmbiguousTransport                ExecutionFailureFact = "ambiguous_transport"
	ExecutionFailureResponseStarted                   ExecutionFailureFact = "response_started"
	ExecutionFailureCancellation                      ExecutionFailureFact = "cancellation"
)

func (fact ExecutionFailureFact) Validate() error {
	switch fact {
	case ExecutionFailureModelNotEntitled, ExecutionFailureAccountRestricted, ExecutionFailureRateLimited, ExecutionFailureUpstreamRefused,
		ExecutionFailureDefinitiveAuthRejection,
		ExecutionFailureDefinitivePreExecutionUnavailable,
		ExecutionFailurePermissionDenied,
		ExecutionFailureInvalidRequest,
		ExecutionFailureUnsupportedModel,
		ExecutionFailureAmbiguousTransport,
		ExecutionFailureResponseStarted,
		ExecutionFailureCancellation:
		return nil
	default:
		return routerError("router_invalid")
	}
}

func (fact ExecutionFailureFact) allowsFailover() bool {
	return fact == ExecutionFailureModelNotEntitled || fact == ExecutionFailureAccountRestricted || fact == ExecutionFailureRateLimited || fact == ExecutionFailureUpstreamRefused ||
		fact == ExecutionFailureDefinitiveAuthRejection ||
		fact == ExecutionFailureDefinitivePreExecutionUnavailable
}

type clock func() time.Time

type modelKey struct {
	providerID accounts.ProviderID
	modelID    models.ProviderModelID
}

type providerAccountKey struct {
	providerID accounts.ProviderID
	accountID  accounts.AccountID
}

type accountModelKey struct {
	providerID accounts.ProviderID
	accountID  accounts.AccountID
	upstream   models.UpstreamExecutionModelID
}

type lockState struct {
	until     time.Time
	lastProbe time.Time
	timed     bool
}

type accountExclusionState struct {
	generation accounts.Generation
	until      time.Time
}

type Router struct {
	mu              sync.Mutex
	now             clock
	selected        map[accounts.ProviderID]accounts.AccountID
	active          map[modelKey]accounts.AccountID
	locks           map[accountModelKey]lockState
	excluded        map[accountModelKey]struct{}
	accountExcluded map[providerAccountKey]accountExclusionState
	catalogOwners   map[accounts.AccountID]catalogOwnerState
}

func NewRouter(now func() time.Time) (*Router, error) {
	if now == nil {
		return nil, routerError("router_invalid")
	}
	return &Router{
		now:             now,
		selected:        make(map[accounts.ProviderID]accounts.AccountID),
		active:          make(map[modelKey]accounts.AccountID),
		locks:           make(map[accountModelKey]lockState),
		excluded:        make(map[accountModelKey]struct{}),
		accountExcluded: make(map[providerAccountKey]accountExclusionState),
		catalogOwners:   make(map[accounts.AccountID]catalogOwnerState),
	}, nil
}

func (router *Router) ApplyActivation(account accounts.Account) error {
	if !router.valid() || !usableAccount(account) {
		return routerError("activation_rejected")
	}
	router.mu.Lock()
	defer router.mu.Unlock()
	delete(router.accountExcluded, providerAccountKey{providerID: account.ProviderID, accountID: account.ID})
	router.selected[account.ProviderID] = account.ID
	for key := range router.active {
		if key.providerID == account.ProviderID {
			delete(router.active, key)
		}
	}
	return nil
}

// CandidateAccountEligible rechecks whether a previously resolved candidate is
// free of an active in-memory account restriction without performing I/O.
func (router *Router) CandidateAccountEligible(candidate Candidate) bool {
	if !router.valid() || candidate.Validate() != nil {
		return false
	}
	now, ok := router.safeNow()
	if !ok {
		return false
	}
	router.mu.Lock()
	defer router.mu.Unlock()
	return !router.isAccountExcludedLocked(candidate.account, now)
}

func (router *Router) isAccountExcludedLocked(account accounts.Account, now time.Time) bool {
	key := providerAccountKey{providerID: account.ProviderID, accountID: account.ID}
	state, excluded := router.accountExcluded[key]
	if !excluded {
		return false
	}
	if account.CredentialGeneration.Uint64() > state.generation.Uint64() || !state.until.After(now) {
		delete(router.accountExcluded, key)
		return false
	}
	return true
}

func (router *Router) ResolveCandidates(request OfferingKey, available []accounts.Account,
	variants VariantAccessor, failover bool) ([]Candidate, error) {
	return router.resolve(request, available, variants, failover, true)
}

// ResolveAfterFailure classifies the current locks without reserving another
// probe. A request may consume at most one early-renewal permission.
func (router *Router) ResolveAfterFailure(request OfferingKey, available []accounts.Account,
	variants VariantAccessor, failover bool) ([]Candidate, error) {
	return router.resolve(request, available, variants, failover, false)
}

func matchingCandidates(request OfferingKey, available []accounts.Account, variants VariantAccessor) ([]Candidate, int, error) {
	host := variants.HostModelID()
	if host.Validate() != nil {
		return nil, 0, routerError("unsupported_model")
	}
	seen := make(map[providerAccountKey]struct{}, len(available))
	matching := make([]Candidate, 0, len(available))
	providerAccounts := 0
	foundOffering := false
	for _, account := range available {
		if account.Validate() != nil {
			return nil, 0, routerError("routing_invalid")
		}
		seenKey := providerAccountKey{providerID: account.ProviderID, accountID: account.ID}
		if _, duplicate := seen[seenKey]; duplicate {
			return nil, 0, routerError("routing_invalid")
		}
		seen[seenKey] = struct{}{}
		if account.ProviderID != request.providerID {
			continue
		}
		providerAccounts++
		values := variants.Variants(account.ID)
		if values.Validate() != nil {
			return nil, 0, routerError("unsupported_model")
		}
		var exact models.ServingVariant
		present := false
		for _, variant := range values.Values() {
			hostMatches := variant.HostModelID() == host
			offeringMatches := variant.ProviderModelID() == request.providerModelID
			if hostMatches != offeringMatches {
				return nil, 0, routerError("unsupported_model")
			}
			if !hostMatches {
				continue
			}
			if present {
				return nil, 0, routerError("unsupported_model")
			}
			exact, present = variant, true
		}
		if present {
			foundOffering = true
			if !request.requirements.ImageInput || exact.HasCapability(models.CapabilityImageInput) {
				matching = append(matching, Candidate{account: account, variant: exact})
			}
		}
	}
	if request.requirements.ImageInput && foundOffering && len(matching) == 0 {
		return nil, providerAccounts, &ResolutionError{Kind: ResolutionImageInputUnsupported}
	}
	if providerAccounts != 0 && !foundOffering {
		return nil, providerAccounts, routerError("unsupported_model")
	}
	return matching, providerAccounts, nil
}

func (router *Router) resolve(request OfferingKey, available []accounts.Account,
	variants VariantAccessor, failover, allowProbe bool) ([]Candidate, error) {
	if !router.valid() || request.Validate() != nil || nilVariantAccessor(variants) {
		return nil, routerError("unsupported_model")
	}
	matching, providerAccounts, err := matchingCandidates(request, available, variants)
	if err != nil {
		return nil, err
	}
	now, ok := router.safeNow()
	if !ok {
		return nil, routerError("routing_unavailable")
	}
	router.mu.Lock()
	defer router.mu.Unlock()
	eligible := make([]Candidate, 0, len(matching))
	for _, candidate := range matching {
		if router.isAccountExcludedLocked(candidate.account, now) {
			continue
		}
		key := candidate.lockKey()
		if _, excluded := router.excluded[key]; excluded {
			continue
		}
		state := router.locks[key]
		if !state.until.IsZero() && !state.until.After(now) {
			delete(router.locks, key)
			state = lockState{}
		}
		if usableAccount(candidate.account) && state.until.IsZero() {
			eligible = append(eligible, candidate)
		}
	}
	if len(eligible) == 0 {
		if allowProbe {
			if candidate, ok := router.reserveProbe(matching, now); ok {
				return []Candidate{candidate}, nil
			}
		}
		return nil, router.classify(matching, now, providerAccounts == 0)
	}
	sort.Slice(eligible, func(i, j int) bool { return candidateLess(eligible[i], eligible[j]) })
	key := modelKey{providerID: request.providerID, modelID: request.providerModelID}
	ordered := make([]Candidate, 0, len(eligible))
	for _, preferred := range []accounts.AccountID{request.preferredAccount, router.active[key], router.selected[request.providerID]} {
		ordered = appendPreferredCandidate(ordered, eligible, preferred)
	}
	for _, candidate := range eligible {
		if !containsCandidate(ordered, candidate.account.ID) {
			ordered = append(ordered, candidate)
		}
	}
	if !failover && len(ordered) > 1 {
		ordered = ordered[:1]
	}
	return ordered, nil
}

func candidateLess(left, right Candidate) bool {
	a, b := left.account.CreatedAt.Time(), right.account.CreatedAt.Time()
	if !a.Equal(b) {
		return a.Before(b)
	}
	return left.account.ID.String() < right.account.ID.String()
}

func (candidate Candidate) lockKey() accountModelKey {
	return accountModelKey{
		providerID: candidate.account.ProviderID,
		accountID:  candidate.account.ID,
		upstream:   candidate.variant.UpstreamExecutionModelID(),
	}
}

// Both the decision and the permission timestamp are protected by mu. No I/O
// or clock callback runs while the routing state is locked.
func (router *Router) reserveProbe(matching []Candidate, now time.Time) (Candidate, bool) {
	var chosen Candidate
	var until time.Time
	for _, candidate := range matching {
		if router.isAccountExcludedLocked(candidate.account, now) {
			continue
		}
		if _, excluded := router.excluded[candidate.lockKey()]; excluded {
			continue
		}
		state := router.locks[candidate.lockKey()]
		if !usableAccount(candidate.account) || !state.timed || !state.until.After(now) || now.Before(state.lastProbe.Add(time.Hour)) {
			continue
		}
		if until.IsZero() || state.until.Before(until) || state.until.Equal(until) && candidateLess(candidate, chosen) {
			chosen, until = candidate, state.until
		}
	}
	if until.IsZero() {
		return Candidate{}, false
	}
	key := chosen.lockKey()
	state := router.locks[key]
	state.lastProbe = now
	router.locks[key] = state
	chosen.probe = true
	return chosen, true
}

func (router *Router) classify(matching []Candidate, now time.Time, empty bool) *ResolutionError {
	result := &ResolutionError{Kind: ResolutionNoAccount, EmptyAccounts: empty}
	attention, unknown, count, accountRestricted, excluded := false, false, 0, false, false
	for _, candidate := range matching {
		if candidate.account.ManualInactive {
			continue
		}
		if !usableAccount(candidate.account) {
			attention = true
			continue
		}
		if router.isAccountExcludedLocked(candidate.account, now) {
			accountRestricted = true
			continue
		}
		if _, omitted := router.excluded[candidate.lockKey()]; omitted {
			excluded = true
			continue
		}
		count++
		state := router.locks[candidate.lockKey()]
		if !state.until.After(now) {
			continue
		}
		if result.EarliestEligibleUTC.IsZero() || state.until.Before(result.EarliestEligibleUTC) {
			result.EarliestEligibleUTC = state.until.UTC()
		}
		if !state.timed {
			unknown = true
		}
	}
	switch {
	case !result.EarliestEligibleUTC.IsZero() && !result.EarliestEligibleUTC.After(now.Add(2*time.Minute)):
		result.Kind = ResolutionBriefLimit
	case attention:
		result.Kind = ResolutionAccountAction
	case unknown:
		result.Kind = ResolutionUnknownReset
	case count > 0:
		result.Kind = ResolutionAllLimited
	case accountRestricted:
		result.Kind = ResolutionAccountRestricted
	case excluded:
		result.Kind = ResolutionModelNotEntitled
	}
	return result
}

func (router *Router) ApplyFailure(candidate Candidate, fact ExecutionFailureFact, reset *time.Time,
	started bool, attempted []accounts.AccountID) (bool, ExecutionFailureFact) {
	failover, reason, _ := router.ApplyFailureWithEffective(candidate, fact, reset, started, attempted)
	return failover, reason
}

// ApplyFailureWithEffective returns the effective opening time in the same
// critical section as the lock write. The newest rate-limit response wins.
func (router *Router) ApplyFailureWithEffective(candidate Candidate, fact ExecutionFailureFact, reset *time.Time,
	started bool, attempted []accounts.AccountID) (bool, ExecutionFailureFact, *time.Time) {
	if !router.valid() || candidate.Validate() != nil || fact.Validate() != nil ||
		!validAttempted(candidate.account.ID, attempted) || reset != nil && (reset.IsZero() || fact != ExecutionFailureRateLimited) {
		return false, ExecutionFailureInvalidRequest, nil
	}
	if started {
		return false, ExecutionFailureResponseStarted, nil
	}
	if !fact.allowsFailover() {
		return false, fact, nil
	}
	if fact == ExecutionFailureModelNotEntitled {
		router.mu.Lock()
		router.excluded[candidate.lockKey()] = struct{}{}
		router.mu.Unlock()
		return true, fact, nil
	}
	if fact == ExecutionFailureAccountRestricted {
		now, ok := router.safeNow()
		if !ok {
			return false, ExecutionFailureAmbiguousTransport, nil
		}
		router.mu.Lock()
		key := providerAccountKey{providerID: candidate.account.ProviderID, accountID: candidate.account.ID}
		existing, present := router.accountExcluded[key]
		if !present {
			router.accountExcluded[key] = accountExclusionState{
				generation: candidate.account.CredentialGeneration,
				until:      now.Add(accountExclusionTTL),
			}
		} else if candidate.account.CredentialGeneration.Uint64() < existing.generation.Uint64() {
			// Stale generation must not overwrite or re-exclude a newer generation.
		} else if candidate.account.CredentialGeneration.Uint64() == existing.generation.Uint64() && existing.until.After(now) {
			// Do not extend an active exclusion TTL for the same generation.
		} else {
			router.accountExcluded[key] = accountExclusionState{
				generation: candidate.account.CredentialGeneration,
				until:      now.Add(accountExclusionTTL),
			}
		}
		router.mu.Unlock()
		return true, fact, nil
	}
	if fact != ExecutionFailureRateLimited {
		return true, fact, nil
	}
	now, ok := router.safeNow()
	if !ok {
		return false, ExecutionFailureAmbiguousTransport, nil
	}
	router.mu.Lock()
	defer router.mu.Unlock()
	key := candidate.lockKey()
	state, present := router.locks[key]
	if !present || !state.until.After(now) {
		state = lockState{lastProbe: now}
	}
	state.timed = reset != nil && reset.After(now) && !reset.After(now.Add(maxResetHorizon))
	state.until = now.Add(unknownResetLock)
	if state.timed {
		state.until = reset.Round(0).UTC().Add(knownResetGrace)
	}
	router.locks[key] = state
	until := state.until.UTC()
	return true, fact, &until
}

func (router *Router) ApplySuccess(candidate Candidate) error {
	if !router.valid() || candidate.Validate() != nil {
		return routerError("router_invalid")
	}
	router.mu.Lock()
	defer router.mu.Unlock()
	if candidate.probe {
		delete(router.locks, candidate.lockKey())
	}
	router.active[modelKey{providerID: candidate.account.ProviderID, modelID: candidate.variant.ProviderModelID()}] = candidate.account.ID
	return nil
}

func (router *Router) Reset() {
	if router == nil {
		return
	}
	router.mu.Lock()
	defer router.mu.Unlock()
	clear(router.selected)
	clear(router.active)
	clear(router.locks)
	clear(router.excluded)
	clear(router.accountExcluded)
	clear(router.catalogOwners)
}

func (router *Router) safeNow() (time.Time, bool) {
	// Discard monotonic readings at the clock boundary. UTC presentation is
	// applied separately to returned opening times.
	now := router.now().Round(0)
	return now, !now.IsZero()
}

func (router *Router) valid() bool { return router != nil && router.now != nil }

func usableAccount(account accounts.Account) bool {
	return account.Validate() == nil && !account.ManualInactive && account.AuthenticationState == accounts.AuthenticationReady && account.SetupState == accounts.SetupReady
}

func validAttempted(current accounts.AccountID, attempted []accounts.AccountID) bool {
	if current.Validate() != nil || len(attempted) == 0 {
		return false
	}
	seen := make(map[accounts.AccountID]struct{}, len(attempted))
	currentCount := 0
	for _, accountID := range attempted {
		if accountID.Validate() != nil {
			return false
		}
		if _, duplicate := seen[accountID]; duplicate {
			return false
		}
		seen[accountID] = struct{}{}
		if accountID == current {
			currentCount++
		}
	}
	return currentCount == 1
}

func appendPreferredCandidate(ordered, eligible []Candidate, preferred accounts.AccountID) []Candidate {
	if preferred.Validate() != nil {
		return ordered
	}
	for _, candidate := range eligible {
		if candidate.account.ID == preferred && !containsCandidate(ordered, preferred) {
			return append(ordered, candidate)
		}
	}
	return ordered
}

func containsCandidate(candidates []Candidate, accountID accounts.AccountID) bool {
	for _, candidate := range candidates {
		if candidate.account.ID == accountID {
			return true
		}
	}
	return false
}

func nilVariantAccessor(value VariantAccessor) bool {
	if value == nil {
		return true
	}
	reflected := reflect.ValueOf(value)
	switch reflected.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return reflected.IsNil()
	default:
		return false
	}
}

type safeRouterError struct{ code string }

func (err safeRouterError) Error() string { return err.code }

func routerError(code string) error { return safeRouterError{code: code} }
