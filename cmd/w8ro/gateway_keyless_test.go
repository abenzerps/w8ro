package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/config"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	corecatalog "github.com/abenzerps/w8ro/internal/core/catalog"
	"github.com/abenzerps/w8ro/internal/core/models"
	"github.com/abenzerps/w8ro/internal/gateway"
	"github.com/abenzerps/w8ro/internal/providers"
	"github.com/abenzerps/w8ro/internal/providers/googlegemini"
	"github.com/abenzerps/w8ro/internal/state"
)

const gatewayKeylessOpenAIUnauthorized = "{\"error\":{\"message\":\"Gateway authorization failed for this request.\"," +
	"\"type\":\"authentication_error\",\"code\":\"gateway_unauthorized\"}}\n"

type gatewayKeylessEntropyReader struct {
	reader io.Reader
	bytes  int
}

func (counter *gatewayKeylessEntropyReader) Read(buffer []byte) (int, error) {
	read, err := counter.reader.Read(buffer)
	counter.bytes += read
	return read, err
}

func gatewayKeylessCompositionInput(
	t *testing.T,
	home string,
	transport http.RoundTripper,
	entropy io.Reader,
	serverFactory gatewayServerFactory,
) gatewayCompositionInput {
	t.Helper()
	profiles := gatewayHarnessProfiles(t)
	t.Cleanup(profiles.Dispose)
	return gatewayCompositionInput{
		ctx:                       context.Background(),
		home:                      home,
		profiles:                  profiles,
		roundTripper:              transport,
		entropy:                   entropy,
		clock:                     time.Now,
		serverFactory:             serverFactory,
		clientPresentationFactory: providers.Assemble,
	}
}

func startGatewayKeylessServe(
	t *testing.T,
	runtime *gatewayServeRuntime,
	listener *gatewayHarnessListener,
) (*http.Client, string, func()) {
	t.Helper()
	serveCtx, cancel := context.WithCancel(context.Background())
	serveResult := make(chan error, 1)
	go func() {
		serveResult <- runtime.Serve(serveCtx)
	}()

	var once sync.Once
	stop := func() {
		once.Do(func() {
			cancel()
			select {
			case err := <-serveResult:
				if err != nil {
					t.Errorf("gateway serve result = %v", err)
				}
			case <-time.After(8 * time.Second):
				t.Error("gateway serve cleanup did not join")
			}
		})
	}
	t.Cleanup(stop)

	client := &http.Client{Timeout: 3 * time.Second}
	address := listener.waitAddress(t)
	waitForGatewayReady(t, client, address)
	return client, address, stop
}

func assertGatewayKeylessModelIDs(t *testing.T, body string, want ...string) {
	t.Helper()
	var modelList struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(body), &modelList); err != nil {
		t.Fatalf("model list body = %q: %v", body, err)
	}
	got := make([]string, 0, len(modelList.Data))
	for _, entry := range modelList.Data {
		got = append(got, entry.ID)
	}
	sort.Strings(got)
	sorted := append([]string(nil), want...)
	sort.Strings(sorted)
	if len(got) != len(sorted) {
		t.Fatalf("model ids = %v, want %v", got, sorted)
	}
	for index := range sorted {
		if got[index] != sorted[index] {
			t.Fatalf("model ids = %v, want %v", got, sorted)
		}
	}
}

func gatewayKeylessControlAccountID(t *testing.T) string {
	t.Helper()
	providerID, err := accounts.ParseProviderID("google-gemini")
	if err != nil {
		t.Fatal(err)
	}
	kind, err := accounts.ParseAccountKind("personal")
	if err != nil {
		t.Fatal(err)
	}
	scope, err := accounts.ParseScopeKey("personal")
	if err != nil {
		t.Fatal(err)
	}
	identity, err := accounts.ParseProviderIdentityKey("keyless-absent-state-subject")
	if err != nil {
		t.Fatal(err)
	}
	accountID, err := accounts.DeriveAccountID(providerID, kind, identity, scope)
	if err != nil {
		t.Fatal(err)
	}
	return accountID.String()
}

func gatewayKeylessStateRepository(t *testing.T, home string) *state.Repository {
	t.Helper()
	registration, err := googlegemini.NewRegistration()
	if err != nil {
		t.Fatal(err)
	}
	registry := validatedProviderRegistry([]app.ProviderRegistration{registration})
	repository, err := composeStateRepository(home, registry)
	if err != nil {
		t.Fatal(err)
	}
	return repository
}

func gatewayKeylessStateLoad(
	t *testing.T,
	repository app.StateRepository,
) app.StateSnapshot {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	snapshot, err := repository.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return snapshot
}

func gatewayKeylessStateCommit(
	t *testing.T,
	repository app.StateRepository,
	request app.CommitRequest,
) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	result, err := repository.Commit(ctx, request)
	if err != nil {
		t.Fatal(err)
	}
	disposeGatewayStateSnapshot(&result.Snapshot)
}

