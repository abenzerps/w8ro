package app

import (
	"bytes"
	"context"
	"errors"
	"reflect"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/abenzerps/w8ro/internal/core/accounts"
	"github.com/abenzerps/w8ro/internal/core/models"
)

const (
	maxSetupPresentationBytes            = 4_096
	maxProviderMetadataBytes             = 128
	maxBorrowedAccessTokenBytes          = 65_536
	maxModelCatalogSemanticRevisionBytes = 64
)

// ModelCatalogSemanticRevision is a provider-scoped, non-secret opaque fact.
// Core compares it only for byte-exact equality and assigns it no ordering.
type ModelCatalogSemanticRevision struct{ value string }

func ParseModelCatalogSemanticRevision(value string) (ModelCatalogSemanticRevision, error) {
	if len(value) == 0 || len(value) > maxModelCatalogSemanticRevisionBytes {
		return ModelCatalogSemanticRevision{}, providerRegistryError("model_catalog_semantic_revision_invalid")
	}
	for index := range len(value) {
		character := value[index]
		validAlpha := character >= 'a' && character <= 'z' || character >= 'A' && character <= 'Z'
		validDigit := character >= '0' && character <= '9'
		validPunctuation := index > 0 && (character == '.' || character == '_' || character == '-')
		if !validAlpha && !validDigit && !validPunctuation {
			return ModelCatalogSemanticRevision{}, providerRegistryError("model_catalog_semantic_revision_invalid")
		}
	}
	return ModelCatalogSemanticRevision{value: value}, nil
}

func (revision ModelCatalogSemanticRevision) String() string { return revision.value }

func (revision ModelCatalogSemanticRevision) Validate() error {
	_, err := ParseModelCatalogSemanticRevision(revision.value)
	return err
}

type ProviderCapability string

const (
	ProviderCapabilityAdd            ProviderCapability = "add"
	ProviderCapabilityReauthenticate ProviderCapability = "reauth"
	ProviderCapabilityRefresh        ProviderCapability = "refresh"
	ProviderCapabilityModelDiscovery ProviderCapability = "model_discovery"
	ProviderCapabilityExecution      ProviderCapability = "execution"
	ProviderCapabilityQuota          ProviderCapability = "quota"
)

func (capability ProviderCapability) Validate() error {
	switch capability {
	case ProviderCapabilityAdd,
		ProviderCapabilityReauthenticate,
		ProviderCapabilityRefresh,
		ProviderCapabilityModelDiscovery,
		ProviderCapabilityExecution,
		ProviderCapabilityQuota:
		return nil
	default:
		return providerRegistryError("provider_capability_invalid")
	}
}

type ProviderKindDescriptor struct {
	Kind           accounts.AccountKind
	Capabilities   []ProviderCapability
	ConnectionInfo ConnectionInfo
}

type ProviderDescriptor struct {
	ProviderID   accounts.ProviderID
	DisplayName  string
	AccountKinds []ProviderKindDescriptor
}

// Validate checks static provider identity, display metadata, unique account
// kinds, connection info and unique capabilities.
func (descriptor ProviderDescriptor) Validate() error {
	if descriptor.ProviderID.Validate() != nil ||
		!validProviderDisplayName(descriptor.DisplayName) ||
		len(descriptor.AccountKinds) == 0 {
		return providerRegistryError("provider_descriptor_invalid")
	}
	seenKinds := make(map[accounts.AccountKind]struct{}, len(descriptor.AccountKinds))
	for _, kindDescriptor := range descriptor.AccountKinds {
		if kindDescriptor.Kind.Validate() != nil || kindDescriptor.ConnectionInfo.Validate() != nil {
			return providerRegistryError("provider_descriptor_invalid")
		}
		if _, duplicate := seenKinds[kindDescriptor.Kind]; duplicate {
			return providerRegistryError("provider_descriptor_invalid")
		}
		seenKinds[kindDescriptor.Kind] = struct{}{}
		seenCapabilities := make(map[ProviderCapability]struct{}, len(kindDescriptor.Capabilities))
		for _, capability := range kindDescriptor.Capabilities {
			if capability.Validate() != nil {
				return providerRegistryError("provider_descriptor_invalid")
			}
			if _, duplicate := seenCapabilities[capability]; duplicate {
				return providerRegistryError("provider_descriptor_invalid")
			}
			seenCapabilities[capability] = struct{}{}
		}
	}
	return nil
}

type SetupPresentation struct{ text string }

func NewSetupPresentation(text string) (SetupPresentation, error) {
	if !validSetupText(text) {
		return SetupPresentation{}, providerRegistryError("setup_presentation_invalid")
	}
	return SetupPresentation{text: text}, nil
}

func (presentation SetupPresentation) Text() string { return presentation.text }

func (presentation SetupPresentation) Validate() error {
	if !validSetupText(presentation.text) {
		return providerRegistryError("setup_presentation_invalid")
	}
	return nil
}

type SetupInputMode uint8

const (
	SetupInputNormal SetupInputMode = iota + 1
	SetupInputNoEcho
)

type SetupInputRequest struct {
	prompt       SetupPresentation
	maximumBytes uint16
	mode         SetupInputMode
}

func NewSetupInputRequest(
	prompt SetupPresentation,
	maximumBytes uint16,
	mode SetupInputMode,
) (SetupInputRequest, error) {
	request := SetupInputRequest{prompt: prompt, maximumBytes: maximumBytes, mode: mode}
	if request.Validate() != nil {
		return SetupInputRequest{}, providerRegistryError("setup_input_request_invalid")
	}
	return request, nil
}

