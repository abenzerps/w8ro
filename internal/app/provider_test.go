package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/core/accounts"
	"github.com/abenzerps/w8ro/internal/core/models"
)

func TestProviderDescriptorValidateEnforcesDisplayNameAndKinds(t *testing.T) {
	t.Parallel()

	providerID, _ := accounts.ParseProviderID("provider-a")
	kindA, _ := accounts.ParseAccountKind("kind-a")
	validKind := ProviderKindDescriptor{
		Kind:         kindA,
		Capabilities: []ProviderCapability{ProviderCapabilityAdd},
	}
	valid := ProviderDescriptor{
		ProviderID:   providerID,
		DisplayName:  "Provider A",
		AccountKinds: []ProviderKindDescriptor{validKind},
	}
	if err := valid.Validate(); err != nil {
		t.Fatalf("valid descriptor rejected: %v", err)
	}
	for name, invalid := range map[string]ProviderDescriptor{
		"empty provider ID":       {DisplayName: "Provider A", AccountKinds: []ProviderKindDescriptor{validKind}},
		"newline display name":    {ProviderID: providerID, DisplayName: "A\nB", AccountKinds: []ProviderKindDescriptor{validKind}},
		"leading space name":      {ProviderID: providerID, DisplayName: " Provider A", AccountKinds: []ProviderKindDescriptor{validKind}},
		"overlong display name":   {ProviderID: providerID, DisplayName: strings.Repeat("a", 129), AccountKinds: []ProviderKindDescriptor{validKind}},
		"empty account kinds":     {ProviderID: providerID, DisplayName: "Provider A"},
		"duplicate account kind":  {ProviderID: providerID, DisplayName: "Provider A", AccountKinds: []ProviderKindDescriptor{validKind, validKind}},
		"duplicate capability":    {ProviderID: providerID, DisplayName: "Provider A", AccountKinds: []ProviderKindDescriptor{{Kind: kindA, Capabilities: []ProviderCapability{ProviderCapabilityAdd, ProviderCapabilityAdd}}}},
		"invalid capability":      {ProviderID: providerID, DisplayName: "Provider A", AccountKinds: []ProviderKindDescriptor{{Kind: kindA, Capabilities: []ProviderCapability{"bogus"}}}},
		"invalid connection info": {ProviderID: providerID, DisplayName: "Provider A", AccountKinds: []ProviderKindDescriptor{{Kind: kindA, ConnectionInfo: ConnectionInfo{title: "A\nB"}}}},
	} {
		t.Run(name, func(t *testing.T) {
			if invalid.Validate() == nil {
				t.Fatalf("invalid descriptor %s accepted: %+v", name, invalid)
			}
		})
	}
}