func seedGatewayKeylessPlatformKey(t *testing.T, home string, key []byte) {
	t.Helper()
	platformIDs, err := registeredGatewayPlatformIDs()
	if err != nil || len(platformIDs) == 0 {
		t.Fatalf("registered gateway platforms = %v/%d", err, len(platformIDs))
	}
	platformID := platformIDs[0]
	repository := gatewayKeylessStateRepository(t, home)
	snapshot := gatewayKeylessStateLoad(t, repository)
	defer disposeGatewayStateSnapshot(&snapshot)
	for _, credential := range snapshot.PlatformCredentials {
		if credential.PlatformID == platformID {
			t.Fatal("platform key already configured")
		}
	}
	generation, err := accounts.NewGeneration(1)
	if err != nil {
		t.Fatal(err)
	}
	gatewayKey, err := app.NewPlatformGatewayKey(key)
	if err != nil {
		t.Fatal(err)
	}
	defer gatewayKey.Dispose()
	gatewayKeylessStateCommit(t, repository, app.CommitRequest{
		ExpectedRevision: snapshot.Revision,
		Accounts:         snapshot.Accounts,
		PlatformCredentials: []app.PlatformCredential{{
			PlatformID: platformID,
			GatewayKey: gatewayKey,
			Generation: generation,
		}},
		PlatformGenerationPreconditions: []app.PlatformGenerationPrecondition{{
			PlatformID:       platformID,
			ExpectedPresence: false,
		}},
	})
}

func removeGatewayKeylessPlatformKey(t *testing.T, home string) {
	t.Helper()
	repository := gatewayKeylessStateRepository(t, home)
	snapshot := gatewayKeylessStateLoad(t, repository)
	defer disposeGatewayStateSnapshot(&snapshot)
	if len(snapshot.PlatformCredentials) != 1 {
		t.Fatalf("platform credentials = %d, want 1", len(snapshot.PlatformCredentials))
	}
	credential := snapshot.PlatformCredentials[0]
	generation := credential.Generation
	gatewayKeylessStateCommit(t, repository, app.CommitRequest{
		ExpectedRevision: snapshot.Revision,
		Accounts:         snapshot.Accounts,
		PlatformGenerationPreconditions: []app.PlatformGenerationPrecondition{{
			PlatformID:         credential.PlatformID,
			ExpectedPresence:   true,
			ExpectedGeneration: &generation,
		}},
	})
}

func setGatewayKeylessAccountState(
	t *testing.T,
	home string,
	ownerAccount accounts.Account,
	updatedAtValue string,
	inactive bool,
) {
	t.Helper()
	repository := gatewayKeylessStateRepository(t, home)
	snapshot := gatewayKeylessStateLoad(t, repository)
	defer disposeGatewayStateSnapshot(&snapshot)
	updatedAt, err := accounts.ParseTimestamp(updatedAtValue)
	if err != nil {
		t.Fatal(err)
	}
	updated := false
	for index := range snapshot.Accounts {
		if snapshot.Accounts[index].Account.ID != ownerAccount.ID {
			continue
		}
		if snapshot.Accounts[index].Account.ManualInactive == inactive {
			t.Fatal("account already holds the requested state")
		}
		snapshot.Accounts[index].Account.ManualInactive = inactive
		snapshot.Accounts[index].Account.UpdatedAt = updatedAt
		updated = true
	}
	if !updated {
		t.Fatal("owner account not present in durable state")
	}
	generation := ownerAccount.CredentialGeneration
	gatewayKeylessStateCommit(t, repository, app.CommitRequest{
		ExpectedRevision:    snapshot.Revision,
		Accounts:            snapshot.Accounts,
		PlatformCredentials: snapshot.PlatformCredentials,
		AccountGenerationPreconditions: []app.AccountGenerationPrecondition{{
			AccountID:          ownerAccount.ID,
			ExpectedPresence:   true,
			ExpectedGeneration: &generation,
		}},
	})
}