func (request SetupInputRequest) Prompt() SetupPresentation { return request.prompt }
func (request SetupInputRequest) MaximumBytes() uint16      { return request.maximumBytes }
func (request SetupInputRequest) Mode() SetupInputMode      { return request.mode }

func (request SetupInputRequest) Validate() error {
	if request.prompt.Validate() != nil || request.maximumBytes == 0 ||
		(request.mode != SetupInputNormal && request.mode != SetupInputNoEcho) {
		return providerRegistryError("setup_input_request_invalid")
	}
	return nil
}

// SetupInteraction is a synchronous, memory-only consumer boundary. ReadInput
// returns a caller-owned buffer that the caller must clear after use.
type SetupInteraction interface {
	Present(context.Context, SetupPresentation) error
	ReadInput(context.Context, SetupInputRequest) ([]byte, error)
}

// AddAccountRequest is an immutable provider-neutral add request. The scope is
// always resolved by the provider: no caller supplies one.
type AddAccountRequest struct {
	kind accounts.AccountKind
}

func NewAddAccountRequest(kind accounts.AccountKind) (AddAccountRequest, error) {
	request := AddAccountRequest{kind: kind}
	if request.Validate() != nil {
		return AddAccountRequest{}, providerRegistryError("add_account_request_invalid")
	}
	return request, nil
}

func (request AddAccountRequest) Kind() accounts.AccountKind { return request.kind }

func (request AddAccountRequest) Validate() error {
	if request.kind.Validate() != nil {
		return providerRegistryError("add_account_request_invalid")
	}
	return nil
}

// AccountConnection owns its credential until a successful TakeCredential or
// Dispose. Construction failure leaves credential ownership with the caller.
// A connector retains ownership of every partial result on failure or panic;
// successful return transfers the connection and its credential to the caller.
type AccountConnection struct {
	mu         sync.Mutex
	identity   accounts.ProviderIdentityKey
	scope      accounts.ScopeKey
	display    accounts.DisplayLabel
	credential ProviderCredential
}

func NewAccountConnection(
	identity accounts.ProviderIdentityKey,
	scope accounts.ScopeKey,
	display accounts.DisplayLabel,
	credential ProviderCredential,
) (*AccountConnection, error) {
	if identity.Validate() != nil || scope.Validate() != nil || display.Validate() != nil ||
		nilProviderCredential(credential) {
		return nil, providerRegistryError("account_connection_invalid")
	}
	return &AccountConnection{
		identity: identity, scope: scope, display: display, credential: credential,
	}, nil
}

func (connection *AccountConnection) Identity() accounts.ProviderIdentityKey {
	if connection == nil {
		return accounts.ProviderIdentityKey{}
	}
	return connection.identity
}

func (connection *AccountConnection) Scope() accounts.ScopeKey {
	if connection == nil {
		return accounts.ScopeKey{}
	}
	return connection.scope
}

func (connection *AccountConnection) DisplayLabel() accounts.DisplayLabel {
	if connection == nil {
		return accounts.DisplayLabel{}
	}
	return connection.display
}

func (connection *AccountConnection) TakeCredential() (ProviderCredential, error) {
	if connection == nil {
		return nil, providerRegistryError("account_connection_unavailable")
	}
	connection.mu.Lock()
	defer connection.mu.Unlock()
	if nilProviderCredential(connection.credential) {
		return nil, providerRegistryError("account_connection_unavailable")
	}
	credential := connection.credential
	connection.credential = nil
	return credential, nil
}

func (connection *AccountConnection) Dispose() {
	if connection == nil {
		return
	}
	connection.mu.Lock()
	credential := connection.credential
	connection.credential = nil
	connection.mu.Unlock()
	safeDisposeProviderCredential(credential)
}

func (connection *AccountConnection) validate() error {
	if connection == nil || connection.identity.Validate() != nil || connection.scope.Validate() != nil ||
		connection.display.Validate() != nil {
		return providerRegistryError("account_connection_invalid")
	}
	connection.mu.Lock()
	defer connection.mu.Unlock()
	if nilProviderCredential(connection.credential) {
		return providerRegistryError("account_connection_invalid")
	}
	return nil
}

type AccountConnector interface {
	Add(context.Context, AddAccountRequest, SetupInteraction) (*AccountConnection, error)
	Reauthenticate(context.Context, accounts.Account, SetupInteraction) (*AccountConnection, error)
}

type ProviderLifecycleClassification string

const (
	ProviderLifecycleCompatibilityUpdateRequired ProviderLifecycleClassification = "compatibility_update_required"
	ProviderLifecycleScopeUnavailable            ProviderLifecycleClassification = "scope_unavailable"
	ProviderLifecycleReauthRequired              ProviderLifecycleClassification = "reauth_required"
	ProviderLifecycleTransient                   ProviderLifecycleClassification = "transient"
	ProviderLifecycleClientUpdateRequired        ProviderLifecycleClassification = "client_update_required"
)

func (classification ProviderLifecycleClassification) Validate() error {
	switch classification {
	case ProviderLifecycleCompatibilityUpdateRequired, ProviderLifecycleScopeUnavailable,
		ProviderLifecycleReauthRequired,
		ProviderLifecycleTransient,
		ProviderLifecycleClientUpdateRequired:
		return nil
	default:
		return providerRegistryError("provider_lifecycle_classification_invalid")
	}
}

