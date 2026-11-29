package googlegemini

import (
	"context"
	"net/http"
	"runtime"
	"sync"
	"testing"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
)

func TestParseClientVersionStrictBoundedGrammar(t *testing.T) {
	t.Parallel()
	valid := []string{
		"0.0.0",
		"1.0.13",
		"1.1.13",
		"18446744073709551615.18446744073709551615.18446744073709551615",
	}
	for _, value := range valid {
		version, ok := parseClientVersion(value)
		if !ok || version.value != value || !version.valid() {
			t.Fatalf("parseClientVersion(%q) = %#v/%t", value, version, ok)
		}
	}

	invalid := []string{
		"",
		"1",
		"1.2",
		"1.2.3.4",
		"01.2.3",
		"1.02.3",
		"1.2.03",
		"+1.2.3",
		"-1.2.3",
		"1.-2.3",
		"1.2.3 ",
		" 1.2.3",
		"1.2.3\r\nInjected: true",
		"1.2.18446744073709551616",
		"18446744073709551616.2.3",
		"1.2.3-beta",
	}
	for _, value := range invalid {
		if version, ok := parseClientVersion(value); ok || version != (clientVersion{}) {
			t.Fatalf("parseClientVersion(%q) accepted: %#v", value, version)
		}
	}
}

func TestClientPresentationBaselineExactFourSurfaces(t *testing.T) {
	t.Parallel()
	baseline, ok := baselineClientPresentation()
	if !ok {
		t.Fatal("baseline client presentation invalid")
	}
	want := map[clientPresentationSurface]string{
		clientPresentationPersonalLoad:      wantCompatibilityUserAgent,
		clientPresentationPersonalDiscovery: wantPersonalModelsCompatibilityUserAgent,
		clientPresentationPersonalQuota:     wantCompatibilityUserAgent,
		clientPresentationPersonalExecution: "antigravity/cli/1.5.18 (aidev_client; os_type=" + runtime.GOOS + "; arch=" + runtime.GOARCH + "; cl=1030252320; auth_method=consumer)",
	}
	for surface, expected := range want {
		actual, rendered := baseline.userAgent(surface)
		if !rendered || actual != expected {
			t.Fatalf("surface %d User-Agent = %q/%t, want %q", surface, actual, rendered, expected)
		}
	}
	if _, rendered := baseline.userAgent(0); rendered {
		t.Fatal("unknown client presentation surface rendered")
	}
}

