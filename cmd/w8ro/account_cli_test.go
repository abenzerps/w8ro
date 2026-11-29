package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	goruntime "runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	"github.com/abenzerps/w8ro/internal/providers"
	"golang.org/x/sys/unix"
)

type accountCLIFakeService struct {
	account        accounts.Account
	outcome        app.AccountLifecycleOutcome
	facts          []app.AccountFact
	readinessFacts []app.AccountReadinessFact
	readinessErr   error
	readinessCalls int
	err            error
	calls          []string
}

func (service *accountCLIFakeService) Add(
	_ context.Context,
	_ accounts.ProviderID,
	request app.AddAccountRequest,
) (app.AccountLifecycleOutcome, error) {
	service.calls = append(service.calls, "add:"+request.Kind().String())
	return service.lifecycleOutcome()
}

func (service *accountCLIFakeService) Reauthenticate(
	_ context.Context,
	accountID accounts.AccountID,
) (app.AccountLifecycleOutcome, error) {
	service.calls = append(service.calls, "reauth:"+accountID.String())
	return service.lifecycleOutcome()
}

func (service *accountCLIFakeService) lifecycleOutcome() (
	app.AccountLifecycleOutcome,
	error,
) {
	if len(service.outcome.Outcomes()) > 0 || service.err != nil {
		return service.outcome, service.err
	}
	outcome, err := app.NewCompletedAccountLifecycleOutcome(
		service.account,
		app.AccountCatalogReady,
	)
	if err != nil {
		return app.AccountLifecycleOutcome{}, err
	}
	return outcome, nil
}

func (service *accountCLIFakeService) List(context.Context) ([]app.AccountFact, error) {
	service.calls = append(service.calls, "list")
	return append([]app.AccountFact(nil), service.facts...), service.err
}

func (service *accountCLIFakeService) Readiness(context.Context) ([]app.AccountReadinessFact, error) {
	service.readinessCalls++
	if service.readinessErr != nil {
		return nil, service.readinessErr
	}
	if service.err != nil {
		return nil, service.err
	}
	if service.readinessFacts != nil {
		return append([]app.AccountReadinessFact(nil), service.readinessFacts...), nil
	}
	if len(service.facts) == 0 {
		return nil, nil
	}
	derived := make([]app.AccountReadinessFact, len(service.facts))
	for index, fact := range service.facts {
		derived[index] = app.AccountReadinessFact{
			AccountID:      fact.AccountID,
			DisplayLabel:   "Safe account",
			Enabled:        fact.Enabled,
			Authentication: app.AccountAuthenticationReady,
			Setup:          app.AccountSetupReady,
		}
	}
	return derived, nil
}

func (service *accountCLIFakeService) Delete(
	_ context.Context,
	accountID accounts.AccountID,
) error {
	service.calls = append(service.calls, "delete:"+accountID.String())
	return service.err
}

func (service *accountCLIFakeService) Enable(
	_ context.Context,
	accountID accounts.AccountID,
) error {
	service.calls = append(service.calls, "enable:"+accountID.String())
	return service.err
}

func (service *accountCLIFakeService) Disable(
	_ context.Context,
	accountID accounts.AccountID,
) error {
	service.calls = append(service.calls, "disable:"+accountID.String())
	return service.err
}

func (service *accountCLIFakeService) Activate(
	_ context.Context,
	accountID accounts.AccountID,
) error {
	service.calls = append(service.calls, "activate:"+accountID.String())
	return service.err
}

type accountCLIFakeComposer struct {
	service    accountCommandService
	err        error
	calls      int
	needsOAuth []bool
	cleanups   int
}

func (composer *accountCLIFakeComposer) Compose(
	_ context.Context,
	invocation accountInvocation,
	_ io.Reader,
	_ io.Writer,
) (accountCommandService, accountServiceCleanup, error) {
	needsOAuth := invocation.needsOAuth()
	composer.calls++
	composer.needsOAuth = append(composer.needsOAuth, needsOAuth)
	return composer.service, func() { composer.cleanups++ }, composer.err
}

func TestAccountCommandReducedDispatchMatrix(t *testing.T) {
	t.Parallel()
	account := accountCLIAccount(t, "account-123")
	providerID, _ := accounts.ParseProviderID("google-gemini")
	personal, _ := accounts.ParseAccountKind("personal")
	facts := []app.AccountFact{{
		AccountID: account.ID, ProviderID: providerID, Kind: personal, Enabled: true,
	}}
	tests := []struct {
		name        string
		args        []string
		wantCode    int
		wantOut     string
		wantErr     string
		wantCall    string
		wantOAuth   bool
		wantCompose int
	}{
		{
			name: "personal add", args: []string{"add", "google-gemini", "--kind", "personal"},
			wantOut: "authorization_succeeded account-123\n" +
				"account_persisted account-123\n" +
				"catalog_ready account-123\n",
			wantCall: "add:personal", wantOAuth: true, wantCompose: 1,
		},
		{
			name:     "explicit kind with scope rejected before composition",
			args:     []string{"add", "google-gemini", "--kind", "other-kind", "--scope", "scope-12345"},
			wantCode: 2, wantErr: "w8ro: invalid_arguments\nRun 'w8ro account add --help' for usage.\n",
		},
		{
			name: "reauth", args: []string{"reauth", "account-123"},
			wantOut: "authorization_succeeded account-123\n" +
				"account_persisted account-123\n" +
				"catalog_ready account-123\n",
			wantCall:  "reauth:account-123",
			wantOAuth: true, wantCompose: 1,
		},
		{
			name: "prefer", args: []string{"prefer", "account-123"},
			wantOut: "account_preferred account-123\n", wantCall: "activate:account-123", wantCompose: 1,
		},
		{
			name: "delete", args: []string{"delete", "account-123"},
			wantOut: "account_deleted account-123\n", wantCall: "delete:account-123", wantCompose: 1,
		},
		{
			name: "list", args: []string{"list"},
			wantOut: "Safe account (google-gemini, personal)\n" +
				"  ID: account-123\n" +
				"  Status: enabled, sign-in: ready, setup: ready\n",
			wantCall: "list", wantCompose: 1,
		},
		{
			name: "list json", args: []string{"list", "--json"},
			wantOut: "{\n  \"schema_version\": 1,\n  \"accounts\": [\n    {\n" +
				"      \"account_id\": \"account-123\",\n" +
				"      \"provider_id\": \"google-gemini\",\n" +
				"      \"account_kind\": \"personal\",\n" +
				"      \"enabled\": true,\n" +
				"      \"display_label\": \"Safe account\",\n" +
				"      \"authentication\": \"ready\",\n" +
				"      \"setup\": \"ready\"\n    }\n  ]\n}\n",
			wantCall: "list", wantCompose: 1,
		},
		{
			name:     "explicit unsupported kind rejected before composition",
			args:     []string{"add", "google-gemini", "--kind", "other-kind"},
			wantCode: 2, wantErr: "w8ro: invalid_arguments\nRun 'w8ro account add --help' for usage.\n",
		},
		{
			name:     "personal scope rejected before composition",
			args:     []string{"add", "google-gemini", "--kind", "personal", "--scope", "project-12345"},
			wantCode: 2, wantErr: "w8ro: invalid_arguments\nRun 'w8ro account add --help' for usage.\n",
		},
		{
			name: "enable", args: []string{"enable", "account-123"},
			wantOut: "account_enabled account-123\n", wantCall: "enable:account-123", wantCompose: 1,
		},
		{
			name: "disable", args: []string{"disable", "account-123"},
			wantOut: "account_disabled account-123\n", wantCall: "disable:account-123", wantCompose: 1,
		},
		{
			name:     "unknown provider",
			args:     []string{"add", "other-provider", "--kind", "personal"},
			wantCode: 2, wantErr: "w8ro: invalid_arguments\nRun 'w8ro account add --help' for usage.\n",
		},
		{
			name:     "personal scope forbidden",
			args:     []string{"add", "google-gemini", "--kind", "personal", "--scope", "personal"},
			wantCode: 2, wantErr: "w8ro: invalid_arguments\nRun 'w8ro account add --help' for usage.\n",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			service := &accountCLIFakeService{account: account, facts: facts}
			composer := &accountCLIFakeComposer{service: service}
			var stdout, stderr bytes.Buffer
			code := runAccountCommand(test.args, strings.NewReader(""), &stdout, &stderr, composer)
			if code != test.wantCode || stdout.String() != test.wantOut || stderr.String() != test.wantErr {
				t.Fatalf("result = %d/%q/%q", code, stdout.String(), stderr.String())
			}
			if composer.calls != test.wantCompose {
				t.Fatalf("compose calls = %d, want %d", composer.calls, test.wantCompose)
			}
			if test.wantCompose == 1 {
				if len(composer.needsOAuth) != 1 || composer.needsOAuth[0] != test.wantOAuth ||
					composer.cleanups != 1 {
					t.Fatal("composition OAuth or cleanup ownership mismatch")
				}
			}
			if test.wantCall == "" {
				if len(service.calls) != 0 {
					t.Fatalf("unexpected calls = %v", service.calls)
				}
			} else if len(service.calls) != 1 || service.calls[0] != test.wantCall {
				t.Fatalf("calls = %v, want %q", service.calls, test.wantCall)
			}
		})
	}
}