// ProviderLifecycleError is an application-owned safe classification. It
// deliberately carries no provider cause, body, header, or Unwrap surface.
type ProviderLifecycleError struct {
	classification ProviderLifecycleClassification
}

func NewProviderLifecycleError(
	classification ProviderLifecycleClassification,
) (ProviderLifecycleError, error) {
	if classification.Validate() != nil {
		return ProviderLifecycleError{}, providerRegistryError("provider_lifecycle_classification_invalid")
	}
	return ProviderLifecycleError{classification: classification}, nil
}

func (failure ProviderLifecycleError) Error() string {
	if failure.classification.Validate() != nil {
		return "provider_lifecycle_failed"
	}
	return string(failure.classification)
}

func (failure ProviderLifecycleError) Classification() ProviderLifecycleClassification {
	return failure.classification
}

type CredentialRefreshOutcome uint8

const (
	CredentialRefreshUnchanged CredentialRefreshOutcome = iota + 1
	CredentialRefreshReplacement
)

// CredentialRefreshResult owns an optional replacement credential until it is
// taken exactly once or disposed. Unchanged explicitly preserves the caller's
// existing credential and requests no credential write or generation change.
type CredentialRefreshResult struct {
	mu          sync.Mutex
	outcome     CredentialRefreshOutcome
	replacement ProviderCredential
	lifetime    time.Duration
	hasLifetime bool
}

func NewUnchangedCredentialRefresh() *CredentialRefreshResult {
	return &CredentialRefreshResult{outcome: CredentialRefreshUnchanged}
}

func NewUnchangedCredentialRefreshWithLifetime(
	lifetime time.Duration,
) (*CredentialRefreshResult, error) {
	if lifetime <= 0 {
		return nil, providerRegistryError("credential_refresh_result_invalid")
	}
	return &CredentialRefreshResult{
		outcome:     CredentialRefreshUnchanged,
		lifetime:    lifetime,
		hasLifetime: true,
	}, nil
}

// NewReplacementCredentialRefresh transfers replacement ownership on success.
// On failure, the caller retains ownership of credential.
func NewReplacementCredentialRefresh(
	credential ProviderCredential,
) (*CredentialRefreshResult, error) {
	return newReplacementCredentialRefresh(credential, 0, false)
}

func NewReplacementCredentialRefreshWithLifetime(
	credential ProviderCredential,
	lifetime time.Duration,
) (*CredentialRefreshResult, error) {
	if lifetime <= 0 {
		return nil, providerRegistryError("credential_refresh_result_invalid")
	}
	return newReplacementCredentialRefresh(credential, lifetime, true)
}

func newReplacementCredentialRefresh(
	credential ProviderCredential,
	lifetime time.Duration,
	hasLifetime bool,
) (*CredentialRefreshResult, error) {
	if nilProviderCredential(credential) {
		return nil, providerRegistryError("credential_refresh_result_invalid")
	}
	return &CredentialRefreshResult{
		outcome:     CredentialRefreshReplacement,
		replacement: credential,
		lifetime:    lifetime,
		hasLifetime: hasLifetime,
	}, nil
}

func (result *CredentialRefreshResult) TokenLifetime() (time.Duration, bool) {
	if result == nil {
		return 0, false
	}
	return result.lifetime, result.hasLifetime
}

func (result *CredentialRefreshResult) Outcome() CredentialRefreshOutcome {
	if result == nil {
		return 0
	}
	return result.outcome
}

func (result *CredentialRefreshResult) TakeReplacement() (ProviderCredential, error) {
	if result == nil {
		return nil, providerRegistryError("credential_refresh_replacement_unavailable")
	}
	result.mu.Lock()
	defer result.mu.Unlock()
	if result.outcome != CredentialRefreshReplacement || nilProviderCredential(result.replacement) {
		return nil, providerRegistryError("credential_refresh_replacement_unavailable")
	}
	credential := result.replacement
	result.replacement = nil
	return credential, nil
}

func (result *CredentialRefreshResult) Dispose() {
	if result == nil {
		return
	}
	result.mu.Lock()
	credential := result.replacement
	result.replacement = nil
	result.mu.Unlock()
	safeDisposeProviderCredential(credential)
}

func (result *CredentialRefreshResult) validate() error {
	if result == nil {
		return providerRegistryError("credential_refresh_result_invalid")
	}
	result.mu.Lock()
	defer result.mu.Unlock()
	switch result.outcome {
	case CredentialRefreshUnchanged:
		if result.replacement != nil {
			return providerRegistryError("credential_refresh_result_invalid")
		}
	case CredentialRefreshReplacement:
		if nilProviderCredential(result.replacement) {
			return providerRegistryError("credential_refresh_result_invalid")
		}
	default:
		return providerRegistryError("credential_refresh_result_invalid")
	}
	if result.hasLifetime != (result.lifetime > 0) {
		return providerRegistryError("credential_refresh_result_invalid")
	}
	return nil
}

func (result *CredentialRefreshResult) discardAliasedReplacement(
	input ProviderCredential,
) bool {
	if result == nil {
		return false
	}
	result.mu.Lock()
	defer result.mu.Unlock()
	if result.outcome != CredentialRefreshReplacement ||
		!sameProviderCredentialInstance(input, result.replacement) {
		return false
	}
	// The provider never acquired caller-owned input ownership. Clear the
	// invalid alias without disposing or mutating the input credential.
	result.replacement = nil
	return true
}

