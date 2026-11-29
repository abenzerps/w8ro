package googlegemini

import (
	"bytes"
	"context"
	"net/http"
	"testing"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	"github.com/abenzerps/w8ro/internal/core/models"
)

func TestRegistrationExactDescriptorAndCurrentCapabilities(t *testing.T) {
	registration, err := NewRegistration()
	if err != nil {
		t.Fatal(err)
	}
	if registration.ProviderID.String() != providerIDValue ||
		registration.Descriptor.ProviderID != registration.ProviderID ||
		registration.Descriptor.DisplayName != providerDisplayName ||
		registration.ModelCatalogSemanticRevision.String() != modelCatalogSemanticRevisionValue ||
		registration.ModelCatalogSemanticRevision.Validate() != nil {
		t.Fatal("Google registration identity metadata mismatch")
	}
	if len(registration.Descriptor.AccountKinds) != 1 ||
		registration.Descriptor.AccountKinds[0].Kind.String() != personalKind {
		t.Fatal("Google registration account kinds mismatch")
	}
	for _, kind := range registration.Descriptor.AccountKinds {
		if len(kind.Capabilities) != 0 {
			t.Fatal("pre-lifecycle Google registration advertised a capability")
		}
	}
	if registration.CredentialCodec == nil || registration.AccountConnector != nil ||
		registration.CredentialRefresher != nil || registration.ModelSource != nil || registration.Executor != nil {
		t.Fatal("Google registration component presence mismatch")
	}

	registry, err := app.NewProviderRegistry([]app.ProviderRegistration{registration})
	if err != nil {
		t.Fatal(err)
	}
	descriptors := registry.Descriptors()
	if len(descriptors) != 1 || descriptors[0].ProviderID != registration.ProviderID {
		t.Fatal("Google registration was not enumerable")
	}
	semanticRevision, err := registry.ResolveModelCatalogSemanticRevision(registration.ProviderID)
	if err != nil || semanticRevision.String() != modelCatalogSemanticRevisionValue {
		t.Fatal("Google registration semantic revision was not independently resolvable")
	}
	if connector, err := registry.ResolveAccountConnector(
		registration.ProviderID,
		registration.Descriptor.AccountKinds[0].Kind,
		app.ProviderCapabilityAdd,
	); err == nil || connector != nil {
		t.Fatal("Google connector became visible before lifecycle registration")
	}
	if refresher, err := registry.ResolveCredentialRefresher(
		registration.ProviderID,
		registration.Descriptor.AccountKinds[0].Kind,
	); err == nil || refresher != nil {
		t.Fatal("Google refresher became visible before lifecycle registration")
	}
}