func TestAccountCommandPresentsTerminalReadinessAndRetry(t *testing.T) {
	t.Parallel()
	account := accountCLIAccount(t, "account-readiness-warning")
	providerID, _ := accounts.ParseProviderID("google-gemini")
	personal, _ := accounts.ParseAccountKind("personal")
	request, _ := app.NewAddAccountRequest(personal)
	for _, terminal := range []app.AccountReadinessOutcome{
		app.AccountCatalogRefreshNeeded,
		app.AccountModelsNotReady,
	} {
		t.Run(terminal.String(), func(t *testing.T) {
			outcome, err := app.NewCompletedAccountLifecycleOutcome(
				account,
				terminal,
			)
			if err != nil {
				t.Fatal(err)
			}
			service := &accountCLIFakeService{outcome: outcome}
			var stdout, stderr bytes.Buffer
			code := executeAccountInvocation(
				context.Background(),
				accountInvocation{
					action: accountActionAdd, providerID: providerID, kind: personal,
				},
				service,
				&stdout,
				&stderr,
			)
			want := "authorization_succeeded " + account.ID.String() + "\n" +
				"account_persisted " + account.ID.String() + "\n" +
				terminal.String() + " " + account.ID.String() + "\n" +
				`retry_models command="w8ro models refresh --account ` +
				account.ID.String() + `"` + "\n"
			if code != 0 || stdout.String() != want || stderr.String() != "" ||
				len(service.calls) != 1 || service.calls[0] != "add:"+request.Kind().String() {
				t.Fatalf(
					"warning result = %d/%q/%q calls=%v",
					code,
					stdout.String(),
					stderr.String(),
					service.calls,
				)
			}
		})
	}
}

func TestAccountListJSONV1GoldenStrictAndTextCompatibility(t *testing.T) {
	t.Parallel()
	accountID := processGoogleAccountID(t)
	account := accountCLIAccount(t, accountID)
	providerID, _ := accounts.ParseProviderID("google-gemini")
	personal, _ := accounts.ParseAccountKind("personal")
	facts := []app.AccountFact{{
		AccountID: account.ID, ProviderID: providerID, Kind: personal, Enabled: true,
	}}
	readiness := []app.AccountReadinessFact{{
		AccountID:      account.ID,
		DisplayLabel:   "alice@example.invalid",
		Enabled:        true,
		Authentication: app.AccountAuthenticationReady,
		Setup:          app.AccountSetupReady,
	}}
	tests := []struct {
		name      string
		args      []string
		facts     []app.AccountFact
		readiness []app.AccountReadinessFact
		wantOut   string
	}{
		{
			name:      "populated json",
			args:      []string{"list", "--json"},
			facts:     facts,
			readiness: readiness,
			wantOut: "{\n  \"schema_version\": 1,\n  \"accounts\": [\n    {\n" +
				"      \"account_id\": \"" + accountID + "\",\n" +
				"      \"provider_id\": \"google-gemini\",\n" +
				"      \"account_kind\": \"personal\",\n" +
				"      \"enabled\": true,\n" +
				"      \"display_label\": \"alice@example.invalid\",\n" +
				"      \"authentication\": \"ready\",\n" +
				"      \"setup\": \"ready\"\n    }\n  ]\n}\n",
		},
		{
			name:    "empty json",
			args:    []string{"list", "--json"},
			wantOut: "{\n  \"schema_version\": 1,\n  \"accounts\": []\n}\n",
		},
		{
			name:    "empty text",
			args:    []string{"list"},
			wantOut: "No accounts. Run 'w8ro account add google-gemini --kind personal' to add one.\n",
		},
		{
			name:      "populated text",
			args:      []string{"list"},
			facts:     facts,
			readiness: readiness,
			wantOut: "alice@example.invalid (google-gemini, personal)\n" +
				"  ID: " + accountID + "\n" +
				"  Status: enabled, sign-in: ready, setup: ready\n",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			service := &accountCLIFakeService{facts: test.facts, readinessFacts: test.readiness}
			composer := &accountCLIFakeComposer{service: service}
			var stdout, stderr bytes.Buffer
			code := runAccountCommand(test.args, strings.NewReader(""), &stdout, &stderr, composer)
			if code != 0 || stdout.String() != test.wantOut || stderr.Len() != 0 {
				t.Fatalf("result = %d/%q/%q", code, stdout.String(), stderr.String())
			}
		})
	}

	var decoded struct {
		SchemaVersion int                      `json:"schema_version"`
		Accounts      []map[string]interface{} `json:"accounts"`
	}
	var stdout bytes.Buffer
	service := &accountCLIFakeService{facts: facts, readinessFacts: readiness}
	composer := &accountCLIFakeComposer{service: service}
	if code := runAccountCommand(
		[]string{"list", "--json"},
		strings.NewReader(""),
		&stdout,
		io.Discard,
		composer,
	); code != 0 {
		t.Fatalf("strict JSON command exit = %d", code)
	}
	if err := json.Unmarshal(stdout.Bytes(), &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.SchemaVersion != 1 || len(decoded.Accounts) != 1 {
		t.Fatalf("decoded JSON = %#v", decoded)
	}
	wantKeys := []string{"account_id", "account_kind", "authentication", "display_label", "enabled", "provider_id", "setup"}
	gotKeys := make([]string, 0, len(decoded.Accounts[0]))
	for key := range decoded.Accounts[0] {
		gotKeys = append(gotKeys, key)
	}
	sort.Strings(gotKeys)
	if !reflect.DeepEqual(gotKeys, wantKeys) {
		t.Fatalf("account JSON keys = %v, want %v", gotKeys, wantKeys)
	}
	// Verify exact serialized field order (existing fields first, additive fields appended).
	wantOrder := []string{
		`"account_id":`,
		`"provider_id":`,
		`"account_kind":`,
		`"enabled":`,
		`"display_label":`,
		`"authentication":`,
		`"setup":`,
	}
	rawJSON := stdout.String()
	lastPos := -1
	for _, field := range wantOrder {
		pos := strings.Index(rawJSON, field)
		if pos <= lastPos {
			t.Fatalf("field %s out of order (pos=%d, prev=%d) in %s", field, pos, lastPos, rawJSON)
		}
		lastPos = pos
	}
}

func TestAccountListHumanActionRequiredAndDisabledFormatting(t *testing.T) {
	t.Parallel()
	providerID, _ := accounts.ParseProviderID("google-gemini")
	personal, _ := accounts.ParseAccountKind("personal")
	alphaID, _ := accounts.ParseAccountID("acct_alpha")
	betaID, _ := accounts.ParseAccountID("acct_beta")
	gammaID, _ := accounts.ParseAccountID("acct_gamma")
	deltaID, _ := accounts.ParseAccountID("acct_delta")

	service := &accountCLIFakeService{
		facts: []app.AccountFact{
			{AccountID: betaID, ProviderID: providerID, Kind: personal, Enabled: true},
			{AccountID: alphaID, ProviderID: providerID, Kind: personal, Enabled: true},
			{AccountID: deltaID, ProviderID: providerID, Kind: personal, Enabled: false},
			{AccountID: gammaID, ProviderID: providerID, Kind: personal, Enabled: true},
		},
		readinessFacts: []app.AccountReadinessFact{
			{
				AccountID:      alphaID,
				DisplayLabel:   "alice@example.invalid",
				Enabled:        true,
				Authentication: app.AccountAuthenticationReady,
				Setup:          app.AccountSetupReady,
			},
			{
				AccountID:      betaID,
				DisplayLabel:   "bob@example.invalid",
				Enabled:        true,
				Authentication: app.AccountAuthenticationActionRequired,
				Setup:          app.AccountSetupReady,
			},
			{
				AccountID:      gammaID,
				DisplayLabel:   "carol@example.invalid",
				Enabled:        true,
				Authentication: app.AccountAuthenticationReady,
				Setup:          app.AccountSetupActionRequired,
			},
			{
				AccountID:      deltaID,
				DisplayLabel:   "dave@example.invalid",
				Enabled:        false,
				Authentication: app.AccountAuthenticationActionRequired,
				Setup:          app.AccountSetupActionRequired,
			},
		},
	}
	composer := &accountCLIFakeComposer{service: service}
	var stdout, stderr bytes.Buffer
	code := runAccountCommand([]string{"list"}, strings.NewReader(""), &stdout, &stderr, composer)
	const want = "alice@example.invalid (google-gemini, personal)\n" +
		"  ID: acct_alpha\n" +
		"  Status: enabled, sign-in: ready, setup: ready\n\n" +
		"bob@example.invalid (google-gemini, personal)\n" +
		"  ID: acct_beta\n" +
		"  Status: enabled, sign-in: action required, setup: ready\n" +
		"  Next: w8ro account reauth acct_beta\n\n" +
		"dave@example.invalid (google-gemini, personal)\n" +
		"  ID: acct_delta\n" +
		"  Status: disabled, sign-in: action required, setup: action required\n\n" +
		"carol@example.invalid (google-gemini, personal)\n" +
		"  ID: acct_gamma\n" +
		"  Status: enabled, sign-in: ready, setup: action required\n" +
		"  Next: w8ro account reauth acct_gamma\n"
	if code != 0 || stdout.String() != want || stderr.Len() != 0 {
		t.Fatalf("human list = %d/%q/%q\nwant:\n%q", code, stdout.String(), stderr.String(), want)
	}
	if service.readinessCalls != 1 {
		t.Fatalf("readiness calls = %d, want 1", service.readinessCalls)
	}
}