func updateGatewayKeylessCatalogHosts(
	t *testing.T,
	home string,
	ownerAccount accounts.Account,
	fetchedAtValue string,
	hostValues []string,
) {
	t.Helper()
	stateRepository := gatewayKeylessStateRepository(t, home)
	catalogRepository, _, err := composeGatewayRepositories(home, stateRepository)
	if err != nil {
		t.Fatal(err)
	}
	registration, err := googlegemini.NewRegistration()
	if err != nil {
		t.Fatal(err)
	}
	owner, err := corecatalog.NewOwner(
		ownerAccount.ProviderID,
		ownerAccount.ID,
		ownerAccount.Kind,
		ownerAccount.ScopeKey,
	)
	if err != nil {
		t.Fatal(err)
	}
	variantsInput := make([]models.ServingVariant, 0, len(hostValues))
	for _, hostValue := range hostValues {
		variantsInput = append(variantsInput, gatewayHarnessVariant(t, hostValue))
	}
	variants, err := models.NewServingVariants(variantsInput)
	if err != nil {
		t.Fatal(err)
	}
	fetchedAt, err := accounts.ParseTimestamp(fetchedAtValue)
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := corecatalog.NewSnapshot(
		owner,
		ownerAccount.CredentialGeneration,
		fetchedAt,
		models.FreshnessFresh,
		variants,
	)
	if err != nil {
		t.Fatal(err)
	}
	transition, err := app.NewCatalogAuthoritativeDiscoveryTransition(
		registration.ModelCatalogSemanticRevision,
	)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	current, err := catalogRepository.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	generation := ownerAccount.CredentialGeneration
	if _, err := catalogRepository.Commit(ctx, app.CatalogCommitRequest{
		ExpectedRevision: current.Revision,
		Snapshot:         snapshot,
		OwnerPreconditions: []app.CatalogOwnerPrecondition{{
			Owner:              owner,
			ExpectedPresence:   true,
			ExpectedGeneration: &generation,
		}},
		Provenance: transition,
	}); err != nil {
		t.Fatal(err)
	}
}

func gatewayHarnessVariant(t testing.TB, hostValue string) models.ServingVariant {
	t.Helper()
	host, err := models.ParseHostModelID(hostValue)
	if err != nil {
		t.Fatal(err)
	}
	providerModel, err := models.ParseProviderModelID(hostValue)
	if err != nil {
		t.Fatal(err)
	}
	upstream, err := models.ParseUpstreamExecutionModelID(hostValue)
	if err != nil {
		t.Fatal(err)
	}
	family, err := models.ParseFamilyID("gemini")
	if err != nil {
		t.Fatal(err)
	}
	display, err := models.ParseDisplayName("Gemini Harness")
	if err != nil {
		t.Fatal(err)
	}
	variant, err := models.NewServingVariant(models.ServingVariantInput{
		HostModelID:              host,
		ProviderModelID:          providerModel,
		UpstreamExecutionModelID: upstream,
		FamilyID:                 family,
		DisplayName:              display,
		Capabilities: []models.Capability{
			models.CapabilityText,
			models.CapabilityThinking,
		},
		ContextTokenLimit: models.AbsentTokenLimit(),
		OutputTokenLimit:  models.AbsentTokenLimit(),
		Freshness:         models.FreshnessFresh,
	})
	if err != nil {
		t.Fatal(err)
	}
	return variant
}

func TestGatewayCompositionKeylessAbsentStateStartsAndFailsClosed(t *testing.T) {
	home := gatewayHarnessHome(t)
	stateRoot := filepath.Join(home, config.StateDirName)
	transport := &gatewayHarnessRoundTripper{}
	entropy := &gatewayKeylessEntropyReader{
		reader: strings.NewReader(strings.Repeat("K", 4096)),
	}
	listenerHarness := newGatewayHarnessListener()
	runtime, err := composeGatewayServe(gatewayKeylessCompositionInput(
		t,
		home,
		transport,
		entropy,
		listenerHarness.newServer,
	))
	if err != nil {
		t.Fatalf("keyless absent-state composition failed: %v", err)
	}
	client, address, stop := startGatewayKeylessServe(t, runtime, listenerHarness)

	controlAccountID := gatewayKeylessControlAccountID(t)
	for _, test := range []struct {
		name   string
		method string
		path   string
		body   string
		key    string
		want   string
	}{
		{
			name: "models without authorization", method: http.MethodGet, path: "/v1/models",
			want: gatewayKeylessOpenAIUnauthorized,
		},
		{
			name: "models with sentinel key", method: http.MethodGet, path: "/v1/models",
			key: gatewayHarnessKey, want: gatewayKeylessOpenAIUnauthorized,
		},
		{
			name: "chat", method: http.MethodPost, path: "/v1/chat/completions",
			body: `{"model":"` + gatewayHarnessHostModel + `","messages":[{"role":"user",` +
				`"content":"hello"}],"stream":false}`,
			key: gatewayHarnessKey, want: gatewayKeylessOpenAIUnauthorized,
		},
		{
			name: "internal control", method: http.MethodPut, path: "/internal/v1/active-account",
			body: `{"account_id":"` + controlAccountID + `"}`,
			key:  gatewayHarnessKey,
			want: "{\"error\":\"gateway_unauthorized\"}\n",
		},
		{
			name: "execution observations", method: http.MethodGet,
			path: "/internal/v1/execution-observations",
			key:  gatewayHarnessKey,
			want: "{\"error\":\"gateway_unauthorized\"}\n",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			status, body := gatewayHarnessRequestWithStatus(
				t,
				client,
				address,
				test.method,
				test.path,
				test.body,
				test.key,
			)
			if status != http.StatusUnauthorized || body != test.want {
				t.Fatalf("keyless result = %d/%q, want 401/%q", status, body, test.want)
			}
		})
	}

	transport.mu.Lock()
	tokenCalls, projectCalls, executionCalls :=
		transport.tokenCalls, transport.projectCalls, transport.executionCalls
	transport.mu.Unlock()
	if tokenCalls != 0 || projectCalls != 0 || executionCalls != 0 {
		t.Fatalf(
			"keyless absent-state serving performed upstream work: token=%d project=%d execution=%d",
			tokenCalls,
			projectCalls,
			executionCalls,
		)
	}
	if entropy.bytes != 0 {
		t.Fatalf("keyless absent-state startup consumed %d entropy bytes", entropy.bytes)
	}
	if _, statErr := os.Lstat(stateRoot); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("keyless absent-state startup created durable state: %v", statErr)
	}

	stop()
}

