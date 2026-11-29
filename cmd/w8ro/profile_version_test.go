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
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/config"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	corecatalog "github.com/abenzerps/w8ro/internal/core/catalog"
	"github.com/abenzerps/w8ro/internal/core/models"
	corerouter "github.com/abenzerps/w8ro/internal/core/router"
	"github.com/abenzerps/w8ro/internal/providers"
	"github.com/abenzerps/w8ro/internal/providers/googlegemini"
	"github.com/abenzerps/w8ro/internal/state"
)

const oldProfileLabel = "sentinel-profile:older-v0"

func olderProfileFixture(t *testing.T) (string, accounts.Account, accounts.Account, *state.Repository) {
	t.Helper()
	return olderProfileFixtureWithCurrentCatalogTime(t, time.Time{})
}

func olderProfileFixtureWithCurrentCatalogTime(t *testing.T, currentCatalogTime time.Time) (string, accounts.Account, accounts.Account, *state.Repository) {
	t.Helper()
	home := gatewayHarnessHome(t)
	older := seedGatewayHarnessStateAndCatalog(t, home, true)
	path := filepath.Join(home, config.StateDirName, config.StateFileName)
	raw := readProfileFixtureState(t, home)
	if bytes.Count(raw, []byte(gatewayHarnessProfile)) != 1 {
		t.Fatal("expected exactly one active fixture label")
	}
	raw = bytes.Replace(raw, []byte(gatewayHarnessProfile), []byte(oldProfileLabel), 1)
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	registry := composeProviderRegistry()
	repository, err := composeStateRepository(home, registry)
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := repository.Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer snapshot.Dispose()
	current := older
	identity, _ := accounts.ParseProviderIdentityKey("sentinel-current-subject")
	current.ID, _ = accounts.DeriveAccountID(current.ProviderID, current.Kind, identity, current.ScopeKey)
	current.DisplayLabel, _ = accounts.ParseDisplayLabel("Sentinel Current")
	credential, err := googlegemini.NewCredential(current.Kind, identity, []byte("SENTINEL_CURRENT_REFRESH"))
	if err != nil {
		t.Fatal(err)
	}
	defer credential.Dispose()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	result, err := repository.Commit(ctx, app.CommitRequest{
		ExpectedRevision:               snapshot.Revision,
		Accounts:                       append(snapshot.Accounts, app.StateAccount{Account: current, Credential: credential}),
		PlatformCredentials:            snapshot.PlatformCredentials,
		AccountGenerationPreconditions: []app.AccountGenerationPrecondition{{AccountID: current.ID, ExpectedPresence: false}},
	})
	result.Snapshot.Dispose()
	if err != nil {
		t.Fatal(err)
	}
	catalog, _, err := composeGatewayRepositories(home, repository)
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := catalog.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	owner, _ := corecatalog.NewOwner(current.ProviderID, current.ID, current.Kind, current.ScopeKey)
	baseline := loaded.Catalog.Snapshots()[0]
	fetchedAt := current.CreatedAt
	if !currentCatalogTime.IsZero() {
		fetchedAt, err = accounts.ParseTimestamp(currentCatalogTime.UTC().Format(time.RFC3339Nano))
		if err != nil {
			t.Fatal(err)
		}
	}
	newSnapshot, err := corecatalog.NewSnapshot(owner, current.CredentialGeneration, fetchedAt, baseline.Freshness(), baseline.Variants())
	if err != nil {
		t.Fatal(err)
	}
	registration, err := googlegemini.NewRegistration()
	if err != nil {
		t.Fatal(err)
	}
	transition, _ := app.NewCatalogAuthoritativeDiscoveryTransition(registration.ModelCatalogSemanticRevision)
	_, err = catalog.Commit(ctx, app.CatalogCommitRequest{
		ExpectedRevision: loaded.Revision, Snapshot: newSnapshot, Provenance: transition,
		OwnerPreconditions: []app.CatalogOwnerPrecondition{{Owner: owner, ExpectedPresence: false}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return home, older, current, repository
}

func readProfileFixtureState(t *testing.T, home string) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(home, config.StateDirName, config.StateFileName))
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func profileAccountRecord(t *testing.T, raw []byte, id accounts.AccountID) []byte {
	t.Helper()
	var document struct {
		Accounts []json.RawMessage `json:"accounts"`
	}
	if err := json.Unmarshal(raw, &document); err != nil {
		t.Fatal(err)
	}
	for _, record := range document.Accounts {
		var account struct {
			ID string `json:"account_id"`
		}
		if err := json.Unmarshal(record, &account); err != nil {
			t.Fatal(err)
		}
		if account.ID == id.String() {
			return record
		}
	}
	t.Fatal("fixture account absent")
	return nil
}

func TestOlderProfileReadOnlySurfacesAndOtherAccountCommit(t *testing.T) {
	home, older, current, repository := olderProfileFixture(t)
	t.Setenv("HOME", home)
	ctx := context.Background()
	before := readProfileFixtureState(t, home)
	checkUnchanged := func(t *testing.T) {
		t.Helper()
		if !bytes.Equal(before, readProfileFixtureState(t, home)) {
			t.Fatal("read-only surface changed state bytes")
		}
	}
	t.Run("Load and Inspect", func(t *testing.T) {
		loaded, err := repository.Load(ctx)
		if err != nil || len(loaded.Accounts) != 2 {
			t.Fatal("load failed", err)
		}
		defer loaded.Dispose()
		inspection, err := composeStateInspector().Inspect(ctx)
		if err != nil || len(inspection.Reasons()) != 1 || inspection.Reasons()[0] != app.StateReasonReady {
			t.Fatal("inspect failed", err, inspection.Reasons())
		}
		checkUnchanged(t)
	})
	t.Run("doctor CLI", func(t *testing.T) {
		var out, errout bytes.Buffer
		if code := app.Run([]string{"doctor", "--json"}, &out, &errout, composeDoctorInspectorForHome(home)); code != 0 || errout.Len() != 0 || !strings.Contains(out.String(), `"code": "state_ready"`) {
			t.Fatal("doctor rejected loadable state", code)
		}
		checkUnchanged(t)
	})
	t.Run("update admission", func(t *testing.T) {
		prep := runtimePreparation{seams: runtimePreparationSeams{resolveProfiles: func() (*providers.BoundProfiles, bool) { return gatewayHarnessProfiles(t), true }}}
		if code, ok := prep.admit(ctx); !ok {
			t.Fatal("update admission rejected older credential", code)
		}
		checkUnchanged(t)
	})
	t.Run("models and quota CLI", func(t *testing.T) {
		var out, errout bytes.Buffer
		if code := runModelsCommand([]string{"list", "--json"}, &out, &errout, productionModelsComposer{}); code != 0 || errout.Len() != 0 || !strings.Contains(out.String(), gatewayHarnessHostModel) {
			t.Fatal("models failed", code)
		}
		out.Reset()
		if code := runQuotaCommand([]string{"show", "--json"}, &out, &errout, productionQuotaComposer{}); code != 0 || errout.Len() != 0 {
			t.Fatal("quota failed", code)
		}
		checkUnchanged(t)
	})
	t.Run("TUI opening account readiness", func(t *testing.T) {
		header, cleanup := composeTUIHeaderForRoot(home, &refusingRoundTripper{t: t}, nil, "127.0.0.1:1")
		defer cleanup()
		rows, err := header.Accounts.ReadAccounts(ctx)
		if err != nil || len(rows) != 2 {
			t.Fatal("TUI failed to read accounts", err)
		}
		for _, row := range rows {
			if row.AccountID == older.ID.String() && (row.Authentication != "action_required" || row.ActivationReady) {
				t.Fatal("TUI described older credential as ready")
			}
			if row.AccountID == current.ID.String() && (row.Authentication != "ready" || !row.ActivationReady) {
				t.Fatal("TUI affected other account")
			}
		}
		checkUnchanged(t)
	})
	t.Run("health", func(t *testing.T) {
		listener := newGatewayHarnessListener()
		profiles := gatewayHarnessProfiles(t)
		defer profiles.Dispose()
		runtime, err := composeGatewayServe(gatewayCompositionInput{ctx: ctx, home: home, profiles: profiles, roundTripper: &refusingRoundTripper{t: t}, entropy: strings.NewReader(strings.Repeat("E", 4096)), clock: gateTestClock(), serverFactory: listener.newServer, clientPresentationFactory: providers.Assemble})
		if err != nil {
			t.Fatal(err)
		}
		defer runtime.dispose()
		defer runtime.shutdownServer()
		if err := runtime.start(); err != nil {
			t.Fatal(err)
		}
		if err := runtime.markReady(); err != nil {
			t.Fatal(err)
		}
		health := installHealthProbe(&http.Client{Timeout: time.Second}, "http://"+listener.waitAddress(t)+"/healthz")(ctx)
		if !health.Valid || !health.Ready || !health.Serving {
			t.Fatal("update health rejected loadable state")
		}
		checkUnchanged(t)
	})
	loaded, err := repository.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer loaded.Dispose()
	for index := range loaded.Accounts {
		if loaded.Accounts[index].Account.ID == current.ID {
			loaded.Accounts[index].Account.DisplayLabel, _ = accounts.ParseDisplayLabel("Sentinel Updated")
			loaded.Accounts[index].Account.UpdatedAt, _ = accounts.ParseTimestamp("2026-07-27T11:00:00Z")
		}
	}
	commitCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	result, err := repository.Commit(commitCtx, app.CommitRequest{ExpectedRevision: loaded.Revision, Accounts: loaded.Accounts, PlatformCredentials: loaded.PlatformCredentials, AccountGenerationPreconditions: []app.AccountGenerationPrecondition{{AccountID: current.ID, ExpectedPresence: true, ExpectedGeneration: &current.CredentialGeneration}}})
	defer result.Snapshot.Dispose()
	if err != nil || !result.Changed {
		t.Fatal("other account commit failed", err)
	}
	if !bytes.Equal(profileAccountRecord(t, before, older.ID), profileAccountRecord(t, readProfileFixtureState(t, home), older.ID)) {
		t.Fatal("other account commit changed older account bytes")
	}
}

func TestOlderProfileStartupRefreshPersistsReauthBeforeAnyToken(t *testing.T) {
	clock := func() time.Time { return gateTestClock()().Add(24 * time.Hour) }
	home, older, current, repository := olderProfileFixtureWithCurrentCatalogTime(t, clock())
	beforeCurrent := profileAccountRecord(t, readProfileFixtureState(t, home), current.ID)
	profiles := gatewayHarnessProfiles(t)
	defer profiles.Dispose()
	transport := &olderProfileTransport{}
	catalog, _, err := composeGatewayRepositories(home, repository)
	if err != nil {
		t.Fatal(err)
	}
	seeded, err := catalog.Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	currentOwner, err := corecatalog.NewOwner(current.ProviderID, current.ID, current.Kind, current.ScopeKey)
	if err != nil {
		t.Fatal(err)
	}
	registration, err := googlegemini.NewRegistration()
	if err != nil {
		t.Fatal(err)
	}
	olderStale, currentFresh := false, false
	for _, snapshot := range seeded.Catalog.Snapshots() {
		if snapshot.Owner().AccountID() == older.ID {
			olderStale = app.IsSnapshotStaleForRefresh(snapshot, clock())
		}
		if snapshot.Owner().Equal(currentOwner) {
			binding, bound := seeded.Provenance.Binding(currentOwner)
			currentFresh = !app.IsSnapshotStaleForRefresh(snapshot, clock()) &&
				snapshot.Freshness() == models.FreshnessFresh &&
				snapshot.CredentialGeneration() == current.CredentialGeneration &&
				snapshot.FetchedAt().Time().Equal(clock()) && bound &&
				binding.SemanticRevision() == registration.ModelCatalogSemanticRevision
		}
	}
	if !olderStale || !currentFresh {
		t.Fatal("startup fixture must have only the older catalog owner stale")
	}
	runtime, err := composeGatewayServe(gatewayCompositionInput{ctx: context.Background(), home: home, profiles: profiles, roundTripper: transport, entropy: strings.NewReader(strings.Repeat("E", 4096)), clock: clock, serverFactory: newGatewayHarnessListener().newServer, clientPresentationFactory: providers.Assemble})
	if err != nil {
		t.Fatal(err)
	}
	defer runtime.dispose()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	// Observe startup's durable result without starting another refresh.
	observationTimer := time.NewTimer(time.Millisecond)
	defer observationTimer.Stop()
	var lastReadErr error
	for {
		settled, readErr := repository.Load(ctx)
		olderReauthPersisted := false
		if readErr != nil {
			lastReadErr = readErr
		} else {
			for _, entry := range settled.Accounts {
				if entry.Account.ID == older.ID {
					olderReauthPersisted = entry.Account.AuthenticationState == accounts.AuthenticationReauthRequired
				}
			}
		}
		settled.Dispose()
		if olderReauthPersisted {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatalf("startup did not persist older account reauth before deadline: %v; last read error: %v", ctx.Err(), lastReadErr)
		case <-observationTimer.C:
			observationTimer.Reset(time.Millisecond)
		}
	}
	transport.mu.Lock()
	startupTokenCalls := transport.token
	transport.mu.Unlock()
	if startupTokenCalls != 0 {
		t.Fatalf("current token used before older settlement: %d", startupTokenCalls)
	}
	refreshed, err := runtime.coordinator.RefreshAccountCatalog(ctx, current.ID)
	if err != nil {
		t.Fatal("explicit current account refresh failed", err)
	}
	if refreshed.Catalog == nil {
		t.Fatal("current refresh returned no catalog")
	}
	currentSnapshot, found, err := refreshed.Catalog.Get(currentOwner)
	if err != nil || !found || !currentSnapshot.Owner().Equal(currentOwner) ||
		currentSnapshot.Freshness() != models.FreshnessFresh ||
		currentSnapshot.CredentialGeneration() != current.CredentialGeneration ||
		!currentSnapshot.FetchedAt().Time().Equal(clock()) {
		t.Fatal("current refresh did not return its fresh generation", err)
	}
	if err := runtime.coordinator.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	loaded, err := repository.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer loaded.Dispose()
	for _, entry := range loaded.Accounts {
		if entry.Account.ID == older.ID && entry.Account.AuthenticationState != accounts.AuthenticationReauthRequired {
			t.Fatal("startup did not persist reauth")
		}
	}
	transport.mu.Lock()
	calls := transport.token
	unexpected := transport.unexpected
	transport.mu.Unlock()
	if calls != 1 || unexpected != 0 || transport.oldRefreshCalls.Load() != 0 {
		t.Fatalf("startup token calls=%d unexpected=%d", calls, unexpected)
	}
	if !bytes.Equal(beforeCurrent, profileAccountRecord(t, readProfileFixtureState(t, home), current.ID)) {
		t.Fatal("old account transition changed current account bytes")
	}
	consumerCalls := 0
	if err := runtime.credentials.UseCredential(ctx, older.ID, func(context.Context, accounts.Account, accounts.Generation, []byte) error {
		consumerCalls++
		return nil
	}); err == nil || consumerCalls != 0 {
		t.Fatal("older account borrowed an access token")
	}
}

type olderProfileTransport struct {
	googleOAuthRoundTripper
	oldRefreshCalls atomic.Int32
}

func (transport *olderProfileTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	var body []byte
	if request.Body != nil {
		var err error
		body, err = io.ReadAll(request.Body)
		if err != nil {
			return nil, err
		}
		_ = request.Body.Close()
		request.Body = io.NopCloser(bytes.NewReader(body))
	}
	if bytes.Contains(body, []byte("refresh_token="+gatewayHarnessRefreshToken)) {
		transport.oldRefreshCalls.Add(1)
		return nil, errors.New("older token reached transport")
	}
	response, err := transport.googleOAuthRoundTripper.RoundTrip(request)
	if err != nil {
		return nil, err
	}
	if request.URL.Host == "www.googleapis.com" {
		_ = response.Body.Close()
		response.Body = io.NopCloser(strings.NewReader(`{"sub":"sentinel-harness-subject","email":"sentinel@example.invalid"}`))
	}
	if request.URL.Host == "oauth2.googleapis.com" && bytes.Contains(body, []byte("grant_type=refresh_token")) {
		_ = response.Body.Close()
		response.Body = io.NopCloser(strings.NewReader(`{"access_token":"SENTINEL_ACCESS_TOKEN","token_type":"Bearer","expires_in":3600}`))
	}
	return response, nil
}

func TestOlderProfileExplicitUseAndCLIReauthKeepSiblingUsable(t *testing.T) {
	home, older, current, repository := olderProfileFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	before := readProfileFixtureState(t, home)
	currentRecord := profileAccountRecord(t, before, current.ID)
	profiles := gatewayHarnessProfiles(t)
	defer profiles.Dispose()
	transport := &olderProfileTransport{}
	clock := func() time.Time { return gateTestClock()().Add(time.Hour) }
	runtime, err := composeQuotaRefresh(quotaRefreshCompositionInput{ctx: ctx, home: home, profiles: profiles, roundTripper: transport, entropy: strings.NewReader(strings.Repeat("E", 4096)), clock: clock, jobTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer runtime.Shutdown(ctx)
	consumerCalls := 0
	err = runtime.credentials.UseCredential(ctx, older.ID, func(context.Context, accounts.Account, accounts.Generation, []byte) error {
		consumerCalls++
		return nil
	})
	var classification app.ProviderLifecycleError
	if !errors.As(err, &classification) || classification.Classification() != app.ProviderLifecycleReauthRequired || consumerCalls != 0 {
		t.Fatal("explicit use did not require reauth before consumer", err)
	}
	transport.mu.Lock()
	calls := transport.token
	transport.mu.Unlock()
	if calls != 0 || transport.oldRefreshCalls.Load() != 0 {
		t.Fatal("explicit old use reached transport")
	}
	loaded, err := repository.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range loaded.Accounts {
		if entry.Account.ID == older.ID && entry.Account.AuthenticationState != accounts.AuthenticationReauthRequired {
			t.Fatal("explicit use did not persist reauth")
		}
	}
	loaded.Dispose()
	if !bytes.Equal(currentRecord, profileAccountRecord(t, readProfileFixtureState(t, home), current.ID)) {
		t.Fatal("explicit old use changed sibling")
	}
	refresh, err := runtime.Refresh(ctx)
	if err != nil || refresh.succeeded != 1 || refresh.failed != 0 {
		t.Fatal("sibling quota failed or old account selected", err, refresh)
	}
	catalog, _, err := composeGatewayRepositories(home, repository)
	if err != nil {
		t.Fatal(err)
	}
	projection, err := app.NewModelServingProjectionUseCase(catalog, repository, composeProviderRegistry())
	if err != nil {
		t.Fatal(err)
	}
	serving, err := projection.Execute(ctx)
	if err != nil || !app.ModelServingProjectionHasServingAccount(serving, current) || app.ModelServingProjectionHasServingAccount(serving, older) {
		t.Fatal("serving did not isolate old account", err)
	}
	service, cleanup, err := composeOAuthAccountServiceWithClock(ctx, home, profiles, transport, strings.NewReader(strings.Repeat("E", 4096)), &compositionInteraction{input: []byte("SENTINEL_AUTHORIZATION_CODE")}, func() time.Time { return clock().Add(time.Hour) })
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	var out, errout bytes.Buffer
	composer := &accountCLIFakeComposer{service: service}
	if code := runAccountCommand([]string{"reauth", older.ID.String()}, strings.NewReader(""), &out, &errout, composer); code != 0 || errout.Len() != 0 || !strings.Contains(out.String(), "account_persisted "+older.ID.String()) {
		t.Fatalf("CLI could not reauth old account: code=%d stderr=%q", code, errout.String())
	}
	loaded, err = repository.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer loaded.Dispose()
	for _, entry := range loaded.Accounts {
		if entry.Account.ID == older.ID {
			credential := entry.Credential.(*googlegemini.Credential)
			if entry.Account.AuthenticationState != accounts.AuthenticationReady || !credential.Usable() || credential.ProfileVersion() != gatewayHarnessProfile {
				t.Fatal("successful reauth did not store current ready credential")
			}
		}
	}
	if !bytes.Equal(currentRecord, profileAccountRecord(t, readProfileFixtureState(t, home), current.ID)) {
		t.Fatal("old account recovery changed sibling")
	}
	if transport.oldRefreshCalls.Load() != 0 {
		t.Fatal("old refresh token crossed transport boundary")
	}
}

func TestOlderProfileIsExcludedFromPresentationTargetsAndModelRefresh(t *testing.T) {
	home, older, current, repository := olderProfileFixture(t)
	before := readProfileFixtureState(t, home)
	catalog, quota, err := composeGatewayRepositories(home, repository)
	if err != nil {
		t.Fatal(err)
	}
	var catalogTargets, quotaTargets []accounts.AccountID
	lifecycle := &gatewayClientPresentationLifecycle{
		providers: []gatewayProviderPresentationState{{
			descriptor:      clientPresentationTargetDescriptor(t),
			pendingRevision: 1,
		}},
		loadState:   repository.Load,
		loadCatalog: catalog.Load, loadQuota: quota.Load, now: gateTestClock(),
		refreshCatalog: func(_ context.Context, id accounts.AccountID) error {
			catalogTargets = append(catalogTargets, id)
			return nil
		},
		refreshQuota: func(_ context.Context, id accounts.AccountID) error {
			quotaTargets = append(quotaTargets, id)
			return nil
		},
	}
	lifecycle.reconcilePersonalContent(context.Background())
	if len(catalogTargets) != 1 || catalogTargets[0] != current.ID || len(quotaTargets) != 1 || quotaTargets[0] != current.ID {
		t.Fatal("presentation selected unusable account")
	}
	profiles := gatewayHarnessProfiles(t)
	defer profiles.Dispose()
	transport := &olderProfileTransport{}
	runtime, err := composeModelsRefresh(modelsRefreshCompositionInput{ctx: context.Background(), home: home, profiles: profiles, roundTripper: transport, entropy: strings.NewReader(strings.Repeat("E", 4096)), clock: gateTestClock(), jobTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	defer runtime.Shutdown(ctx)
	result := runtime.refresh.Refresh(ctx, &older.ID)
	if result.Outcome() != app.ModelRefreshOutcomeUnavailable {
		t.Fatal("explicit model plan selected old account")
	}
	transport.mu.Lock()
	calls := transport.token
	transport.mu.Unlock()
	if calls != 0 || !bytes.Equal(before, readProfileFixtureState(t, home)) {
		t.Fatal("target selection used token or changed state")
	}
}

func TestOlderProfileDisablesPreviouslyCachedAccessToken(t *testing.T) {
	home, older, _, repository := olderProfileFixture(t)
	path := filepath.Join(home, config.StateDirName, config.StateFileName)
	// Prime the same account/generation while its stored label is still current.
	active := bytes.Replace(readProfileFixtureState(t, home), []byte(oldProfileLabel), []byte(gatewayHarnessProfile), 1)
	if err := os.WriteFile(path, active, 0600); err != nil {
		t.Fatal(err)
	}
	profiles := gatewayHarnessProfiles(t)
	defer profiles.Dispose()
	transport := &googleOAuthRoundTripper{}
	now := gateTestClock()().Add(time.Hour)
	clock := func() time.Time { return now }
	runtime, err := composeQuotaRefresh(quotaRefreshCompositionInput{ctx: context.Background(), home: home, profiles: profiles, roundTripper: transport, entropy: strings.NewReader(strings.Repeat("E", 4096)), clock: clock, jobTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	defer runtime.Shutdown(ctx)
	calls := 0
	consume := func(context.Context, accounts.Account, accounts.Generation, []byte) error { calls++; return nil }
	if err := runtime.credentials.UseCredential(ctx, older.ID, consume); err != nil {
		t.Fatal(err)
	}
	// Change only this fixture's label; the lifecycle still owns a cached lease.
	snapshot, err := repository.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range snapshot.Accounts {
		if entry.Account.ID == older.ID {
			now = entry.Account.UpdatedAt.Time().Add(time.Second)
		}
	}
	snapshot.Dispose()
	oldDoc := readProfileFixtureState(t, home)
	record := profileAccountRecord(t, oldDoc, older.ID)
	oldDoc = bytes.Replace(oldDoc, record, bytes.Replace(record, []byte(gatewayHarnessProfile), []byte(oldProfileLabel), 1), 1)
	if err := os.WriteFile(path, oldDoc, 0600); err != nil {
		t.Fatal(err)
	}
	if err := runtime.credentials.UseCredential(ctx, older.ID, consume); err == nil || calls != 1 {
		t.Fatal("old label borrowed cached access token")
	}
	transport.mu.Lock()
	tokenCalls := transport.token
	transport.mu.Unlock()
	if tokenCalls != 1 {
		t.Fatal("old label caused refresh after cache priming")
	}
}

// Any accidental execution would enter the real credential lifecycle and its
// injected transport. Correct diagnostic responses never reach either boundary.
type profileDiagnosticExecutor struct {
	credentials *app.CredentialLifecycle
	calls       atomic.Int32
	consumers   atomic.Int32
}

func (executor *profileDiagnosticExecutor) Execute(ctx context.Context, account accounts.Account, _ app.ExecutionRequest, _ app.ExecutionEventConsumer) app.ExecutionFailure {
	executor.calls.Add(1)
	_ = executor.credentials.UseCredential(ctx, account.ID, func(context.Context, accounts.Account, accounts.Generation, []byte) error {
		executor.consumers.Add(1)
		return nil
	})
	failure, _ := app.NewExecutionFailure(app.ExecutionFailureAmbiguousTransport)
	return failure
}

func TestOlderProfileChatDiagnosticsAreReadOnlyAndRequireAction(t *testing.T) {
	for _, test := range []struct {
		name        string
		oldInactive bool
		currentOpen bool
		locked      bool
		timedLock   bool
		wantCode    string
	}{
		{name: "only old ready account", wantCode: "account_action_required"},
		{name: "current timed lock and old ready account", currentOpen: true, locked: true, timedLock: true, wantCode: "account_action_required"},
		{name: "current unknown lock and old ready account", currentOpen: true, locked: true, wantCode: "account_action_required"},
		{name: "all matching accounts manually inactive", oldInactive: true, wantCode: "no_account"},
	} {
		t.Run(test.name, func(t *testing.T) {
			home, older, current, repository := olderProfileFixture(t)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			local, cleanup, err := composeLocalAccountServiceForRoot(home, &refusingRoundTripper{t: t}, "127.0.0.1:1")
			if err != nil {
				t.Fatal(err)
			}
			defer cleanup()
			if !test.currentOpen {
				if test.oldInactive {
					err = local.Disable(ctx, current.ID)
				} else {
					err = local.Delete(ctx, current.ID)
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			if test.oldInactive {
				if err := local.Disable(ctx, older.ID); err != nil {
					t.Fatal(err)
				}
			}
			loaded, err := repository.Load(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if !test.currentOpen && !test.oldInactive && len(loaded.Accounts) != 1 {
				t.Fatal("single-account diagnostic fixture has extra accounts")
			}
			for _, entry := range loaded.Accounts {
				if entry.Account.ID == older.ID && entry.Account.AuthenticationState != accounts.AuthenticationReady {
					t.Fatal("old credential must still be durably ready before diagnostics")
				}
			}
			loaded.Dispose()
			before := readProfileFixtureState(t, home)
			profiles := gatewayHarnessProfiles(t)
			defer profiles.Dispose()
			transport := &olderProfileTransport{}
			runtime, err := composeQuotaRefresh(quotaRefreshCompositionInput{ctx: ctx, home: home, profiles: profiles, roundTripper: transport, entropy: strings.NewReader(strings.Repeat("E", 4096)), clock: gateTestClock(), jobTimeout: 5 * time.Second})
			if err != nil {
				t.Fatal(err)
			}
			defer runtime.Shutdown(ctx)
			catalog, _, err := composeGatewayRepositories(home, repository)
			if err != nil {
				t.Fatal(err)
			}
			projection, err := app.NewModelServingProjectionUseCase(catalog, repository, composeProviderRegistry())
			if err != nil {
				t.Fatal(err)
			}
			adapter := &gatewayStateCatalogAdapter{models: projection}
			routing, err := corerouter.NewRouter(gateTestClock())
			if err != nil {
				t.Fatal(err)
			}
			if test.locked {
				host, _ := models.ParseHostModelID(gatewayHarnessHostModel)
				resolution, disposition, err := adapter.ResolveHostModel(ctx, host)
				if err != nil || disposition != app.ModelHostServing || len(resolution.AvailableAccounts) != 1 || resolution.AvailableAccounts[0].ID != current.ID {
					t.Fatal("current account not isolated from old account", err)
				}
				offering, _ := corerouter.NewOfferingKey(current.ProviderID, resolution.Identity.Variant().ProviderModelID())
				candidates, err := routing.ResolveCandidates(offering, resolution.AvailableAccounts, resolution.Variants, true)
				if err != nil || len(candidates) != 1 {
					t.Fatal("current account candidate unavailable", err)
				}
				var reset *time.Time
				if test.timedLock {
					reset = timePointer(gateTestClock()().Add(24 * time.Hour))
				}
				routing.ApplyFailure(candidates[0], corerouter.ExecutionFailureRateLimited, reset, false, []accounts.AccountID{current.ID})
			}
			executor := &profileDiagnosticExecutor{credentials: runtime.credentials}
			chat, err := app.NewChatExecutionUseCase(routing, executor)
			if err != nil {
				t.Fatal(err)
			}
			client, address := startAccountErrorGateway(t, adapter, chat)
			for _, stream := range []bool{false, true} {
				body, err := json.Marshal(map[string]any{"model": gatewayHarnessHostModel, "messages": []map[string]string{{"role": "user", "content": "SENTINEL_PROMPT"}}, "stream": stream})
				if err != nil {
					t.Fatal(err)
				}
				response := accountErrorRequest(t, client, address, string(body))
				var output struct {
					Error struct {
						Code string `json:"code"`
					} `json:"error"`
				}
				err = json.NewDecoder(response.Body).Decode(&output)
				_ = response.Body.Close()
				if err != nil || response.StatusCode != http.StatusBadRequest || output.Error.Code != test.wantCode || response.Header.Get("Retry-After") != "" {
					t.Fatalf("stream=%v status=%d code=%q err=%v", stream, response.StatusCode, output.Error.Code, err)
				}
			}
			transport.mu.Lock()
			tokenCalls, projectCalls, modelCalls, quotaCalls := transport.token, transport.project, transport.models, transport.quota
			transport.mu.Unlock()
			if executor.calls.Load() != 0 || executor.consumers.Load() != 0 || tokenCalls != 0 || projectCalls != 0 || modelCalls != 0 || quotaCalls != 0 || transport.oldRefreshCalls.Load() != 0 {
				t.Fatal("diagnostic chat crossed token or transport boundary")
			}
			if !bytes.Equal(before, readProfileFixtureState(t, home)) {
				t.Fatal("diagnostic chat changed durable state")
			}
		})
	}
}