// AccessTokenConsumer borrows token bytes only for the callback duration. A
// consumer retaining a token must make and own a memory-only copy.
type AccessTokenConsumer func([]byte) error

// CredentialRefresher never mutates or disposes its caller-owned credential.
// It owns and clears provider-side partial sensitive state on error or panic,
// and wipes access-token bytes after the callback returns.
type CredentialRefresher interface {
	Refresh(
		context.Context,
		accounts.Account,
		ProviderCredential,
		AccessTokenConsumer,
	) (*CredentialRefreshResult, error)
}

// ModelSource borrows access-token bytes only for the duration of Discover.
// It must not retain or mutate them and does not own credential refresh or
// durable credential mutation.
type ModelSource interface {
	Discover(
		context.Context,
		accounts.Account,
		[]byte,
	) (models.ServingVariants, error)
}

// QuotaReader borrows access-token bytes only for the duration of ReadQuota.
// It must not retain or mutate them and does not perform network or durable
// credential mutation.
type QuotaReader interface {
	ReadQuota(
		context.Context,
		accounts.Account,
		[]byte,
	) (QuotaOwnerEnvelope, error)
}

type ProviderRegistration struct {
	ProviderID                   accounts.ProviderID
	Descriptor                   ProviderDescriptor
	CredentialCodec              CredentialCodec
	AccountConnector             AccountConnector
	CredentialRefresher          CredentialRefresher
	ModelSource                  ModelSource
	ModelCatalogSemanticRevision ModelCatalogSemanticRevision
	Executor                     Executor
	QuotaReader                  QuotaReader
}

type providerRegistryEntry struct {
	descriptor                   ProviderDescriptor
	credentialCodec              CredentialCodec
	accountConnector             AccountConnector
	credentialRefresher          CredentialRefresher
	modelSource                  ModelSource
	modelCatalogSemanticRevision ModelCatalogSemanticRevision
	executor                     Executor
	quotaReader                  QuotaReader
	capabilities                 map[string]map[ProviderCapability]struct{}
}

type ProviderRegistry struct {
	entries []providerRegistryEntry
	byID    map[string]int
}

var _ CredentialResolver = (*ProviderRegistry)(nil)

func NewProviderRegistry(registrations []ProviderRegistration) (*ProviderRegistry, error) {
	if len(registrations) == 0 {
		return nil, providerRegistryError("provider_registry_invalid")
	}
	entries := make([]providerRegistryEntry, 0, len(registrations))
	seen := make(map[string]struct{}, len(registrations))
	for _, registration := range registrations {
		entry, err := validateProviderRegistration(registration)
		if err != nil {
			return nil, providerRegistryError("provider_registry_invalid")
		}
		id := entry.descriptor.ProviderID.String()
		if _, duplicate := seen[id]; duplicate {
			return nil, providerRegistryError("provider_registry_invalid")
		}
		seen[id] = struct{}{}
		entries = append(entries, entry)
	}
	sort.Slice(entries, func(left, right int) bool {
		return entries[left].descriptor.ProviderID.String() < entries[right].descriptor.ProviderID.String()
	})
	byID := make(map[string]int, len(entries))
	for index := range entries {
		byID[entries[index].descriptor.ProviderID.String()] = index
	}
	return &ProviderRegistry{entries: entries, byID: byID}, nil
}

func (registry *ProviderRegistry) Descriptors() []ProviderDescriptor {
	if registry == nil {
		return nil
	}
	result := make([]ProviderDescriptor, len(registry.entries))
	for index := range registry.entries {
		result[index] = cloneProviderDescriptor(registry.entries[index].descriptor)
	}
	return result
}

func (registry *ProviderRegistry) ResolveCredentialCodec(
	providerID accounts.ProviderID,
) (CredentialCodec, error) {
	entry, err := registry.resolve(providerID)
	if err != nil || nilCredentialCodec(entry.credentialCodec) {
		return nil, providerRegistryError("provider_unavailable")
	}
	return entry.credentialCodec, nil
}

func (registry *ProviderRegistry) ResolveAccountConnector(
	providerID accounts.ProviderID,
	kind accounts.AccountKind,
	capability ProviderCapability,
) (AccountConnector, error) {
	if kind.Validate() != nil ||
		(capability != ProviderCapabilityAdd && capability != ProviderCapabilityReauthenticate) {
		return nil, providerRegistryError("provider_capability_unavailable")
	}
	entry, err := registry.resolve(providerID)
	if err != nil || nilAccountConnector(entry.accountConnector) ||
		!entry.hasCapability(kind, capability) {
		return nil, providerRegistryError("provider_capability_unavailable")
	}
	kindDescriptor, ok := entry.kindDescriptor(kind)
	if !ok {
		return nil, providerRegistryError("provider_capability_unavailable")
	}
	return &guardedAccountConnector{
		source:         entry.accountConnector,
		kindDescriptor: kindDescriptor,
		capability:     capability,
	}, nil
}

func (registry *ProviderRegistry) ResolveCredentialRefresher(
	providerID accounts.ProviderID,
	kind accounts.AccountKind,
) (CredentialRefresher, error) {
	if kind.Validate() != nil {
		return nil, providerRegistryError("provider_capability_unavailable")
	}
	entry, err := registry.resolve(providerID)
	if err != nil || nilCredentialRefresher(entry.credentialRefresher) ||
		!entry.hasCapability(kind, ProviderCapabilityRefresh) {
		return nil, providerRegistryError("provider_capability_unavailable")
	}
	return &guardedCredentialRefresher{
		source: entry.credentialRefresher,
		kind:   kind,
	}, nil
}