func TestAccountListJSONOrdersAccountsByAccountID(t *testing.T) {
	t.Parallel()
	providerID, _ := accounts.ParseProviderID("google-gemini")
	personal, _ := accounts.ParseAccountKind("personal")
	fact := func(accountID string, enabled bool) app.AccountFact {
		t.Helper()
		parsed, err := accounts.ParseAccountID(accountID)
		if err != nil {
			t.Fatal(err)
		}
		return app.AccountFact{
			AccountID: parsed, ProviderID: providerID, Kind: personal, Enabled: enabled,
		}
	}
	readinessFact := func(accountID, label string, enabled bool, auth app.AccountAuthenticationReadiness) app.AccountReadinessFact {
		t.Helper()
		parsed, err := accounts.ParseAccountID(accountID)
		if err != nil {
			t.Fatal(err)
		}
		return app.AccountReadinessFact{
			AccountID:      parsed,
			DisplayLabel:   label,
			Enabled:        enabled,
			Authentication: auth,
			Setup:          app.AccountSetupReady,
		}
	}
	service := &accountCLIFakeService{
		facts: []app.AccountFact{
			fact("account-zulu", true),
			fact("account-alpha", false),
			fact("account-middle", true),
		},
		readinessFacts: []app.AccountReadinessFact{
			readinessFact("account-zulu", "zulu@example.invalid", true, app.AccountAuthenticationReady),
			readinessFact("account-alpha", "alpha@example.invalid", false, app.AccountAuthenticationReady),
			readinessFact("account-middle", "middle@example.invalid", true, app.AccountAuthenticationActionRequired),
		},
	}
	composer := &accountCLIFakeComposer{service: service}
	var stdout, stderr bytes.Buffer
	code := runAccountCommand(
		[]string{"list", "--json"},
		strings.NewReader(""),
		&stdout,
		&stderr,
		composer,
	)
	const want = `{
  "schema_version": 1,
  "accounts": [
    {
      "account_id": "account-alpha",
      "provider_id": "google-gemini",
      "account_kind": "personal",
      "enabled": false,
      "display_label": "alpha@example.invalid",
      "authentication": "ready",
      "setup": "ready"
    },
    {
      "account_id": "account-middle",
      "provider_id": "google-gemini",
      "account_kind": "personal",
      "enabled": true,
      "display_label": "middle@example.invalid",
      "authentication": "action_required",
      "setup": "ready"
    },
    {
      "account_id": "account-zulu",
      "provider_id": "google-gemini",
      "account_kind": "personal",
      "enabled": true,
      "display_label": "zulu@example.invalid",
      "authentication": "ready",
      "setup": "ready"
    }
  ]
}
`
	if code != 0 || stdout.String() != want || stderr.Len() != 0 {
		t.Fatalf("ordered result = %d/%q/%q", code, stdout.String(), stderr.String())
	}
}

func TestAccountListInvalidArgumentsDoNotCompose(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{

		{"list", "--JSON"},

		{"list", "extra"},
		{"list", "--json", "--json"},
		{"list", "--json", "extra"},
		{"enable"},
		{"enable", "invalid account"},
		{"enable", "account-123", "extra"},
		{"disable"},
		{"disable", "invalid account"},
		{"disable", "account-123", "extra"},
	} {
		t.Run(fmt.Sprintf("%q", args), func(t *testing.T) {
			composer := &accountCLIFakeComposer{service: &accountCLIFakeService{}}
			var stdout, stderr bytes.Buffer
			code := runAccountCommand(args, strings.NewReader(""), &stdout, &stderr, composer)
			if code != 2 || stdout.Len() != 0 ||
				stderr.String() != expectedCommandUsage("account", args) || composer.calls != 0 {
				t.Fatalf(
					"invalid result = %d/%q/%q/compose:%d",
					code,
					stdout.String(),
					stderr.String(),
					composer.calls,
				)
			}
		})
	}
}

type accountCLIReadOnlyRepository struct {
	snapshot app.StateSnapshot
	loads    int
	commits  int
}

func (repository *accountCLIReadOnlyRepository) Load(
	context.Context,
) (app.StateSnapshot, error) {
	repository.loads++
	snap := repository.snapshot
	hasContent := len(snap.Accounts) > 0 || len(snap.PlatformCredentials) > 0 || len(snap.GenericAPIKeys) > 0 || snap.ManagementCredential != nil
	if hasContent && snap.Revision == 0 {
		snap.Revision = 1
	}
	if snap.Revision > 0 && snap.SchemaVersion == 0 {
		snap.SchemaVersion = 1
	}
	return snap, nil
}

func (repository *accountCLIReadOnlyRepository) Commit(
	context.Context,
	app.CommitRequest,
) (app.CommitResult, error) {
	repository.commits++
	return app.CommitResult{}, errors.New("unexpected mutation")
}

func TestAccountListJSONUsesReadOnlyFilesystemAndNoNetwork(t *testing.T) {
	t.Parallel()
	repository := &accountCLIReadOnlyRepository{snapshot: app.StateSnapshot{
		SchemaVersion: 1,
		Revision:      1, Accounts: []app.StateAccount{}, PlatformCredentials: []app.PlatformCredential{},
	}}
	management, err := app.NewAccountManagement(repository, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	readiness, err := app.NewAccountReadinessProjection(repository)
	if err != nil {
		t.Fatal(err)
	}
	networkCalls := 0
	activation, err := newActivationHTTPClient(activationRoundTripperFunc(
		func(*http.Request) (*http.Response, error) {
			networkCalls++
			return nil, errors.New("unexpected network")
		},
	))
	if err != nil {
		t.Fatal(err)
	}
	composer := &accountCLIFakeComposer{service: &composedAccountService{
		management: management,
		readiness:  readiness,
		activation: activation,
	}}
	var stdout, stderr bytes.Buffer
	code := runAccountCommand(
		[]string{"list", "--json"},
		strings.NewReader(""),
		&stdout,
		&stderr,
		composer,
	)
	if code != 0 ||
		stdout.String() != "{\n  \"schema_version\": 1,\n  \"accounts\": []\n}\n" ||
		stderr.Len() != 0 {
		t.Fatalf("result = %d/%q/%q", code, stdout.String(), stderr.String())
	}
	if composer.calls != 1 || len(composer.needsOAuth) != 1 || composer.needsOAuth[0] ||
		composer.cleanups != 1 {
		t.Fatal("list JSON composition did not stay on the local read-only path")
	}
	if repository.loads != 2 || repository.commits != 0 || networkCalls != 0 {
		t.Fatalf(
			"read-only calls = loads:%d commits:%d network:%d",
			repository.loads,
			repository.commits,
			networkCalls,
		)
	}
}

func TestAccountCommandErrorsAreAllowlistedAndSecretFree(t *testing.T) {
	t.Parallel()
	const sentinel = "SENTINEL_PRIVATE_DETAIL_DO_NOT_ECHO"
	account := accountCLIAccount(t, "account-123")
	tests := []struct {
		name    string
		err     error
		want    string
		command []string
	}{
		{name: "generic", err: errors.New(sentinel), want: codeAccountUnavailable, command: []string{"delete", "account-123"}},
		{name: "runtime", err: commandError(codeRuntimeUnavailable), want: codeRuntimeUnavailable, command: []string{"prefer", "account-123"}},
		{name: "scope", err: mustLifecycleError(t, app.ProviderLifecycleScopeUnavailable), want: codeScopeUnavailable, command: []string{"reauth", "account-123"}},
		{name: "reauth", err: mustLifecycleError(t, app.ProviderLifecycleReauthRequired), want: codeReauthRequired, command: []string{"reauth", "account-123"}},
		{name: "transient", err: mustLifecycleError(t, app.ProviderLifecycleTransient), want: codeTransient, command: []string{"reauth", "account-123"}},
		{name: "enable transient", err: commandError(codeTransient), want: codeTransient, command: []string{"enable", "account-123"}},
		{name: "disable unavailable", err: commandError(codeAccountUnavailable), want: codeAccountUnavailable, command: []string{"disable", "account-123"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			service := &accountCLIFakeService{account: account, err: test.err}
			composer := &accountCLIFakeComposer{service: service}
			var stdout, stderr bytes.Buffer
			code := runAccountCommand(test.command, strings.NewReader(""), &stdout, &stderr, composer)
			if code != 1 || stdout.Len() != 0 || stderr.String() != "w8ro: "+test.want+"\n" ||
				strings.Contains(stderr.String(), sentinel) {
				t.Fatalf("safe error result = %d/%q/%q", code, stdout.String(), stderr.String())
			}
		})
	}
}

type bridgeCredentialPort struct{ calls atomic.Int32 }

func (port *bridgeCredentialPort) UseCredential(
	ctx context.Context,
	accountID accounts.AccountID,
	consumer app.CredentialUseConsumer,
) error {
	port.calls.Add(1)
	var account accounts.Account
	var generation accounts.Generation
	return consumer(ctx, account, generation, []byte("token"))
}

func TestCredentialUseBridgeStateMachineAndConcurrency(t *testing.T) {
	t.Parallel()
	accountID, _ := accounts.ParseAccountID("account-123")
	consumer := func(context.Context, accounts.Account, accounts.Generation, []byte) error { return nil }
	var bridge credentialUseBridge
	if err := bridge.UseCredential(context.Background(), accountID, consumer); err == nil ||
		err.Error() != codeAccountUnavailable {
		t.Fatal("pre-bind use did not fail closed")
	}
	var typedNil *bridgeCredentialPort
	if err := bridge.Bind(typedNil); err == nil || err.Error() != codeAccountUnavailable {
		t.Fatal("invalid bind did not fail closed")
	}
	if err := bridge.Bind(&bridgeCredentialPort{}); err == nil {
		t.Fatal("poisoned bridge rebound")
	}

	target := &bridgeCredentialPort{}
	var bound credentialUseBridge
	if err := bound.Bind(target); err != nil {
		t.Fatal(err)
	}
	if err := bound.Bind(&bridgeCredentialPort{}); err == nil {
		t.Fatal("second bind accepted")
	}
	const workers = 32
	var wait sync.WaitGroup
	wait.Add(workers)
	errorsSeen := make(chan error, workers)
	for index := 0; index < workers; index++ {
		go func() {
			defer wait.Done()
			errorsSeen <- bound.UseCredential(context.Background(), accountID, consumer)
		}()
	}
	wait.Wait()
	close(errorsSeen)
	for err := range errorsSeen {
		if err != nil {
			t.Fatal(err)
		}
	}
	if target.calls.Load() != workers {
		t.Fatalf("target calls = %d, want %d", target.calls.Load(), workers)
	}
}

type activationRoundTripperFunc func(*http.Request) (*http.Response, error)

func (function activationRoundTripperFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	if request != nil && request.Body != nil {
		defer request.Body.Close()
	}
	return function(request)
}

func TestActivationHTTPClientExactRequestAndSafeFailure(t *testing.T) {
	t.Parallel()
	const keySentinel = "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY"
	accountID, _ := accounts.ParseAccountID("account-123")
	calls := 0
	var retainedRequest *http.Request
	client, err := newActivationHTTPClient(activationRoundTripperFunc(func(request *http.Request) (*http.Response, error) {
		calls++
		retainedRequest = request
		body, readErr := io.ReadAll(request.Body)
		if readErr != nil {
			t.Fatal(readErr)
		}
		if request.Method != http.MethodPut ||
			request.URL.String() != "http://127.0.0.1:8765/internal/v1/active-account" ||
			request.Host != "127.0.0.1:8765" ||
			request.Header.Get("Authorization") != "Bearer "+keySentinel ||
			request.Header.Get("Content-Type") != "application/json" ||
			string(body) != `{"account_id":"account-123"}` {
			t.Fatal("activation request contract mismatch")
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader("{\"status\":\"ok\"}\n")),
			Header:     make(http.Header),
		}, nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	key := []byte(keySentinel)
	if err := client.Activate(context.Background(), accountID, key); err != nil {
		t.Fatal(err)
	}
	if calls != 1 || string(key) != keySentinel {
		t.Fatal("activation call count or borrowed key ownership mismatch")
	}
	if retainedRequest == nil ||
		retainedRequest.Header.Get("Authorization") != "Bearer "+keySentinel ||
		retainedRequest.Body == nil || retainedRequest.GetBody != nil {
		t.Fatal("activation request ownership contract mismatch")
	}

	failures := []struct {
		name      string
		transport http.RoundTripper
	}{
		{
			name: "transport",
			transport: activationRoundTripperFunc(func(*http.Request) (*http.Response, error) {
				return nil, errors.New("SENTINEL_TRANSPORT_DETAIL")
			}),
		},
		{
			name: "unauthorized",
			transport: activationRoundTripperFunc(func(*http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusUnauthorized,
					Body:       io.NopCloser(strings.NewReader(`{"error":"gateway_unauthorized"}`)),
					Header:     make(http.Header),
				}, nil
			}),
		},
		{
			name: "unavailable",
			transport: activationRoundTripperFunc(func(*http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusServiceUnavailable,
					Body:       io.NopCloser(strings.NewReader(`{"error":"runtime_unavailable"}`)),
					Header:     make(http.Header),
				}, nil
			}),
		},
		{
			name: "non-allowlisted success body",
			transport: activationRoundTripperFunc(func(*http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(`{"status":"SENTINEL_DETAIL"}`)),
					Header:     make(http.Header),
				}, nil
			}),
		},
	}
	for _, failure := range failures {
		t.Run(failure.name, func(t *testing.T) {
			failing, constructionErr := newActivationHTTPClient(failure.transport)
			if constructionErr != nil {
				t.Fatal(constructionErr)
			}
			err := failing.Activate(context.Background(), accountID, key)
			if err == nil || err.Error() != codeRuntimeUnavailable ||
				strings.Contains(err.Error(), "SENTINEL") {
				t.Fatalf("unsafe activation failure = %v", err)
			}
		})
	}
}