func TestGatewayCompositionKeylessExistingStateTracksKeyAndCatalogChangesWithoutRestart(
	t *testing.T,
) {
	home := gatewayHarnessHome(t)
	account := seedGatewayHarnessStateAndCatalog(t, home, false)
	updateGatewayKeylessCatalogHosts(
		t,
		home,
		account,
		time.Now().UTC().Format(time.RFC3339Nano),
		[]string{gatewayHarnessHostModel},
	)
	transport := &gatewayHarnessRoundTripper{}
	listenerHarness := newGatewayHarnessListener()
	runtime, err := composeGatewayServe(gatewayKeylessCompositionInput(
		t,
		home,
		transport,
		strings.NewReader(strings.Repeat("L", 4096)),
		listenerHarness.newServer,
	))
	if err != nil {
		t.Fatalf("keyless existing-state composition failed: %v", err)
	}
	client, address, stop := startGatewayKeylessServe(t, runtime, listenerHarness)

	models := func(key string) (int, string) {
		t.Helper()
		return gatewayHarnessRequestWithStatus(
			t,
			client,
			address,
			http.MethodGet,
			"/v1/models",
			"",
			key,
		)
	}

	status, body := models(gatewayHarnessKey)
	if status != http.StatusUnauthorized || body != gatewayKeylessOpenAIUnauthorized {
		t.Fatalf("keyless existing-state models = %d/%q", status, body)
	}

	seedGatewayKeylessPlatformKey(t, home, []byte(gatewayHarnessKey))
	status, body = models(gatewayHarnessKey)
	if status != http.StatusOK {
		t.Fatalf("configured-key models = %d/%q", status, body)
	}
	assertGatewayKeylessModelIDs(t, body, gatewayHarnessHostModel)

	status, body = models("SENTINEL_WRONG_KEYLESS_GATEWAY_KEY")
	if status != http.StatusUnauthorized || body != gatewayKeylessOpenAIUnauthorized {
		t.Fatalf("wrong-key models = %d/%q", status, body)
	}

	updateGatewayKeylessCatalogHosts(
		t,
		home,
		account,
		time.Now().UTC().Format(time.RFC3339Nano),
		[]string{gatewayHarnessHostModel, "gemini-harness-two"},
	)
	status, body = models(gatewayHarnessKey)
	if status != http.StatusOK {
		t.Fatalf("updated-catalog models = %d/%q", status, body)
	}
	assertGatewayKeylessModelIDs(t, body, gatewayHarnessHostModel, "gemini-harness-two")

	setGatewayKeylessAccountState(t, home, account, "2026-07-27T13:00:00Z", true)
	status, body = models(gatewayHarnessKey)
	if status != http.StatusOK {
		t.Fatalf("inactive-account models = %d/%q", status, body)
	}
	assertGatewayKeylessModelIDs(t, body)

	setGatewayKeylessAccountState(t, home, account, "2026-07-27T14:00:00Z", false)
	status, body = models(gatewayHarnessKey)
	if status != http.StatusOK {
		t.Fatalf("reactivated-account models = %d/%q", status, body)
	}
	assertGatewayKeylessModelIDs(t, body, gatewayHarnessHostModel, "gemini-harness-two")

	removeGatewayKeylessPlatformKey(t, home)
	status, body = models(gatewayHarnessKey)
	if status != http.StatusUnauthorized || body != gatewayKeylessOpenAIUnauthorized {
		t.Fatalf("removed-key models = %d/%q", status, body)
	}

	transport.mu.Lock()
	tokenCalls, projectCalls, executionCalls :=
		transport.tokenCalls, transport.projectCalls, transport.executionCalls
	transport.mu.Unlock()
	if tokenCalls != 0 || projectCalls != 0 || executionCalls != 0 {
		t.Fatalf(
			"keyless existing-state serving performed upstream work: token=%d project=%d execution=%d",
			tokenCalls,
			projectCalls,
			executionCalls,
		)
	}

	stop()
}

