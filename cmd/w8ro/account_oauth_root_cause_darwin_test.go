//go:build heavy && darwin

package main

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	"github.com/abenzerps/w8ro/internal/providers"
	"github.com/abenzerps/w8ro/internal/providers/googlegemini"
	"golang.org/x/sys/unix"
)

const rootCauseAuthorizationPrefix = "https://accounts.google.com/o/oauth2/v2/auth?"

type rootCauseIdentityTransport struct {
	base *googleOAuthRoundTripper

	mu               sync.Mutex
	userInfoOverride string
}

func (transport *rootCauseIdentityTransport) RoundTrip(
	request *http.Request,
) (*http.Response, error) {
	response, err := transport.base.RoundTrip(request)
	if err != nil || response == nil || request.URL.Host != "www.googleapis.com" {
		return response, err
	}
	transport.mu.Lock()
	override := transport.userInfoOverride
	transport.mu.Unlock()
	if override == "" {
		return response, nil
	}
	if response.Body != nil {
		_ = response.Body.Close()
	}
	response.Body = io.NopCloser(strings.NewReader(override))
	return response, nil
}

func (transport *rootCauseIdentityTransport) setUserInfoOverride(value string) {
	transport.mu.Lock()
	defer transport.mu.Unlock()
	transport.userInfoOverride = value
}

type rootCauseOAuthComposer struct {
	home      string
	profiles  *providers.BoundProfiles
	transport http.RoundTripper
	clock     func() time.Time

	mu         sync.Mutex
	oauthNeeds []bool
}

func (composer *rootCauseOAuthComposer) Compose(
	ctx context.Context,
	invocation accountInvocation,
	input io.Reader,
	presentation io.Writer,
) (accountCommandService, accountServiceCleanup, error) {
	needsOAuth := invocation.needsOAuth()
	composer.mu.Lock()
	composer.oauthNeeds = append(composer.oauthNeeds, needsOAuth)
	composer.mu.Unlock()
	if !needsOAuth {
		return nil, nil, commandError(codeAccountUnavailable)
	}
	interaction, err := newTerminalSetupInteraction(input, presentation)
	if err != nil {
		return nil, nil, err
	}
	return composeOAuthAccountServiceWithClock(
		ctx,
		composer.home,
		composer.profiles,
		composer.transport,
		bytes.NewReader(bytes.Repeat([]byte{23}, 192)),
		interaction,
		composer.clock,
	)
}

func (composer *rootCauseOAuthComposer) exactOAuthCall() bool {
	composer.mu.Lock()
	defer composer.mu.Unlock()
	return len(composer.oauthNeeds) == 1 && composer.oauthNeeds[0]
}

type rootCauseCLIResult struct {
	code   int
	stdout []byte
	stderr []byte
}

func runRootCauseOAuthCLI(
	t *testing.T,
	args []string,
	composer accountComposer,
) rootCauseCLIResult {
	t.Helper()
	master, slave, baseline := openPTY(t)
	defer func() { _ = master.Close() }()
	defer func() { _ = slave.Close() }()
	var stdout synchronizedPTYBuffer
	var stderr synchronizedPTYBuffer
	result := make(chan int, 1)
	go func() {
		result <- runAccountCommand(args, slave, &stdout, &stderr, composer)
	}()

	state := waitForRootCauseAuthorizationState(t, &stderr)
	callback := "https://antigravity.google/oauth-callback?code=sentinel-code&state=" +
		url.QueryEscape(state) + "\n"
	if _, err := master.Write([]byte(callback)); err != nil {
		t.Fatal(err)
	}

	var code int
	select {
	case code = <-result:
	case <-time.After(15 * time.Second):
		t.Fatal("OAuth CLI did not terminate")
	}
	current, err := unix.IoctlGetTermios(int(master.Fd()), unix.TIOCGETA)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(current, baseline) {
		t.Fatal("OAuth CLI did not restore terminal state")
	}
	if err := slave.Close(); err != nil {
		t.Fatal(err)
	}
	if err := master.Close(); err != nil {
		t.Fatal(err)
	}
	return rootCauseCLIResult{
		code: code, stdout: stdout.Bytes(), stderr: stderr.Bytes(),
	}
}