func (registry *ProviderRegistry) ResolveModelSource(
	providerID accounts.ProviderID,
	kind accounts.AccountKind,
) (ModelSource, error) {
	source, _, err := registry.ResolveModelCatalog(providerID, kind)
	return source, err
}

// ResolveModelCatalogSemanticRevision returns the provider-scoped current
// semantic fact without resolving or invoking a discovery component.
func (registry *ProviderRegistry) ResolveModelCatalogSemanticRevision(
	providerID accounts.ProviderID,
) (ModelCatalogSemanticRevision, error) {
	entry, err := registry.resolve(providerID)
	if err != nil || entry.modelCatalogSemanticRevision.Validate() != nil {
		return ModelCatalogSemanticRevision{}, providerRegistryError("provider_unavailable")
	}
	return entry.modelCatalogSemanticRevision, nil
}

// ResolveModelCatalog returns the guarded discovery source and the semantic
// revision from the same immutable provider registration entry.
func (registry *ProviderRegistry) ResolveModelCatalog(
	providerID accounts.ProviderID,
	kind accounts.AccountKind,
) (ModelSource, ModelCatalogSemanticRevision, error) {
	entry, err := registry.resolveCapability(providerID, kind, ProviderCapabilityModelDiscovery)
	if err != nil || nilModelSource(entry.modelSource) ||
		entry.modelCatalogSemanticRevision.Validate() != nil {
		return nil, ModelCatalogSemanticRevision{}, providerRegistryError("provider_capability_unavailable")
	}
	return &guardedModelSource{
		source:     entry.modelSource,
		providerID: providerID,
		kind:       kind,
	}, entry.modelCatalogSemanticRevision, nil
}

func (registry *ProviderRegistry) ResolveQuotaReader(
	providerID accounts.ProviderID,
	kind accounts.AccountKind,
) (QuotaReader, error) {
	entry, err := registry.resolveCapability(providerID, kind, ProviderCapabilityQuota)
	if err != nil || nilQuotaReader(entry.quotaReader) {
		return nil, providerRegistryError("provider_capability_unavailable")
	}
	return &guardedQuotaReader{
		source:     entry.quotaReader,
		providerID: providerID,
		kind:       kind,
	}, nil
}

func (registry *ProviderRegistry) ResolveExecutor(
	providerID accounts.ProviderID,
	kind accounts.AccountKind,
) (Executor, error) {
	entry, err := registry.resolveCapability(providerID, kind, ProviderCapabilityExecution)
	if err != nil || nilExecutor(entry.executor) {
		return nil, providerRegistryError("provider_capability_unavailable")
	}
	return &guardedExecutor{
		source:     entry.executor,
		providerID: providerID,
		kind:       kind,
	}, nil
}

func (registry *ProviderRegistry) resolveCapability(
	providerID accounts.ProviderID,
	kind accounts.AccountKind,
	capability ProviderCapability,
) (providerRegistryEntry, error) {
	if kind.Validate() != nil {
		return providerRegistryEntry{}, providerRegistryError("provider_capability_unavailable")
	}
	entry, err := registry.resolve(providerID)
	if err != nil || !entry.hasCapability(kind, capability) {
		return providerRegistryEntry{}, providerRegistryError("provider_capability_unavailable")
	}
	return entry, nil
}

func (registry *ProviderRegistry) resolve(providerID accounts.ProviderID) (providerRegistryEntry, error) {
	if registry == nil || providerID.Validate() != nil {
		return providerRegistryEntry{}, providerRegistryError("provider_unavailable")
	}
	index, ok := registry.byID[providerID.String()]
	if !ok || index < 0 || index >= len(registry.entries) {
		return providerRegistryEntry{}, providerRegistryError("provider_unavailable")
	}
	entry := registry.entries[index]
	if entry.descriptor.ProviderID != providerID {
		return providerRegistryEntry{}, providerRegistryError("provider_unavailable")
	}
	return entry, nil
}

func (entry providerRegistryEntry) hasCapability(
	kind accounts.AccountKind,
	capability ProviderCapability,
) bool {
	capabilities, ok := entry.capabilities[kind.String()]
	if !ok {
		return false
	}
	_, ok = capabilities[capability]
	return ok
}

func (entry providerRegistryEntry) kindDescriptor(
	kind accounts.AccountKind,
) (ProviderKindDescriptor, bool) {
	for _, descriptor := range entry.descriptor.AccountKinds {
		if descriptor.Kind == kind {
			return descriptor, true
		}
	}
	return ProviderKindDescriptor{}, false
}

type guardedAccountConnector struct {
	source         AccountConnector
	kindDescriptor ProviderKindDescriptor
	capability     ProviderCapability
}

func (connector *guardedAccountConnector) Add(
	ctx context.Context,
	request AddAccountRequest,
	interaction SetupInteraction,
) (*AccountConnection, error) {
	if connector == nil || connector.capability != ProviderCapabilityAdd ||
		nilAccountConnector(connector.source) ||
		!connector.validAddRequest(request) || nilSetupInteraction(interaction) {
		return nil, providerRegistryError("provider_lifecycle_failed")
	}
	connection, err := connector.source.Add(ctx, request, interaction)
	transferred := false
	defer func() {
		if !transferred {
			connection.Dispose()
		}
	}()
	if err != nil || connection.validate() != nil {
		return nil, normalizeProviderLifecycleError(err)
	}
	transferred = true
	return connection, nil
}