func TestCommandRequestOwnedBodySeparatesSourceAndClearsExactlyOnce(t *testing.T) {
	t.Parallel()
	source := []byte("SENTINEL_COMMAND_REQUEST_BODY")
	want := bytes.Clone(source)
	request, err := newOwnedBodyRequest(
		context.Background(),
		http.MethodPost,
		"http://127.0.0.1:8765/sentinel",
		source,
	)
	if err != nil {
		t.Fatal(err)
	}
	owned, ok := request.Body.(*requestOwnedBody)
	if !ok || request.GetBody != nil || request.ContentLength != int64(len(want)) ||
		len(request.TransferEncoding) != 0 {
		t.Fatal("command request-owned body framing contract mismatch")
	}
	retained := owned.value
	clear(source)
	body, err := io.ReadAll(request.Body)
	if err != nil || !bytes.Equal(body, want) {
		t.Fatalf("command request-owned body = %q, want %q, err=%v", body, want, err)
	}
	if err := request.Body.Close(); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(retained, make([]byte, len(retained))) {
		t.Fatal("command request-owned body was not cleared on transport close")
	}
	retained[0] = 'X'
	if err := request.Body.Close(); err != nil || retained[0] != 'X' {
		t.Fatal("command request-owned body cleanup ran more than once")
	}
	clear(retained)
}

func TestProductionActivationClientDisablesProxy(t *testing.T) {
	t.Parallel()
	client, err := newProductionActivationHTTPClient()
	if err != nil {
		t.Fatal(err)
	}
	transport, ok := client.client.Transport.(*http.Transport)
	if !ok || transport.Proxy != nil {
		t.Fatal("production activation transport retained a proxy path")
	}
}

type terminalEchoFake struct {
	disableCalls int
	restoreCalls int
	disableErr   error
	restoreErr   error
}

func (echo *terminalEchoFake) DisableEcho() (func() error, error) {
	echo.disableCalls++
	if echo.disableErr != nil {
		return nil, echo.disableErr
	}
	return func() error {
		echo.restoreCalls++
		return echo.restoreErr
	}, nil
}

type terminalCancelReader struct {
	cancel context.CancelFunc
	read   bool
}

func (reader *terminalCancelReader) Read(output []byte) (int, error) {
	if reader.read {
		return 0, io.EOF
	}
	reader.read = true
	output[0] = 'x'
	reader.cancel()
	return 1, nil
}

func TestTerminalSetupInteractionBoundedNoEchoAndRestore(t *testing.T) {
	t.Parallel()
	prompt, _ := app.NewSetupPresentation("Safe prompt")
	request, _ := app.NewSetupInputRequest(prompt, 8, app.SetupInputNoEcho)
	echo := &terminalEchoFake{}
	var output bytes.Buffer
	interaction := &terminalSetupInteraction{
		input: strings.NewReader("raw-code\n"), output: &output, echo: echo,
	}
	input, err := interaction.ReadInput(context.Background(), request)
	if err != nil || string(input) != "raw-code" || output.String() != "Safe prompt\n" ||
		echo.disableCalls != 1 || echo.restoreCalls != 1 {
		t.Fatalf("terminal result = %q/%v/%q/%d/%d", input, err, output.String(), echo.disableCalls, echo.restoreCalls)
	}
	clear(input)

	restoreFailure := &terminalEchoFake{restoreErr: errors.New("restore failed")}
	interaction = &terminalSetupInteraction{
		input: strings.NewReader("raw-code\n"), output: io.Discard, echo: restoreFailure,
	}
	input, err = interaction.ReadInput(context.Background(), request)
	if err == nil || err.Error() != codeAccountUnavailable || input != nil ||
		restoreFailure.restoreCalls != 1 {
		t.Fatal("restore failure was accepted")
	}

	oversize := &terminalEchoFake{}
	interaction = &terminalSetupInteraction{
		input: strings.NewReader("123456789\n"), output: io.Discard, echo: oversize,
	}
	if input, err = interaction.ReadInput(context.Background(), request); err == nil || input != nil ||
		oversize.restoreCalls != 1 {
		t.Fatal("oversize no-echo input was accepted or not restored")
	}

	cancelContext, cancel := context.WithCancel(context.Background())
	cancelEcho := &terminalEchoFake{}
	interaction = &terminalSetupInteraction{
		input: &terminalCancelReader{cancel: cancel}, output: io.Discard, echo: cancelEcho,
	}
	if input, err = interaction.ReadInput(cancelContext, request); err == nil || input != nil ||
		cancelEcho.restoreCalls != 1 {
		t.Fatal("canceled no-echo input was accepted or not restored")
	}
}

type compositionInteraction struct {
	presented int
	input     []byte
}

func (interaction *compositionInteraction) Present(context.Context, app.SetupPresentation) error {
	interaction.presented++
	return nil
}

func (interaction *compositionInteraction) ReadInput(
	context.Context,
	app.SetupInputRequest,
) ([]byte, error) {
	return bytes.Clone(interaction.input), nil
}

type googleOAuthRoundTripper struct {
	mu          sync.Mutex
	token       int
	userInfo    int
	project     int
	models      int
	quota       int
	otherModels int
	unexpected  int
	projectUA   string
	modelsUA    string
	failModels  bool
	failQuota   bool
}

func (transport *googleOAuthRoundTripper) RoundTrip(request *http.Request) (*http.Response, error) {
	transport.mu.Lock()
	defer transport.mu.Unlock()
	var body string
	switch request.URL.Host {
	case "oauth2.googleapis.com":
		transport.token++
		body = fmt.Sprintf(
			`{"access_token":"sentinel-access-token-%d","refresh_token":"sentinel-refresh-token-%d","expires_in":3600,"token_type":"Bearer"}`,
			transport.token,
			transport.token,
		)
	case "www.googleapis.com":
		transport.userInfo++
		body = `{"sub":"sentinel-subject","email":"user@example.test"}`
	case "daily-cloudcode-pa.googleapis.com":
		switch {
		case strings.Contains(request.URL.Path, "loadCodeAssist"):
			transport.project++
			transport.projectUA = request.Header.Get("User-Agent")
			body = `{"cloudaicompanionProject":"sentinel-personal-project"}`
		case strings.Contains(request.URL.Path, "fetchAvailableModels"):
			transport.models++
			transport.modelsUA = request.Header.Get("User-Agent")
			if transport.failModels {
				return nil, errors.New("SENTINEL_MODEL_REFRESH_FAILURE")
			}
			body = `{"models":{"gemini-sentinel":{"displayName":"Gemini Sentinel"}},"agentModelSorts":[{"groups":[{"modelIds":["gemini-sentinel"]}]}]}`
		case strings.Contains(request.URL.Path, "retrieveUserQuotaSummary"):
			transport.quota++
			if transport.failQuota {
				return nil, errors.New("SENTINEL_QUOTA_REFRESH_FAILURE")
			}
			body = `{"groups":[{"buckets":[{"bucketId":"gemini-sentinel","remainingFraction":0.5}]}]}`
		default:
			return nil, errors.New("unexpected Personal endpoint")
		}
	case "cloudcode-pa.googleapis.com":
		transport.otherModels++
		body = `{"models":{"gemini-other":{"vertexModelId":"gemini-other"}}}`
	default:
		transport.unexpected++
		return nil, errors.New("unexpected endpoint")
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(strings.NewReader(body)),
		Header:     make(http.Header),
	}, nil
}