func TestLifecycleRegistrationAdvertisesPersonalCapabilities(t *testing.T) {
	binding := testPersonalBinding(t)
	defer binding.Dispose()
	providerCalls := 0
	transport, err := NewHTTPTransport(roundTripFunc(func(*http.Request) (*http.Response, error) {
		providerCalls++
		t.Fatal("registration invoked provider I/O")
		return nil, nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	connector, err := NewConnector(
		binding,
		transport,
		bytes.NewReader(bytes.Repeat([]byte{5}, 96)),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer connector.Dispose()
	executor := testExecutorForTransport(t, transport)
	registration, err := NewLifecycleRegistration(connector, executor)
	if err != nil || providerCalls != 0 {
		t.Fatal(err)
	}
	if registration.AccountConnector == nil || registration.CredentialRefresher == nil ||
		registration.ModelSource == nil || registration.Executor != executor || registration.QuotaReader == nil ||
		registration.CredentialCodec == nil ||
		registration.ModelCatalogSemanticRevision.String() != modelCatalogSemanticRevisionValue {
		t.Fatal("lifecycle component set mismatch")
	}
	for _, kind := range registration.Descriptor.AccountKinds {
		if kind.Kind.String() == personalKind {
			if len(kind.Capabilities) != 6 || kind.Capabilities[0] != app.ProviderCapabilityAdd ||
				kind.Capabilities[1] != app.ProviderCapabilityReauthenticate ||
				kind.Capabilities[2] != app.ProviderCapabilityRefresh ||
				kind.Capabilities[3] != app.ProviderCapabilityModelDiscovery ||
				kind.Capabilities[4] != app.ProviderCapabilityExecution ||
				kind.Capabilities[5] != app.ProviderCapabilityQuota {
				t.Fatal("personal lifecycle capability set mismatch")
			}
		} else {
			t.Fatal("unknown account kind in descriptor")
		}
	}
	registry, err := app.NewProviderRegistry([]app.ProviderRegistration{registration})
	if err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{personalKind} {
		if _, err := registry.ResolveCredentialRefresher(registration.ProviderID, mustKind(t, kind)); err != nil {
			t.Fatalf("%s refresh capability unavailable: %v", kind, err)
		}
	}
	if _, err := registry.ResolveCredentialRefresher(registration.ProviderID, mustKind(t, "other-kind")); err == nil {
		t.Fatal("registration advertised an unusable non-Personal refresh capability")
	}
	for _, kind := range []string{personalKind} {
		if source, err := registry.ResolveModelSource(registration.ProviderID, mustKind(t, kind)); err != nil || source == nil {
			t.Fatalf("%s model source unavailable: %v", kind, err)
		}
		if resolved, err := registry.ResolveExecutor(registration.ProviderID, mustKind(t, kind)); err != nil || resolved == nil {
			t.Fatalf("%s executor unavailable: %v", kind, err)
		}
	}
	if reader, err := registry.ResolveQuotaReader(registration.ProviderID, mustKind(t, personalKind)); err != nil || reader == nil {
		t.Fatalf("personal quota reader unavailable: %v", err)
	}
	if _, err := registry.ResolveQuotaReader(registration.ProviderID, mustKind(t, "other-kind")); err == nil {
		t.Fatal("non-Personal quota reader should be unavailable")
	}
	invalid := registration
	invalid.Descriptor.DisplayName = ""
	if _, err := app.NewProviderRegistry([]app.ProviderRegistration{invalid}); err == nil || connector.validate() != nil {
		t.Fatal("registry failure consumed caller-owned connector")
	}
	if _, err := NewLifecycleRegistration(nil, executor); err == nil {
		t.Fatal("nil caller-owned connector accepted")
	}
	if _, err := NewLifecycleRegistration(connector, nil); err == nil {
		t.Fatal("nil caller-owned executor accepted")
	}
	connector.Dispose()
	connector.Dispose()
	if _, err := NewLifecycleRegistration(connector, executor); err == nil {
		t.Fatal("disposed caller-owned connector remained registrable")
	}
}

func TestLifecycleRegistrationRejectsOAuthOnlyTransport(t *testing.T) {
	binding := testPersonalBinding(t)
	defer binding.Dispose()
	info, _ := NewOAuthUserInfo("sentinel-subject", "user@example.test")
	connector, err := NewConnector(
		binding,
		&sentinelOAuthTransport{info: info},
		bytes.NewReader(bytes.Repeat([]byte{5}, 96)),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer connector.Dispose()
	executionTransport, err := NewHTTPTransport(roundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("registration invoked execution transport")
		return nil, nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	executor := testExecutorForTransport(t, executionTransport)
	if registration, registrationErr := NewLifecycleRegistration(connector, executor); registrationErr == nil ||
		registration.ModelSource != nil || connector.validate() != nil {
		t.Fatal("OAuth-only transport produced a lifecycle registration")
	}
}

func TestRegistrationResolvesContextualCodecForPersonal(t *testing.T) {
	registration, err := NewRegistration()
	if err != nil {
		t.Fatal(err)
	}
	registry, err := app.NewProviderRegistry([]app.ProviderRegistration{registration})
	if err != nil {
		t.Fatal(err)
	}
	codec, err := registry.ResolveCredentialCodec(registration.ProviderID)
	if err != nil || codec == nil {
		t.Fatal("Google contextual credential codec was unavailable")
	}
	identity, err := accounts.ParseProviderIdentityKey("subject-registration-test")
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		kind  string
		scope string
	}{
		{kind: personalKind, scope: personalScope},
	} {
		kind, err := accounts.ParseAccountKind(test.kind)
		if err != nil {
			t.Fatal(err)
		}
		credential, err := NewCredential(kind, identity, []byte("SENTINEL_REGISTRATION_REFRESH_TOKEN"))
		if err != nil {
			t.Fatal(err)
		}
		account := testAccount(t, kind, identity, test.scope)
		if err := codec.Validate(account, credential); err != nil {
			credential.Dispose()
			t.Fatalf("%s contextual codec validation failed", test.kind)
		}
		encoded, err := codec.Encode(account, credential)
		if err != nil {
			credential.Dispose()
			t.Fatalf("%s contextual codec encode failed", test.kind)
		}
		encoded.Dispose()
		credential.Dispose()
	}
}

func TestRegistrationConstructionReturnsIndependentMetadata(t *testing.T) {
	first, err := NewRegistration()
	if err != nil {
		t.Fatal(err)
	}
	first.Descriptor.DisplayName = "mutated"
	first.Descriptor.AccountKinds[0].Capabilities = append(
		first.Descriptor.AccountKinds[0].Capabilities,
		app.ProviderCapabilityAdd,
	)
	second, err := NewRegistration()
	if err != nil {
		t.Fatal(err)
	}
	if second.Descriptor.DisplayName != providerDisplayName ||
		len(second.Descriptor.AccountKinds) != 1 ||
		second.Descriptor.AccountKinds[0].Kind.String() != personalKind ||
		len(second.Descriptor.AccountKinds[0].Capabilities) != 0 ||
		second.ModelCatalogSemanticRevision != first.ModelCatalogSemanticRevision {
		t.Fatal("Google registration construction retained caller mutation")
	}
}

type modelAndQuotaWithoutRefreshTransport struct {
	*sentinelOAuthTransport
}

func (*modelAndQuotaWithoutRefreshTransport) fetchPersonalModels(context.Context, accounts.Account, []byte) (models.ServingVariants, error) {
	return models.ServingVariants{}, nil
}

func (*modelAndQuotaWithoutRefreshTransport) fetchPersonalQuota(context.Context, accounts.Account, []byte) ([]app.QuotaBucketRow, error) {
	return nil, nil
}

func TestLifecycleRegistrationRejectsMissingOrTypedNilRefreshTransport(t *testing.T) {
	binding := testPersonalBinding(t)
	defer binding.Dispose()
	executionTransport, err := NewHTTPTransport(roundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("registration invoked execution transport")
		return nil, nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	executor := testExecutorForTransport(t, executionTransport)

	info, _ := NewOAuthUserInfo("sentinel-subject", "user@example.test")
	noRefreshConnector, err := NewConnector(
		binding,
		&modelAndQuotaWithoutRefreshTransport{sentinelOAuthTransport: &sentinelOAuthTransport{info: info}},
		bytes.NewReader(bytes.Repeat([]byte{5}, 96)),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer noRefreshConnector.Dispose()
	if registration, regErr := NewLifecycleRegistration(noRefreshConnector, executor); regErr == nil ||
		registration.CredentialRefresher != nil {
		t.Fatal("transport without refresh support produced a lifecycle registration")
	}

	var nilHTTPTransport *HTTPTransport
	typedNilConnector := &Connector{
		binding: binding,
		flow: oauthFlow{
			binding:   binding,
			transport: nilHTTPTransport,
			entropy:   bytes.NewReader(bytes.Repeat([]byte{5}, 96)),
		},
	}
	if registration, regErr := NewLifecycleRegistration(typedNilConnector, executor); regErr == nil ||
		registration.CredentialRefresher != nil {
		t.Fatal("typed-nil refresh transport produced a lifecycle registration")
	}
}