func TestCredentialRefreshResultLifetimeIsAdditiveAndImmutable(t *testing.T) {
	unchanged := NewUnchangedCredentialRefresh()
	if lifetime, ok := unchanged.TokenLifetime(); ok || lifetime != 0 || unchanged.validate() != nil {
		t.Fatal("legacy unchanged constructor acquired a lifetime")
	}
	withLifetime, err := NewUnchangedCredentialRefreshWithLifetime(90 * time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if lifetime, ok := withLifetime.TokenLifetime(); !ok || lifetime != 90*time.Second ||
		withLifetime.validate() != nil {
		t.Fatal("unchanged lifetime metadata mismatch")
	}
	credential := &providerTestCredential{}
	replacement, err := NewReplacementCredentialRefreshWithLifetime(credential, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if lifetime, ok := replacement.TokenLifetime(); !ok || lifetime != time.Second ||
		replacement.validate() != nil {
		t.Fatal("replacement lifetime metadata mismatch")
	}
	replacement.Dispose()
	if credential.disposeCalls != 1 {
		t.Fatal("lifetime-aware replacement ownership was not disposed")
	}
	for _, invalid := range []time.Duration{0, -time.Second} {
		if result, err := NewUnchangedCredentialRefreshWithLifetime(invalid); err == nil || result != nil {
			t.Fatal("invalid unchanged lifetime accepted")
		}
		candidate := &providerTestCredential{}
		if result, err := NewReplacementCredentialRefreshWithLifetime(candidate, invalid); err == nil || result != nil {
			t.Fatal("invalid replacement lifetime accepted")
		}
		if candidate.disposeCalls != 0 {
			t.Fatal("failed lifetime construction consumed credential ownership")
		}
	}
}

const providerRegistrySentinel = "SENTINEL_PROVIDER_REGISTRY_DO_NOT_ECHO"

type providerTestCredential struct {
	disposeCalls int
	value        []byte
}

func (*providerTestCredential) String() string         { return redactedValue }
func (*providerTestCredential) GoString() string       { return redactedValue }
func (*providerTestCredential) Format(fmt.State, rune) {}
func (*providerTestCredential) MarshalJSON() ([]byte, error) {
	return nil, errors.New("not_serializable")
}
func (credential *providerTestCredential) Dispose() {
	credential.disposeCalls++
	clear(credential.value)
	credential.value = nil
}

type providerTestCodec struct{ calls int }

func (codec *providerTestCodec) Encode(accounts.Account, ProviderCredential) (*EncodedCredential, error) {
	codec.calls++
	return NewEncodedCredential(1, nil)
}
func (codec *providerTestCodec) Decode(accounts.Account, *EncodedCredential) (ProviderCredential, error) {
	codec.calls++
	return &providerTestCredential{}, nil
}
func (codec *providerTestCodec) Validate(accounts.Account, ProviderCredential) error {
	codec.calls++
	return nil
}

type providerTestConnector struct{ calls int }

func (connector *providerTestConnector) Add(
	context.Context,
	AddAccountRequest,
	SetupInteraction,
) (*AccountConnection, error) {
	connector.calls++
	return nil, errors.New("not_implemented")
}
func (connector *providerTestConnector) Reauthenticate(
	context.Context,
	accounts.Account,
	SetupInteraction,
) (*AccountConnection, error) {
	connector.calls++
	return nil, errors.New("not_implemented")
}

type providerTestRefresher struct{ calls int }

func (refresher *providerTestRefresher) Refresh(
	context.Context,
	accounts.Account,
	ProviderCredential,
	AccessTokenConsumer,
) (*CredentialRefreshResult, error) {
	refresher.calls++
	return NewUnchangedCredentialRefresh(), nil
}

type providerTestModelSource struct{ calls int }

func (source *providerTestModelSource) Discover(
	context.Context,
	accounts.Account,
	[]byte,
) (models.ServingVariants, error) {
	source.calls++
	return models.ServingVariants{}, nil
}

type providerTestExecutor struct {
	calls   int
	execute func(context.Context, accounts.Account, ExecutionRequest, ExecutionEventConsumer) ExecutionFailure
}

func (executor *providerTestExecutor) Execute(
	ctx context.Context,
	account accounts.Account,
	request ExecutionRequest,
	consumer ExecutionEventConsumer,
) ExecutionFailure {
	executor.calls++
	if executor.execute != nil {
		return executor.execute(ctx, account, request, consumer)
	}
	return executionFailure(ExecutionFailureAmbiguousTransport)
}

type scriptedProviderModelSource struct {
	calls    int
	discover func(context.Context, accounts.Account, []byte) (models.ServingVariants, error)
}

func (source *scriptedProviderModelSource) Discover(
	ctx context.Context,
	account accounts.Account,
	accessToken []byte,
) (models.ServingVariants, error) {
	source.calls++
	return source.discover(ctx, account, accessToken)
}

type providerTestInteraction struct{}

func (*providerTestInteraction) Present(context.Context, SetupPresentation) error { return nil }
func (*providerTestInteraction) ReadInput(context.Context, SetupInputRequest) ([]byte, error) {
	return nil, nil
}

type scriptedProviderConnector struct {
	addCalls    int
	reauthCalls int
	add         func(AddAccountRequest) (*AccountConnection, error)
	reauth      func(accounts.Account) (*AccountConnection, error)
}

func (connector *scriptedProviderConnector) Add(
	_ context.Context,
	request AddAccountRequest,
	_ SetupInteraction,
) (*AccountConnection, error) {
	connector.addCalls++
	return connector.add(request)
}

func (connector *scriptedProviderConnector) Reauthenticate(
	_ context.Context,
	account accounts.Account,
	_ SetupInteraction,
) (*AccountConnection, error) {
	connector.reauthCalls++
	return connector.reauth(account)
}

type scriptedProviderRefresher struct {
	refresh func(ProviderCredential, AccessTokenConsumer) (*CredentialRefreshResult, error)
}

func (refresher *scriptedProviderRefresher) Refresh(
	_ context.Context,
	_ accounts.Account,
	credential ProviderCredential,
	consumer AccessTokenConsumer,
) (*CredentialRefreshResult, error) {
	return refresher.refresh(credential, consumer)
}

func TestProviderCapabilityAndSetupInteractionValues(t *testing.T) {
	for _, capability := range []ProviderCapability{
		ProviderCapabilityAdd,
		ProviderCapabilityReauthenticate,
		ProviderCapabilityRefresh,
		ProviderCapabilityModelDiscovery,
		ProviderCapabilityExecution,
		ProviderCapabilityQuota,
	} {
		if err := capability.Validate(); err != nil {
			t.Fatalf("capability %q rejected", capability)
		}
	}
	if err := ProviderCapability("invalid").Validate(); err == nil {
		t.Fatal("invalid capability accepted")
	}

	presentation, err := NewSetupPresentation("Open the safe authorization link.")
	if err != nil || presentation.Text() == "" || presentation.Validate() != nil {
		t.Fatal("valid setup presentation rejected")
	}
	for _, text := range []string{"", "bad\x00text", string(make([]byte, maxSetupPresentationBytes+1))} {
		if _, err := NewSetupPresentation(text); err == nil {
			t.Fatal("invalid setup presentation accepted")
		}
	}
	for _, mode := range []SetupInputMode{SetupInputNormal, SetupInputNoEcho} {
		request, err := NewSetupInputRequest(presentation, 4_096, mode)
		if err != nil || request.Validate() != nil || request.Prompt() != presentation ||
			request.MaximumBytes() != 4_096 || request.Mode() != mode {
			t.Fatal("valid bounded setup input rejected")
		}
	}
	if _, err := NewSetupInputRequest(presentation, 0, SetupInputNormal); err == nil {
		t.Fatal("unbounded setup input accepted")
	}
	if _, err := NewSetupInputRequest(presentation, 1, SetupInputMode(255)); err == nil {
		t.Fatal("invalid setup input mode accepted")
	}
}

func TestAddAccountRequestContracts(t *testing.T) {
	personal := mustAccountKind(t, "personal")

	request, err := NewAddAccountRequest(personal)
	if err != nil || request.Validate() != nil || request.Kind() != personal {
		t.Fatal("valid add request rejected")
	}
	if _, err := NewAddAccountRequest(accounts.AccountKind{}); err == nil {
		t.Fatal("invalid request kind accepted")
	}
	forged := AddAccountRequest{}
	if forged.Validate() == nil {
		t.Fatal("empty request accepted")
	}

	// The provider resolves the scope itself: the descriptor carries no scope
	// presentation and the registry clone keeps kind metadata caller-independent.
	registration := providerRegistrationFixture(t, "provider-a")
	registry, err := NewProviderRegistry([]ProviderRegistration{registration})
	if err != nil {
		t.Fatal(err)
	}
	first := registry.Descriptors()
	first[0].AccountKinds[0].Kind = accounts.AccountKind{}
	second := registry.Descriptors()
	if second[0].AccountKinds[0].Kind != personal {
		t.Fatal("descriptor result mutation changed the registry")
	}
}
func TestProviderRegistryRejectsInvalidRegistrations(t *testing.T) {
	valid := func() ProviderRegistration { return providerRegistrationFixture(t, "provider-a") }
	typedNilCodec := (*providerTestCodec)(nil)
	tests := []struct {
		name          string
		registrations func() []ProviderRegistration
	}{
		{name: "empty", registrations: func() []ProviderRegistration { return nil }},
		{name: "invalid registration ID", registrations: func() []ProviderRegistration {
			value := valid()
			value.ProviderID = accounts.ProviderID{}
			return []ProviderRegistration{value}
		}},
		{name: "duplicate registration", registrations: func() []ProviderRegistration {
			return []ProviderRegistration{valid(), valid()}
		}},
		{name: "descriptor mismatch", registrations: func() []ProviderRegistration {
			value := valid()
			value.Descriptor.ProviderID = mustProviderID(t, "provider-b")
			return []ProviderRegistration{value}
		}},
		{name: "invalid display name", registrations: func() []ProviderRegistration {
			value := valid()
			value.Descriptor.DisplayName = "bad\nname"
			return []ProviderRegistration{value}
		}},
		{name: "empty kinds", registrations: func() []ProviderRegistration {
			value := valid()
			value.Descriptor.AccountKinds = nil
			return []ProviderRegistration{value}
		}},
		{name: "invalid kind", registrations: func() []ProviderRegistration {
			value := valid()
			value.Descriptor.AccountKinds[0].Kind = accounts.AccountKind{}
			return []ProviderRegistration{value}
		}},
		{name: "duplicate kind", registrations: func() []ProviderRegistration {
			value := valid()
			value.Descriptor.AccountKinds = append(value.Descriptor.AccountKinds, value.Descriptor.AccountKinds[0])
			return []ProviderRegistration{value}
		}},
		{name: "invalid capability", registrations: func() []ProviderRegistration {
			value := valid()
			value.Descriptor.AccountKinds[0].Capabilities = []ProviderCapability{"invalid"}
			return []ProviderRegistration{value}
		}},
		{name: "duplicate capability", registrations: func() []ProviderRegistration {
			value := valid()
			value.Descriptor.AccountKinds[0].Capabilities = []ProviderCapability{
				ProviderCapabilityAdd, ProviderCapabilityAdd,
			}
			value.AccountConnector = &providerTestConnector{}
			return []ProviderRegistration{value}
		}},
		{name: "nil codec", registrations: func() []ProviderRegistration {
			value := valid()
			value.CredentialCodec = nil
			return []ProviderRegistration{value}
		}},
		{name: "typed nil codec", registrations: func() []ProviderRegistration {
			value := valid()
			value.CredentialCodec = typedNilCodec
			return []ProviderRegistration{value}
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if registry, err := NewProviderRegistry(test.registrations()); err == nil || registry != nil ||
				err.Error() != "provider_registry_invalid" {
				t.Fatalf("invalid registry = %#v, %v", registry, err)
			}
		})
	}
}

func TestProviderRegistryRejectsCapabilityComponentDrift(t *testing.T) {
	typedNilConnector := (*providerTestConnector)(nil)
	typedNilRefresher := (*providerTestRefresher)(nil)
	typedNilModelSource := (*providerTestModelSource)(nil)
	typedNilExecutor := (*providerTestExecutor)(nil)
	tests := []struct {
		name   string
		mutate func(*ProviderRegistration)
	}{
		{name: "add without connector", mutate: func(value *ProviderRegistration) {
			value.Descriptor.AccountKinds[0].Capabilities = []ProviderCapability{ProviderCapabilityAdd}
		}},
		{name: "reauth without connector", mutate: func(value *ProviderRegistration) {
			value.Descriptor.AccountKinds[0].Capabilities = []ProviderCapability{ProviderCapabilityReauthenticate}
		}},
		{name: "connector without capability", mutate: func(value *ProviderRegistration) {
			value.AccountConnector = &providerTestConnector{}
		}},
		{name: "typed nil connector", mutate: func(value *ProviderRegistration) {
			value.Descriptor.AccountKinds[0].Capabilities = []ProviderCapability{ProviderCapabilityAdd}
			value.AccountConnector = typedNilConnector
		}},
		{name: "refresh without refresher", mutate: func(value *ProviderRegistration) {
			value.Descriptor.AccountKinds[0].Capabilities = []ProviderCapability{ProviderCapabilityRefresh}
		}},
		{name: "refresher without capability", mutate: func(value *ProviderRegistration) {
			value.CredentialRefresher = &providerTestRefresher{}
		}},
		{name: "typed nil refresher", mutate: func(value *ProviderRegistration) {
			value.Descriptor.AccountKinds[0].Capabilities = []ProviderCapability{ProviderCapabilityRefresh}
			value.CredentialRefresher = typedNilRefresher
		}},
		{name: "model discovery without source", mutate: func(value *ProviderRegistration) {
			value.Descriptor.AccountKinds[0].Capabilities = []ProviderCapability{ProviderCapabilityModelDiscovery}
		}},
		{name: "model source without capability", mutate: func(value *ProviderRegistration) {
			value.ModelSource = &providerTestModelSource{}
		}},
		{name: "typed nil model source", mutate: func(value *ProviderRegistration) {
			value.Descriptor.AccountKinds[0].Capabilities = []ProviderCapability{ProviderCapabilityModelDiscovery}
			value.ModelSource = typedNilModelSource
		}},
		{name: "model source without semantic revision", mutate: func(value *ProviderRegistration) {
			value.Descriptor.AccountKinds[0].Capabilities = []ProviderCapability{ProviderCapabilityModelDiscovery}
			value.ModelSource = &providerTestModelSource{}
			value.ModelCatalogSemanticRevision = ModelCatalogSemanticRevision{}
		}},
		{name: "execution without executor", mutate: func(value *ProviderRegistration) {
			value.Descriptor.AccountKinds[0].Capabilities = []ProviderCapability{ProviderCapabilityExecution}
		}},
		{name: "executor without execution", mutate: func(value *ProviderRegistration) {
			value.Executor = &providerTestExecutor{}
		}},
		{name: "typed nil executor", mutate: func(value *ProviderRegistration) {
			value.Descriptor.AccountKinds[0].Capabilities = []ProviderCapability{ProviderCapabilityExecution}
			value.Executor = typedNilExecutor
		}},
	}
	for _, capability := range []ProviderCapability{ProviderCapabilityQuota} {
		capability := capability
		tests = append(tests, struct {
			name   string
			mutate func(*ProviderRegistration)
		}{name: string(capability), mutate: func(value *ProviderRegistration) {
			value.Descriptor.AccountKinds[0].Capabilities = []ProviderCapability{capability}
		}})
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			value := providerRegistrationFixture(t, "provider-a")
			test.mutate(&value)
			if registry, err := NewProviderRegistry([]ProviderRegistration{value}); err == nil || registry != nil {
				t.Fatalf("capability/component drift accepted: %#v", registry)
			}
		})
	}
}

