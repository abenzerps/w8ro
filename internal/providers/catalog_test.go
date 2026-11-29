package providers

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	"github.com/abenzerps/w8ro/internal/providers/googlegemini"
)

// Every catalog entry has an explicit descriptor/credential fixture. Adding an
// entry without its fixture, or a fixture without its entry, fails this test.
func TestCatalogDescriptorAndCredentialFixtures(t *testing.T) {
	fixtures := []struct {
		id, kind, scope, profile, version string
	}{
		{"google-gemini", "personal", "personal", "antigravity-personal", "53c9069f175f373fcaa32b2814508c0e569252b2:7f039227486c7294c3da93377c33030cef716dea"},
	}
	registrations, err := Registrations()
	if err != nil || len(registrations) != len(fixtures) {
		t.Fatal("catalog and fixture entry sets differ")
	}
	registry, err := app.NewProviderRegistry(registrations)
	if err != nil {
		t.Fatal(err)
	}
	declared, err := LifecycleDescriptors()
	if err != nil || len(declared) != len(fixtures) {
		t.Fatal("static declarations and fixture entries differ")
	}
	previous := ""
	for index, fixture := range fixtures {
		registration := registrations[index]
		descriptor := registration.Descriptor
		if registration.ProviderID.String() != fixture.id || fixture.id <= previous ||
			descriptor.ProviderID != registration.ProviderID || len(descriptor.AccountKinds) != 1 ||
			descriptor.AccountKinds[0].Kind.String() != fixture.kind || len(descriptor.AccountKinds[0].Capabilities) != 0 {
			t.Fatal("descriptor and fixture identity/order/capabilities differ")
		}
		previous = fixture.id
		kind := descriptor.AccountKinds[0].Kind
		profiles, err := newBoundProfiles([]profileValues{{Provider: fixture.id, ProfileID: fixture.profile, ProfileVersion: fixture.version,
			Values: map[string][]byte{"client_id": []byte("SENTINEL_CATALOG_CLIENT_ID"), "client_secret": []byte("SENTINEL_CATALOG_CLIENT_SECRET")}}})
		if err != nil {
			t.Fatal(err)
		}
		defer profiles.Dispose()
		assemblies, err := Assemble(t.Context(), AssemblyInputs{
			Home: t.TempDir(), Profiles: profiles, RoundTripper: catalogOfflineTransport{},
			Entropy: bytes.NewReader(bytes.Repeat([]byte{5}, 96)), Clock: time.Now,
			CredentialUse: catalogUnusedCredentials{},
		})
		if err != nil || len(assemblies) != len(fixtures) {
			t.Fatal("lifecycle catalog and fixtures differ")
		}
		for _, assembly := range assemblies {
			defer assembly.Dispose()
		}
		lifecycle := assemblies[index].Registration
		if !reflect.DeepEqual(declared[index], lifecycle.Descriptor) {
			t.Fatal("static lifecycle declaration differs from assembled descriptor")
		}
		if lifecycle.ProviderID != registration.ProviderID || !reflect.DeepEqual(lifecycle.Descriptor.AccountKinds[0].Capabilities, []app.ProviderCapability{
			app.ProviderCapabilityAdd, app.ProviderCapabilityReauthenticate, app.ProviderCapabilityRefresh,
			app.ProviderCapabilityModelDiscovery, app.ProviderCapabilityExecution, app.ProviderCapabilityQuota,
		}) {
			t.Fatal("assembled descriptor and fixture capabilities differ")
		}
		if _, err := app.NewProviderRegistry([]app.ProviderRegistration{lifecycle}); err != nil {
			t.Fatal(err)
		}
		subject, _ := accounts.ParseProviderIdentityKey("SENTINEL_CATALOG_SUBJECT")
		scope, _ := accounts.ParseScopeKey(fixture.scope)
		id, err := accounts.DeriveAccountID(registration.ProviderID, kind, subject, scope)
		if err != nil {
			t.Fatal(err)
		}
		label, _ := accounts.ParseDisplayLabel("Catalog fixture")
		generation, _ := accounts.NewGeneration(1)
		at, _ := accounts.ParseTimestamp("2026-07-16T00:00:00Z")
		account := accounts.Account{ID: id, ProviderID: registration.ProviderID, Kind: kind, ScopeKey: scope,
			DisplayLabel: label, AuthenticationState: accounts.AuthenticationReady, SetupState: accounts.SetupReady,
			CredentialGeneration: generation, CreatedAt: at, UpdatedAt: at}
		credential, err := googlegemini.NewCredential(kind, subject, []byte("SENTINEL_CATALOG_REFRESH_TOKEN"))
		if err != nil {
			t.Fatal(err)
		}
		defer credential.Dispose()
		codec, err := registry.ResolveCredentialCodec(registration.ProviderID)
		if err != nil {
			t.Fatal(err)
		}
		encoded, err := codec.Encode(account, credential)
		if err != nil {
			t.Fatal("catalog codec rejected its provider fixture")
		}
		defer encoded.Dispose()
		decoded, err := lifecycle.CredentialCodec.Decode(account, encoded)
		if err != nil {
			t.Fatal("lifecycle codec rejected lightweight catalog fixture")
		}
		defer decoded.Dispose()
		if codec.Validate(account, decoded) != nil {
			t.Fatal("catalog fixture failed codec round trip")
		}
	}
	registrations[0].Descriptor.AccountKinds[0].Capabilities = []app.ProviderCapability{app.ProviderCapabilityAdd}
	fresh, err := Registrations()
	if err != nil || len(fresh[0].Descriptor.AccountKinds[0].Capabilities) != 0 {
		t.Fatal("catalog retained caller mutation")
	}
}