func (connector *guardedAccountConnector) Reauthenticate(
	ctx context.Context,
	account accounts.Account,
	interaction SetupInteraction,
) (*AccountConnection, error) {
	if connector == nil || connector.capability != ProviderCapabilityReauthenticate ||
		nilAccountConnector(connector.source) || account.Validate() != nil ||
		account.Kind != connector.kindDescriptor.Kind || nilSetupInteraction(interaction) {
		return nil, providerRegistryError("provider_lifecycle_failed")
	}
	connection, err := connector.source.Reauthenticate(ctx, account, interaction)
	transferred := false
	defer func() {
		if !transferred {
			connection.Dispose()
		}
	}()
	if err != nil || connection.validate() != nil {
		return nil, normalizeProviderLifecycleError(err)
	}
	transferred = true
	return connection, nil
}

func (connector *guardedAccountConnector) validAddRequest(request AddAccountRequest) bool {
	return request.Validate() == nil && request.Kind() == connector.kindDescriptor.Kind
}

type guardedCredentialRefresher struct {
	source CredentialRefresher
	kind   accounts.AccountKind
}

type guardedModelSource struct {
	source     ModelSource
	providerID accounts.ProviderID
	kind       accounts.AccountKind
}

func (source *guardedModelSource) Discover(
	ctx context.Context,
	account accounts.Account,
	accessToken []byte,
) (models.ServingVariants, error) {
	if source == nil || nilModelSource(source.source) || ctx == nil || account.Validate() != nil ||
		account.ProviderID != source.providerID || account.Kind != source.kind ||
		len(accessToken) == 0 || len(accessToken) > maxBorrowedAccessTokenBytes {
		return models.ServingVariants{}, providerRegistryError("provider_model_discovery_failed")
	}
	borrowed := bytes.Clone(accessToken)
	defer clear(borrowed)
	result, err := source.source.Discover(ctx, account, borrowed)
	if err != nil {
		return models.ServingVariants{}, normalizeModelDiscoveryError(err)
	}
	if result.Validate() != nil {
		return models.ServingVariants{}, providerRegistryError("provider_model_discovery_failed")
	}
	return result, nil
}

type guardedQuotaReader struct {
	source     QuotaReader
	providerID accounts.ProviderID
	kind       accounts.AccountKind
}

type guardedExecutor struct {
	source     Executor
	providerID accounts.ProviderID
	kind       accounts.AccountKind
}

var errExecutionConsumerStopped = errors.New("execution_consumer_stopped")

func (executor *guardedExecutor) Execute(
	ctx context.Context,
	account accounts.Account,
	request ExecutionRequest,
	consumer ExecutionEventConsumer,
) ExecutionFailure {
	started := false
	finished := false
	invalidEvent := false
	consumerFailed := false
	if executor == nil || nilExecutor(executor.source) || ctx == nil || account.Validate() != nil ||
		account.ProviderID != executor.providerID || account.Kind != executor.kind ||
		request.Validate() != nil || request.Model().ProviderID() != account.ProviderID || consumer == nil {
		return executionFailure(ExecutionFailureInvalidRequest)
	}
	if exactAccount, constrained := request.ExactAccountConstraint(); constrained && exactAccount != account.ID {
		return executionFailure(ExecutionFailureInvalidRequest)
	}
	sourceFailure := executor.source.Execute(ctx, account, request, func(event ExecutionEvent) error {
		if finished || event.Validate() != nil {
			invalidEvent = true
			return errExecutionConsumerStopped
		}
		started = true
		if event.Kind() == ExecutionEventFinish {
			finished = true
		}
		if err := consumer(event); err != nil {
			consumerFailed = true
			return errExecutionConsumerStopped
		}
		return nil
	})
	if ctx.Err() != nil {
		if started {
			return executionFailure(ExecutionFailureResponseStarted)
		}
		return executionFailure(ExecutionFailureCancellation)
	}
	if invalidEvent || consumerFailed {
		if started {
			return executionFailure(ExecutionFailureResponseStarted)
		}
		return executionFailure(ExecutionFailureAmbiguousTransport)
	}
	if sourceFailure.Validate() != nil {
		if started {
			return executionFailure(ExecutionFailureResponseStarted)
		}
		return executionFailure(ExecutionFailureAmbiguousTransport)
	}
	if _, failed := sourceFailure.Fact(); failed {
		if started {
			return executionFailure(ExecutionFailureResponseStarted)
		}
		return sourceFailure
	}
	if !started {
		return executionFailure(ExecutionFailureAmbiguousTransport)
	}
	if !finished {
		return executionFailure(ExecutionFailureResponseStarted)
	}
	return NoExecutionFailure()
}

func (reader *guardedQuotaReader) ReadQuota(
	ctx context.Context,
	account accounts.Account,
	accessToken []byte,
) (QuotaOwnerEnvelope, error) {
	if reader == nil || nilQuotaReader(reader.source) || ctx == nil || account.Validate() != nil ||
		account.ProviderID != reader.providerID || account.Kind != reader.kind ||
		len(accessToken) == 0 || len(accessToken) > maxBorrowedAccessTokenBytes {
		return QuotaOwnerEnvelope{}, providerRegistryError("provider_quota_failed")
	}
	borrowed := bytes.Clone(accessToken)
	defer clear(borrowed)
	result, err := reader.source.ReadQuota(ctx, account, borrowed)
	if err != nil {
		return QuotaOwnerEnvelope{}, normalizeQuotaReaderError(err)
	}
	if result.Validate() != nil {
		return QuotaOwnerEnvelope{}, providerRegistryError("provider_quota_failed")
	}
	return result, nil
}