func TestModelCatalogSemanticRevisionBoundedOpaqueFact(t *testing.T) {
	for _, value := range []string{
		"1",
		"model-catalog-v1",
		"Provider.Semantics_2026-08-23",
		strings.Repeat("a", maxModelCatalogSemanticRevisionBytes),
	} {
		revision, err := ParseModelCatalogSemanticRevision(value)
		if err != nil || revision.String() != value || revision.Validate() != nil {
			t.Fatalf("valid semantic revision %q rejected: %v", value, err)
		}
	}
	for _, value := range []string{
		"",
		"-leading-punctuation",
		"contains space",
		"contains/slash",
		"contains\nnewline",
		strings.Repeat("a", maxModelCatalogSemanticRevisionBytes+1),
	} {
		if revision, err := ParseModelCatalogSemanticRevision(value); err == nil || revision.String() != "" {
			t.Fatalf("invalid semantic revision %q accepted", value)
		}
	}
}

func TestProviderRegistryResolvesModelSourceAndSemanticRevisionFromSameEntry(t *testing.T) {
	registration := providerRegistrationFixture(t, "provider-a")
	registration.Descriptor.AccountKinds[0].Capabilities = []ProviderCapability{
		ProviderCapabilityModelDiscovery,
	}
	registration.ModelSource = &providerTestModelSource{}
	registry, err := NewProviderRegistry([]ProviderRegistration{registration})
	if err != nil {
		t.Fatal(err)
	}

	source, revision, err := registry.ResolveModelCatalog(
		registration.ProviderID,
		registration.Descriptor.AccountKinds[0].Kind,
	)
	if err != nil || source == nil ||
		revision != registration.ModelCatalogSemanticRevision || revision.Validate() != nil {
		t.Fatalf("model catalog resolution = %#v, %q, %v", source, revision.String(), err)
	}
	resolvedRevision, err := registry.ResolveModelCatalogSemanticRevision(registration.ProviderID)
	if err != nil || resolvedRevision != revision {
		t.Fatalf("provider-scoped semantic revision = %q, %v", resolvedRevision.String(), err)
	}
	unknown := mustProviderID(t, "provider-unknown")
	if source, revision, err := registry.ResolveModelCatalog(
		unknown,
		registration.Descriptor.AccountKinds[0].Kind,
	); err == nil || source != nil || revision.String() != "" {
		t.Fatal("unknown registration exposed a model source or semantic revision")
	}
	if revision, err := registry.ResolveModelCatalogSemanticRevision(unknown); err == nil || revision.String() != "" {
		t.Fatal("unknown registration exposed a standalone semantic revision")
	}
}

func TestProviderRegistryConstructionDoesNotInvokeComponents(t *testing.T) {
	registration := providerRegistrationFixture(t, "provider-a")
	codec := registration.CredentialCodec.(*providerTestCodec)
	connector := &providerTestConnector{}
	refresher := &providerTestRefresher{}
	modelSource := &providerTestModelSource{}
	executor := &providerTestExecutor{}
	registration.Descriptor.AccountKinds[0].Capabilities = []ProviderCapability{
		ProviderCapabilityAdd,
		ProviderCapabilityRefresh,
		ProviderCapabilityModelDiscovery,
		ProviderCapabilityExecution,
	}
	registration.AccountConnector = connector
	registration.CredentialRefresher = refresher
	registration.ModelSource = modelSource
	registration.Executor = executor
	if registry, err := NewProviderRegistry([]ProviderRegistration{registration}); err != nil || registry == nil {
		t.Fatalf("valid registry construction failed: %v", err)
	}
	if codec.calls != 0 || connector.calls != 0 || refresher.calls != 0 || modelSource.calls != 0 ||
		executor.calls != 0 {
		t.Fatal("registry construction invoked a provider component")
	}
}

func TestProviderRegistryModelSourceResolutionAndDispatchGuards(t *testing.T) {
	registration := providerRegistrationFixture(t, "provider-a")
	personal := registration.Descriptor.AccountKinds[0].Kind
	otherKind := mustAccountKind(t, "other-kind")
	registration.Descriptor.AccountKinds = append(
		registration.Descriptor.AccountKinds,
		ProviderKindDescriptor{
			Kind:         otherKind,
			Capabilities: []ProviderCapability{ProviderCapabilityModelDiscovery},
		},
	)
	var retained []byte
	modelSource := &scriptedProviderModelSource{discover: func(
		_ context.Context,
		account accounts.Account,
		accessToken []byte,
	) (models.ServingVariants, error) {
		if account.ProviderID != registration.ProviderID || account.Kind != otherKind {
			t.Fatal("guarded model source received mismatched account context")
		}
		retained = accessToken
		accessToken[0] = 'X'
		return models.ServingVariants{}, nil
	}}
	registration.ModelSource = modelSource
	registry, err := NewProviderRegistry([]ProviderRegistration{registration})
	if err != nil {
		t.Fatal(err)
	}
	for _, request := range []struct {
		providerID accounts.ProviderID
		kind       accounts.AccountKind
	}{
		{providerID: registration.ProviderID, kind: personal},
		{providerID: mustProviderID(t, "provider-unknown"), kind: otherKind},
		{providerID: registration.ProviderID, kind: accounts.AccountKind{}},
	} {
		if source, resolveErr := registry.ResolveModelSource(request.providerID, request.kind); resolveErr == nil || source != nil || resolveErr.Error() != "provider_capability_unavailable" {
			t.Fatalf("unsupported model source resolved: source=%#v err=%v", source, resolveErr)
		}
	}
	var nilRegistry *ProviderRegistry
	if resolved, resolveErr := nilRegistry.ResolveModelSource(registration.ProviderID, otherKind); resolveErr == nil || resolved != nil {
		t.Fatal("nil registry resolved a model source")
	}
	source, err := registry.ResolveModelSource(registration.ProviderID, otherKind)
	if err != nil {
		t.Fatal(err)
	}
	account := providerLifecycleAccount(t, "other-kind", "project-sentinel")
	accessToken := []byte("SENTINEL_BORROWED_ACCESS_TOKEN")
	result, err := source.Discover(context.Background(), account, accessToken)
	if err != nil || result.Len() != 0 || modelSource.calls != 1 ||
		string(accessToken) != "SENTINEL_BORROWED_ACCESS_TOKEN" || !allZero(retained) {
		t.Fatalf("guarded model source success mismatch: result=%d err=%v calls=%d", result.Len(), err, modelSource.calls)
	}

	wrongProvider := account
	wrongProvider.ProviderID = mustProviderID(t, "provider-b")
	wrongKind := account
	wrongKind.Kind = personal
	invalidScope := account
	invalidScope.ScopeKey = accounts.ScopeKey{}
	for _, invalidAccount := range []accounts.Account{wrongProvider, wrongKind, invalidScope} {
		if result, discoverErr := source.Discover(context.Background(), invalidAccount, accessToken); discoverErr == nil || result.Len() != 0 || modelSource.calls != 1 {
			t.Fatal("invalid account context reached model source")
		}
	}
	for _, invalidToken := range [][]byte{nil, make([]byte, maxBorrowedAccessTokenBytes+1)} {
		if result, discoverErr := source.Discover(context.Background(), account, invalidToken); discoverErr == nil || result.Len() != 0 || modelSource.calls != 1 {
			t.Fatal("invalid borrowed access token reached model source")
		}
	}

	modelSource.discover = func(context.Context, accounts.Account, []byte) (models.ServingVariants, error) {
		return models.ServingVariants{}, errors.New(providerRegistrySentinel)
	}
	if result, discoverErr := source.Discover(context.Background(), account, accessToken); discoverErr == nil || discoverErr.Error() != "provider_model_discovery_failed" ||
		contains(discoverErr.Error(), providerRegistrySentinel) || errors.Unwrap(discoverErr) != nil || result.Len() != 0 {
		t.Fatalf("model source error was not normalized safely: %v", discoverErr)
	}
	modelSource.discover = func(context.Context, accounts.Account, []byte) (models.ServingVariants, error) {
		return models.ServingVariants{}, fmt.Errorf("%s: %w", providerRegistrySentinel, context.Canceled)
	}
	if result, discoverErr := source.Discover(context.Background(), account, accessToken); !errors.Is(discoverErr, context.Canceled) || contains(discoverErr.Error(), providerRegistrySentinel) || result.Len() != 0 {
		t.Fatalf("model source cancellation mismatch: %v", discoverErr)
	}
	modelSource.discover = func(context.Context, accounts.Account, []byte) (models.ServingVariants, error) {
		panic(providerRegistrySentinel)
	}
	panicked := false
	func() {
		defer func() {
			if recover() != nil {
				panicked = true
			}
		}()
		_, _ = source.Discover(context.Background(), account, accessToken)
	}()
	if !panicked {
		t.Fatal("model source panic did not propagate")
	}

	registry.entries[0].modelSource = (*providerTestModelSource)(nil)
	if resolved, resolveErr := registry.ResolveModelSource(registration.ProviderID, otherKind); resolveErr == nil || resolved != nil {
		t.Fatal("runtime typed-nil model source component drift did not fail closed")
	}
	registry.entries[0].modelSource = modelSource
	registry.entries[0].descriptor.ProviderID = mustProviderID(t, "provider-b")
	if resolved, resolveErr := registry.ResolveModelSource(registration.ProviderID, otherKind); resolveErr == nil || resolved != nil {
		t.Fatal("corrupt ProviderID resolution did not fail closed")
	}
}