func TestGatewayCompositionProductionProfileAndClientPresentationComposeHermetically(
	t *testing.T,
) {
	home := gatewayHarnessHome(t)
	stateRoot := filepath.Join(home, config.StateDirName)
	profiles := gatewayHarnessProfiles(t)
	defer profiles.Dispose()
	input := productionGatewayCompositionInput(context.Background(), home, profiles)
	if input.serverFactory == nil ||
		reflect.ValueOf(input.serverFactory).Pointer() != reflect.ValueOf(productionGatewayServerFactory).Pointer() {
		t.Fatal("production input did not bind production server factory")
	}
	if input.clientPresentationFactory == nil ||
		reflect.ValueOf(input.clientPresentationFactory).Pointer() != reflect.ValueOf(providers.Assemble).Pointer() {
		t.Fatal("production input did not bind providers.Assemble")
	}
	runtime, err := composeGatewayServe(input)
	if err != nil {
		t.Fatalf("production-shaped empty-state composition failed: %v", err)
	}
	if runtime == nil || len(runtime.clientPresentations) == 0 ||
		runtime.clientPresentationLifecycle == nil {
		t.Fatal("production-shaped composition lost the client-presentation path")
	}
	runtime.dispose()
	if _, statErr := os.Lstat(stateRoot); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("production-shaped empty-state composition created durable state: %v", statErr)
	}
}

func TestGatewayCompositionClientPresentationFirstCycleIsHermetic(t *testing.T) {
	home := gatewayHarnessHome(t)
	stateRoot := filepath.Join(home, config.StateDirName)
	providerTransport := &gatewayHarnessRoundTripper{}
	entropy := &gatewayKeylessEntropyReader{
		reader: strings.NewReader(strings.Repeat("N", 4096)),
	}
	var manifestFetches atomic.Int64
	fetched := make(chan struct{}, 1)
	manifestTransport := activationRoundTripperFunc(func(*http.Request) (*http.Response, error) {
		manifestFetches.Add(1)
		select {
		case fetched <- struct{}{}:
		default:
		}
		return nil, errors.New("SENTINEL_MANIFEST_FETCH_DENIED")
	})
	listenerHarness := newGatewayHarnessListener()
	input := gatewayKeylessCompositionInput(
		t,
		home,
		providerTransport,
		entropy,
		listenerHarness.newServer,
	)
	input.clientPresentation = true
	input.manifestRoundTripper = manifestTransport
	input.clientPresentationWaitFn = waitGatewayClientPresentationInterval
	runtime, err := composeGatewayServe(input)
	if err != nil {
		t.Fatalf("client-presentation composition failed: %v", err)
	}
	_, _, stop := startGatewayKeylessServe(t, runtime, listenerHarness)

	select {
	case <-fetched:
	case <-time.After(3 * time.Second):
		t.Fatal("first client-presentation reconciliation cycle did not run")
	}
	if manifestFetches.Load() != 1 {
		t.Fatalf("manifest fetches before the hourly interval = %d, want 1", manifestFetches.Load())
	}

	providerTransport.mu.Lock()
	tokenCalls, projectCalls, executionCalls :=
		providerTransport.tokenCalls, providerTransport.projectCalls, providerTransport.executionCalls
	providerTransport.mu.Unlock()
	if tokenCalls != 0 || projectCalls != 0 || executionCalls != 0 {
		t.Fatalf(
			"empty-state presentation lifecycle performed provider work: token=%d project=%d execution=%d",
			tokenCalls,
			projectCalls,
			executionCalls,
		)
	}
	if entropy.bytes != 0 {
		t.Fatalf("empty-state presentation lifecycle consumed %d entropy bytes", entropy.bytes)
	}
	if _, statErr := os.Lstat(stateRoot); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("empty-state presentation lifecycle created durable state: %v", statErr)
	}

	stop()
	if manifestFetches.Load() != 1 {
		t.Fatalf("manifest fetches after serve join = %d, want 1", manifestFetches.Load())
	}
}