func (refresher *guardedCredentialRefresher) Refresh(
	ctx context.Context,
	account accounts.Account,
	credential ProviderCredential,
	consumer AccessTokenConsumer,
) (*CredentialRefreshResult, error) {
	if refresher == nil || nilCredentialRefresher(refresher.source) || account.Validate() != nil ||
		account.Kind != refresher.kind || nilProviderCredential(credential) || consumer == nil {
		return nil, providerRegistryError("provider_lifecycle_failed")
	}
	result, err := refresher.source.Refresh(ctx, account, credential, func(token []byte) error {
		if len(token) == 0 || len(token) > maxBorrowedAccessTokenBytes {
			return providerRegistryError("access_token_invalid")
		}
		borrowed := bytes.Clone(token)
		defer clear(borrowed)
		if err := consumer(borrowed); err != nil {
			return providerRegistryError("access_token_consumer_failed")
		}
		return nil
	})
	transferred := false
	defer func() {
		if !transferred {
			result.Dispose()
		}
	}()
	if err != nil {
		return nil, normalizeProviderLifecycleError(err)
	}
	if result.validate() != nil {
		return nil, providerRegistryError("provider_lifecycle_failed")
	}
	if result.discardAliasedReplacement(credential) {
		return nil, providerRegistryError("provider_lifecycle_failed")
	}
	transferred = true
	return result, nil
}

func normalizeProviderLifecycleError(err error) error {
	if err == nil {
		return providerRegistryError("provider_lifecycle_failed")
	}
	if errors.Is(err, context.Canceled) {
		return context.Canceled
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return context.DeadlineExceeded
	}
	var classified ProviderLifecycleError
	if errors.As(err, &classified) && classified.classification.Validate() == nil {
		return ProviderLifecycleError{classification: classified.classification}
	}
	return providerRegistryError("provider_lifecycle_failed")
}

func normalizeModelDiscoveryError(err error) error {
	if errors.Is(err, context.Canceled) {
		return context.Canceled
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return context.DeadlineExceeded
	}
	var classified ProviderLifecycleError
	if errors.As(err, &classified) && classified.classification.Validate() == nil {
		return ProviderLifecycleError{classification: classified.classification}
	}
	return providerRegistryError("provider_model_discovery_failed")
}

func normalizeQuotaReaderError(err error) error {
	if errors.Is(err, context.Canceled) {
		return context.Canceled
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return context.DeadlineExceeded
	}
	var classified ProviderLifecycleError
	if errors.As(err, &classified) && classified.classification.Validate() == nil {
		return ProviderLifecycleError{classification: classified.classification}
	}
	return providerRegistryError("provider_quota_failed")
}

func validateProviderRegistration(registration ProviderRegistration) (providerRegistryEntry, error) {
	if registration.ProviderID.Validate() != nil || registration.Descriptor.Validate() != nil ||
		registration.ProviderID != registration.Descriptor.ProviderID ||
		nilCredentialCodec(registration.CredentialCodec) {
		return providerRegistryEntry{}, providerRegistryError("provider_registration_invalid")
	}
	if registration.AccountConnector != nil && nilAccountConnector(registration.AccountConnector) {
		return providerRegistryEntry{}, providerRegistryError("provider_registration_invalid")
	}
	if registration.CredentialRefresher != nil && nilCredentialRefresher(registration.CredentialRefresher) {
		return providerRegistryEntry{}, providerRegistryError("provider_registration_invalid")
	}
	if registration.ModelSource != nil && nilModelSource(registration.ModelSource) {
		return providerRegistryEntry{}, providerRegistryError("provider_registration_invalid")
	}
	if registration.Executor != nil && nilExecutor(registration.Executor) {
		return providerRegistryEntry{}, providerRegistryError("provider_registration_invalid")
	}
	if registration.QuotaReader != nil && nilQuotaReader(registration.QuotaReader) {
		return providerRegistryEntry{}, providerRegistryError("provider_registration_invalid")
	}

	descriptor := cloneProviderDescriptor(registration.Descriptor)
	capabilities := make(map[string]map[ProviderCapability]struct{}, len(descriptor.AccountKinds))
	hasConnectorCapability := false
	hasRefreshCapability := false
	hasModelDiscoveryCapability := false
	hasExecutionCapability := false
	hasQuotaCapability := false
	for _, kindDescriptor := range descriptor.AccountKinds {
		if kindDescriptor.Kind.Validate() != nil || kindDescriptor.ConnectionInfo.Validate() != nil {
			return providerRegistryEntry{}, providerRegistryError("provider_registration_invalid")
		}
		kindKey := kindDescriptor.Kind.String()
		if _, duplicate := capabilities[kindKey]; duplicate {
			return providerRegistryEntry{}, providerRegistryError("provider_registration_invalid")
		}
		kindCapabilities := make(map[ProviderCapability]struct{}, len(kindDescriptor.Capabilities))
		for _, capability := range kindDescriptor.Capabilities {
			if capability.Validate() != nil {
				return providerRegistryEntry{}, providerRegistryError("provider_registration_invalid")
			}
			if _, duplicate := kindCapabilities[capability]; duplicate {
				return providerRegistryEntry{}, providerRegistryError("provider_registration_invalid")
			}
			switch capability {
			case ProviderCapabilityAdd, ProviderCapabilityReauthenticate:
				hasConnectorCapability = true
			case ProviderCapabilityRefresh:
				hasRefreshCapability = true
			case ProviderCapabilityModelDiscovery:
				hasModelDiscoveryCapability = true
			case ProviderCapabilityExecution:
				hasExecutionCapability = true
			case ProviderCapabilityQuota:
				hasQuotaCapability = true
			}
			kindCapabilities[capability] = struct{}{}
		}
		capabilities[kindKey] = kindCapabilities
	}
	connectorPresent := registration.AccountConnector != nil
	refresherPresent := registration.CredentialRefresher != nil
	modelSourcePresent := registration.ModelSource != nil
	semanticRevisionPresent := registration.ModelCatalogSemanticRevision.String() != ""
	executorPresent := registration.Executor != nil
	quotaPresent := registration.QuotaReader != nil
	if connectorPresent != hasConnectorCapability || refresherPresent != hasRefreshCapability ||
		modelSourcePresent != hasModelDiscoveryCapability || executorPresent != hasExecutionCapability ||
		quotaPresent != hasQuotaCapability ||
		(modelSourcePresent && registration.ModelCatalogSemanticRevision.Validate() != nil) ||
		(semanticRevisionPresent && registration.ModelCatalogSemanticRevision.Validate() != nil) {
		return providerRegistryEntry{}, providerRegistryError("provider_registration_invalid")
	}
	return providerRegistryEntry{
		descriptor:                   descriptor,
		credentialCodec:              registration.CredentialCodec,
		accountConnector:             registration.AccountConnector,
		credentialRefresher:          registration.CredentialRefresher,
		modelSource:                  registration.ModelSource,
		modelCatalogSemanticRevision: registration.ModelCatalogSemanticRevision,
		executor:                     registration.Executor,
		quotaReader:                  registration.QuotaReader,
		capabilities:                 capabilities,
	}, nil
}