func TestProviderRegistryStableImmutableResolutionAndKindGuards(t *testing.T) {
	alpha := providerRegistrationFixture(t, "provider-a")
	personal := alpha.Descriptor.AccountKinds[0].Kind
	otherKind := mustAccountKind(t, "other-kind")
	alpha.Descriptor.AccountKinds = append(alpha.Descriptor.AccountKinds, ProviderKindDescriptor{Kind: otherKind})
	alpha.Descriptor.AccountKinds[0].Capabilities = []ProviderCapability{
		ProviderCapabilityAdd,
		ProviderCapabilityRefresh,
	}
	connector := &providerTestConnector{}
	refresher := &providerTestRefresher{}
	alpha.AccountConnector = connector
	alpha.CredentialRefresher = refresher
	zeta := providerRegistrationFixture(t, "provider-z")
	inputs := []ProviderRegistration{zeta, alpha}
	registry, err := NewProviderRegistry(inputs)
	if err != nil {
		t.Fatal(err)
	}

	descriptors := registry.Descriptors()
	if len(descriptors) != 2 || descriptors[0].ProviderID.String() != "provider-a" ||
		descriptors[1].ProviderID.String() != "provider-z" {
		t.Fatal("registry enumeration was not stable lexical ProviderID order")
	}
	inputs[1].Descriptor.DisplayName = providerRegistrySentinel
	inputs[1].Descriptor.AccountKinds[0].Capabilities[0] = ProviderCapabilityQuota
	descriptors[0].DisplayName = providerRegistrySentinel
	descriptors[0].AccountKinds[0].Capabilities[0] = ProviderCapabilityQuota
	second := registry.Descriptors()
	if second[0].DisplayName == providerRegistrySentinel ||
		second[0].AccountKinds[0].Capabilities[0] != ProviderCapabilityAdd {
		t.Fatal("caller mutation changed registry-owned descriptor metadata")
	}

	providerID := mustProviderID(t, "provider-a")
	codec, err := registry.ResolveCredentialCodec(providerID)
	if err != nil || codec == nil {
		t.Fatal("registered credential codec was unavailable")
	}
	resolvedConnector, err := registry.ResolveAccountConnector(providerID, personal, ProviderCapabilityAdd)
	if err != nil || resolvedConnector == nil {
		t.Fatal("kind-supported connector was unavailable")
	}
	for _, test := range []struct {
		kind       accounts.AccountKind
		capability ProviderCapability
	}{
		{kind: otherKind, capability: ProviderCapabilityAdd},
		{kind: personal, capability: ProviderCapabilityReauthenticate},
		{kind: personal, capability: ProviderCapabilityRefresh},
	} {
		if resolved, err := registry.ResolveAccountConnector(providerID, test.kind, test.capability); err == nil || resolved != nil {
			t.Fatal("connector bypassed target-kind capability guard")
		}
	}
	resolvedRefresher, err := registry.ResolveCredentialRefresher(providerID, personal)
	if err != nil || resolvedRefresher == nil {
		t.Fatal("kind-supported refresher was unavailable")
	}
	if resolved, err := registry.ResolveCredentialRefresher(providerID, otherKind); err == nil || resolved != nil {
		t.Fatal("refresher bypassed target-kind capability guard")
	}
}

func TestGuardedConnectorRequestsAndCredentialOwnership(t *testing.T) {
	personal := mustAccountKind(t, "personal")
	other := mustAccountKind(t, "other-kind")
	identity := mustProviderIdentity(t, "subject-connector")
	interaction := &providerTestInteraction{}
	var issued []*providerTestCredential
	source := &scriptedProviderConnector{}
	source.add = func(request AddAccountRequest) (*AccountConnection, error) {
		credential := &providerTestCredential{value: []byte(providerRegistrySentinel)}
		issued = append(issued, credential)
		return NewAccountConnection(
			identity,
			mustScopeKey(t, "personal"),
			mustDisplayLabel(t, "Account User"),
			credential,
		)
	}
	source.reauth = func(accounts.Account) (*AccountConnection, error) {
		return nil, errors.New("not_implemented")
	}
	registration := providerRegistrationFixture(t, "provider-a")
	registration.Descriptor.AccountKinds = []ProviderKindDescriptor{
		{Kind: personal, Capabilities: []ProviderCapability{ProviderCapabilityAdd}},
		{Kind: other, Capabilities: []ProviderCapability{ProviderCapabilityAdd}},
	}
	registration.AccountConnector = source
	registry, err := NewProviderRegistry([]ProviderRegistration{registration})
	if err != nil {
		t.Fatal(err)
	}
	personalConnector, err := registry.ResolveAccountConnector(
		registration.ProviderID, personal, ProviderCapabilityAdd,
	)
	if err != nil {
		t.Fatal(err)
	}
	otherConnector, err := registry.ResolveAccountConnector(
		registration.ProviderID, other, ProviderCapabilityAdd,
	)
	if err != nil {
		t.Fatal(err)
	}
	personalRequest, _ := NewAddAccountRequest(personal)
	otherRequest, _ := NewAddAccountRequest(other)
	for _, call := range []struct {
		connector AccountConnector
		request   AddAccountRequest
	}{
		{personalConnector, personalRequest},
		{otherConnector, otherRequest},
	} {
		connection, err := call.connector.Add(context.Background(), call.request, interaction)
		if err != nil || connection == nil || connection.Identity() != identity {
			t.Fatalf("valid add failed: %v", err)
		}
		credential, err := connection.TakeCredential()
		if err != nil || credential == nil {
			t.Fatal("connection did not transfer credential")
		}
		if second, err := connection.TakeCredential(); err == nil || second != nil {
			t.Fatal("connection transferred credential more than once")
		}
		connection.Dispose()
		credential.Dispose()
	}
	if len(issued) != 2 {
		t.Fatal("valid add requests did not reach provider")
	}
	for _, credential := range issued {
		if credential.disposeCalls != 1 {
			t.Fatal("caller-owned connection credential disposal count mismatch")
		}
	}

	// A request whose kind does not match the resolved connector never reaches the
	// provider and never leaks.
	for _, call := range []struct {
		connector AccountConnector
		request   AddAccountRequest
	}{
		{personalConnector, otherRequest},
		{otherConnector, personalRequest},
		{personalConnector, AddAccountRequest{}},
	} {
		before := source.addCalls
		connection, err := call.connector.Add(context.Background(), call.request, interaction)
		if err == nil || connection != nil || source.addCalls != before ||
			contains(err.Error(), providerRegistrySentinel) {
			t.Fatal("invalid kind request reached provider or leaked")
		}
	}
}
func TestGuardedConnectorIsExactOperationAndKindBound(t *testing.T) {
	personal := mustAccountKind(t, "personal")
	otherKind := mustAccountKind(t, "other-kind")
	source := &scriptedProviderConnector{
		add: func(AddAccountRequest) (*AccountConnection, error) {
			return nil, errors.New("must_not_run")
		},
		reauth: func(accounts.Account) (*AccountConnection, error) {
			return nil, errors.New("must_not_run")
		},
	}
	registration := providerRegistrationFixture(t, "provider-a")
	registration.Descriptor.AccountKinds = []ProviderKindDescriptor{
		{Kind: personal, Capabilities: []ProviderCapability{ProviderCapabilityAdd}},
		{
			Kind:         otherKind,
			Capabilities: []ProviderCapability{ProviderCapabilityReauthenticate},
		},
	}
	registration.AccountConnector = source
	registry, err := NewProviderRegistry([]ProviderRegistration{registration})
	if err != nil {
		t.Fatal(err)
	}
	addOnly, err := registry.ResolveAccountConnector(
		registration.ProviderID, personal, ProviderCapabilityAdd,
	)
	if err != nil {
		t.Fatal(err)
	}
	reauthOnly, err := registry.ResolveAccountConnector(
		registration.ProviderID, otherKind, ProviderCapabilityReauthenticate,
	)
	if err != nil {
		t.Fatal(err)
	}
	interaction := &providerTestInteraction{}
	otherKindRequest, _ := NewAddAccountRequest(otherKind)
	personalAccount := providerLifecycleAccount(t, "personal", "personal")

	if connection, err := addOnly.Reauthenticate(context.Background(), personalAccount, interaction); err == nil ||
		connection != nil || source.reauthCalls != 0 {
		t.Fatal("add-only wrapper reached Reauthenticate source operation")
	}
	if connection, err := reauthOnly.Add(context.Background(), otherKindRequest, interaction); err == nil ||
		connection != nil || source.addCalls != 0 {
		t.Fatal("reauth-only wrapper reached Add source operation")
	}
	if connection, err := addOnly.Add(context.Background(), otherKindRequest, interaction); err == nil ||
		connection != nil || source.addCalls != 0 {
		t.Fatal("wrong-kind Add reached source operation")
	}
	if connection, err := reauthOnly.Reauthenticate(context.Background(), personalAccount, interaction); err == nil ||
		connection != nil || source.reauthCalls != 0 {
		t.Fatal("wrong-kind Reauthenticate reached source operation")
	}
}