type catalogOfflineTransport struct{}

func (catalogOfflineTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("SENTINEL_OFFLINE")
}

type catalogUnusedCredentials struct{}

func (catalogUnusedCredentials) UseCredential(context.Context, accounts.AccountID, app.CredentialUseConsumer) error {
	return errors.New("SENTINEL_UNUSED_CREDENTIALS")
}

type catalogRoundTripperFunc func(*http.Request) (*http.Response, error)

func (fn catalogRoundTripperFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return fn(request)
}

func TestAssembleRoutesCompatibilityRejectedWithProviderID(t *testing.T) {
	t.Parallel()
	profiles, err := newBoundProfiles([]profileValues{{
		Provider:       "google-gemini",
		ProfileID:      "antigravity-personal",
		ProfileVersion: "53c9069f175f373fcaa32b2814508c0e569252b2:7f039227486c7294c3da93377c33030cef716dea",
		Values: map[string][]byte{
			"client_id":     []byte("SENTINEL_CATALOG_CLIENT_ID"),
			"client_secret": []byte("SENTINEL_CATALOG_CLIENT_SECRET"),
		},
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer profiles.Dispose()

	transport := catalogRoundTripperFunc(func(request *http.Request) (*http.Response, error) {
		if strings.Contains(request.URL.Path, "loadCodeAssist") {
			return &http.Response{
				StatusCode: http.StatusBadRequest,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"error":{"details":[{"reason":"UNSUPPORTED_CLIENT"}]}}`)),
			}, nil
		}
		return nil, errors.New("SENTINEL_UNEXPECTED_ENDPOINT")
	})

	providerID, _ := accounts.ParseProviderID("google-gemini")
	kind, _ := accounts.ParseAccountKind("personal")
	scope, _ := accounts.ParseScopeKey("personal")
	accountID, _ := accounts.ParseAccountID("acct-compat-catalog")
	label, _ := accounts.ParseDisplayLabel("Catalog compat")
	gen, _ := accounts.NewGeneration(1)
	ts, _ := accounts.ParseTimestamp("2026-11-25T12:00:00Z")
	account := accounts.Account{
		ID: accountID, ProviderID: providerID, Kind: kind, ScopeKey: scope,
		DisplayLabel: label, AuthenticationState: accounts.AuthenticationReady,
		SetupState: accounts.SetupReady, CredentialGeneration: gen,
		CreatedAt: ts, UpdatedAt: ts,
	}

	t.Run("provider-scoped callback receives ProviderID without invoking unscoped callback", func(t *testing.T) {
		var gotProviders []accounts.ProviderID
		unscopedCalls := 0
		assemblies, err := Assemble(t.Context(), AssemblyInputs{
			Home:                      t.TempDir(),
			Profiles:                  profiles,
			RoundTripper:              transport,
			Entropy:                   bytes.NewReader(bytes.Repeat([]byte{7}, 96)),
			Clock:                     func() time.Time { return time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC) },
			CredentialUse:             catalogUnusedCredentials{},
			CompatibilityRejected:     func() { unscopedCalls++ },
			CompatibilityRejectedByID: func(id accounts.ProviderID) { gotProviders = append(gotProviders, id) },
		})
		if err != nil || len(assemblies) != 1 {
			t.Fatalf("Assemble failed: len=%d err=%v", len(assemblies), err)
		}
		defer assemblies[0].Dispose()

		if _, err := assemblies[0].Registration.ModelSource.Discover(t.Context(), account, []byte("SENTINEL_ACCESS")); err == nil {
			t.Fatal("expected compatibility rejection error from Discover")
		}
		if len(gotProviders) != 1 || gotProviders[0] != providerID || unscopedCalls != 0 {
			t.Fatalf("callbacks = providers:%v unscoped:%d, want [%s]/0", gotProviders, unscopedCalls, providerID)
		}
	})

	t.Run("nil provider-scoped callback preserves legacy CompatibilityRejected", func(t *testing.T) {
		unscopedCalls := 0
		assemblies, err := Assemble(t.Context(), AssemblyInputs{
			Home:                  t.TempDir(),
			Profiles:              profiles,
			RoundTripper:          transport,
			Entropy:               bytes.NewReader(bytes.Repeat([]byte{7}, 96)),
			Clock:                 func() time.Time { return time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC) },
			CredentialUse:         catalogUnusedCredentials{},
			CompatibilityRejected: func() { unscopedCalls++ },
		})
		if err != nil || len(assemblies) != 1 {
			t.Fatalf("Assemble failed: len=%d err=%v", len(assemblies), err)
		}
		defer assemblies[0].Dispose()

		if _, err := assemblies[0].Registration.ModelSource.Discover(t.Context(), account, []byte("SENTINEL_ACCESS")); err == nil {
			t.Fatal("expected compatibility rejection error from Discover")
		}
		if unscopedCalls != 1 {
			t.Fatalf("unscopedCalls = %d, want 1", unscopedCalls)
		}
	})
}