func TestProductionOAuthCompositionLoadsSignedLKGWithoutManifestHTTP(t *testing.T) {
	t.Parallel()
	home := accountCLITestHome(t)
	document, targetPath := seedProductionClientPresentationLKG(t, home)
	profiles := accountCLITestProfiles(t)
	defer profiles.Dispose()
	transport := &googleOAuthRoundTripper{}
	interaction := &compositionInteraction{input: []byte("sentinel-authorization-code")}
	service, cleanup, err := composeProductionOAuthAccountService(
		context.Background(),
		home,
		profiles,
		transport,
		bytes.NewReader(bytes.Repeat([]byte{19}, 192)),
		interaction,
	)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	providerID, _ := accounts.ParseProviderID("google-gemini")
	personal, _ := accounts.ParseAccountKind("personal")
	request, _ := app.NewAddAccountRequest(personal)
	outcome, err := service.Add(context.Background(), providerID, request)
	terminal, terminalPresent := outcome.Terminal()
	if err != nil || !terminalPresent || terminal != app.AccountCatalogReady {
		t.Fatalf("production add outcome = %v/%q/%v", outcome.Outcomes(), terminal, err)
	}
	account, persisted := outcome.Account()
	if !persisted {
		t.Fatal("production add did not persist account")
	}
	reauthenticated, err := service.Reauthenticate(context.Background(), account.ID)
	terminal, terminalPresent = reauthenticated.Terminal()
	if err != nil || !terminalPresent || terminal != app.AccountCatalogReady {
		t.Fatalf(
			"production reauth outcome = %v/%q/%v",
			reauthenticated.Outcomes(),
			terminal,
			err,
		)
	}
	transport.mu.Lock()
	projectUA := transport.projectUA
	modelsUA := transport.modelsUA
	unexpected := transport.unexpected
	projectCalls := transport.project
	modelCalls := transport.models
	transport.mu.Unlock()
	if projectUA != "antigravity/cli/1.5.18 (aidev_client; os_type="+goruntime.GOOS+"; arch="+goruntime.GOARCH+"; cl=1030252320; auth_method=consumer)" ||
		modelsUA != "antigravity/cli/1.5.18 (aidev_client; os_type="+goruntime.GOOS+"; arch="+goruntime.GOARCH+"; cl=1030252320; auth_method=consumer)" ||
		unexpected != 0 || projectCalls != 2 || modelCalls != 2 {
		t.Fatalf(
			"production account presentation = project:%q models:%q unexpected:%d project_calls:%d model_calls:%d",
			projectUA,
			modelsUA,
			unexpected,
			projectCalls,
			modelCalls,
		)
	}
	after, readErr := os.ReadFile(targetPath)
	if readErr != nil || !bytes.Equal(after, document) {
		t.Fatal("production account composition mutated signed ClientPresentation LKG")
	}
}

func TestConcreteOAuthCompositionAddAndReauthenticate(t *testing.T) {
	t.Parallel()
	profiles := accountCLITestProfiles(t)
	defer profiles.Dispose()
	transport := &googleOAuthRoundTripper{}
	interaction := &compositionInteraction{input: []byte("sentinel-authorization-code")}
	home := accountCLITestHome(t)
	service, cleanup, err := composeOAuthAccountService(
		context.Background(),
		home,
		profiles,
		transport,
		bytes.NewReader(bytes.Repeat([]byte{7}, 192)),
		interaction,
	)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	providerID, _ := accounts.ParseProviderID("google-gemini")
	personal, _ := accounts.ParseAccountKind("personal")
	request, _ := app.NewAddAccountRequest(personal)
	added, err := service.Add(context.Background(), providerID, request)
	if err != nil {
		transport.mu.Lock()
		tokenCalls, userInfoCalls := transport.token, transport.userInfo
		transport.mu.Unlock()
		t.Fatalf("add failed: %v (presented=%d token=%d userinfo=%d)", err, interaction.presented, tokenCalls, userInfoCalls)
	}
	account, persisted := added.Account()
	terminal, terminalPresent := added.Terminal()
	if !persisted || !terminalPresent || terminal != app.AccountCatalogReady {
		t.Fatalf("add readiness = %v/%v", added.Outcomes(), terminal)
	}
	if account.ProviderID != providerID || account.Kind != personal || account.ScopeKey.String() != "personal" {
		t.Fatal("concrete add account facts mismatch")
	}
	reauthenticatedOutcome, err := service.Reauthenticate(context.Background(), account.ID)
	if err != nil {
		transport.mu.Lock()
		tokenCalls, userInfoCalls := transport.token, transport.userInfo
		transport.mu.Unlock()
		t.Fatalf("reauth failed: %v (presented=%d token=%d userinfo=%d)", err, interaction.presented, tokenCalls, userInfoCalls)
	}
	reauthenticated, persisted := reauthenticatedOutcome.Account()
	terminal, terminalPresent = reauthenticatedOutcome.Terminal()
	if !persisted || !terminalPresent || terminal != app.AccountCatalogReady {
		t.Fatalf("reauth readiness = %v/%v", reauthenticatedOutcome.Outcomes(), terminal)
	}
	if reauthenticated.ID != account.ID ||
		reauthenticated.CredentialGeneration.Uint64() <= account.CredentialGeneration.Uint64() {
		t.Fatal("concrete reauthentication identity or generation mismatch")
	}
	transport.mu.Lock()
	tokenCalls, userInfoCalls := transport.token, transport.userInfo
	projectCalls, modelCalls, quotaCalls := transport.project, transport.models, transport.quota
	transport.mu.Unlock()
	if interaction.presented != 2 || tokenCalls != 4 || userInfoCalls != 2 ||
		projectCalls != 2 || modelCalls != 2 || quotaCalls != 2 {
		t.Fatalf(
			"OAuth/refresh calls = presented:%d token:%d userinfo:%d project:%d models:%d quota:%d",
			interaction.presented,
			tokenCalls,
			userInfoCalls,
			projectCalls,
			modelCalls,
			quotaCalls,
		)
	}
}

func TestConcreteOAuthReadinessTerminalOutcomesPreserveAccountCommit(t *testing.T) {
	t.Parallel()
	compose := func(
		t *testing.T,
		transport *googleOAuthRoundTripper,
	) accountCommandService {
		t.Helper()
		profiles := accountCLITestProfiles(t)
		interaction := &compositionInteraction{
			input: []byte("sentinel-authorization-code"),
		}
		service, cleanup, err := composeOAuthAccountService(
			context.Background(),
			accountCLITestHome(t),
			profiles,
			transport,
			bytes.NewReader(bytes.Repeat([]byte{9}, 192)),
			interaction,
		)
		profiles.Dispose()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(cleanup)
		return service
	}
	providerID, _ := accounts.ParseProviderID("google-gemini")
	personal, _ := accounts.ParseAccountKind("personal")
	request, _ := app.NewAddAccountRequest(personal)

	t.Run("fresh no LKG failure persists account", func(t *testing.T) {
		transport := &googleOAuthRoundTripper{failModels: true}
		service := compose(t, transport)
		outcome, err := service.Add(context.Background(), providerID, request)
		account, persisted := outcome.Account()
		terminal, terminalPresent := outcome.Terminal()
		facts, listErr := service.List(context.Background())
		if err != nil || !persisted || !terminalPresent ||
			terminal != app.AccountModelsNotReady ||
			account.CredentialGeneration.Uint64() != 1 ||
			listErr != nil || len(facts) != 1 || facts[0].AccountID != account.ID {
			t.Fatalf(
				"fresh failure result = %v terminal=%q persisted=%v list=%v/%v err=%v",
				outcome.Outcomes(),
				terminal,
				persisted,
				facts,
				listErr,
				err,
			)
		}
	})

	t.Run("valid LKG reauth failure preserves new generation", func(t *testing.T) {
		transport := &googleOAuthRoundTripper{}
		service := compose(t, transport)
		added, err := service.Add(context.Background(), providerID, request)
		account, persisted := added.Account()
		if err != nil || !persisted {
			t.Fatalf("initial add = %v/%v", added.Outcomes(), err)
		}
		transport.mu.Lock()
		transport.failModels = true
		transport.mu.Unlock()
		reauthenticated, err := service.Reauthenticate(
			context.Background(),
			account.ID,
		)
		updated, persisted := reauthenticated.Account()
		terminal, terminalPresent := reauthenticated.Terminal()
		facts, listErr := service.List(context.Background())
		if err != nil || !persisted || !terminalPresent ||
			terminal != app.AccountCatalogRefreshNeeded ||
			updated.CredentialGeneration.Uint64() <=
				account.CredentialGeneration.Uint64() ||
			listErr != nil || len(facts) != 1 || facts[0].AccountID != updated.ID {
			t.Fatalf(
				"reauth failure result = %v terminal=%q persisted=%v list=%v/%v err=%v",
				reauthenticated.Outcomes(),
				terminal,
				persisted,
				facts,
				listErr,
				err,
			)
		}
	})

	t.Run("quota-only failure stays catalog ready", func(t *testing.T) {
		transport := &googleOAuthRoundTripper{failQuota: true}
		service := compose(t, transport)
		outcome, err := service.Add(context.Background(), providerID, request)
		_, persisted := outcome.Account()
		terminal, terminalPresent := outcome.Terminal()
		if err != nil || !persisted || !terminalPresent ||
			terminal != app.AccountCatalogReady {
			t.Fatalf(
				"quota failure result = %v terminal=%q persisted=%v err=%v",
				outcome.Outcomes(),
				terminal,
				persisted,
				err,
			)
		}
	})
}