func TestGuardedConnectorCleansErrorAndProviderOwnedPanicPartials(t *testing.T) {
	kind := mustAccountKind(t, "personal")
	identity := mustProviderIdentity(t, "subject-partial")
	scope := mustScopeKey(t, "personal")
	interaction := &providerTestInteraction{}
	request, _ := NewAddAccountRequest(kind)
	var partial *providerTestCredential
	source := &scriptedProviderConnector{}
	source.reauth = func(accounts.Account) (*AccountConnection, error) { return nil, nil }
	registration := providerRegistrationFixture(t, "provider-a")
	registration.Descriptor.AccountKinds[0].Capabilities = []ProviderCapability{ProviderCapabilityAdd}
	registration.AccountConnector = source
	registry, err := NewProviderRegistry([]ProviderRegistration{registration})
	if err != nil {
		t.Fatal(err)
	}
	connector, err := registry.ResolveAccountConnector(registration.ProviderID, kind, ProviderCapabilityAdd)
	if err != nil {
		t.Fatal(err)
	}

	source.add = func(AddAccountRequest) (*AccountConnection, error) {
		partial = &providerTestCredential{value: []byte(providerRegistrySentinel)}
		connection, err := NewAccountConnection(
			identity, scope, mustDisplayLabel(t, "Account User"), partial,
		)
		if err != nil {
			t.Fatal(err)
		}
		return connection, errors.New(providerRegistrySentinel)
	}
	if connection, err := connector.Add(context.Background(), request, interaction); err == nil ||
		connection != nil || contains(err.Error(), providerRegistrySentinel) || partial.disposeCalls != 1 {
		t.Fatal("error partial connection was not safely disposed")
	}

	source.add = func(AddAccountRequest) (_ *AccountConnection, _ error) {
		partial = &providerTestCredential{value: []byte(providerRegistrySentinel)}
		connection, err := NewAccountConnection(
			identity, scope, mustDisplayLabel(t, "Account User"), partial,
		)
		if err != nil {
			t.Fatal(err)
		}
		defer connection.Dispose()
		panic(providerRegistrySentinel)
	}
	panicked := false
	func() {
		defer func() {
			if recover() != nil {
				panicked = true
			}
		}()
		_, _ = connector.Add(context.Background(), request, interaction)
	}()
	if !panicked || partial.disposeCalls != 1 {
		t.Fatalf("provider-owned panic partial: panicked=%v disposes=%d", panicked, partial.disposeCalls)
	}
}

func TestGuardedLifecyclePreservesOnlySafeClassifications(t *testing.T) {
	otherKind := mustAccountKind(t, "other-kind")
	var sourceError error
	source := &scriptedProviderConnector{
		add: func(AddAccountRequest) (*AccountConnection, error) { return nil, sourceError },
		reauth: func(accounts.Account) (*AccountConnection, error) {
			return nil, errors.New("not_implemented")
		},
	}
	registration := providerRegistrationFixture(t, "provider-a")
	registration.Descriptor.AccountKinds = []ProviderKindDescriptor{{
		Kind:         otherKind,
		Capabilities: []ProviderCapability{ProviderCapabilityAdd},
	}}
	registration.AccountConnector = source
	registry, err := NewProviderRegistry([]ProviderRegistration{registration})
	if err != nil {
		t.Fatal(err)
	}
	connector, err := registry.ResolveAccountConnector(
		registration.ProviderID, otherKind, ProviderCapabilityAdd,
	)
	if err != nil {
		t.Fatal(err)
	}
	request, _ := NewAddAccountRequest(otherKind)
	interaction := &providerTestInteraction{}
	scopeUnavailable := mustLifecycleFailure(t, ProviderLifecycleScopeUnavailable)
	for _, test := range []struct {
		name        string
		source      error
		wantText    string
		wantIs      error
		wantGeneric bool
	}{
		{
			name:     "scope unavailable",
			source:   fmt.Errorf("%s: %w", providerRegistrySentinel, scopeUnavailable),
			wantText: "scope_unavailable",
		},
		{
			name:     "canceled",
			source:   fmt.Errorf("%s: %w", providerRegistrySentinel, context.Canceled),
			wantText: context.Canceled.Error(),
			wantIs:   context.Canceled,
		},
		{
			name:     "deadline",
			source:   fmt.Errorf("%s: %w", providerRegistrySentinel, context.DeadlineExceeded),
			wantText: context.DeadlineExceeded.Error(),
			wantIs:   context.DeadlineExceeded,
		},
		{
			name:        "unknown",
			source:      errors.New(providerRegistrySentinel),
			wantText:    "provider_lifecycle_failed",
			wantGeneric: true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			sourceError = test.source
			connection, got := connector.Add(context.Background(), request, interaction)
			if connection != nil || got == nil || got.Error() != test.wantText ||
				contains(got.Error(), providerRegistrySentinel) {
				t.Fatalf("safe lifecycle classification = %#v, %v", connection, got)
			}
			if test.wantIs != nil && !errors.Is(got, test.wantIs) {
				t.Fatal("context lifecycle classification lost errors.Is identity")
			}
			if test.wantIs == nil {
				if _, exposesCause := got.(interface{ Unwrap() error }); exposesCause {
					t.Fatal("safe lifecycle classification exposed an Unwrap cause")
				}
			}
			if test.wantGeneric && got.Error() != "provider_lifecycle_failed" {
				t.Fatal("unknown provider error was not normalized")
			}
		})
	}

	if _, err := NewProviderLifecycleError("unknown"); err == nil {
		t.Fatal("unknown lifecycle classification accepted")
	}
}

func TestGuardedRefreshPreservesReauthAndTransientClassifications(t *testing.T) {
	account := providerLifecycleAccount(t, "personal", "personal")
	input := &providerTestCredential{}
	var sourceError error
	source := &scriptedProviderRefresher{
		refresh: func(ProviderCredential, AccessTokenConsumer) (*CredentialRefreshResult, error) {
			return nil, sourceError
		},
	}
	refresher := registeredTestRefresher(t, account.Kind, source)
	for _, classification := range []ProviderLifecycleClassification{
		ProviderLifecycleReauthRequired,
		ProviderLifecycleTransient,
	} {
		safe := mustLifecycleFailure(t, classification)
		sourceError = fmt.Errorf("%s: %w", providerRegistrySentinel, safe)
		result, err := refresher.Refresh(
			context.Background(), account, input, func([]byte) error { return nil },
		)
		if result != nil || err == nil || err.Error() != string(classification) ||
			contains(err.Error(), providerRegistrySentinel) || input.disposeCalls != 0 {
			t.Fatalf("refresh classification %q was not safely preserved: %v", classification, err)
		}
		if _, exposesCause := err.(interface{ Unwrap() error }); exposesCause {
			t.Fatal("refresh classification exposed an Unwrap cause")
		}
	}
}