func TestPersonalExecutionPinsPresentationAcrossLoadAndStream(t *testing.T) {
	account := executionTestAccount(t, personalKind, personalScope)
	request := executionTestRequest(t, "gemini", account, "gemini-personal-pinning", true, nil)
	calls := 0
	var transport *HTTPTransport
	transport, err := NewHTTPTransport(roundTripFunc(func(httpRequest *http.Request) (*http.Response, error) {
		calls++
		switch calls {
		case 1:
			if httpRequest.URL.String() != personalLoadCodeAssistEndpoint ||
				httpRequest.Header.Get("User-Agent") != wantCompatibilityUserAgent {
				t.Fatal("first execution load presentation mismatch")
			}
			if !transport.clientPresentation.applyPersonalV3(personalPresentationV3{
				compatibilityGeneration: 3, revision: 2,
				issuedAtUnix:       currentMonotonicWallClockUnix() - 60,
				expiresAtUnix:      currentMonotonicWallClockUnix() + 86400,
				personalAPIVersion: "v1internal",
				clientVersion:      mustClientVersionForTest(t, "2.1.0"),
				clientChangelist:   "1000494485",
			}) {
				t.Fatal("Personal execution presentation update failed")
			}
			return response(http.StatusOK, `{"cloudaicompanionProject":"sentinel-project"}`), nil
		case 2:
			if httpRequest.URL.String() != personalModelsEndpoint ||
				httpRequest.Header.Get("User-Agent") != wantPersonalModelsCompatibilityUserAgent {
				t.Fatal("in-flight Personal warm discovery mixed presentation revisions")
			}
			return response(http.StatusOK, `{"models":{},"agentModelSorts":[]}`), nil
		case 3:
			if httpRequest.URL.String() != personalExecutionEndpoint ||
				httpRequest.Header.Get("User-Agent") != personalExecutionUserAgent() {
				t.Fatal("in-flight Personal execution mixed presentation revisions")
			}
		case 4:
			want := "antigravity/cli/2.1.0 (aidev_client; os_type=" + runtime.GOOS +
				"; arch=" + runtime.GOARCH + "; cl=1000494485; auth_method=consumer)"
			if httpRequest.URL.String() != personalModelsEndpoint ||
				httpRequest.Header.Get("User-Agent") != want {
				t.Fatal("next Personal warm discovery did not observe new presentation")
			}
			return response(http.StatusOK, `{"models":{},"agentModelSorts":[]}`), nil
		case 5:
			want := "antigravity/cli/2.1.0 (aidev_client; os_type=" + runtime.GOOS +
				"; arch=" + runtime.GOARCH + "; cl=1000494485; auth_method=consumer)"
			if httpRequest.URL.String() != personalExecutionEndpoint ||
				httpRequest.Header.Get("User-Agent") != want {
				t.Fatal("next Personal execution did not observe new presentation")
			}
		default:
			t.Fatal("unexpected Personal execution request")
		}
		return response(
			http.StatusOK,
			`data: {"response":{"candidates":[{"content":{"parts":[{"text":"ok"}]},"finishReason":"STOP"}]}}`+"\n\n",
		), nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	executor := executionTestExecutor(t, account, transport)
	for range 2 {
		failure := executor.Execute(
			context.Background(),
			account,
			request,
			func(app.ExecutionEvent) error { return nil },
		)
		if fact, present := failure.Fact(); present {
			t.Fatalf("Personal execution failed: %s", fact)
		}
	}
	if calls != 5 {
		t.Fatalf("Personal execution calls = %d, want 5", calls)
	}
}

func mustClientVersionForTest(t *testing.T, value string) clientVersion {
	t.Helper()
	version, ok := parseClientVersion(value)
	if !ok {
		t.Fatalf("invalid test client version %q", value)
	}
	return version
}

func TestValidPersonalAPIVersionStrictBoundedGrammar(t *testing.T) {
	t.Parallel()
	valid := []string{
		"v1internal",
		"v2internal",
		"v9internal",
		"v10internal",
		"v99internal",
		"v100internal",
		"v999internal",
	}
	for _, value := range valid {
		if !validPersonalAPIVersion(value) {
			t.Fatalf("validPersonalAPIVersion(%q) = false, want true", value)
		}
	}

	invalid := []string{
		"",
		"v",
		"v1",
		"vinternal",
		"v0internal",
		"v01internal",
		"v1000internal",
		"v1external",
		"v1INTERNAL",
		" v1internal",
		"v1internal ",
		"v1internal\n",
		"v-1internal",
		"v1.0internal",
	}
	for _, value := range invalid {
		if validPersonalAPIVersion(value) {
			t.Fatalf("validPersonalAPIVersion(%q) = true, want false", value)
		}
	}
}

func TestValidValidityWindow(t *testing.T) {
	t.Parallel()
	base := int64(1_710_000_000)
	if !validValidityWindow(base, base+3600) {
		t.Fatal("valid 1 hour window rejected")
	}
	if !validValidityWindow(base, base+86400) {
		t.Fatal("valid 1 day window rejected")
	}
	if !validValidityWindow(base, base+maxValidityDurationSecs) {
		t.Fatal("valid 30 day window rejected")
	}

	if validValidityWindow(0, base) {
		t.Fatal("issued 0 accepted")
	}
	if validValidityWindow(-1, base) {
		t.Fatal("issued negative accepted")
	}
	if validValidityWindow(base, 0) {
		t.Fatal("expires 0 accepted")
	}
	if validValidityWindow(base, base) {
		t.Fatal("issued == expires accepted")
	}
	if validValidityWindow(base+100, base) {
		t.Fatal("issued > expires accepted")
	}
	if validValidityWindow(base, base+maxValidityDurationSecs+1) {
		t.Fatal("duration > 30 days accepted")
	}
	if validValidityWindow(1000, 2000) {
		t.Fatal("implausibly low timestamp accepted")
	}
	if validValidityWindow(base, maxPlausibleUnixSeconds+1) {
		t.Fatal("implausibly high timestamp accepted")
	}
}

func TestMonotonicWallClockDoesNotMoveBackwards(t *testing.T) {
	t.Parallel()
	first := currentMonotonicWallClockUnix()
	if first <= 0 {
		t.Fatalf("wall clock = %d", first)
	}
	observeWallClock(first + 100)
	second := currentMonotonicWallClockUnix()
	if second < first+100 {
		t.Fatalf("monotonic clock did not advance: %d < %d", second, first+100)
	}
	observeWallClock(first - 100)
	third := currentMonotonicWallClockUnix()
	if third < second {
		t.Fatalf("monotonic clock went backwards: %d < %d", third, second)
	}
}

func TestClientPresentationV3ApplyAndEndpoints(t *testing.T) {
	t.Parallel()
	store, ok := newClientPresentationStore()
	if !ok {
		t.Fatal("newClientPresentationStore failed")
	}
	discovery := mustClientVersionForTest(t, "2.0.0")

	issuedAt := currentMonotonicWallClockUnix()
	expiresAt := issuedAt + 86400

	v3Superseded := personalPresentationV3{
		compatibilityGeneration: 3,
		revision:                1,
		issuedAtUnix:            issuedAt,
		expiresAtUnix:           expiresAt,
		personalAPIVersion:      "v2internal",
		clientVersion:           discovery,
		clientChangelist:        "1000494485",
	}
	if store.applyPersonalV3(v3Superseded) {
		t.Fatal("superseded rev 1 applied")
	}

	v3Candidate := v3Superseded
	v3Candidate.revision = 2

	if !store.applyPersonalV3(v3Candidate) {
		t.Fatal("applyPersonalV3 failed")
	}

	snapshot, ok := store.snapshot()
	if !ok || snapshot.revision != 2 || snapshot.personalAPIVersion != "v2internal" {
		t.Fatalf("snapshot after v3 apply = %#v/%t", snapshot, ok)
	}

	loadEP, _ := snapshot.endpoint(clientPresentationPersonalLoad)
	if loadEP != "https://daily-cloudcode-pa.googleapis.com/v2internal:loadCodeAssist" {
		t.Fatalf("load endpoint = %s", loadEP)
	}
	discEP, _ := snapshot.endpoint(clientPresentationPersonalDiscovery)
	if discEP != "https://daily-cloudcode-pa.googleapis.com/v2internal:fetchAvailableModels" {
		t.Fatalf("discovery endpoint = %s", discEP)
	}
	quotaEP, _ := snapshot.endpoint(clientPresentationPersonalQuota)
	if quotaEP != "https://daily-cloudcode-pa.googleapis.com/v2internal:retrieveUserQuotaSummary" {
		t.Fatalf("quota endpoint = %s", quotaEP)
	}
	execEP, _ := snapshot.endpoint(clientPresentationPersonalExecution)
	if execEP != "https://daily-cloudcode-pa.googleapis.com/v2internal:streamGenerateContent?alt=sse" {
		t.Fatalf("exec endpoint = %s", execEP)
	}

	if store.applyPersonalV3(v3Candidate) {
		t.Fatal("equal revision applied")
	}
	v3CandidateLower := v3Candidate
	v3CandidateLower.revision = 0
	if store.applyPersonalV3(v3CandidateLower) {
		t.Fatal("lower revision applied")
	}
}

func TestClientPresentationV3SnapshotExpiryFallbackToBaseline(t *testing.T) {
	store, ok := newClientPresentationStore()
	if !ok {
		t.Fatal("newClientPresentationStore failed")
	}
	now := currentMonotonicWallClockUnix()
	issuedAt := now
	expiresAt := now + 10

	v3Candidate := personalPresentationV3{
		compatibilityGeneration: 3,
		revision:                5,
		issuedAtUnix:            issuedAt,
		expiresAtUnix:           expiresAt,
		personalAPIVersion:      "v2internal",
		clientVersion:           mustClientVersionForTest(t, "3.0.0"),
		clientChangelist:        "1000494485",
	}
	if !store.applyPersonalV3(v3Candidate) {
		t.Fatal("applyPersonalV3 failed")
	}

	snapshotBefore, ok := store.snapshot()
	if !ok || snapshotBefore.revision != 5 || snapshotBefore.personalAPIVersion != "v2internal" {
		t.Fatalf("snapshot before expiry = %#v/%t", snapshotBefore, ok)
	}

	observeWallClock(expiresAt + 1)

	snapshotAfter, ok := store.snapshot()
	if !ok || snapshotAfter.revision != 0 || snapshotAfter.personalAPIVersion != "v1internal" {
		t.Fatalf("snapshot after expiry = %#v/%t, want baseline", snapshotAfter, ok)
	}

	if snapshotBefore.revision != 5 || snapshotBefore.personalAPIVersion != "v2internal" {
		t.Fatal("in-flight snapshot was mutated")
	}

	v3CandidateLower := v3Candidate
	v3CandidateLower.revision = 4
	v3CandidateLower.issuedAtUnix = expiresAt + 10
	v3CandidateLower.expiresAtUnix = expiresAt + 86400
	if store.applyPersonalV3(v3CandidateLower) {
		t.Fatal("lower revision accepted after expiry")
	}

	v3CandidateEqual := v3Candidate
	v3CandidateEqual.issuedAtUnix = expiresAt + 10
	v3CandidateEqual.expiresAtUnix = expiresAt + 86400
	if store.applyPersonalV3(v3CandidateEqual) {
		t.Fatal("equal revision accepted after expiry")
	}

	v3CandidateHigher := v3Candidate
	v3CandidateHigher.revision = 6
	v3CandidateHigher.issuedAtUnix = expiresAt + 10
	v3CandidateHigher.expiresAtUnix = expiresAt + 86400
	if !store.applyPersonalV3(v3CandidateHigher) {
		t.Fatal("higher revision rejected after expiry")
	}
}

func TestPersonalDiscoveryPinsV3PresentationAcrossLoadAndModels(t *testing.T) {
	calls := 0
	var transport *HTTPTransport
	now := currentMonotonicWallClockUnix()
	issuedAt := now
	expiresAt := now + 86400

	v3Rev1 := personalPresentationV3{
		compatibilityGeneration: 3,
		revision:                2,
		issuedAtUnix:            issuedAt,
		expiresAtUnix:           expiresAt,
		personalAPIVersion:      "v2internal",
		clientVersion:           mustClientVersionForTest(t, "2.0.0"),
		clientChangelist:        "1000494485",
	}
	v3Rev2 := personalPresentationV3{
		compatibilityGeneration: 3,
		revision:                3,
		issuedAtUnix:            issuedAt,
		expiresAtUnix:           expiresAt,
		personalAPIVersion:      "v3internal",
		clientVersion:           mustClientVersionForTest(t, "3.0.0"),
		clientChangelist:        "1000494485",
	}

	transport, err := NewHTTPTransport(roundTripFunc(func(request *http.Request) (*http.Response, error) {
		calls++
		switch calls {
		case 1:
			if request.URL.String() != "https://daily-cloudcode-pa.googleapis.com/v2internal:loadCodeAssist" ||
				request.Header.Get("User-Agent") != "antigravity/cli/2.0.0 (aidev_client; os_type="+runtime.GOOS+"; arch="+runtime.GOARCH+"; cl=1000494485; auth_method=consumer)" {
				t.Fatalf("first load URL = %s, UA = %s", request.URL.String(), request.Header.Get("User-Agent"))
			}
			if !transport.clientPresentation.applyPersonalV3(v3Rev2) {
				t.Fatal("mid-flight v3 apply failed")
			}
			return response(http.StatusOK, `{"cloudaicompanionProject":"sentinel-project"}`), nil
		case 2:
			wantUA := "antigravity/cli/2.0.0 (aidev_client; os_type=" + runtime.GOOS + "; arch=" + runtime.GOARCH + "; cl=1000494485; auth_method=consumer)"
			if request.URL.String() != "https://daily-cloudcode-pa.googleapis.com/v2internal:fetchAvailableModels" ||
				request.Header.Get("User-Agent") != wantUA {
				t.Fatalf("pinned models URL = %s, UA = %s", request.URL.String(), request.Header.Get("User-Agent"))
			}
		case 3:
			if request.URL.String() != "https://daily-cloudcode-pa.googleapis.com/v3internal:loadCodeAssist" {
				t.Fatalf("second load URL = %s", request.URL.String())
			}
			return response(http.StatusOK, `{"cloudaicompanionProject":"sentinel-project"}`), nil
		case 4:
			wantUA := "antigravity/cli/3.0.0 (aidev_client; os_type=" + runtime.GOOS + "; arch=" + runtime.GOARCH + "; cl=1000494485; auth_method=consumer)"
			if request.URL.String() != "https://daily-cloudcode-pa.googleapis.com/v3internal:fetchAvailableModels" ||
				request.Header.Get("User-Agent") != wantUA {
				t.Fatalf("second models URL = %s, UA = %s", request.URL.String(), request.Header.Get("User-Agent"))
			}
		default:
			t.Fatal("unexpected request")
		}
		return response(http.StatusOK, `{"models":{"gemini-personal":{"maxTokens":1024}},"agentModelSorts":[{"groups":[{"modelIds":["gemini-personal"]}]}]}`), nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	if !transport.clientPresentation.applyPersonalV3(v3Rev1) {
		t.Fatal("initial v3 apply failed")
	}

	accessToken := []byte("SENTINEL_ACCESS_TOKEN")
	account := executionTestAccount(t, personalKind, personalScope)
	for round := range 2 {
		if round == 1 {
			account.CredentialGeneration, _ = accounts.NewGeneration(2)
		}
		result, fetchErr := transport.fetchPersonalModels(context.Background(), account, accessToken)
		if fetchErr != nil || result.Len() != 1 {
			t.Fatalf("Personal discovery = len %d, err %v", result.Len(), fetchErr)
		}
	}
	if calls != 4 {
		t.Fatalf("calls = %d, want 4", calls)
	}
}

func TestClientPresentationSnapshotEndpointMalformedAPIVersionFailClosed(t *testing.T) {
	t.Parallel()
	invalidVersions := []string{
		"",
		"v0internal",
		"invalid",
		"v1000internal",
		"v1",
		"v1internal\x00",
		"v1beta1",
		"v01internal",
		"v 1internal",
		"V1internal",
	}

	for _, invalidVersion := range invalidVersions {
		snap := clientPresentationSnapshot{
			revision:           2,
			personalAPIVersion: invalidVersion,
			personalLoad:       mustClientVersionForTest(t, "1.0.0"),
			personalDiscovery:  mustClientVersionForTest(t, "1.0.0"),
			personalQuota:      mustClientVersionForTest(t, "1.0.0"),
			personalExecution:  mustClientVersionForTest(t, "1.0.0"),
		}

		// Must return ("", false) for all surfaces, never falling back to baseline
		for _, surface := range []clientPresentationSurface{
			clientPresentationPersonalLoad,
			clientPresentationPersonalDiscovery,
			clientPresentationPersonalQuota,
			clientPresentationPersonalExecution,
		} {
			ep, ok := snap.endpoint(surface)
			if ok || ep != "" {
				t.Fatalf("endpoint for invalid version %q on surface %d = %q/%t, want false", invalidVersion, surface, ep, ok)
			}
		}

		// setInitialLKG must reject malformed snapshot
		store, ok := newClientPresentationStore()
		if !ok {
			t.Fatal("newClientPresentationStore failed")
		}
		if store.setInitialLKG(snap) {
			t.Fatalf("setInitialLKG accepted malformed snapshot with apiVersion %q", invalidVersion)
		}
	}
}

func TestClientPresentationMalformedAPIVersionEmitsZeroHTTPRequests(t *testing.T) {
	t.Parallel()
	networkCalls := 0
	transport, err := NewHTTPTransport(roundTripFunc(func(*http.Request) (*http.Response, error) {
		networkCalls++
		t.Fatal("unexpected HTTP request emitted when presentation snapshot has malformed API version")
		return nil, nil
	}))
	if err != nil {
		t.Fatal(err)
	}

	// Directly store a malformed snapshot in store
	now := currentMonotonicWallClockUnix()
	malformedSnapshot := clientPresentationSnapshot{
		issuedAtUnix: now - 60, expiresAtUnix: now + 3600,
		revision:           2,
		personalAPIVersion: "malformed_api_version",
		personalLoad:       mustClientVersionForTest(t, "1.0.0"),
		personalDiscovery:  mustClientVersionForTest(t, "1.0.0"),
		personalQuota:      mustClientVersionForTest(t, "1.0.0"),
		personalExecution:  mustClientVersionForTest(t, "1.0.0"),
	}
	transport.clientPresentation.current.Store(&malformedSnapshot)

	accessToken := []byte("SENTINEL_TOKEN")
	account := executionTestAccount(t, personalKind, personalScope)

	// 1. Models / Discovery request: must fail closed without network calls
	_, err = transport.fetchPersonalModels(context.Background(), account, accessToken)
	if err == nil {
		t.Fatal("fetchPersonalModels succeeded with malformed API version")
	}

	// 2. Quota request: must fail closed without network calls
	_, err = transport.fetchPersonalQuota(context.Background(), account, accessToken)
	if err == nil {
		t.Fatal("fetchPersonalQuota succeeded with malformed API version")
	}

	// 3. Load request: must fail closed without network calls
	_, err = transport.loadPersonalProject(context.Background(), accessToken, malformedSnapshot)
	if err == nil {
		t.Fatal("loadPersonalProject succeeded with malformed API version")
	}

	if networkCalls != 0 {
		t.Fatalf("expected 0 HTTP requests, got %d", networkCalls)
	}
}

func TestClientPresentationDiagnosticsBaselineActiveFallbackUnavailable(t *testing.T) {
	t.Parallel()
	now := currentMonotonicWallClockUnix()

	// 1. Nil store
	var nilStore *clientPresentationStore
	floor, state := nilStore.diagnostics()
	if floor != 0 || state != CompatibilityStateUnavailable {
		t.Fatalf("nil store = (%d, %q), want (0, unavailable)", floor, state)
	}

	// 2. Fresh store -> baseline
	store, ok := newClientPresentationStore()
	if !ok {
		t.Fatal("newClientPresentationStore failed")
	}
	floor, state = store.diagnostics()
	if floor != 0 || state != CompatibilityStateBaseline {
		t.Fatalf("fresh store = (%d, %q), want (0, baseline)", floor, state)
	}

	// 3. Store with active valid V3
	activeCandidate := personalPresentationV3{
		compatibilityGeneration: 3,
		revision:                3,
		issuedAtUnix:            now - 60,
		expiresAtUnix:           now + 3600,
		personalAPIVersion:      "v1internal",
		clientVersion:           clientVersion{value: "1.2.3"},
		clientChangelist:        "1000494485",
	}
	if !store.applyPersonalV3(activeCandidate) {
		t.Fatal("apply active candidate failed")
	}
	floor, state = store.diagnostics()
	if floor != 3 || state != CompatibilityStateActive {
		t.Fatalf("active store = (%d, %q), want (3, active)", floor, state)
	}

	// 4. Store with expired valid V3 -> fallback
	storeExpired, _ := newClientPresentationStore()
	expiredCandidate := personalPresentationV3{
		compatibilityGeneration: 3,
		revision:                5,
		issuedAtUnix:            now - 7200,
		expiresAtUnix:           now - 3600,
		personalAPIVersion:      "v1internal",
		clientVersion:           clientVersion{value: "1.2.3"},
		clientChangelist:        "1000494485",
	}
	expiredSnapshot, _ := expiredCandidate.snapshot()
	if !storeExpired.setInitialLKG(expiredSnapshot) {
		t.Fatal("setInitialLKG with expired snapshot failed")
	}
	floor, state = storeExpired.diagnostics()
	if floor != 5 || state != CompatibilityStateFallback {
		t.Fatalf("expired store = (%d, %q), want (5, fallback)", floor, state)
	}

	// 5. Store with future valid V3 -> fallback
	storeFuture, _ := newClientPresentationStore()
	futureCandidate := personalPresentationV3{
		compatibilityGeneration: 3,
		revision:                7,
		issuedAtUnix:            now + 1000,
		expiresAtUnix:           now + 86400,
		personalAPIVersion:      "v1internal",
		clientVersion:           clientVersion{value: "1.2.3"},
		clientChangelist:        "1000494485",
	}
	futureSnapshot, _ := futureCandidate.snapshot()
	if !storeFuture.setInitialLKG(futureSnapshot) {
		t.Fatal("setInitialLKG with future snapshot failed")
	}
	floor, state = storeFuture.diagnostics()
	if floor != 7 || state != CompatibilityStateFallback {
		t.Fatalf("future store = (%d, %q), want (7, fallback)", floor, state)
	}

	// 6. HTTPTransport with nil store
	transport := &HTTPTransport{}
	floor, state = transport.CompatibilityDiagnostics()
	if floor != 0 || state != CompatibilityStateUnavailable {
		t.Fatalf("transport with nil store = (%d, %q), want (0, unavailable)", floor, state)
	}

	// 7. ProductionClientPresentation with nil updater
	var nilProd *ProductionClientPresentation
	floor, state = nilProd.CompatibilityDiagnostics()
	if floor != 0 || state != CompatibilityStateUnavailable {
		t.Fatalf("nil production = (%d, %q), want (0, unavailable)", floor, state)
	}
}

func TestClientPresentationSetInitialLKGRejectsUnsupportedGenerationSnapshot(t *testing.T) {
	t.Parallel()
	now := currentMonotonicWallClockUnix()
	valid := personalPresentationV3{3, 9, now - 60, now + 3600, "v1internal", clientVersion{value: "1.2.3"}, "123"}
	for _, generation := range []uint64{1, 2} {
		snapshot, ok := valid.snapshot()
		if !ok {
			t.Fatal("valid fixture snapshot failed")
		}
		snapshot.compatibilityGeneration = generation
		store, _ := newClientPresentationStore()
		if store.setInitialLKG(snapshot) {
			t.Fatalf("accepted generation %d", generation)
		}
		if got, ok := store.snapshot(); !ok || got.revision != 0 || got.personalAPIVersion != baselinePersonalAPIVersion {
			t.Fatal("rejection changed baseline")
		}
		if floor, state := store.diagnostics(); floor != 0 || state != CompatibilityStateBaseline {
			t.Fatal("rejection changed diagnostics")
		}
	}
}

func TestClientPresentationDiagnosticsRaceSafety(t *testing.T) {
	t.Parallel()
	store, ok := newClientPresentationStore()
	if !ok {
		t.Fatal("newClientPresentationStore failed")
	}
	now := currentMonotonicWallClockUnix()

	stop := make(chan struct{})
	ready := make(chan struct{}, 10)
	var wg sync.WaitGroup
	var writers sync.WaitGroup

	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = store.diagnostics()
			ready <- struct{}{}
			for {
				select {
				case <-stop:
					return
				default:
					floor, state := store.diagnostics()
					if state != CompatibilityStateBaseline &&
						state != CompatibilityStateActive &&
						state != CompatibilityStateFallback {
						t.Errorf("unexpected state: %s", state)
						return
					}
					_ = floor
				}
			}
		}()
	}

	for range 10 {
		<-ready
	}
	for i := 0; i < 5; i++ {
		wg.Add(1)
		writers.Add(1)
		rev := uint64(i + 1)
		go func(r uint64) {
			defer wg.Done()
			defer writers.Done()
			candidate := personalPresentationV3{
				compatibilityGeneration: 3,
				revision:                r,
				issuedAtUnix:            now - 10,
				expiresAtUnix:           now + 3600,
				personalAPIVersion:      "v1internal",
				clientVersion:           clientVersion{value: "1.0.0"},
				clientChangelist:        "1000494485",
			}
			_ = store.applyPersonalV3(candidate)
		}(rev)
	}

	writers.Wait()
	close(stop)
	wg.Wait()
}

func TestClientPresentationBaselineAlwaysActiveAndExpiredV3Inactive(t *testing.T) {
	baseline, ok := baselineClientPresentation()
	if !ok {
		t.Fatal("baseline unavailable")
	}
	for _, now := range []int64{-1 << 63, -1, 0, 1770000000, 1<<63 - 1} {
		if !baseline.isActive(now) {
			t.Fatalf("baseline inactive at %d", now)
		}
	}
	expired := personalPresentationV3{3, 1, 1770000000, 1770086400, "v1internal", clientVersion{value: "1.2.3"}, "123"}
	snapshot, ok := expired.snapshot()
	if !ok {
		t.Fatal("fixture snapshot invalid")
	}
	for _, now := range []int64{1770086400, 1770086401} {
		if snapshot.isActive(now) {
			t.Fatalf("expired v3 active at %d", now)
		}
	}
}

func TestClientPresentationV3ApplyIsWholeMonotonicAndFailClosed(t *testing.T) {
	store, _ := newClientPresentationStore()
	now := currentMonotonicWallClockUnix()
	valid := personalPresentationV3{3, 5, now - 60, now + 3600, "v2internal", mustClientVersionForTest(t, "2.0.0"), "210"}
	before, _ := store.snapshot()
	for name, mutate := range map[string]func(*personalPresentationV3){
		"generation":         func(c *personalPresentationV3) { c.compatibilityGeneration = 2 },
		"zero revision":      func(c *personalPresentationV3) { c.revision = 0 },
		"version injection":  func(c *personalPresentationV3) { c.clientVersion = clientVersion{value: "2.0.0\r\nInjected"} },
		"invalid version":    func(c *personalPresentationV3) { c.clientVersion = clientVersion{value: "-1.0.0"} },
		"invalid changelist": func(c *personalPresentationV3) { c.clientChangelist = "01" },
		"zero expiry":        func(c *personalPresentationV3) { c.expiresAtUnix = 0 },
	} {
		t.Run(name, func(t *testing.T) {
			candidate := valid
			mutate(&candidate)
			if store.applyPersonalV3(candidate) {
				t.Fatal("invalid candidate applied")
			}
			if after, _ := store.snapshot(); after != before {
				t.Fatal("invalid candidate changed snapshot")
			}
		})
	}
	changed := before
	changed.revision = 4
	changed.personalLoad = mustClientVersionForTest(t, "9.0.0")
	changed.personalQuota = mustClientVersionForTest(t, "9.0.1")
	store.current.Store(&changed)
	if !store.applyPersonalV3(valid) {
		t.Fatal("valid higher candidate rejected")
	}
	accepted, _ := store.snapshot()
	if !accepted.validV3() || accepted.personalClientChangelist != "210" || accepted.personalLoad != valid.clientVersion || accepted.personalQuota != valid.clientVersion {
		t.Fatal("apply did not replace whole snapshot")
	}
	for _, revision := range []uint64{5, 4, 0} {
		candidate := valid
		candidate.revision = revision
		if store.applyPersonalV3(candidate) {
			t.Fatal("non-higher candidate applied")
		}
		if after, _ := store.snapshot(); after != accepted {
			t.Fatal("non-higher candidate changed snapshot")
		}
	}
}

func personalExecutionUserAgent() string {
	baseline, ok := baselineClientPresentation()
	if !ok {
		return ""
	}
	userAgent, _ := baseline.userAgent(clientPresentationPersonalExecution)
	return userAgent
}

func observeWallClock(t int64) int64 {
	for {
		current := highestObservedWallClock.Load()
		if t <= current {
			return current
		}
		if highestObservedWallClock.CompareAndSwap(current, t) {
			return t
		}
	}
}
