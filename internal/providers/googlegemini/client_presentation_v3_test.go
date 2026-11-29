package googlegemini

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/config"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	"github.com/abenzerps/w8ro/internal/providers/googlegemini/clientpresentationtrust"
)

func TestClientPresentationV3TrustPins(t *testing.T) {
	if clientpresentationtrust.ManifestURLV3 != "https://compat.w8ro.com/google-gemini-client-presentation-v3.json" ||
		clientpresentationtrust.SigningDomainV3 != "w8ro.google-gemini.client-presentation.v3\x00" ||
		config.ClientPresentationV3FileName != "google-gemini-client-presentation-v3.json" ||
		clientpresentationtrust.LKGFileNameV3 != "google-gemini-client-presentation-v3.json" {
		t.Fatal("v3 pin mismatch")
	}
	if clientpresentationtrust.PublicKey() != [32]byte{201, 195, 183, 162, 84, 196, 227, 88, 41, 166, 68, 14, 140, 3, 142, 234, 99, 178, 214, 35, 209, 69, 39, 189, 254, 5, 248, 220, 242, 59, 45, 157} {
		t.Fatal("production public key changed")
	}
}

func TestClientPresentationV3StrictCanonicalValidityAndDomains(t *testing.T) {
	verifier, key := clientPresentationSigningFixture(t)
	const issued int64 = 1770000000
	valid := signedClientPresentationManifestV3ForTest(t, key, 9, issued, issued+30*86400, "v1internal", "1.4.0", "1000494485")
	if _, ok := verifier.verifyV3(valid); !ok {
		t.Fatal("valid maximum validity rejected")
	}
	var dto clientPresentationManifestV3DTO
	if err := json.Unmarshal(valid, &dto); err != nil {
		t.Fatal(err)
	}
	// Re-sign malformed DTOs: rejection must come from the grammar, not a stale signature.
	mutations := map[string]func(*clientPresentationManifestV3DTO){
		"schema-1":        func(d *clientPresentationManifestV3DTO) { d.SchemaVersion = 1 },
		"schema-2":        func(d *clientPresentationManifestV3DTO) { d.SchemaVersion = 2 },
		"generation":      func(d *clientPresentationManifestV3DTO) { d.CompatibilityGeneration = 2 },
		"revision-zero":   func(d *clientPresentationManifestV3DTO) { d.Revision = 0 },
		"over-30-days":    func(d *clientPresentationManifestV3DTO) { d.ExpiresAtUnix = d.IssuedAtUnix + 30*86400 + 1 },
		"zero-window":     func(d *clientPresentationManifestV3DTO) { d.ExpiresAtUnix = d.IssuedAtUnix },
		"negative-window": func(d *clientPresentationManifestV3DTO) { d.ExpiresAtUnix = d.IssuedAtUnix - 1 },
		"api":             func(d *clientPresentationManifestV3DTO) { d.PersonalAPIVersion = "v1external" },
		"client":          func(d *clientPresentationManifestV3DTO) { d.PersonalClientVersion = "1.04.0" },
	}
	for _, cl := range []string{"", "+1", "-1", "01", "12345678901234567890", "1x", "１２"} {
		mutations["changelist-"+cl] = func(d *clientPresentationManifestV3DTO) { d.PersonalClientChangelist = cl }
	}
	for name, mutate := range mutations {
		t.Run(name, func(t *testing.T) {
			d := dto
			mutate(&d)
			unsigned, _ := canonicalUnsignedClientPresentationV3Manifest(d)
			d.Signature = base64.StdEncoding.EncodeToString(ed25519.Sign(key, append([]byte(clientPresentationSigningDomainV3), unsigned...)))
			document, _ := canonicalClientPresentationV3Manifest(d)
			if _, ok := verifier.verifyV3(document); ok {
				t.Fatal("malformed signed v3 accepted")
			}
		})
	}
	for _, domain := range []string{oldClientPresentationDomainForTest(), strings.TrimSuffix(clientPresentationSigningDomainV3, "\x00")} {
		d := dto
		unsigned, _ := canonicalUnsignedClientPresentationV3Manifest(d)
		d.Signature = base64.StdEncoding.EncodeToString(ed25519.Sign(key, append([]byte(domain), unsigned...)))
		document, _ := canonicalClientPresentationV3Manifest(d)
		if _, ok := verifier.verifyV3(document); ok {
			t.Fatal("wrong domain accepted")
		}
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(valid, &fields); err != nil {
		t.Fatal(err)
	}
	for name := range fields {
		t.Run("missing-"+name, func(t *testing.T) {
			var f map[string]json.RawMessage
			_ = json.Unmarshal(valid, &f)
			delete(f, name)
			doc, _ := json.MarshalIndent(f, "", "  ")
			if _, ok := verifier.verifyV3(append(doc, '\n')); ok {
				t.Fatal("missing field accepted")
			}
		})
	}
	text := string(valid)
	for name, document := range map[string][]byte{
		"unknown":   []byte(strings.Replace(text, "  \"revision\"", "  \"unknown\": 1,\n  \"revision\"", 1)),
		"duplicate": []byte(strings.Replace(text, "  \"revision\": 9,", "  \"revision\": 9,\n  \"revision\": 9,", 1)),
		"null":      []byte(strings.Replace(text, "\"1000494485\"", "null", 1)),
		"trailing":  append(bytes.Clone(valid), []byte("{}")...), "noncanonical": append([]byte(" "), valid...),
		"oversize": bytes.Repeat([]byte{' '}, 4097), "unsigned": []byte(strings.Replace(text, dto.Signature, "", 1)),
	} {
		t.Run(name, func(t *testing.T) {
			if _, ok := verifier.verifyV3(document); ok {
				t.Fatal("invalid document accepted")
			}
		})
	}
	for _, cl := range []string{"0", "1", "9999999999999999999"} {
		if !validClientChangelist(cl) {
			t.Fatalf("valid changelist %q rejected", cl)
		}
	}
}

func TestClientPresentationV3AtomicWholeSnapshotAndStrictHigher(t *testing.T) {
	store, _ := newClientPresentationStore()
	now := currentMonotonicWallClockUnix()
	var wg sync.WaitGroup
	for rev := uint64(1); rev <= 32; rev++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			version, _ := parseClientVersion("1.4." + strconv.FormatUint(rev, 10))
			store.applyPersonalV3(personalPresentationV3{3, rev, now, now + 86400, "v2internal", version, strconv.FormatUint(rev, 10)})
		}()
	}
	wg.Wait()
	s, ok := store.snapshot()
	if !ok || s.revision != 32 || !s.validV3() || s.personalClientChangelist != "32" {
		t.Fatalf("partial snapshot: %#v", s)
	}
	if store.applyPersonalV3(s.personalV3()) {
		t.Fatal("equal revision accepted")
	}
	for _, surface := range []clientPresentationSurface{clientPresentationPersonalLoad, clientPresentationPersonalDiscovery, clientPresentationPersonalQuota, clientPresentationPersonalExecution} {
		got, _ := s.userAgent(surface)
		want := "antigravity/cli/1.4.32 (aidev_client; os_type=" + runtime.GOOS + "; arch=" + runtime.GOARCH + "; cl=32; auth_method=consumer)"
		if got != want {
			t.Fatalf("surface %d = %q", surface, got)
		}
	}
}