// TestConcreteOAuthCompositionRejectsNonPersonalWithoutOAuth proves the composed
// production OAuth account service refuses non-Personal and scoped requests without
// reaching the provider OAuth transport.
func TestConcreteOAuthCompositionRejectsNonPersonalWithoutOAuth(t *testing.T) {
	t.Parallel()
	profiles := accountCLITestProfiles(t)
	defer profiles.Dispose()
	home := accountCLITestHome(t)
	transport := &googleOAuthRoundTripper{}
	interaction := &compositionInteraction{input: []byte("sentinel-authorization-code")}
	service, cleanup, err := composeOAuthAccountService(
		context.Background(),
		home,
		profiles,
		transport,
		bytes.NewReader(bytes.Repeat([]byte{8}, 192)),
		interaction,
	)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	providerID, _ := accounts.ParseProviderID("google-gemini")
	unsupported, _ := accounts.ParseAccountKind("other-kind")
	secondUnsupported, _ := accounts.ParseAccountKind("unsupported-kind")
	for _, request := range []app.AddAccountRequest{
		mustAddAccountRequest(t, unsupported),
		mustAddAccountRequest(t, secondUnsupported),
	} {
		if _, err := service.Add(context.Background(), providerID, request); err == nil {
			t.Fatal("non-Personal add accepted")
		}
	}
	transport.mu.Lock()
	token, userInfo := transport.token, transport.userInfo
	otherModels := transport.otherModels
	projectCalls, personalModelCalls, quotaCalls := transport.project, transport.models, transport.quota
	transport.mu.Unlock()
	if token != 0 || userInfo != 0 || otherModels != 0 ||
		projectCalls != 0 || personalModelCalls != 0 || quotaCalls != 0 {
		t.Fatal("rejected add reached provider transport")
	}
}

func mustAddAccountRequest(
	t *testing.T,
	kind accounts.AccountKind,
) app.AddAccountRequest {
	t.Helper()
	request, err := app.NewAddAccountRequest(kind)
	if err != nil {
		t.Fatal(err)
	}
	return request
}

func TestTrackedGoogleProfileSeamIsUnbound(t *testing.T) {
	t.Parallel()
	profiles, present := resolveBoundProfiles()
	if present || profiles != nil {
		t.Fatal("tracked build unexpectedly contains an owner-private profile")
	}
}

func TestBuiltBinaryAccountHarnessUnboundAndReadOnlyPaths(t *testing.T) {
	t.Parallel()
	binary := buildBinary(t, "")
	home := accountCLITestHome(t)
	environment := replaceEnvironmentValue(os.Environ(), "HOME", home)
	tests := []struct {
		name       string
		args       []string
		wantCode   int
		wantStdout string
		wantStderr string
	}{
		{
			name: "unbound personal add", args: []string{"account", "add", "google-gemini", "--kind", "personal"},
			wantCode: 1, wantStderr: "w8ro: account_unavailable\n",
		},
		{
			name:       "unsupported account kind",
			args:       []string{"account", "add", "google-gemini", "--kind", "other-kind"},
			wantCode:   2,
			wantStderr: "w8ro: invalid_arguments\nRun 'w8ro account add --help' for usage.\n",
		},
		{
			name: "missing enable", args: []string{"account", "enable", "account-123"},
			wantCode: 1, wantStderr: "w8ro: account_unavailable\n",
		},
		{
			name: "missing disable", args: []string{"account", "disable", "account-123"},
			wantCode: 1, wantStderr: "w8ro: account_unavailable\n",
		},
		{
			name: "empty list", args: []string{"account", "list"},
			wantStdout: accountListEmptyMessage(),
		},
		{
			name: "empty list json", args: []string{"account", "list", "--json"},
			wantStdout: "{\n  \"schema_version\": 1,\n  \"accounts\": []\n}\n",
		},
		{
			name: "missing delete", args: []string{"account", "delete", "account-123"},
			wantCode: 1, wantStderr: "w8ro: account_unavailable\n",
		},
		{
			name: "missing activation", args: []string{"account", "prefer", "account-123"},
			wantCode: 1, wantStderr: "w8ro: runtime_unavailable\n",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			before := captureProcessTree(t, home)
			code, stdout, stderr := runBinary(t, binary, test.args, t.TempDir(), environment)
			if code != test.wantCode || stdout != test.wantStdout || stderr != test.wantStderr {
				t.Fatalf("result = %d/%q/%q", code, stdout, stderr)
			}
			if after := captureProcessTree(t, home); !reflect.DeepEqual(before, after) {
				t.Fatal("account harness read-only/fail-closed path mutated HOME")
			}
		})
	}
}

func TestBuiltBinaryAccountEnableDisableMutatesOnlyManualStateAndBookkeeping(t *testing.T) {
	t.Parallel()
	const credentialSentinel = "SENTINEL_ACCOUNT_MUTATION_CREDENTIAL_DO_NOT_ECHO"
	const profileVersion = "53c9069f175f373fcaa32b2814508c0e569252b2:7f039227486c7294c3da93377c33030cef716dea"
	binary := buildBinary(t, "")
	home := accountCLITestHome(t)
	accountID := processGoogleAccountID(t)
	fixture := []byte(fmt.Sprintf(
		`{"schema_version":2,"revision":1,"accounts":[{"account_id":%q,"provider_id":"google-gemini","account_kind":"personal","scope_key":"personal","display_label":"Google Personal","manual_inactive":false,"authentication_state":"ready","setup_state":"ready","setup_reason":null,"created_at":"2026-07-13T12:00:00Z","updated_at":"2026-07-13T12:00:00Z","credential_generation":1,"credential":{"version":1,"payload":{"subject":"subject-process-test","profile_id":"antigravity-personal","profile_version":%q,"refresh_token":%q}}}],"platform_credentials":[],"generic_api_keys":[],"management_credential":{"gateway_key":"MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY"}}`,
		accountID,
		profileVersion,
		credentialSentinel,
	))
	writeStateFixture(t, home, fixture, 0o600)
	statePath := filepath.Join(home, ".w8ro", "state.json")
	environment := replaceEnvironmentValue(os.Environ(), "HOME", home)
	before := decodeAccountMutationState(t, fixture)

	for _, failure := range []struct {
		name       string
		args       []string
		wantCode   int
		wantStderr string
	}{
		{
			name:     "unknown account",
			args:     []string{"account", "disable", "account-unknown"},
			wantCode: 1, wantStderr: "w8ro: account_unavailable\n",
		},
		{
			name:     "extra argument",
			args:     []string{"account", "enable", accountID, "extra"},
			wantCode: 2, wantStderr: "w8ro: invalid_arguments\nRun 'w8ro account enable --help' for usage.\n",
		},
	} {
		t.Run(failure.name, func(t *testing.T) {
			failureBefore := captureProcessTree(t, home)
			code, stdout, stderr := runBinary(
				t,
				binary,
				failure.args,
				t.TempDir(),
				environment,
			)
			if code != failure.wantCode || stdout != "" || stderr != failure.wantStderr ||
				strings.Contains(stderr, credentialSentinel) {
				t.Fatalf("failure result = %d/%q/%q", code, stdout, stderr)
			}
			if failureAfter := captureProcessTree(t, home); !reflect.DeepEqual(failureBefore, failureAfter) {
				t.Fatal("failed invocation changed isolated HOME")
			}
		})
	}

	code, stdout, stderr := runBinary(
		t,
		binary,
		[]string{"account", "disable", accountID},
		t.TempDir(),
		environment,
	)
	if code != 0 || stdout != "account_disabled "+accountID+"\n" || stderr != "" ||
		strings.Contains(stdout+stderr, credentialSentinel) {
		t.Fatalf("disable result = %d/%q/%q", code, stdout, stderr)
	}
	afterBytes, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	after := decodeAccountMutationState(t, afterBytes)
	assertAccountMutationStateDelta(t, before, after, true)

	code, stdout, stderr = runBinary(
		t,
		binary,
		[]string{"account", "list"},
		t.TempDir(),
		environment,
	)
	wantDisabledList := "Google Personal (google-gemini, personal)\n" +
		"  ID: " + accountID + "\n" +
		"  Status: disabled, sign-in: ready, setup: ready\n"
	if code != 0 ||
		stdout != wantDisabledList ||
		stderr != "" {
		t.Fatalf("disabled list result = %d/%q/%q", code, stdout, stderr)
	}
	code, stdout, stderr = runBinary(
		t,
		binary,
		[]string{"account", "list", "--json"},
		t.TempDir(),
		environment,
	)
	wantJSON := "{\n  \"schema_version\": 1,\n  \"accounts\": [\n    {\n" +
		"      \"account_id\": \"" + accountID + "\",\n" +
		"      \"provider_id\": \"google-gemini\",\n" +
		"      \"account_kind\": \"personal\",\n" +
		"      \"enabled\": false,\n" +
		"      \"display_label\": \"Google Personal\",\n" +
		"      \"authentication\": \"ready\",\n" +
		"      \"setup\": \"ready\"\n    }\n  ]\n}\n"
	if code != 0 || stdout != wantJSON || stderr != "" {
		t.Fatalf("disabled JSON list result = %d/%q/%q", code, stdout, stderr)
	}

	noOpBefore := captureProcessTree(t, home)
	code, stdout, stderr = runBinary(
		t,
		binary,
		[]string{"account", "disable", accountID},
		t.TempDir(),
		environment,
	)
	if code != 0 || stdout != "account_disabled "+accountID+"\n" || stderr != "" {
		t.Fatalf("idempotent disable result = %d/%q/%q", code, stdout, stderr)
	}
	if afterTree := captureProcessTree(t, home); !reflect.DeepEqual(noOpBefore, afterTree) {
		t.Fatal("idempotent disable changed revision, file identity, or durable bytes")
	}

	code, stdout, stderr = runBinary(
		t,
		binary,
		[]string{"account", "enable", accountID},
		t.TempDir(),
		environment,
	)
	if code != 0 || stdout != "account_enabled "+accountID+"\n" || stderr != "" {
		t.Fatalf("enable result = %d/%q/%q", code, stdout, stderr)
	}
	code, stdout, stderr = runBinary(
		t,
		binary,
		[]string{"account", "list"},
		t.TempDir(),
		environment,
	)
	wantEnabledList := "Google Personal (google-gemini, personal)\n" +
		"  ID: " + accountID + "\n" +
		"  Status: enabled, sign-in: ready, setup: ready\n"
	if code != 0 ||
		stdout != wantEnabledList ||
		stderr != "" {
		t.Fatalf("enabled list result = %d/%q/%q", code, stdout, stderr)
	}

	lockPath := filepath.Join(home, ".w8ro", "mutation.lock")
	lock, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	defer unix.Flock(int(lock.Fd()), unix.LOCK_UN)
	conflictBefore := captureProcessTree(t, home)
	code, stdout, stderr = runBinary(
		t,
		binary,
		[]string{"account", "disable", accountID},
		t.TempDir(),
		environment,
	)
	if code != 1 || stdout != "" || stderr != "w8ro: transient\n" ||
		strings.Contains(stderr, credentialSentinel) {
		t.Fatalf("locked mutation result = %d/%q/%q", code, stdout, stderr)
	}
	if afterTree := captureProcessTree(t, home); !reflect.DeepEqual(conflictBefore, afterTree) {
		t.Fatal("failed mutation changed isolated HOME")
	}
}