func TestGatewayCompositionClientPresentationCycleDrivesCoordinatorRefresh(t *testing.T) {
	home := gatewayHarnessHome(t)
	account := seedGatewayHarnessStateAndCatalog(t, home, false)
	updateGatewayKeylessCatalogHosts(
		t,
		home,
		account,
		time.Now().UTC().Format(time.RFC3339Nano),
		[]string{gatewayHarnessHostModel},
	)
	var tokenCalls, projectCalls, modelCalls, quotaCalls, unexpectedCalls atomic.Int64
	providerTransport := activationRoundTripperFunc(func(
		request *http.Request,
	) (*http.Response, error) {
		switch {
		case strings.Contains(request.URL.Host, "oauth2.googleapis.com"):
			tokenCalls.Add(1)
			return gatewayHarnessResponse(
				http.StatusOK,
				`{"access_token":"SENTINEL_KEYLESS_REFRESH_ACCESS_TOKEN",`+
					`"token_type":"Bearer","expires_in":3600}`,
				"application/json",
			), nil
		case strings.Contains(request.URL.Path, "loadCodeAssist"):
			projectCalls.Add(1)
			return gatewayHarnessResponse(
				http.StatusOK,
				`{"cloudaicompanionProject":"sentinel-keyless-project"}`,
				"application/json",
			), nil
		case strings.Contains(request.URL.Path, "fetchAvailableModels"):
			modelCalls.Add(1)
			return gatewayHarnessResponse(
				http.StatusOK,
				`{"models":{"gemini-keyless-refresh":{`+
					`"displayName":"Gemini Keyless Refresh"}},`+
					`"agentModelSorts":[{"groups":[{`+
					`"modelIds":["gemini-keyless-refresh"]}]}]}`,
				"application/json",
			), nil
		case strings.Contains(request.URL.Path, "retrieveUserQuotaSummary"):
			quotaCalls.Add(1)
			return gatewayHarnessResponse(http.StatusOK, `{"groups":[]}`, "application/json"), nil
		default:
			unexpectedCalls.Add(1)
			return nil, errors.New("unexpected endpoint")
		}
	})
	var manifestFetches atomic.Int64
	manifestTransport := activationRoundTripperFunc(func(*http.Request) (*http.Response, error) {
		manifestFetches.Add(1)
		return nil, errors.New("SENTINEL_MANIFEST_FETCH_DENIED")
	})
	listenerHarness := newGatewayHarnessListener()
	input := gatewayKeylessCompositionInput(
		t,
		home,
		providerTransport,
		strings.NewReader(strings.Repeat("P", 4096)),
		listenerHarness.newServer,
	)
	input.clientPresentation = true
	input.manifestRoundTripper = manifestTransport
	input.clientPresentationWaitFn = waitGatewayClientPresentationInterval
	runtime, err := composeGatewayServe(input)
	if err != nil {
		t.Fatalf("client-presentation composition failed: %v", err)
	}
	defer runtime.dispose()
	lifecycle := runtime.clientPresentationLifecycle
	if lifecycle == nil {
		t.Fatal("client-presentation lifecycle was not composed")
	}
	if tokenCalls.Load() != 0 || projectCalls.Load() != 0 || modelCalls.Load() != 0 ||
		unexpectedCalls.Load() != 0 {
		t.Fatal("composition performed provider work before any cycle")
	}

	lifecycle.providers[0].pendingRevision = 1
	lifecycle.cycle(context.Background())

	if tokenCalls.Load() != 1 || projectCalls.Load() != 1 || modelCalls.Load() != 1 || quotaCalls.Load() != 1 ||
		unexpectedCalls.Load() != 0 {
		t.Fatalf(
			"presentation-triggered refresh calls = token:%d project:%d model:%d unexpected:%d",
			tokenCalls.Load(),
			projectCalls.Load(),
			modelCalls.Load(),
			unexpectedCalls.Load(),
		)
	}
	if manifestFetches.Load() != 1 {
		t.Fatalf("cycle manifest fetches = %d, want 1", manifestFetches.Load())
	}
	if lifecycle.providers[0].pendingRevision != 0 || lifecycle.providers[0].reconciledRevision != 1 {
		t.Fatalf(
			"reconciled revision state = pending:%d reconciled:%d",
			lifecycle.providers[0].pendingRevision,
			lifecycle.providers[0].reconciledRevision,
		)
	}

	owner, err := corecatalog.NewOwner(
		account.ProviderID,
		account.ID,
		account.Kind,
		account.ScopeKey,
	)
	if err != nil {
		t.Fatal(err)
	}
	stateRepository := gatewayKeylessStateRepository(t, home)
	catalogRepository, _, err := composeGatewayRepositories(home, stateRepository)
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := catalogRepository.Load(context.Background())
	if err != nil || snapshot.Validate() != nil {
		t.Fatalf("refreshed catalog = %v", err)
	}
	ownerSnapshot, found, err := snapshot.Catalog.Get(owner)
	if err != nil || !found {
		t.Fatal("presentation-triggered refresh did not commit the owner snapshot")
	}
	hosts := make([]string, 0, len(ownerSnapshot.Variants().Values()))
	for _, variant := range ownerSnapshot.Variants().Values() {
		hosts = append(hosts, variant.HostModelID().String())
	}
	if len(hosts) != 1 || hosts[0] != "gemini-keyless-refresh" {
		t.Fatalf("presentation-triggered refresh hosts = %v", hosts)
	}
}