func TestClientPresentationV3LKGStrictCASRecoveryAndFloor(t *testing.T) {
	repo, verifier, key, _, target := clientPresentationRepositoryV3Fixture(t)
	now := currentMonotonicWallClockUnix()
	makeCandidate := func(rev uint64, issued, expires int64) verifiedPersonalPresentationV3 {
		doc := signedClientPresentationManifestV3ForTest(t, key, rev, issued, expires, "v1internal", "1.4.0", "1000494485")
		c, ok := verifier.verifyV3(doc)
		if !ok {
			t.Fatal("fixture invalid")
		}
		return c
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	expired := makeCandidate(5, now-86400, now-1)
	if _, err := repo.commitV3(ctx, 0, expired); err != nil {
		t.Fatal(err)
	}
	store, _ := newClientPresentationStore()
	store.setInitialLKG(repo.load(ctx).snapshot)
	if floor, state := store.diagnostics(); floor != 5 || state != CompatibilityStateFallback {
		t.Fatalf("expired floor=%d/%s", floor, state)
	}
	for _, rev := range []uint64{4, 5} {
		if store.applyPersonalV3(makeCandidate(rev, now, now+86400).presentation) {
			t.Fatal("floor bypass")
		}
	}
	candidate := makeCandidate(6, now, now+86400)
	if _, err := repo.commitV3(ctx, 0, candidate); !errors.Is(err, errClientPresentationStale) {
		t.Fatalf("stale CAS=%v", err)
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	success := 0
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if r, e := repo.commitV3(ctx, 5, candidate); e == nil && r.changed {
				mu.Lock()
				success++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if success != 1 {
		t.Fatalf("CAS winners=%d", success)
	}
	forged := candidate
	forged.presentation.clientChangelist = "7"
	if _, err := repo.commitV3(ctx, 6, forged); !errors.Is(err, errClientPresentationInvalid) {
		t.Fatal("forged candidate accepted")
	}
	if err := os.WriteFile(target, []byte("CORRUPT_SENTINEL"), 0600); err != nil {
		t.Fatal(err)
	}
	if r, e := repo.commitV3(ctx, 0, makeCandidate(7, now, now+86400)); e != nil || !r.recovered {
		t.Fatalf("safe recovery=%#v/%v", r, e)
	}
	if err := os.Chmod(target, 0644); err != nil {
		t.Fatal(err)
	}
	if _, e := repo.commitV3(ctx, 0, makeCandidate(8, now, now+86400)); e == nil {
		t.Fatal("unsafe recovery accepted")
	}
}

func TestClientPresentationV3FetchApplyAndUncertainRecovery(t *testing.T) {
	repo, verifier, key, _, target := clientPresentationRepositoryV3Fixture(t)
	now := currentMonotonicWallClockUnix()
	doc := signedClientPresentationManifestV3ForTest(t, key, 8, now, now+86400, "v2internal", "1.5.0", "123")
	fetchTarget, _ := productionClientPresentationFetchTarget()
	fetcher, _ := newClientPresentationFetcher(fetchTarget, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.String() != clientpresentationtrust.ManifestURLV3 || r.Header.Get("Authorization") != "" || r.Header.Get("User-Agent") != "" || r.Body != nil {
			t.Fatal("manifest fetch escaped boundary")
		}
		return clientPresentationHTTPResponse(200, doc, int64(len(doc))), nil
	}), verifier)
	store, _ := newClientPresentationStore()
	updater, _ := newClientPresentationUpdater(fetcher, repo, store)
	if r := updater.update(context.Background()); r.state != clientPresentationUpdateApplied || r.revision != 8 {
		t.Fatalf("update=%#v", r)
	}
	persisted, _ := os.ReadFile(target)
	if !bytes.Equal(persisted, doc) {
		t.Fatal("noncanonical persistence")
	}
	store2, _ := newClientPresentationStore()
	updater2, _ := newClientPresentationUpdater(fetcher, repo, store2)
	if r := updater2.update(context.Background()); r.state != clientPresentationUpdateApplied || r.revision != 8 {
		t.Fatalf("recover committed LKG=%#v", r)
	}
	candidate, _ := verifier.verifyV3(doc)
	store3, _ := newClientPresentationStore()
	updater3, _ := newClientPresentationUpdater(fetcher, repo, store3)
	if r := updater3.publishCommittedV3(candidate, clientPresentationCommitResult{revision: 8, changed: true}, errClientPresentationUncertain); r.state != clientPresentationUpdateUncertain || store3.revision() != 0 {
		t.Fatal("uncertain commit published")
	}
	if r := updater2.update(context.Background()); r.state != clientPresentationUpdateNoChange {
		t.Fatal("replay changed store")
	}
}

func TestClientPresentationV3FourPersonalWireSurfacesBaselineAndSignedUpdate(t *testing.T) {
	verifier, key := clientPresentationSigningFixture(t)
	now := currentMonotonicWallClockUnix()
	document := signedClientPresentationManifestV3ForTest(t, key, 2, now, now+86400, "v2internal", "1.5.0", "123456")
	verified, ok := verifier.verifyV3(document)
	if !ok {
		t.Fatal("fixture invalid")
	}
	expected := wantCompatibilityUserAgent
	api := "v1internal"
	seen := map[string]int{}
	transport, err := NewHTTPTransport(roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("User-Agent") != expected {
			t.Fatalf("wire UA=%q expected=%q", r.Header.Get("User-Agent"), expected)
		}
		if !strings.HasPrefix(r.URL.Path, "/"+api+":") {
			t.Fatalf("wire API=%s", r.URL.Path)
		}
		operation := strings.SplitN(r.URL.Path, ":", 2)[1]
		seen[operation]++
		switch operation {
		case "loadCodeAssist":
			return response(200, `{"cloudaicompanionProject":"sentinel-project"}`), nil
		case "fetchAvailableModels":
			return response(200, `{"models":{"gemini-test":{}},"agentModelSorts":[{"groups":[{"modelIds":["gemini-test"]}]}]}`), nil
		case "retrieveUserQuotaSummary":
			return response(200, `{"groups":[]}`), nil
		case "streamGenerateContent":
			return response(200, `data: {"response":{"candidates":[{"content":{"parts":[{"text":"ok"}]},"finishReason":"STOP"}]}}`+"\n\n"), nil
		default:
			t.Fatal("unexpected operation")
			return nil, nil
		}
	}))
	if err != nil {
		t.Fatal(err)
	}
	account := executionTestAccount(t, personalKind, personalScope)
	executor := executionTestExecutor(t, account, transport)
	for round := range 2 {
		if _, err := transport.fetchPersonalModels(context.Background(), account, []byte("SENTINEL_ACCESS_TOKEN")); err != nil {
			t.Fatal(err)
		}
		if _, err := transport.fetchPersonalQuota(context.Background(), account, []byte("SENTINEL_ACCESS_TOKEN")); err != nil {
			t.Fatal(err)
		}
		request := executionTestRequest(t, "gemini", account, "gemini-test", true, nil)
		if fact, present := executor.Execute(context.Background(), account, request, func(app.ExecutionEvent) error { return nil }).Fact(); present {
			t.Fatalf("execution failure=%s", fact)
		}
		for _, op := range []string{"loadCodeAssist", "fetchAvailableModels", "retrieveUserQuotaSummary", "streamGenerateContent"} {
			if seen[op] == 0 {
				t.Fatalf("surface %s untested", op)
			}
		}
		if round == 0 {
			if !transport.clientPresentation.applyPersonalV3(verified.presentation) {
				t.Fatal("signed update failed")
			}
			account.CredentialGeneration, _ = accounts.NewGeneration(2)
			executor = executionTestExecutor(t, account, transport)
			expected = "antigravity/cli/1.5.0 (aidev_client; os_type=" + runtime.GOOS + "; arch=" + runtime.GOARCH + "; cl=123456; auth_method=consumer)"
			api = "v2internal"
			seen = map[string]int{}
		}
	}
}