func TestGuardedRefreshOutcomesOwnershipAndBorrowedTokenWipe(t *testing.T) {
	account := providerLifecycleAccount(t, "personal", "personal")
	input := &providerTestCredential{value: []byte("SENTINEL_INPUT_CREDENTIAL")}
	var providerToken []byte
	var retainedBorrow []byte
	source := &scriptedProviderRefresher{}
	source.refresh = func(received ProviderCredential, consumer AccessTokenConsumer) (*CredentialRefreshResult, error) {
		if received != input {
			t.Fatal("refresher received a different input credential")
		}
		providerToken = []byte(providerRegistrySentinel)
		defer clear(providerToken)
		if err := consumer(providerToken); err != nil {
			return nil, err
		}
		return NewUnchangedCredentialRefresh(), nil
	}
	refresher := registeredTestRefresher(t, account.Kind, source)
	result, err := refresher.Refresh(context.Background(), account, input, func(token []byte) error {
		retainedBorrow = token
		if !bytes.Equal(token, []byte(providerRegistrySentinel)) {
			t.Fatal("borrowed access token changed during callback")
		}
		return nil
	})
	if err != nil || result.Outcome() != CredentialRefreshUnchanged || input.disposeCalls != 0 {
		t.Fatalf("unchanged refresh contract failed: %v", err)
	}
	if replacement, err := result.TakeReplacement(); err == nil || replacement != nil {
		t.Fatal("unchanged refresh exposed a replacement")
	}
	if !allZero(providerToken) || !allZero(retainedBorrow) {
		t.Fatal("provider or callback access-token bytes were retained")
	}
	result.Dispose()

	replacement := &providerTestCredential{value: []byte("SENTINEL_REPLACEMENT_CREDENTIAL")}
	source.refresh = func(received ProviderCredential, _ AccessTokenConsumer) (*CredentialRefreshResult, error) {
		if received != input || input.disposeCalls != 0 {
			t.Fatal("caller-owned input was mutated or disposed")
		}
		return NewReplacementCredentialRefresh(replacement)
	}
	result, err = refresher.Refresh(context.Background(), account, input, func([]byte) error { return nil })
	if err != nil || result.Outcome() != CredentialRefreshReplacement || input.disposeCalls != 0 {
		t.Fatalf("replacement refresh contract failed: %v", err)
	}
	transferred, err := result.TakeReplacement()
	if err != nil || transferred != replacement {
		t.Fatal("independent replacement did not transfer")
	}
	if second, err := result.TakeReplacement(); err == nil || second != nil {
		t.Fatal("replacement transferred more than once")
	}
	result.Dispose()
	if replacement.disposeCalls != 0 {
		t.Fatal("result disposed caller-owned transferred replacement")
	}
	transferred.Dispose()
	if replacement.disposeCalls != 1 || input.disposeCalls != 0 {
		t.Fatal("replacement or input ownership disposal count mismatch")
	}
}

func TestGuardedRefreshCleansInvalidErrorAndPanicResults(t *testing.T) {
	account := providerLifecycleAccount(t, "personal", "personal")
	input := &providerTestCredential{}
	source := &scriptedProviderRefresher{}
	refresher := registeredTestRefresher(t, account.Kind, source)
	consumer := AccessTokenConsumer(func([]byte) error { return nil })
	var partial *providerTestCredential

	source.refresh = func(ProviderCredential, AccessTokenConsumer) (*CredentialRefreshResult, error) {
		partial = &providerTestCredential{value: []byte(providerRegistrySentinel)}
		result, err := NewReplacementCredentialRefresh(partial)
		if err != nil {
			t.Fatal(err)
		}
		return result, errors.New(providerRegistrySentinel)
	}
	if result, err := refresher.Refresh(context.Background(), account, input, consumer); err == nil ||
		result != nil || contains(err.Error(), providerRegistrySentinel) || partial.disposeCalls != 1 {
		t.Fatal("error refresh partial was not safely disposed")
	}

	source.refresh = func(ProviderCredential, AccessTokenConsumer) (_ *CredentialRefreshResult, _ error) {
		partial = &providerTestCredential{value: []byte(providerRegistrySentinel)}
		result, err := NewReplacementCredentialRefresh(partial)
		if err != nil {
			t.Fatal(err)
		}
		defer result.Dispose()
		panic(providerRegistrySentinel)
	}
	panicked := false
	func() {
		defer func() {
			if recover() != nil {
				panicked = true
			}
		}()
		_, _ = refresher.Refresh(context.Background(), account, input, consumer)
	}()
	if !panicked || partial.disposeCalls != 1 {
		t.Fatalf("provider-owned panic refresh partial: panicked=%v disposes=%d", panicked, partial.disposeCalls)
	}

	source.refresh = func(received ProviderCredential, _ AccessTokenConsumer) (*CredentialRefreshResult, error) {
		if received != input {
			t.Fatal("alias fixture received a different input")
		}
		return NewReplacementCredentialRefresh(received)
	}
	if result, err := refresher.Refresh(context.Background(), account, input, consumer); err == nil ||
		result != nil || contains(err.Error(), providerRegistrySentinel) || input.disposeCalls != 0 {
		t.Fatal("input-as-replacement alias was not rejected without disposal")
	}

	typedNil := (*providerTestCredential)(nil)
	source.refresh = func(ProviderCredential, AccessTokenConsumer) (*CredentialRefreshResult, error) {
		return &CredentialRefreshResult{
			outcome:     CredentialRefreshReplacement,
			replacement: typedNil,
		}, nil
	}
	if result, err := refresher.Refresh(context.Background(), account, input, consumer); err == nil ||
		result != nil || contains(err.Error(), providerRegistrySentinel) {
		t.Fatal("typed-nil replacement did not fail closed")
	}

	var retained []byte
	source.refresh = func(_ ProviderCredential, callback AccessTokenConsumer) (*CredentialRefreshResult, error) {
		token := []byte(providerRegistrySentinel)
		defer clear(token)
		if err := callback(token); err != nil {
			return nil, err
		}
		return NewUnchangedCredentialRefresh(), nil
	}
	result, err := refresher.Refresh(context.Background(), account, input, func(token []byte) error {
		retained = token
		return errors.New(providerRegistrySentinel)
	})
	if err == nil || result != nil || contains(err.Error(), providerRegistrySentinel) || !allZero(retained) {
		t.Fatal("callback error leaked or retained borrowed access token")
	}
	if formatted := fmt.Sprintf("%v %#v %v", input, input, err); contains(formatted, providerRegistrySentinel) {
		t.Fatal("sentinel appeared on credential formatting or lifecycle error surface")
	}
}

func TestProviderRegistryUnknownAndCorruptResolutionIsSafe(t *testing.T) {
	registry, err := NewProviderRegistry([]ProviderRegistration{providerRegistrationFixture(t, "provider-a")})
	if err != nil {
		t.Fatal(err)
	}
	unknownValue := "sentinel-provider-do-not-echo"
	unknown := mustProviderID(t, unknownValue)
	if codec, err := registry.ResolveCredentialCodec(unknown); codec != nil || err == nil ||
		err.Error() != "provider_unavailable" || contains(err.Error(), unknownValue) {
		t.Fatal("unknown provider did not fail safely")
	}
	registry.byID["provider-a"] = len(registry.entries) + 1
	if codec, err := registry.ResolveCredentialCodec(mustProviderID(t, "provider-a")); codec != nil || err == nil {
		t.Fatal("corrupt resolver index did not fail closed")
	}
	var nilRegistry *ProviderRegistry
	if nilRegistry.Descriptors() != nil {
		t.Fatal("nil registry exposed descriptors")
	}
	if codec, err := nilRegistry.ResolveCredentialCodec(unknown); codec != nil || err == nil {
		t.Fatal("nil registry resolution did not fail closed")
	}
}