func waitForRootCauseAuthorizationState(
	t *testing.T,
	output *synchronizedPTYBuffer,
) string {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		for _, line := range strings.Split(string(output.Bytes()), "\n") {
			if !strings.HasPrefix(line, rootCauseAuthorizationPrefix) {
				continue
			}
			parsed, err := url.Parse(line)
			if err != nil {
				t.Fatal(err)
			}
			state := parsed.Query().Get("state")
			if state == "" {
				t.Fatal("authorization presentation omitted state")
			}
			return state
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("OAuth CLI did not present authorization URL")
	return ""
}

func rootCauseOutcomeNames(output []byte) []string {
	var result []string
	for _, line := range strings.Split(strings.TrimSpace(string(output)), "\n") {
		fields := strings.Fields(line)
		if len(fields) > 0 {
			result = append(result, fields[0])
		}
	}
	return result
}

func rootCauseStoredAccount(t *testing.T, home string) accounts.Account {
	t.Helper()
	registration, err := googlegemini.NewRegistration()
	if err != nil {
		t.Fatal(err)
	}
	registry := validatedProviderRegistry([]app.ProviderRegistration{registration})
	if registry == nil {
		t.Fatal("provider registry unavailable")
	}
	repository, err := composeStateRepository(home, registry)
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := repository.Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer disposeGatewayStateSnapshot(&snapshot)
	if snapshot.Validate() != nil || len(snapshot.Accounts) != 1 {
		t.Fatalf("stored accounts = %d", len(snapshot.Accounts))
	}
	return snapshot.Accounts[0].Account
}

func rootCauseTransportCounts(transport *googleOAuthRoundTripper) [5]int {
	transport.mu.Lock()
	defer transport.mu.Unlock()
	return [5]int{
		transport.token,
		transport.userInfo,
		transport.project,
		transport.models,
		transport.quota,
	}
}

func TestOAuthCLIRealPTYLocatesReauthIdentityCorrelationFailure(t *testing.T) {
	// v1.0.0 commit 36a4ad0e carries the same terminal interaction blob and
	// the same derived/current account correlation guard exercised below.
	profiles := accountCLITestProfiles(t)
	defer profiles.Dispose()
	baseTransport := &googleOAuthRoundTripper{}
	transport := &rootCauseIdentityTransport{base: baseTransport}
	home := accountCLITestHome(t)
	newComposer := func() *rootCauseOAuthComposer {
		return &rootCauseOAuthComposer{
			home: home, profiles: profiles, transport: transport, clock: time.Now,
		}
	}

	addComposer := newComposer()
	added := runRootCauseOAuthCLI(
		t,
		[]string{"add", "google-gemini", "--kind", "personal"},
		addComposer,
	)
	wantReady := []string{
		"authorization_succeeded", "account_persisted", "catalog_ready",
	}
	if added.code != 0 || !reflect.DeepEqual(rootCauseOutcomeNames(added.stdout), wantReady) ||
		bytes.Contains(added.stderr, []byte("w8ro: account_unavailable")) ||
		!addComposer.exactOAuthCall() {
		t.Fatalf(
			"real-PTY CLI add = code:%d outcomes:%v unavailable:%v oauth-route:%v calls:%v",
			added.code,
			rootCauseOutcomeNames(added.stdout),
			bytes.Contains(added.stderr, []byte("w8ro: account_unavailable")),
			addComposer.exactOAuthCall(),
			rootCauseTransportCounts(baseTransport),
		)
	}
	initial := rootCauseStoredAccount(t, home)

	matchingComposer := newComposer()
	matching := runRootCauseOAuthCLI(
		t,
		[]string{"reauth", initial.ID.String()},
		matchingComposer,
	)
	if matching.code != 0 ||
		!reflect.DeepEqual(rootCauseOutcomeNames(matching.stdout), wantReady) ||
		bytes.Contains(matching.stderr, []byte("w8ro: account_unavailable")) ||
		!matchingComposer.exactOAuthCall() {
		t.Fatal("matching-identity real-PTY CLI reauth did not complete")
	}
	matched := rootCauseStoredAccount(t, home)
	if matched.ID != initial.ID ||
		matched.CredentialGeneration.Uint64() <= initial.CredentialGeneration.Uint64() {
		t.Fatalf(
			"matching reauth identity/generation = same:%v before:%d after:%d",
			matched.ID == initial.ID,
			initial.CredentialGeneration.Uint64(),
			matched.CredentialGeneration.Uint64(),
		)
	}

	before := rootCauseTransportCounts(baseTransport)
	transport.setUserInfoOverride(
		`{"sub":"different-sentinel-subject","email":"different@example.test"}`,
	)
	mismatchComposer := newComposer()
	mismatch := runRootCauseOAuthCLI(
		t,
		[]string{"reauth", matched.ID.String()},
		mismatchComposer,
	)
	after := rootCauseTransportCounts(baseTransport)
	stored := rootCauseStoredAccount(t, home)
	if mismatch.code != 1 || len(rootCauseOutcomeNames(mismatch.stdout)) != 0 ||
		!bytes.HasSuffix(mismatch.stderr, []byte("w8ro: account_unavailable\n")) ||
		!mismatchComposer.exactOAuthCall() {
		t.Fatal("identity-mismatch reauth did not fail before readiness")
	}
	if after[0] != before[0]+1 || after[1] != before[1]+1 ||
		after[2] != before[2] || after[3] != before[3] || after[4] != before[4] {
		t.Fatalf("identity-mismatch boundary calls = before:%v after:%v", before, after)
	}
	if stored.ID != matched.ID ||
		stored.CredentialGeneration != matched.CredentialGeneration {
		t.Fatal("identity-mismatch reauth mutated the persisted account")
	}
}