func TestClientPresentationV3OAuthTokenUserInfoAndRefreshIdentityIsolation(t *testing.T) {
	verifier, key := clientPresentationSigningFixture(t)
	now := currentMonotonicWallClockUnix()
	verified, ok := verifier.verifyV3(signedClientPresentationManifestV3ForTest(t, key, 2, now, now+86400, "v2internal", "1.5.0", "123"))
	if !ok {
		t.Fatal("fixture invalid")
	}
	requests := 0
	tripper := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		requests++
		if r.Header.Get("User-Agent") != "" {
			t.Fatal("Personal identity leaked to OAuth")
		}
		if r.URL.String() == userInfoEndpoint {
			return response(200, `{"sub":"sentinel-subject","email":"user@example.test","email_verified":true}`), nil
		}
		if r.URL.String() != tokenEndpoint {
			t.Fatal("unexpected OAuth target")
		}
		return response(200, `{"access_token":"SENTINEL_ACCESS","refresh_token":"SENTINEL_REFRESH","token_type":"Bearer","expires_in":3600}`), nil
	})
	transport, err := NewHTTPTransport(tripper)
	if err != nil {
		t.Fatal(err)
	}
	if !transport.clientPresentation.applyPersonalV3(verified.presentation) {
		t.Fatal("apply failed")
	}
	profile := mustProfile(t, personalKind, personalProfile)
	defer profile.Dispose()
	token, err := transport.ExchangeCode(context.Background(), profile, []byte("SENTINEL_CODE"), bytes.Repeat([]byte{'A'}, 43))
	if err != nil {
		t.Fatal(err)
	}
	defer token.Dispose()
	if _, err := transport.UserInfo(context.Background(), []byte("SENTINEL_ACCESS")); err != nil {
		t.Fatal(err)
	}
	connector := refreshTestConnector(t, tripper)
	defer connector.Dispose()
	connector.flow.transport.(*HTTPTransport).clientPresentation.applyPersonalV3(verified.presentation)
	kind := mustKind(t, personalKind)
	identity := mustSubject(t, "refresh-subject")
	account := testAccount(t, kind, identity, personalScope)
	credential, err := NewCredential(kind, identity, []byte("SENTINEL_CURRENT_REFRESH"))
	if err != nil {
		t.Fatal(err)
	}
	defer credential.Dispose()
	result, err := connector.Refresh(context.Background(), account, credential, func([]byte) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	result.Dispose()
	if requests != 3 {
		t.Fatalf("OAuth requests=%d", requests)
	}
}