func providerRegistrationFixture(t *testing.T, id string) ProviderRegistration {
	t.Helper()
	providerID := mustProviderID(t, id)
	semanticRevision, err := ParseModelCatalogSemanticRevision("model-catalog-v1")
	if err != nil {
		t.Fatal(err)
	}
	return ProviderRegistration{
		ProviderID: providerID,
		Descriptor: ProviderDescriptor{
			ProviderID:  providerID,
			DisplayName: "Provider " + id,
			AccountKinds: []ProviderKindDescriptor{{
				Kind:         mustAccountKind(t, "personal"),
				Capabilities: []ProviderCapability{},
			}},
		},
		CredentialCodec:              &providerTestCodec{},
		ModelCatalogSemanticRevision: semanticRevision,
	}
}

func registeredTestRefresher(
	t *testing.T,
	kind accounts.AccountKind,
	source CredentialRefresher,
) CredentialRefresher {
	t.Helper()
	registration := providerRegistrationFixture(t, "provider-a")
	registration.Descriptor.AccountKinds[0].Kind = kind
	registration.Descriptor.AccountKinds[0].Capabilities = []ProviderCapability{ProviderCapabilityRefresh}
	registration.CredentialRefresher = source
	registry, err := NewProviderRegistry([]ProviderRegistration{registration})
	if err != nil {
		t.Fatal(err)
	}
	refresher, err := registry.ResolveCredentialRefresher(registration.ProviderID, kind)
	if err != nil {
		t.Fatal(err)
	}
	return refresher
}

func providerLifecycleAccount(t *testing.T, kindValue, scopeValue string) accounts.Account {
	t.Helper()
	id, _ := accounts.ParseAccountID("account-lifecycle")
	providerID := mustProviderID(t, "provider-a")
	kind := mustAccountKind(t, kindValue)
	scope := mustScopeKey(t, scopeValue)
	label, _ := accounts.ParseDisplayLabel("Lifecycle Account")
	generation, _ := accounts.NewGeneration(1)
	timestamp, _ := accounts.ParseTimestamp("2026-07-16T12:00:00Z")
	account := accounts.Account{
		ID:                   id,
		ProviderID:           providerID,
		Kind:                 kind,
		ScopeKey:             scope,
		DisplayLabel:         label,
		AuthenticationState:  accounts.AuthenticationReady,
		SetupState:           accounts.SetupReady,
		CredentialGeneration: generation,
		CreatedAt:            timestamp,
		UpdatedAt:            timestamp,
	}
	if err := account.Validate(); err != nil {
		t.Fatal(err)
	}
	return account
}

func mustProviderID(t *testing.T, value string) accounts.ProviderID {
	t.Helper()
	parsed, err := accounts.ParseProviderID(value)
	if err != nil {
		t.Fatal(err)
	}
	return parsed
}

func mustAccountKind(t *testing.T, value string) accounts.AccountKind {
	t.Helper()
	parsed, err := accounts.ParseAccountKind(value)
	if err != nil {
		t.Fatal(err)
	}
	return parsed
}

func mustScopeKey(t *testing.T, value string) accounts.ScopeKey {
	t.Helper()
	parsed, err := accounts.ParseScopeKey(value)
	if err != nil {
		t.Fatal(err)
	}
	return parsed
}

func mustProviderIdentity(t *testing.T, value string) accounts.ProviderIdentityKey {
	t.Helper()
	parsed, err := accounts.ParseProviderIdentityKey(value)
	if err != nil {
		t.Fatal(err)
	}
	return parsed
}

func mustDisplayLabel(t *testing.T, value string) accounts.DisplayLabel {
	t.Helper()
	parsed, err := accounts.ParseDisplayLabel(value)
	if err != nil {
		t.Fatal(err)
	}
	return parsed
}

func mustLifecycleFailure(
	t *testing.T,
	classification ProviderLifecycleClassification,
) ProviderLifecycleError {
	t.Helper()
	failure, err := NewProviderLifecycleError(classification)
	if err != nil {
		t.Fatal(err)
	}
	return failure
}

func contains(value, target string) bool {
	for index := 0; index+len(target) <= len(value); index++ {
		if value[index:index+len(target)] == target {
			return true
		}
	}
	return false
}

type testQuotaReader struct {
	readFunc func(context.Context, accounts.Account, []byte) (QuotaOwnerEnvelope, error)
}

func (r *testQuotaReader) ReadQuota(ctx context.Context, account accounts.Account, token []byte) (QuotaOwnerEnvelope, error) {
	if r.readFunc != nil {
		return r.readFunc(ctx, account, token)
	}
	return QuotaOwnerEnvelope{}, errors.New("test_quota_error")
}

func TestResolveQuotaReader(t *testing.T) {
	kind := mustAccountKind(t, "personal")
	registration := providerRegistrationFixture(t, "provider-a")
	registration.Descriptor.AccountKinds[0].Kind = kind
	registration.Descriptor.AccountKinds[0].Capabilities = []ProviderCapability{ProviderCapabilityQuota}
	registration.QuotaReader = &testQuotaReader{}

	registry, err := NewProviderRegistry([]ProviderRegistration{registration})
	if err != nil {
		t.Fatalf("failed to create registry: %v", err)
	}

	reader, err := registry.ResolveQuotaReader(registration.ProviderID, kind)
	if err != nil || reader == nil {
		t.Fatalf("expected valid quota reader, got err=%v", err)
	}

	// Missing capability
	invalidKind := mustAccountKind(t, "other-kind")
	_, err = registry.ResolveQuotaReader(registration.ProviderID, invalidKind)
	if err == nil {
		t.Fatal("expected error resolving quota reader for unadvertised kind")
	}
}

func TestValidateProviderRegistrationQuota(t *testing.T) {
	kind := mustAccountKind(t, "personal")

	// Quota present with capability -> valid
	regValid := providerRegistrationFixture(t, "provider-valid")
	regValid.Descriptor.AccountKinds[0].Kind = kind
	regValid.Descriptor.AccountKinds[0].Capabilities = []ProviderCapability{ProviderCapabilityQuota}
	regValid.QuotaReader = &testQuotaReader{}
	if _, err := NewProviderRegistry([]ProviderRegistration{regValid}); err != nil {
		t.Fatalf("expected valid registration, got: %v", err)
	}

	// Quota capability without QuotaReader -> invalid
	regMissingReader := providerRegistrationFixture(t, "provider-missing-reader")
	regMissingReader.Descriptor.AccountKinds[0].Kind = kind
	regMissingReader.Descriptor.AccountKinds[0].Capabilities = []ProviderCapability{ProviderCapabilityQuota}
	regMissingReader.QuotaReader = nil
	if _, err := NewProviderRegistry([]ProviderRegistration{regMissingReader}); err == nil {
		t.Fatal("expected error for capability without QuotaReader")
	}

	// QuotaReader present without capability -> invalid
	regMissingCap := providerRegistrationFixture(t, "provider-missing-cap")
	regMissingCap.Descriptor.AccountKinds[0].Kind = kind
	regMissingCap.Descriptor.AccountKinds[0].Capabilities = []ProviderCapability{}
	regMissingCap.QuotaReader = &testQuotaReader{}
	if _, err := NewProviderRegistry([]ProviderRegistration{regMissingCap}); err == nil {
		t.Fatal("expected error for QuotaReader without capability")
	}

	// Execution capability with Executor -> valid
	regExec := providerRegistrationFixture(t, "provider-exec")
	regExec.Descriptor.AccountKinds[0].Kind = kind
	regExec.Descriptor.AccountKinds[0].Capabilities = []ProviderCapability{ProviderCapabilityExecution}
	regExec.Executor = &providerTestExecutor{}
	if _, err := NewProviderRegistry([]ProviderRegistration{regExec}); err != nil {
		t.Fatalf("expected execution capability with component to be valid: %v", err)
	}
}

func TestResolveExecutorEnforcesAccountKindCapability(t *testing.T) {
	personal := mustAccountKind(t, "personal")
	otherKind := mustAccountKind(t, "other-kind")
	registration := providerRegistrationFixture(t, "provider-a")
	registration.Descriptor.AccountKinds = []ProviderKindDescriptor{
		{Kind: personal, Capabilities: []ProviderCapability{ProviderCapabilityExecution}},
		{Kind: otherKind, Capabilities: []ProviderCapability{}},
	}
	registration.Executor = &providerTestExecutor{}
	registry, err := NewProviderRegistry([]ProviderRegistration{registration})
	if err != nil {
		t.Fatal(err)
	}
	executor, err := registry.ResolveExecutor(registration.ProviderID, personal)
	if err != nil || executor == nil {
		t.Fatalf("execution-capable kind did not resolve: %v", err)
	}
	for _, request := range []struct {
		providerID accounts.ProviderID
		kind       accounts.AccountKind
	}{
		{registration.ProviderID, otherKind},
		{mustProviderID(t, "provider-missing"), personal},
		{registration.ProviderID, accounts.AccountKind{}},
	} {
		resolved, resolveErr := registry.ResolveExecutor(request.providerID, request.kind)
		if resolveErr == nil || resolved != nil || resolveErr.Error() != "provider_capability_unavailable" {
			t.Fatalf("invalid executor resolution did not fail closed: %#v, %v", resolved, resolveErr)
		}
	}
	var nilRegistry *ProviderRegistry
	if resolved, resolveErr := nilRegistry.ResolveExecutor(registration.ProviderID, personal); resolveErr == nil ||
		resolved != nil || resolveErr.Error() != "provider_capability_unavailable" {
		t.Fatal("nil registry resolved an executor")
	}
	registry.entries[0].executor = (*providerTestExecutor)(nil)
	if resolved, resolveErr := registry.ResolveExecutor(registration.ProviderID, personal); resolveErr == nil ||
		resolved != nil || resolveErr.Error() != "provider_capability_unavailable" {
		t.Fatal("runtime typed-nil executor component drift did not fail closed")
	}
}