func decodeAccountMutationState(t *testing.T, content []byte) map[string]interface{} {
	t.Helper()
	var decoded map[string]interface{}
	if err := json.Unmarshal(content, &decoded); err != nil {
		t.Fatal(err)
	}
	return decoded
}

func assertAccountMutationStateDelta(
	t *testing.T,
	before map[string]interface{},
	after map[string]interface{},
	manualInactive bool,
) {
	t.Helper()
	beforeRevision, beforeOK := before["revision"].(float64)
	afterRevision, afterOK := after["revision"].(float64)
	if !beforeOK || !afterOK || afterRevision != beforeRevision+1 {
		t.Fatalf("revision delta = %v -> %v", before["revision"], after["revision"])
	}
	beforeAccounts, beforeOK := before["accounts"].([]interface{})
	afterAccounts, afterOK := after["accounts"].([]interface{})
	if !beforeOK || !afterOK || len(beforeAccounts) != 1 || len(afterAccounts) != 1 {
		t.Fatal("account collection shape changed")
	}
	beforeAccount := beforeAccounts[0].(map[string]interface{})
	afterAccount := afterAccounts[0].(map[string]interface{})
	if afterAccount["manual_inactive"] != manualInactive ||
		afterAccount["updated_at"] == beforeAccount["updated_at"] {
		t.Fatal("manual state or updated_at did not change")
	}
	before["revision"] = after["revision"]
	beforeAccount["manual_inactive"] = afterAccount["manual_inactive"]
	beforeAccount["updated_at"] = afterAccount["updated_at"]
	if !reflect.DeepEqual(before, after) {
		t.Fatal("mutation changed a non-allowlisted durable field")
	}
}

func accountCLITestProfiles(t *testing.T) *providers.BoundProfiles {
	t.Helper()
	profiles := profilesFromSentinelValues(t, map[string][]byte{"client_id": []byte("sentinel-personal-client"), "client_secret": []byte("sentinel-personal-secret")})
	return profiles
}

func accountCLIAccount(t *testing.T, id string) accounts.Account {
	t.Helper()
	accountID, _ := accounts.ParseAccountID(id)
	providerID, _ := accounts.ParseProviderID("google-gemini")
	kind, _ := accounts.ParseAccountKind("personal")
	scope, _ := accounts.ParseScopeKey("personal")
	display, _ := accounts.ParseDisplayLabel("Safe account")
	generation, _ := accounts.NewGeneration(1)
	timestamp, _ := accounts.ParseTimestamp(time.Date(2026, 7, 27, 12, 0, 0, 0, time.UTC).Format(time.RFC3339Nano))
	return accounts.Account{
		ID: accountID, ProviderID: providerID, Kind: kind, ScopeKey: scope,
		DisplayLabel: display, AuthenticationState: accounts.AuthenticationReady,
		SetupState: accounts.SetupReady, CredentialGeneration: generation,
		CreatedAt: timestamp, UpdatedAt: timestamp,
	}
}

func accountCLITestHome(t *testing.T) string {
	t.Helper()
	userHome, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	home, err := os.MkdirTemp(userHome, ".account-home-")
	if err != nil {
		t.Fatal(err)
	}
	home, err = filepath.Abs(home)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(home); err != nil {
			t.Error(err)
		}
	})
	return home
}

func mustLifecycleError(
	t *testing.T,
	classification app.ProviderLifecycleClassification,
) error {
	t.Helper()
	err, constructionErr := app.NewProviderLifecycleError(classification)
	if constructionErr != nil {
		t.Fatal(constructionErr)
	}
	return err
}