func cloneProviderDescriptor(descriptor ProviderDescriptor) ProviderDescriptor {
	clone := descriptor
	clone.AccountKinds = make([]ProviderKindDescriptor, len(descriptor.AccountKinds))
	for index := range descriptor.AccountKinds {
		clone.AccountKinds[index] = descriptor.AccountKinds[index]
		clone.AccountKinds[index].Capabilities = append(
			[]ProviderCapability(nil),
			descriptor.AccountKinds[index].Capabilities...,
		)
	}
	return clone
}

func validProviderDisplayName(value string) bool {
	if len(value) == 0 || len(value) > 128 || !utf8.ValidString(value) || strings.TrimSpace(value) != value {
		return false
	}
	for _, character := range value {
		if unicode.IsControl(character) {
			return false
		}
	}
	return true
}

func validSetupText(value string) bool {
	if len(value) == 0 || len(value) > maxSetupPresentationBytes || !utf8.ValidString(value) {
		return false
	}
	for _, character := range value {
		if unicode.IsControl(character) && character != '\n' {
			return false
		}
	}
	return true
}

func nilCredentialCodec(value CredentialCodec) bool {
	if value == nil {
		return true
	}
	return nilReflectValue(reflect.ValueOf(value))
}

func nilProviderCredential(value ProviderCredential) bool {
	if value == nil {
		return true
	}
	return nilReflectValue(reflect.ValueOf(value))
}

func sameProviderCredentialInstance(left, right ProviderCredential) bool {
	if nilProviderCredential(left) || nilProviderCredential(right) {
		return false
	}
	leftValue := reflect.ValueOf(left)
	rightValue := reflect.ValueOf(right)
	if leftValue.Type() != rightValue.Type() || leftValue.Kind() != reflect.Pointer {
		return false
	}
	return leftValue.Pointer() == rightValue.Pointer()
}

func nilSetupInteraction(value SetupInteraction) bool {
	if value == nil {
		return true
	}
	return nilReflectValue(reflect.ValueOf(value))
}

func safeDisposeProviderCredential(credential ProviderCredential) {
	if nilProviderCredential(credential) {
		return
	}
	credential.Dispose()
}

func nilAccountConnector(value AccountConnector) bool {
	if value == nil {
		return true
	}
	return nilReflectValue(reflect.ValueOf(value))
}

func nilCredentialRefresher(value CredentialRefresher) bool {
	if value == nil {
		return true
	}
	return nilReflectValue(reflect.ValueOf(value))
}

func nilModelSource(value ModelSource) bool {
	if value == nil {
		return true
	}
	return nilReflectValue(reflect.ValueOf(value))
}

func nilExecutor(value Executor) bool {
	if value == nil {
		return true
	}
	return nilReflectValue(reflect.ValueOf(value))
}

func nilQuotaReader(value QuotaReader) bool {
	if value == nil {
		return true
	}
	return nilReflectValue(reflect.ValueOf(value))
}

func nilReflectValue(value reflect.Value) bool {
	switch value.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return value.IsNil()
	default:
		return false
	}
}

type safeProviderRegistryError struct{ code string }

func (err safeProviderRegistryError) Error() string { return err.code }

func providerRegistryError(code string) error { return safeProviderRegistryError{code: code} }