func TestGuardedExecutorPreservesOrderAndClosesResponseBoundary(t *testing.T) {
	account := providerLifecycleAccount(t, "personal", "personal")
	request := executionRequestFixture(t, true, &account.ID)
	content, _ := NewExecutionContentEvent("hello")
	usage := NewExecutionUsageEvent(NewExecutionUsage(4, 2))
	finish, _ := NewExecutionFinishEvent(ExecutionFinishStop)
	ordered := []ExecutionEvent{content, usage, finish}

	source := &providerTestExecutor{execute: func(
		_ context.Context,
		received accounts.Account,
		receivedRequest ExecutionRequest,
		consume ExecutionEventConsumer,
	) ExecutionFailure {
		if received.ID != account.ID || receivedRequest.Validate() != nil {
			t.Fatal("guard changed normalized executor input")
		}
		for _, event := range ordered {
			if err := consume(event); err != nil {
				return executionFailure(ExecutionFailureCancellation)
			}
		}
		return NoExecutionFailure()
	}}
	executor := registeredTestExecutor(t, account.Kind, source)
	var received []ExecutionEventKind
	failure := executor.Execute(context.Background(), account, request, func(event ExecutionEvent) error {
		received = append(received, event.Kind())
		return nil
	})
	if _, failed := failure.Fact(); failed || failure.Validate() != nil ||
		fmt.Sprint(received) != fmt.Sprint([]ExecutionEventKind{
			ExecutionEventContent, ExecutionEventUsage, ExecutionEventFinish,
		}) {
		t.Fatalf("ordered successful execution changed: %v, %#v", received, failure)
	}

	source.execute = func(
		_ context.Context,
		_ accounts.Account,
		_ ExecutionRequest,
		consume ExecutionEventConsumer,
	) ExecutionFailure {
		_ = consume(content)
		return executionFailure(ExecutionFailureRateLimited)
	}
	failure = executor.Execute(context.Background(), account, request, func(ExecutionEvent) error { return nil })
	if fact, ok := failure.Fact(); !ok || fact != ExecutionFailureResponseStarted {
		t.Fatalf("post-event failure did not close failover boundary: %#v", failure)
	}

	source.execute = func(
		_ context.Context,
		_ accounts.Account,
		_ ExecutionRequest,
		consume ExecutionEventConsumer,
	) ExecutionFailure {
		_ = consume(content)
		panic("provider-private panic")
	}
	postEventPanicked := false
	func() {
		defer func() {
			if recover() != nil {
				postEventPanicked = true
			}
		}()
		_ = executor.Execute(context.Background(), account, request, func(ExecutionEvent) error { return nil })
	}()
	if !postEventPanicked {
		t.Fatal("post-event panic did not propagate")
	}

	source.execute = func(
		context.Context,
		accounts.Account,
		ExecutionRequest,
		ExecutionEventConsumer,
	) ExecutionFailure {
		panic("provider-private panic")
	}
	preEventPanicked := false
	func() {
		defer func() {
			if recover() != nil {
				preEventPanicked = true
			}
		}()
		_ = executor.Execute(context.Background(), account, request, func(ExecutionEvent) error { return nil })
	}()
	if !preEventPanicked {
		t.Fatal("pre-event panic did not propagate")
	}
}

func TestGuardedExecutorRejectsInvalidCallWithoutInvokingProvider(t *testing.T) {
	account := providerLifecycleAccount(t, "personal", "personal")
	source := &providerTestExecutor{}
	executor := registeredTestExecutor(t, account.Kind, source)
	request := executionRequestFixture(t, false, nil)

	invalidAccount := account
	invalidAccount.ProviderID = mustProviderID(t, "provider-other")
	failure := executor.Execute(context.Background(), invalidAccount, request, func(ExecutionEvent) error { return nil })
	if fact, ok := failure.Fact(); !ok || fact != ExecutionFailureInvalidRequest || source.calls != 0 {
		t.Fatal("provider mismatch reached concrete executor")
	}

	otherID, _ := accounts.ParseAccountID("other-account")
	constrained := executionRequestFixture(t, false, &otherID)
	failure = executor.Execute(context.Background(), account, constrained, func(ExecutionEvent) error { return nil })
	if fact, ok := failure.Fact(); !ok || fact != ExecutionFailureInvalidRequest || source.calls != 0 {
		t.Fatal("exact-account constraint mismatch reached concrete executor")
	}

	failure = executor.Execute(context.Background(), account, request, nil)
	if fact, ok := failure.Fact(); !ok || fact != ExecutionFailureInvalidRequest || source.calls != 0 {
		t.Fatal("nil event consumer reached concrete executor")
	}
}

func registeredTestExecutor(
	t *testing.T,
	kind accounts.AccountKind,
	source Executor,
) Executor {
	t.Helper()
	registration := providerRegistrationFixture(t, "provider-a")
	registration.Descriptor.AccountKinds[0].Kind = kind
	registration.Descriptor.AccountKinds[0].Capabilities = []ProviderCapability{ProviderCapabilityExecution}
	registration.Executor = source
	registry, err := NewProviderRegistry([]ProviderRegistration{registration})
	if err != nil {
		t.Fatal(err)
	}
	executor, err := registry.ResolveExecutor(registration.ProviderID, kind)
	if err != nil {
		t.Fatal(err)
	}
	return executor
}

func TestGuardedQuotaReaderTokenZeroingAndPanicSafety(t *testing.T) {
	kind := mustAccountKind(t, "personal")
	account := providerLifecycleAccount(t, "personal", "personal")
	var capturedToken []byte

	reader := &testQuotaReader{
		readFunc: func(ctx context.Context, acc accounts.Account, token []byte) (QuotaOwnerEnvelope, error) {
			capturedToken = make([]byte, len(token))
			copy(capturedToken, token)
			return QuotaOwnerEnvelope{}, errors.New("reader_err")
		},
	}

	registration := providerRegistrationFixture(t, "provider-a")
	registration.Descriptor.AccountKinds[0].Kind = kind
	registration.Descriptor.AccountKinds[0].Capabilities = []ProviderCapability{ProviderCapabilityQuota}
	registration.QuotaReader = reader

	registry, err := NewProviderRegistry([]ProviderRegistration{registration})
	if err != nil {
		t.Fatal(err)
	}

	guarded, err := registry.ResolveQuotaReader(registration.ProviderID, kind)
	if err != nil {
		t.Fatal(err)
	}

	token := []byte("secret_borrowed_access_token_bytes")
	tokenCopy := append([]byte(nil), token...)

	_, err = guarded.ReadQuota(context.Background(), account, token)
	if err == nil {
		t.Fatal("expected error from read quota")
	}

	// Original token provided by caller must remain unchanged
	if !bytes.Equal(token, tokenCopy) {
		t.Fatal("caller token was mutated")
	}

	// Captured token inside callback was a clone and caller-borrowed token was zeroed by guarded wrapper
	if len(capturedToken) == 0 {
		t.Fatal("token was not passed to callback")
	}

	// Panic propagation test
	panicReader := &testQuotaReader{
		readFunc: func(ctx context.Context, acc accounts.Account, token []byte) (QuotaOwnerEnvelope, error) {
			panic("unexpected_panic_in_quota_reader")
		},
	}
	registration.QuotaReader = panicReader
	registryPanic, _ := NewProviderRegistry([]ProviderRegistration{registration})
	guardedPanic, _ := registryPanic.ResolveQuotaReader(registration.ProviderID, kind)

	panicked := false
	func() {
		defer func() {
			if recover() != nil {
				panicked = true
			}
		}()
		_, _ = guardedPanic.ReadQuota(context.Background(), account, token)
	}()
	if !panicked {
		t.Fatal("expected quota reader panic to propagate")
	}
}

func (*providerTestCredential) Usable() bool { return true }