func TestGatewayCompositionRejectsMissingManifestTransportWhenPresentationEnabled(t *testing.T) {
	home := gatewayHarnessHome(t)
	var typedNilTransport activationRoundTripperFunc
	for _, tc := range []struct {
		name      string
		transport http.RoundTripper
	}{
		{name: "nil"},
		{name: "typed_nil", transport: typedNilTransport},
	} {
		t.Run(tc.name, func(t *testing.T) {
			listenerHarness := newGatewayHarnessListener()
			input := gatewayKeylessCompositionInput(
				t,
				home,
				&gatewayHarnessRoundTripper{},
				strings.NewReader(strings.Repeat("M", 4096)),
				listenerHarness.newServer,
			)
			input.clientPresentation = true
			input.manifestRoundTripper = tc.transport
			runtime, err := composeGatewayServe(input)
			if runtime != nil || !errors.Is(err, errGatewayComposition) {
				if runtime != nil {
					runtime.dispose()
				}
				t.Fatalf("composeGatewayServe(%s manifest transport) = (%v, %v), want nil/errGatewayComposition", tc.name, runtime, err)
			}
		})
	}
}

type gatewayKeylessCredentialProvider struct {
	slots           int
	keys            [][]byte
	mgmtKey         []byte
	returnZeroCreds bool
	err             error
	lastCreds       gateway.GatewayCredentials
}

func (provider *gatewayKeylessCredentialProvider) GatewayKeySlots() int {
	return provider.slots
}

func (provider *gatewayKeylessCredentialProvider) CurrentGatewayCredentials(
	context.Context,
) (gateway.GatewayCredentials, error) {
	if provider.returnZeroCreds {
		provider.lastCreds = gateway.GatewayCredentials{}
		return gateway.GatewayCredentials{}, provider.err
	}
	if provider.err != nil {
		provider.lastCreds = gateway.GatewayCredentials{}
		return gateway.GatewayCredentials{}, provider.err
	}
	mgmt := provider.mgmtKey
	if mgmt == nil {
		mgmt = bytes.Repeat([]byte{0x5a}, 32)
	}
	creds, err := gateway.NewGatewayCredentials(provider.keys, nil, mgmt)
	if err != nil {
		provider.lastCreds = gateway.GatewayCredentials{}
		return gateway.GatewayCredentials{}, err
	}
	provider.lastCreds = creds
	return creds, nil
}