func FuzzClientPresentationV3StrictManifest(f *testing.F) {
	key := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{0x42}, ed25519.SeedSize))
	verifier, _ := newClientPresentationVerifier(key.Public().(ed25519.PublicKey))
	dto := clientPresentationManifestV3DTO{SchemaVersion: 3, CompatibilityGeneration: 3, Revision: 1, IssuedAtUnix: 1770000000, ExpiresAtUnix: 1770086400, PersonalAPIVersion: "v1internal", PersonalClientVersion: "1.4.0", PersonalClientChangelist: "1000494485"}
	unsigned, _ := canonicalUnsignedClientPresentationV3Manifest(dto)
	dto.Signature = base64.StdEncoding.EncodeToString(ed25519.Sign(key, append([]byte(clientPresentationSigningDomainV3), unsigned...)))
	valid, _ := canonicalClientPresentationV3Manifest(dto)
	f.Add(valid)
	f.Add([]byte(`{"schema_version":3}`))
	f.Add([]byte("null"))
	f.Fuzz(func(t *testing.T, document []byte) {
		verified, ok := verifier.verifyV3(document)
		if !ok {
			return
		}
		if !verified.presentation.valid() || verified.canonical != string(document) || len(document) > 4096 {
			t.Fatal("accepted noncanonical or invalid manifest")
		}
	})
}