func TestAccountManagementUsesManagementCredentialInBothCompositionPaths(t *testing.T) {
	t.Parallel()
	home := accountCLITestHome(t)
	profiles := accountCLITestProfiles(t)
	defer profiles.Dispose()
	ctx := context.Background()
	seedService, seedCleanup, err := composeOAuthAccountService(
		ctx,
		home,
		profiles,
		&googleOAuthRoundTripper{},
		bytes.NewReader(bytes.Repeat([]byte{0x19}, 192)),
		&compositionInteraction{input: []byte("sentinel-authorization-code")},
	)
	if err != nil {
		t.Fatalf("composeOAuthAccountService seed error = %v", err)
	}
	providerID, err := accounts.ParseProviderID("google-gemini")
	if err != nil {
		seedCleanup()
		t.Fatal(err)
	}
	personal, err := accounts.ParseAccountKind("personal")
	if err != nil {
		seedCleanup()
		t.Fatal(err)
	}
	request, err := app.NewAddAccountRequest(personal)
	if err != nil {
		seedCleanup()
		t.Fatal(err)
	}
	outcome, err := seedService.Add(ctx, providerID, request)
	seedCleanup()
	if err != nil {
		t.Fatalf("seed Add error = %v", err)
	}
	accountID, ok := outcome.AccountID()
	if !ok || accountID.Validate() != nil {
		t.Fatalf("invalid seeded account ID (ok=%v): %q", ok, accountID)
	}

	statePath := filepath.Join(home, ".w8ro", "state.json")
	rawState, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatalf("read state.json: %v", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(rawState, &doc); err != nil {
		t.Fatalf("unmarshal state.json: %v", err)
	}
	if got, _ := doc["schema_version"].(float64); got != 2 {
		t.Fatalf("first write schema_version = %v, want 2", doc["schema_version"])
	}
	mgmtObj, _ := doc["management_credential"].(map[string]any)
	wantMgmtKey, _ := mgmtObj["gateway_key"].(string)
	if len(wantMgmtKey) < 43 {
		t.Fatalf("expected generated management_credential.gateway_key with len >= 43, got len=%d", len(wantMgmtKey))
	}

	// Add platform credentials alongside v2 management_credential to prove platform keys are never used for activation.
	hermesKey := "SENTINEL_HERMES_KEY_0001"
	openclawKey := "SENTINEL_OPENCLAW_KEY_01"
	doc["platform_credentials"] = []map[string]any{
		{
			"platform_id": "openclaw",
			"generation":  1,
			"gateway_key": base64.RawURLEncoding.EncodeToString([]byte(openclawKey)),
		},
		{
			"platform_id": "hermes",
			"generation":  1,
			"gateway_key": base64.RawURLEncoding.EncodeToString([]byte(hermesKey)),
		},
	}
	encodedV2, err := json.Marshal(doc)
	if err != nil {
		t.Fatalf("marshal v2 state.json: %v", err)
	}
	if err := os.WriteFile(statePath, encodedV2, 0o600); err != nil {
		t.Fatalf("write v2 state.json: %v", err)
	}

	assertActivate := func(name string, svc accountCommandService, wantErr bool) {
		t.Helper()
		composed, ok := svc.(*composedAccountService)
		if !ok || composed == nil || composed.management == nil {
			t.Fatalf("%s did not return *composedAccountService with management", name)
		}
		var gotID accounts.AccountID
		var gotKey string
		called := false
		activateErr := composed.management.Activate(
			ctx,
			accountID,
			func(_ context.Context, id accounts.AccountID, key []byte) error {
				called = true
				gotID = id
				gotKey = string(key)
				return nil
			},
		)
		if wantErr {
			if activateErr == nil {
				t.Fatalf("%s Activate unexpectedly succeeded (called=%v)", name, called)
			}
			if called {
				t.Fatalf("%s Activate invoked consumer despite unmigrated v1 state", name)
			}
			return
		}
		if activateErr != nil {
			t.Fatalf("%s Activate error = %v", name, activateErr)
		}
		if !called || gotID != accountID || gotKey != wantMgmtKey {
			t.Fatalf("%s Activate delivered (called=%v id=%q key_match=%v key_len=%d), want (%v %q true %d)",
				name, called, gotID, gotKey == wantMgmtKey, len(gotKey), true, accountID, len(wantMgmtKey))
		}
	}

	localSvc, localCleanup, err := composeLocalAccountServiceForRoot(
		home,
		&refusingRoundTripper{t: t},
		"127.0.0.1:1",
	)
	if err != nil {
		t.Fatalf("composeLocalAccountServiceForRoot error = %v", err)
	}
	assertActivate("local v2", localSvc, false)
	localCleanup()

	oauthSvc, oauthCleanup, err := composeOAuthAccountService(
		ctx,
		home,
		profiles,
		&refusingRoundTripper{t: t},
		bytes.NewReader(bytes.Repeat([]byte{0x22}, 192)),
		&compositionInteraction{},
	)
	if err != nil {
		t.Fatalf("composeOAuthAccountService error = %v", err)
	}
	assertActivate("oauth v2", oauthSvc, false)
	oauthCleanup()

	// Unmigrated v1 state (even with hermes platform key present) must fail closed in both paths.
	doc["schema_version"] = 1
	delete(doc, "generic_api_keys")
	delete(doc, "management_credential")
	encodedV1, err := json.Marshal(doc)
	if err != nil {
		t.Fatalf("marshal v1 state.json: %v", err)
	}
	if err := os.WriteFile(statePath, encodedV1, 0o600); err != nil {
		t.Fatalf("write v1 state.json: %v", err)
	}

	localV1Svc, localV1Cleanup, err := composeLocalAccountServiceForRoot(
		home,
		&refusingRoundTripper{t: t},
		"127.0.0.1:1",
	)
	if err != nil {
		t.Fatalf("composeLocalAccountServiceForRoot (v1) error = %v", err)
	}
	assertActivate("local v1 fail-closed", localV1Svc, true)
	localV1Cleanup()

	oauthV1Svc, oauthV1Cleanup, err := composeOAuthAccountService(
		ctx,
		home,
		profiles,
		&refusingRoundTripper{t: t},
		bytes.NewReader(bytes.Repeat([]byte{0x33}, 192)),
		&compositionInteraction{},
	)
	if err != nil {
		t.Fatalf("composeOAuthAccountService (v1) error = %v", err)
	}
	assertActivate("oauth v1 fail-closed", oauthV1Svc, true)
	oauthV1Cleanup()
}

func TestBuildProfilesUnboundErrorPreservesCLIOutputAndDistinguishesCause(t *testing.T) {
	t.Parallel()
	if buildProfilesUnboundError.Error(buildProfilesUnboundError{}) != codeAccountUnavailable {
		t.Fatalf("buildProfilesUnboundError.Error() = %q, want %q", buildProfilesUnboundError{}.Error(), codeAccountUnavailable)
	}
	if normalizeAccountCommandError(buildProfilesUnboundError{}) != codeAccountUnavailable {
		t.Fatalf("normalizeAccountCommandError(buildProfilesUnboundError{}) = %q, want %q", normalizeAccountCommandError(buildProfilesUnboundError{}), codeAccountUnavailable)
	}
	if !isBuildProfilesUnbound(buildProfilesUnboundError{}) {
		t.Fatal("isBuildProfilesUnbound(buildProfilesUnboundError{}) = false, want true")
	}
	if !isBuildProfilesUnbound(fmt.Errorf("wrapped: %w", buildProfilesUnboundError{})) {
		t.Fatal("isBuildProfilesUnbound(wrapped) = false, want true")
	}
	if isBuildProfilesUnbound(commandError(codeAccountUnavailable)) {
		t.Fatal("isBuildProfilesUnbound(generic account_unavailable) = true, want false")
	}

	steps := accountCompositionSteps{
		inputIsTerminal: func(io.Reader) bool { return true },
		resolveProfiles: resolveBoundProfiles,
		buildInteraction: func(io.Reader, io.Writer) (*terminalSetupInteraction, error) {
			t.Fatal("unbound build must not build OAuth interaction")
			return nil, nil
		},
		composeService: func(context.Context, string, *providers.BoundProfiles, app.SetupInteraction) (accountCommandService, accountServiceCleanup, error) {
			t.Fatal("unbound build must not compose OAuth account service")
			return nil, nil, nil
		},
	}
	_, _, composeErr := composeInteractiveAccountService(
		steps,
		context.Background(),
		true,
		strings.NewReader(""),
		io.Discard,
	)
	if !isBuildProfilesUnbound(composeErr) {
		t.Fatalf("composeInteractiveAccountService unbound err = %T (%v), want buildProfilesUnboundError", composeErr, composeErr)
	}

	wantGuidance := "w8ro: account_unavailable: " + buildProfilesUnboundGuidance + "\n"
	for _, args := range [][]string{
		{"add", "google-gemini", "--kind", "personal"},
		{"reauth", "account-1"},
	} {
		var stdout, stderr bytes.Buffer
		composer := &accountCLIFakeComposer{err: composeErr}
		code := runAccountCommand(
			args,
			strings.NewReader(""),
			&stdout,
			&stderr,
			composer,
		)
		if code != 1 || stdout.String() != "" || stderr.String() != wantGuidance {
			t.Fatalf("unbound CLI %v = code %d stdout %q stderr %q", args, code, stdout.String(), stderr.String())
		}
	}

	var genericOut, genericErr bytes.Buffer
	genericCode := runAccountCommand(
		[]string{"reauth", "account-1"},
		strings.NewReader(""),
		&genericOut,
		&genericErr,
		&accountCLIFakeComposer{err: commandError(codeAccountUnavailable)},
	)
	if genericCode != 1 || genericOut.String() != "" || genericErr.String() != "w8ro: account_unavailable\n" {
		t.Fatalf("generic CLI reauth = code %d stdout %q stderr %q", genericCode, genericOut.String(), genericErr.String())
	}

	t.Run("cancelled_during_resolve_profiles_returns_bare_error", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancelledSteps := steps
		cancelledSteps.resolveProfiles = func() (*providers.BoundProfiles, bool) {
			cancel()
			return nil, false
		}
		_, _, err := composeInteractiveAccountService(
			cancelledSteps,
			ctx,
			true,
			strings.NewReader(""),
			io.Discard,
		)
		if err == nil || isBuildProfilesUnbound(err) || err.Error() != codeAccountUnavailable {
			t.Fatalf("cancelled resolveProfiles err = %T (%v), want bare account_unavailable", err, err)
		}
		var out bytes.Buffer
		if code := writeAccountCommandError(ctx, &out, buildProfilesUnboundError{}, 1); code != 1 || out.String() != "w8ro: account_unavailable\n" {
			t.Fatalf("writeAccountCommandError(cancelled ctx) = %d/%q", code, out.String())
		}
	})

	t.Run("cancelled_compose_returning_unbound_emits_bare_error", func(t *testing.T) {
		composer := accountComposerFunc(func(
			ctx context.Context,
			_ accountInvocation,
			_ io.Reader,
			_ io.Writer,
		) (accountCommandService, accountServiceCleanup, error) {
			<-ctx.Done()
			return nil, nil, buildProfilesUnboundError{}
		})
		for _, args := range [][]string{
			{"add", "google-gemini", "--kind", "personal"},
			{"reauth", "account-1"},
		} {
			var out, errOut bytes.Buffer
			code := runAccountCommandBounded(args, strings.NewReader(""), &out, &errOut, composer, 10*time.Millisecond)
			if code != 1 || out.Len() != 0 || errOut.String() != "w8ro: account_unavailable\n" {
				t.Fatalf("cancelled unbound %v = code %d stdout %q stderr %q", args, code, out.String(), errOut.String())
			}
		}
	})
}

type accountComposerFunc func(context.Context, accountInvocation, io.Reader, io.Writer) (accountCommandService, accountServiceCleanup, error)

func (fn accountComposerFunc) Compose(
	ctx context.Context,
	invocation accountInvocation,
	input io.Reader,
	presentation io.Writer,
) (accountCommandService, accountServiceCleanup, error) {
	return fn(ctx, invocation, input, presentation)
}

func TestFormatAccountListEmptyMessageSupportsSingleAndMultipleTargets(t *testing.T) {
	t.Parallel()

	googleID, _ := accounts.ParseProviderID("google-gemini")
	personalKind, _ := accounts.ParseAccountKind("personal")
	providerA, _ := accounts.ParseProviderID("provider-a")
	providerB, _ := accounts.ParseProviderID("provider-b")
	kindA, _ := accounts.ParseAccountKind("alpha")
	kindB, _ := accounts.ParseAccountKind("beta")

	if got := accountListEmptyMessage(); got != "No accounts. Run 'w8ro account add google-gemini --kind personal' to add one.\n" {
		t.Fatalf("V1 empty message changed: %q", got)
	}
	if got := formatAccountListEmptyMessage(nil); got != "No accounts.\n" {
		t.Fatalf("zero-target empty message = %q", got)
	}
	if got := formatAccountListEmptyMessage([]setupAccountTarget{{ProviderID: googleID, Kind: personalKind}}); got != "No accounts. Run 'w8ro account add google-gemini --kind personal' to add one.\n" {
		t.Fatalf("single-target empty message = %q", got)
	}
	gotMulti := formatAccountListEmptyMessage([]setupAccountTarget{
		{ProviderID: providerA, Kind: kindA},
		{ProviderID: providerB, Kind: kindB},
	})
	wantMulti := "No accounts. Run one of: 'w8ro account add provider-a --kind alpha', 'w8ro account add provider-b --kind beta'.\n"
	if gotMulti != wantMulti {
		t.Fatalf("multi-target empty message = %q, want %q", gotMulti, wantMulti)
	}
}