func TestValidateGatewayCompositionPreservesKeyProviderBoundary(t *testing.T) {
	home := gatewayHarnessHome(t)
	stateRepository := gatewayKeylessStateRepository(t, home)
	catalogRepository, quotaRepository, err := composeGatewayRepositories(home, stateRepository)
	if err != nil {
		t.Fatal(err)
	}
	const slots = 2
	for _, test := range []struct {
		name          string
		prepare       func(*gatewayKeylessCredentialProvider)
		wantError     bool
		expectDispose bool
	}{
		{
			name: "absent state with ErrCredentialsUninitialized and positive slots succeeds",
			prepare: func(provider *gatewayKeylessCredentialProvider) {
				provider.err = gateway.ErrCredentialsUninitialized
			},
		},
		{
			name: "absent state with ErrCredentialsUninitialized and zero slots fails closed",
			prepare: func(provider *gatewayKeylessCredentialProvider) {
				provider.slots = 0
				provider.err = gateway.ErrCredentialsUninitialized
			},
			wantError: true,
		},
		{
			name: "absent state with ErrCredentialsUninitialized and negative slots fails closed",
			prepare: func(provider *gatewayKeylessCredentialProvider) {
				provider.slots = -1
				provider.err = gateway.ErrCredentialsUninitialized
			},
			wantError: true,
		},
		{
			name: "absent state with ErrCredentialsUninitialized and oversized slots fails closed",
			prepare: func(provider *gatewayKeylessCredentialProvider) {
				provider.slots = maxGatewayCredentialSlots + 1
				provider.err = gateway.ErrCredentialsUninitialized
			},
			wantError: true,
		},
		{
			name:          "absent platform keys are a valid serving state",
			prepare:       func(*gatewayKeylessCredentialProvider) {},
			expectDispose: true,
		},
		{
			name: "configured platform key remains valid",
			prepare: func(provider *gatewayKeylessCredentialProvider) {
				provider.keys[0] = []byte("SENTINEL_BOUNDARY_GATEWAY_KEY")
			},
			expectDispose: true,
		},
		{
			name: "invalid zero credentials fail closed",
			prepare: func(provider *gatewayKeylessCredentialProvider) {
				provider.returnZeroCreds = true
			},
			wantError: true,
		},
		{
			name: "key provider failure still fails closed",
			prepare: func(provider *gatewayKeylessCredentialProvider) {
				provider.err = errors.New("SENTINEL_KEY_PROVIDER_FAILURE")
			},
			wantError: true,
		},
		{
			name: "slot width mismatch still fails closed",
			prepare: func(provider *gatewayKeylessCredentialProvider) {
				provider.keys = make([][]byte, slots-1)
			},
			wantError:     true,
			expectDispose: true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			provider := &gatewayKeylessCredentialProvider{slots: slots, keys: make([][]byte, slots)}
			test.prepare(provider)
			err := validateGatewayComposition(
				context.Background(),
				stateRepository,
				catalogRepository,
				quotaRepository,
				provider,
			)
			if test.expectDispose && !errors.Is(provider.lastCreds.Validate(), gateway.ErrCredentialsDisposed) {
				t.Fatalf("validateGatewayComposition did not dispose credentials: validate=%v", provider.lastCreds.Validate())
			}
			if test.wantError {
				if !errors.Is(err, errGatewayComposition) {
					t.Fatalf("error = %v, want %v", err, errGatewayComposition)
				}
				return
			}
			if err != nil {
				t.Fatalf("error = %v", err)
			}
		})
	}

	platformIDs, err := registeredGatewayPlatformIDs()
	if err != nil {
		t.Fatal(err)
	}
	v1Fixtures := []gatewayKeyFixture{{
		platformID: platformIDs[0],
		key:        []byte("SENTINEL_V1_COMPOSITION_GATEWAY_KEY"),
	}}

	t.Run("valid v1 state passes with real adapter", func(t *testing.T) {
		v1Repo := &gatewayKeyRepository{
			load: func() app.StateSnapshot {
				snap := gatewayKeySnapshot(t, v1Fixtures)
				snap.SchemaVersion = 1
				snap.ManagementCredential.Dispose()
				snap.ManagementCredential = nil
				return snap
			},
		}
		adapter := &gatewayStateCatalogAdapter{state: v1Repo, platformIDs: platformIDs}
		if err := validateGatewayComposition(context.Background(), v1Repo, catalogRepository, quotaRepository, adapter); err != nil {
			t.Fatalf("valid v1 composition error = %v", err)
		}
	})

	t.Run("corrupt v1 duplicate platform fails closed with real adapter", func(t *testing.T) {
		v1DupRepo := &gatewayKeyRepository{
			load: func() app.StateSnapshot {
				snap := gatewayKeySnapshot(t, append(append([]gatewayKeyFixture(nil), v1Fixtures...), gatewayKeyFixture{
					platformID: platformIDs[0],
					key:        []byte("SENTINEL_V1_DUP_COMPOSITION_KEY"),
				}))
				snap.SchemaVersion = 1
				snap.ManagementCredential.Dispose()
				snap.ManagementCredential = nil
				return snap
			},
		}
		adapter := &gatewayStateCatalogAdapter{state: v1DupRepo, platformIDs: platformIDs}
		if err := validateGatewayComposition(context.Background(), v1DupRepo, catalogRepository, quotaRepository, adapter); !errors.Is(err, errGatewayComposition) {
			t.Fatalf("corrupt v1 composition error = %v, want errGatewayComposition", err)
		}
	})

	t.Run("v2 state with empty platform credentials passes and rejects uninitialized seam", func(t *testing.T) {
		v2EmptyRepo := &gatewayKeyRepository{
			load: func() app.StateSnapshot { return gatewayKeySnapshot(t, nil) },
		}
		adapter := &gatewayStateCatalogAdapter{state: v2EmptyRepo, platformIDs: platformIDs}
		if err := validateGatewayComposition(context.Background(), v2EmptyRepo, catalogRepository, quotaRepository, adapter); err != nil {
			t.Fatalf("valid v2 empty platform composition error = %v", err)
		}
		uninitSeam := &gatewayKeylessCredentialProvider{slots: slots, err: gateway.ErrCredentialsUninitialized}
		if err := validateGatewayComposition(context.Background(), v2EmptyRepo, catalogRepository, quotaRepository, uninitSeam); !errors.Is(err, errGatewayComposition) {
			t.Fatalf("v2 state with ErrCredentialsUninitialized seam = %v, want errGatewayComposition", err)
		}
	})

	t.Run("corrupt v2 nil management credential fails closed", func(t *testing.T) {
		corruptV2Repo := &gatewayKeyRepository{
			load: func() app.StateSnapshot {
				snap := gatewayKeySnapshot(t, nil)
				snap.ManagementCredential.Dispose()
				snap.ManagementCredential = nil
				return snap
			},
		}
		adapter := &gatewayStateCatalogAdapter{state: corruptV2Repo, platformIDs: platformIDs}
		if err := validateGatewayComposition(context.Background(), corruptV2Repo, catalogRepository, quotaRepository, adapter); !errors.Is(err, errGatewayComposition) {
			t.Fatalf("corrupt v2 composition error = %v, want errGatewayComposition", err)
		}
	})
}
