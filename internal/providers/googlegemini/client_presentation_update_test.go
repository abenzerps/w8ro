package googlegemini

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestClientPresentationFetchTargetStrictFixedHTTPS(t *testing.T) {
	valid, ok := newClientPresentationFetchTarget("https://manifest.example.test/client-presentation.json")
	if !ok || !valid.valid() {
		t.Fatal("canonical HTTPS target rejected")
	}
	invalid := []string{
		"",
		"http://manifest.example.test/client-presentation.json",
		"HTTPS://manifest.example.test/client-presentation.json",
		"https://USER@manifest.example.test/client-presentation.json",
		"https://manifest.example.test",
		"https://manifest.example.test/a/../client-presentation.json",
		"https://MANIFEST.example.test/client-presentation.json",
		"https://manifest.example.test/client-presentation.json?revision=2",
		"https://manifest.example.test/client-presentation.json#fragment",
		"https://manifest.example.test/client presentation.json",
		"https://manifest.example.test/client-presentation.json\r\nInjected: true",
	}
	for _, value := range invalid {
		if target, accepted := newClientPresentationFetchTarget(value); accepted || target.valid() {
			t.Fatalf("invalid target accepted: %q", value)
		}
	}
}

func TestClientPresentationUpdateExactHTTPSGETCommitAndApply(t *testing.T) {
	repository, verifier, privateKey, _, targetPath := clientPresentationRepositoryV3Fixture(t)
	document := signedClientPresentationManifestForTest(t, privateKey, 3, "2.0.0", "210")
	server := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.Method != http.MethodGet || request.URL.Path != "/client-presentation.json" ||
			request.URL.RawQuery != "" || request.ContentLength != 0 {
			t.Fatalf("request shape = %s %s content-length=%d", request.Method, request.URL.String(), request.ContentLength)
		}
		body, err := io.ReadAll(request.Body)
		if err != nil || len(body) != 0 {
			t.Fatalf("GET body = %q/%v", body, err)
		}
		for _, header := range []string{
			"Authorization",
			"Cookie",
			"Content-Type",
			"User-Agent",
			"X-Goog-User-Project",
			"X-Goog-Api-Key",
		} {
			if request.Header.Get(header) != "" {
				t.Fatalf("forbidden request header %s present", header)
			}
		}
		writer.WriteHeader(http.StatusOK)
		_, _ = writer.Write(document)
	}))
	defer server.Close()

	store, updater := clientPresentationUpdaterForTest(
		t,
		repository,
		verifier,
		server.Client().Transport,
		server.URL+"/client-presentation.json",
	)
	result := updater.update(context.Background())
	if result.state != clientPresentationUpdateApplied ||
		result.failure != clientPresentationUpdateFailureNone || result.revision != 3 {
		t.Fatalf("update result = %#v", result)
	}
	loaded := repository.load(context.Background())
	if loaded.state != clientPresentationSignedLKG || loaded.snapshot.revision != 3 {
		t.Fatalf("committed LKG = %#v", loaded)
	}
	snapshot, ok := store.snapshot()
	if !ok || snapshot.revision != 3 || snapshot.personalDiscovery.value != "2.0.0" ||
		snapshot.personalExecution.value != "2.0.0" ||
		snapshot.personalLoad.value != "2.0.0" ||
		snapshot.personalQuota.value != "2.0.0" {
		t.Fatalf("runtime snapshot = %#v/%t", snapshot, ok)
	}
	persisted, err := os.ReadFile(targetPath)
	if err != nil || !bytes.Equal(persisted, document) {
		t.Fatal("canonical manifest was not committed byte-exact")
	}
}

func TestClientPresentationUpdateRedirectNeverHops(t *testing.T) {
	repository, verifier, privateKey, _, targetPath := clientPresentationRepositoryV3Fixture(t)
	document := signedClientPresentationManifestForTest(t, privateKey, 2, "2.0.0", "210")
	var redirectedHits atomic.Int32
	redirected := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		redirectedHits.Add(1)
		_, _ = writer.Write(document)
	}))
	defer redirected.Close()
	var originHits atomic.Int32
	origin := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		originHits.Add(1)
		http.Redirect(writer, request, redirected.URL+"/other-origin", http.StatusFound)
	}))
	defer origin.Close()

	store, updater := clientPresentationUpdaterForTest(
		t,
		repository,
		verifier,
		origin.Client().Transport,
		origin.URL+"/client-presentation.json",
	)
	result := updater.update(context.Background())
	if result.state != clientPresentationUpdateRejected ||
		result.failure != clientPresentationUpdateFailureFetchStatus {
		t.Fatalf("redirect result = %#v", result)
	}
	if originHits.Load() != 1 || redirectedHits.Load() != 0 {
		t.Fatalf("redirect hits origin/redirected = %d/%d", originHits.Load(), redirectedHits.Load())
	}
	assertClientPresentationBaselineUnchanged(t, store, targetPath)
}

func TestClientPresentationUpdateFailuresDoNotMutateLKGOrRuntime(t *testing.T) {
	for _, test := range []struct {
		name    string
		kind    string
		failure clientPresentationUpdateFailure
	}{
		{name: "non-2xx", kind: "status", failure: clientPresentationUpdateFailureFetchStatus},
		{name: "declared oversize", kind: "declared-oversize", failure: clientPresentationUpdateFailureFetchOversize},
		{name: "sentinel-read oversize", kind: "streamed-oversize", failure: clientPresentationUpdateFailureFetchOversize},
		{name: "invalid signature", kind: "invalid-signature", failure: clientPresentationUpdateFailureManifestInvalid},
		{name: "old signing domain", kind: "old-domain", failure: clientPresentationUpdateFailureManifestInvalid},
		{name: "unsupported schema 1", kind: "schema-1", failure: clientPresentationUpdateFailureManifestInvalid},
		{name: "unsupported schema 2", kind: "schema-2", failure: clientPresentationUpdateFailureManifestInvalid},
		{name: "transport", kind: "transport", failure: clientPresentationUpdateFailureFetchTransport},
		{name: "timeout", kind: "timeout", failure: clientPresentationUpdateFailureFetchTimeout},
		{name: "canceled", kind: "canceled", failure: clientPresentationUpdateFailureFetchCanceled},
	} {
		t.Run(test.name, func(t *testing.T) {
			repository, verifier, privateKey, _, targetPath := clientPresentationRepositoryV3Fixture(t)
			seed := verifiedManifestForRepositoryTest(t, verifier, privateKey, 2, "1.2.3", "124")
			commitClientPresentationForTest(t, repository, 0, seed)
			before, err := os.ReadFile(targetPath)
			if err != nil {
				t.Fatal(err)
			}
			store, ok := newClientPresentationStore()
			if !ok || !store.applyPersonalV3(seed.presentation) {
				t.Fatal("failed to seed runtime presentation")
			}
			wrongPrivateKey := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{0x55}, ed25519.SeedSize))
			invalidSignature := signedClientPresentationManifestForTest(t, wrongPrivateKey, 3, "2.0.0", "210")
			var calls atomic.Int32
			roundTripper := roundTripFunc(func(request *http.Request) (*http.Response, error) {
				calls.Add(1)
				switch test.kind {
				case "status":
					return clientPresentationHTTPResponse(http.StatusServiceUnavailable, []byte("SENTINEL_PROVIDER_BODY"), -1), nil
				case "declared-oversize":
					return clientPresentationHTTPResponse(http.StatusOK, nil, maxClientPresentationManifestBytes+1), nil
				case "streamed-oversize":
					return clientPresentationHTTPResponse(
						http.StatusOK,
						bytes.Repeat([]byte{'x'}, maxClientPresentationManifestBytes+1),
						-1,
					), nil
				case "old-domain", "schema-1", "schema-2":
					document := signedClientPresentationManifestForTest(t, privateKey, 3, "2.0.0", "210")
					domain := clientPresentationSigningDomainV3
					if test.kind == "old-domain" {
						domain = oldClientPresentationDomainForTest()
					} else {
						schema := "1"
						if test.kind == "schema-2" {
							schema = "2"
						}
						document = bytes.Replace(document, []byte(`"schema_version": 3`), []byte(`"schema_version": `+schema), 1)
						document = bytes.Replace(document, []byte(`"compatibility_generation": 3`), []byte(`"compatibility_generation": `+schema), 1)
					}
					document = resignClientPresentationV3ForTest(t, privateKey, document, domain)
					return clientPresentationHTTPResponse(http.StatusOK, document, int64(len(document))), nil
				case "invalid-signature":
					return clientPresentationHTTPResponse(http.StatusOK, invalidSignature, int64(len(invalidSignature))), nil
				case "transport":
					return nil, errors.New("SENTINEL_RAW_TRANSPORT_ERROR")
				case "timeout":
					<-request.Context().Done()
					return nil, request.Context().Err()
				case "canceled":
					t.Fatal("canceled request reached RoundTripper")
				}
				return nil, errors.New("unexpected test kind")
			})
			target, targetOK := newClientPresentationFetchTarget("https://manifest.example.test/client-presentation.json")
			if !targetOK {
				t.Fatal("test target rejected")
			}
			fetcher, fetcherOK := newClientPresentationFetcher(target, roundTripper, verifier)
			updater, updaterOK := newClientPresentationUpdater(fetcher, repository, store)
			if !fetcherOK || !updaterOK {
				t.Fatal("test updater construction failed")
			}
			ctx := context.Background()
			var cancel context.CancelFunc = func() {}
			if test.kind == "timeout" {
				ctx, cancel = context.WithTimeout(ctx, 20*time.Millisecond)
			} else if test.kind == "canceled" {
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			}
			defer cancel()
			result := updater.update(ctx)
			if result.state != clientPresentationUpdateRejected || result.failure != test.failure || result.revision != 0 {
				t.Fatalf("failure result = %#v", result)
			}
			after, readErr := os.ReadFile(targetPath)
			if readErr != nil || !bytes.Equal(after, before) {
				t.Fatal("rejected update mutated LKG")
			}
			snapshot, snapshotOK := store.snapshot()
			if !snapshotOK || snapshot.revision != 2 ||
				snapshot.personalDiscovery.value != "1.2.3" ||
				snapshot.personalExecution.value != "1.2.3" {
				t.Fatalf("rejected update mutated runtime = %#v/%t", snapshot, snapshotOK)
			}
			if test.kind == "canceled" && calls.Load() != 0 {
				t.Fatalf("canceled update HTTP calls = %d", calls.Load())
			}
		})
	}
}

func TestClientPresentationUpdateRecoversInvalidSafeLKG(t *testing.T) {
	repository, verifier, privateKey, _, targetPath := clientPresentationRepositoryV3Fixture(t)
	if err := os.WriteFile(targetPath, []byte("{corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	document := signedClientPresentationManifestForTest(t, privateKey, 4, "2.0.0", "210")
	store, updater := clientPresentationUpdaterForTest(
		t,
		repository,
		verifier,
		roundTripFunc(func(*http.Request) (*http.Response, error) {
			return clientPresentationHTTPResponse(http.StatusOK, document, int64(len(document))), nil
		}),
		"https://manifest.example.test/client-presentation.json",
	)
	result := updater.update(context.Background())
	if result.state != clientPresentationUpdateApplied || result.revision != 4 {
		t.Fatalf("recovery update = %#v", result)
	}
	if loaded := repository.load(context.Background()); loaded.state != clientPresentationSignedLKG || loaded.snapshot.revision != 4 {
		t.Fatalf("recovered LKG = %#v", loaded)
	}
	if snapshot, ok := store.snapshot(); !ok || snapshot.revision != 4 {
		t.Fatalf("recovered runtime = %#v/%t", snapshot, ok)
	}
}

func TestClientPresentationUpdateReplayAndConcurrentSameRevision(t *testing.T) {
	repository, verifier, privateKey, _, targetPath := clientPresentationRepositoryV3Fixture(t)
	seed := verifiedManifestForRepositoryTest(t, verifier, privateKey, 2, "1.2.3", "124")
	commitClientPresentationForTest(t, repository, 0, seed)
	document := signedClientPresentationManifestForTest(t, privateKey, 3, "2.0.0", "210")
	store, updater := clientPresentationUpdaterForTest(
		t,
		repository,
		verifier,
		roundTripFunc(func(*http.Request) (*http.Response, error) {
			return clientPresentationHTTPResponse(http.StatusOK, document, int64(len(document))), nil
		}),
		"https://manifest.example.test/client-presentation.json",
	)
	if !store.applyPersonalV3(seed.presentation) {
		t.Fatal("failed to seed runtime store")
	}

	results := make(chan clientPresentationUpdateResult, 2)
	var wait sync.WaitGroup
	for range 2 {
		wait.Add(1)
		go func() {
			defer wait.Done()
			results <- updater.update(context.Background())
		}()
	}
	wait.Wait()
	close(results)
	applied, noChange := 0, 0
	for result := range results {
		switch result.state {
		case clientPresentationUpdateApplied:
			applied++
		case clientPresentationUpdateNoChange:
			noChange++
		default:
			t.Fatalf("concurrent result = %#v", result)
		}
	}
	if applied != 1 || noChange != 1 {
		t.Fatalf("concurrent applied/no-change = %d/%d", applied, noChange)
	}
	committed, err := os.ReadFile(targetPath)
	if err != nil || !bytes.Equal(committed, document) {
		t.Fatal("concurrent winner was not canonical revision 3")
	}
	if snapshot, ok := store.snapshot(); !ok || snapshot.revision != 3 {
		t.Fatalf("concurrent runtime = %#v/%t", snapshot, ok)
	}
	beforeReplay := bytes.Clone(committed)
	if replay := updater.update(context.Background()); replay.state != clientPresentationUpdateNoChange || replay.failure != 0 {
		t.Fatalf("replay result = %#v", replay)
	}
	afterReplay, _ := os.ReadFile(targetPath)
	if !bytes.Equal(afterReplay, beforeReplay) {
		t.Fatal("replay mutated LKG")
	}
	lowerDocument := signedClientPresentationManifestForTest(t, privateKey, 2, "1.0.0", "101")
	lowerTarget, targetOK := newClientPresentationFetchTarget("https://manifest.example.test/client-presentation.json")
	lowerFetcher, fetcherOK := newClientPresentationFetcher(
		lowerTarget,
		roundTripFunc(func(*http.Request) (*http.Response, error) {
			return clientPresentationHTTPResponse(http.StatusOK, lowerDocument, int64(len(lowerDocument))), nil
		}),
		verifier,
	)
	lowerUpdater, updaterOK := newClientPresentationUpdater(lowerFetcher, repository, store)
	if !targetOK || !fetcherOK || !updaterOK {
		t.Fatal("lower-revision updater construction failed")
	}
	if stale := lowerUpdater.update(context.Background()); stale.state != clientPresentationUpdateNoChange || stale.failure != 0 {
		t.Fatalf("stale result = %#v", stale)
	}
	afterStale, _ := os.ReadFile(targetPath)
	if !bytes.Equal(afterStale, beforeReplay) {
		t.Fatal("stale update mutated LKG")
	}
}

func TestClientPresentationUpdateUncertainAndApplyInvariantNeverPublish(t *testing.T) {
	verifier, privateKey := clientPresentationSigningFixture(t)
	store, ok := newClientPresentationStore()
	if !ok {
		t.Fatal("newClientPresentationStore failed")
	}
	seed := verifiedManifestForRepositoryTest(t, verifier, privateKey, 2, "1.2.3", "124")
	if !store.applyPersonalV3(seed.presentation) {
		t.Fatal("failed to seed runtime")
	}
	candidate := verifiedManifestForRepositoryTest(t, verifier, privateKey, 3, "2.0.0", "210")
	updater := &clientPresentationUpdater{store: store}
	uncertain := updater.publishCommittedV3(
		candidate,
		clientPresentationCommitResult{revision: 3, changed: true},
		errClientPresentationUncertain,
	)
	if uncertain.state != clientPresentationUpdateUncertain ||
		uncertain.failure != clientPresentationUpdateFailureCommitUncertain {
		t.Fatalf("uncertain result = %#v", uncertain)
	}
	invalid := updater.publishCommittedV3(
		candidate,
		clientPresentationCommitResult{revision: 4, changed: true},
		nil,
	)
	if invalid.state != clientPresentationUpdateRejected ||
		invalid.failure != clientPresentationUpdateFailureApplyInvariant {
		t.Fatalf("apply-invariant result = %#v", invalid)
	}
	if snapshot, snapshotOK := store.snapshot(); !snapshotOK || snapshot.revision != 2 {
		t.Fatalf("uncommitted candidate reached runtime = %#v/%t", snapshot, snapshotOK)
	}
}

func TestClientPresentationUpdateReconcilesVerifiedLKGAfterUncertainCommit(t *testing.T) {
	for _, test := range []struct {
		name       string
		revision   uint64
		version    string
		changelist string
	}{
		{name: "same fetched revision", revision: 3, version: "2.0.0", changelist: "210"},
		{name: "stale fetched revision", revision: 2, version: "1.2.3", changelist: "124"},
	} {
		t.Run(test.name, func(t *testing.T) {
			repository, verifier, privateKey, _, targetPath := clientPresentationRepositoryV3Fixture(t)
			seed := verifiedManifestForRepositoryTest(t, verifier, privateKey, 2, "1.2.3", "124")
			commitClientPresentationForTest(t, repository, 0, seed)
			persisted := verifiedManifestForRepositoryTest(t, verifier, privateKey, 3, "2.0.0", "210")
			commitClientPresentationForTest(t, repository, 2, persisted)
			before, err := os.ReadFile(targetPath)
			if err != nil || !bytes.Equal(before, []byte(persisted.canonical)) {
				t.Fatal("simulated uncertain commit did not persist canonical LKG")
			}

			fetched := signedClientPresentationManifestForTest(
				t,
				privateKey,
				test.revision,
				test.version,
				test.changelist,
			)
			store, updater := clientPresentationUpdaterForTest(
				t,
				repository,
				verifier,
				roundTripFunc(func(*http.Request) (*http.Response, error) {
					return clientPresentationHTTPResponse(http.StatusOK, fetched, int64(len(fetched))), nil
				}),
				"https://manifest.example.test/client-presentation.json",
			)
			if !store.applyPersonalV3(seed.presentation) {
				t.Fatal("failed to seed stale runtime snapshot")
			}
			uncertain := updater.publishCommittedV3(
				persisted,
				clientPresentationCommitResult{revision: 3, changed: true},
				errClientPresentationUncertain,
			)
			if uncertain.state != clientPresentationUpdateUncertain ||
				uncertain.failure != clientPresentationUpdateFailureCommitUncertain {
				t.Fatalf("simulated uncertain outcome = %#v", uncertain)
			}
			if stale, ok := store.snapshot(); !ok || stale.revision != 2 {
				t.Fatalf("uncertain outcome published runtime = %#v/%t", stale, ok)
			}

			result := updater.update(context.Background())
			if result.state != clientPresentationUpdateApplied ||
				result.failure != clientPresentationUpdateFailureNone || result.revision != 3 {
				t.Fatalf("LKG reconciliation result = %#v", result)
			}
			snapshot, ok := store.snapshot()
			if !ok || snapshot.revision != 3 || snapshot.personalDiscovery.value != "2.0.0" ||
				snapshot.personalExecution.value != "2.0.0" {
				t.Fatalf("reconciled runtime snapshot = %#v/%t", snapshot, ok)
			}
			after, readErr := os.ReadFile(targetPath)
			if readErr != nil || !bytes.Equal(after, before) {
				t.Fatal("LKG reconciliation rewrote committed bytes")
			}
		})
	}
}

func clientPresentationUpdaterForTest(
	t *testing.T,
	repository *clientPresentationRepository,
	verifier *clientPresentationVerifier,
	roundTripper http.RoundTripper,
	targetValue string,
) (*clientPresentationStore, *clientPresentationUpdater) {
	t.Helper()
	target, ok := newClientPresentationFetchTarget(targetValue)
	if !ok {
		t.Fatal("newClientPresentationFetchTarget failed")
	}
	fetcher, ok := newClientPresentationFetcher(target, roundTripper, verifier)
	if !ok {
		t.Fatal("newClientPresentationFetcher failed")
	}
	store, ok := newClientPresentationStore()
	if !ok {
		t.Fatal("newClientPresentationStore failed")
	}
	updater, ok := newClientPresentationUpdater(fetcher, repository, store)
	if !ok {
		t.Fatal("newClientPresentationUpdater failed")
	}
	return store, updater
}

func clientPresentationHTTPResponse(status int, body []byte, contentLength int64) *http.Response {
	return &http.Response{
		StatusCode:    status,
		Header:        make(http.Header),
		Body:          io.NopCloser(bytes.NewReader(body)),
		ContentLength: contentLength,
	}
}

func assertClientPresentationBaselineUnchanged(
	t *testing.T,
	store *clientPresentationStore,
	targetPath string,
) {
	t.Helper()
	if _, err := os.Stat(targetPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("rejected update created LKG: %v", err)
	}
	if snapshot, ok := store.snapshot(); !ok || snapshot.revision != 0 {
		t.Fatalf("rejected update changed baseline = %#v/%t", snapshot, ok)
	}
}

func TestClientPresentationUpdateV3RollbackToSafeValuesWithHigherRevision(t *testing.T) {
	repository, verifier, privateKey, _, _ := clientPresentationRepositoryV3Fixture(t)
	now := currentMonotonicWallClockUnix()
	issuedAt := now
	expiresAt := now + 86400

	docRev2 := signedClientPresentationManifestV3ForTest(t, privateKey, 2, issuedAt, expiresAt, "v2internal", "2.0.0", "210")
	docRev3 := signedClientPresentationManifestV3ForTest(t, privateKey, 3, issuedAt, expiresAt, "v1internal", "1.1.13", "1113")

	var currentDoc atomic.Pointer[[]byte]
	currentDoc.Store(&docRev2)

	store, updater := clientPresentationUpdaterForTest(
		t,
		repository,
		verifier,
		roundTripFunc(func(*http.Request) (*http.Response, error) {
			doc := *currentDoc.Load()
			return clientPresentationHTTPResponse(http.StatusOK, doc, int64(len(doc))), nil
		}),
		"https://manifest.example.test/client-presentation-v3.json",
	)

	// First update applies rev 2
	res1 := updater.update(context.Background())
	if res1.state != clientPresentationUpdateApplied || res1.revision != 2 {
		t.Fatalf("rev 2 update = %#v", res1)
	}
	s1, _ := store.snapshot()
	if s1.personalAPIVersion != "v2internal" || s1.personalDiscovery.value != "2.0.0" {
		t.Fatalf("snapshot 1 = %#v", s1)
	}

	// Next manifest is revision 3 rolling back to v1internal and 1.1.13
	currentDoc.Store(&docRev3)
	res2 := updater.update(context.Background())
	if res2.state != clientPresentationUpdateApplied || res2.revision != 3 {
		t.Fatalf("rollback update = %#v", res2)
	}
	s2, _ := store.snapshot()
	if s2.personalAPIVersion != "v1internal" || s2.personalDiscovery.value != "1.1.13" || s2.personalExecution.value != "1.1.13" {
		t.Fatalf("snapshot after rollback = %#v", s2)
	}
}

func TestClientPresentationUpdateV3RejectsExpiredOrIncompatibleGeneration(t *testing.T) {
	repository, verifier, privateKey, _, targetPath := clientPresentationRepositoryV3Fixture(t)
	now := currentMonotonicWallClockUnix()

	for _, test := range []struct {
		name     string
		document []byte
	}{
		{
			name: "expired",
			document: signedClientPresentationManifestV3ForTest(
				t, privateKey, 1, now-3600, now-10, "v1internal", "1.1.13", "1113",
			),
		},
		{
			name: "future start exceeds 5 minutes",
			document: signedClientPresentationManifestV3ForTest(
				t, privateKey, 1, now+301, now+86400, "v1internal", "1.1.13", "1113",
			),
		},
		{
			name: "incompatible generation",
			document: canonicalManifestV3ForTest(
				t, 3, 2, 1, now, now+86400, "v1internal", "1.1.13", "1113",
				manifestV3SignatureForTest(t, privateKey, 1, now, now+86400, "v1internal", "1.1.13", "1113"),
			),
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			store, updater := clientPresentationUpdaterForTest(
				t,
				repository,
				verifier,
				roundTripFunc(func(*http.Request) (*http.Response, error) {
					return clientPresentationHTTPResponse(http.StatusOK, test.document, int64(len(test.document))), nil
				}),
				"https://manifest.example.test/client-presentation-v3.json",
			)
			result := updater.update(context.Background())
			if result.state != clientPresentationUpdateRejected ||
				result.failure != clientPresentationUpdateFailureManifestInvalid {
				t.Fatalf("result = %#v, want ManifestInvalid", result)
			}
			assertClientPresentationBaselineUnchanged(t, store, targetPath)
		})
	}
}

func TestClientPresentationUpdateReconcilesDiskLKGOnFetchFailureAndStaleCAS(t *testing.T) {
	t.Run("fetch failure with ctx active reconciles higher active disk LKG", func(t *testing.T) {
		repository, verifier, privateKey, _, targetPath := clientPresentationRepositoryV3Fixture(t)
		now := currentMonotonicWallClockUnix()
		doc := signedClientPresentationManifestV3ForTest(
			t, privateKey, 2, now-60, now+86400, "v2internal", "2.0.0", "2000",
		)
		if err := os.WriteFile(targetPath, doc, 0o600); err != nil {
			t.Fatal(err)
		}
		store, updater := clientPresentationUpdaterForTest(
			t,
			repository,
			verifier,
			roundTripFunc(func(*http.Request) (*http.Response, error) {
				return nil, errors.New("network unavailable")
			}),
			"https://manifest.example.test/client-presentation-v3.json",
		)
		res := updater.update(context.Background())
		if res.state != clientPresentationUpdateApplied || res.revision != 2 {
			t.Fatalf("update() = %#v; want Applied rev 2", res)
		}
		if store.revision() != 2 {
			t.Fatalf("store.revision() = %d; want 2", store.revision())
		}
	})

	t.Run("fetch failure with higher inactive disk LKG updates floor and preserves fetch error", func(t *testing.T) {
		repository, verifier, privateKey, _, targetPath := clientPresentationRepositoryV3Fixture(t)
		now := currentMonotonicWallClockUnix()
		doc := signedClientPresentationManifestV3ForTest(
			t, privateKey, 3, now-7200, now-60, "v2internal", "2.0.0", "2000",
		)
		if err := os.WriteFile(targetPath, doc, 0o600); err != nil {
			t.Fatal(err)
		}
		store, updater := clientPresentationUpdaterForTest(
			t,
			repository,
			verifier,
			roundTripFunc(func(*http.Request) (*http.Response, error) {
				return nil, errors.New("network unavailable")
			}),
			"https://manifest.example.test/client-presentation-v3.json",
		)
		res := updater.update(context.Background())
		if res.state != clientPresentationUpdateRejected ||
			res.failure != clientPresentationUpdateFailureFetchTransport {
			t.Fatalf("update() = %#v; want Rejected FetchTransport", res)
		}
		if store.revision() != 3 {
			t.Fatalf("store.revision() = %d; want 3 (floor recorded via setInitialLKG)", store.revision())
		}
	})

	t.Run("fetch failure with canceled parent ctx skips disk reconciliation", func(t *testing.T) {
		repository, verifier, privateKey, _, targetPath := clientPresentationRepositoryV3Fixture(t)
		now := currentMonotonicWallClockUnix()
		doc := signedClientPresentationManifestV3ForTest(
			t, privateKey, 2, now-60, now+86400, "v2internal", "2.0.0", "2000",
		)
		if err := os.WriteFile(targetPath, doc, 0o600); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		store, updater := clientPresentationUpdaterForTest(
			t,
			repository,
			verifier,
			roundTripFunc(func(*http.Request) (*http.Response, error) {
				cancel()
				return nil, context.Canceled
			}),
			"https://manifest.example.test/client-presentation-v3.json",
		)
		res := updater.update(ctx)
		if res.state != clientPresentationUpdateRejected ||
			res.failure != clientPresentationUpdateFailureFetchCanceled {
			t.Fatalf("update() = %#v; want FetchCanceled", res)
		}
		if store.revision() != 0 {
			t.Fatalf("store.revision() = %d; want 0", store.revision())
		}
	})

	t.Run("concurrent higher revision race in publishCommittedV3 returns NoChange", func(t *testing.T) {
		repository, verifier, privateKey, _, _ := clientPresentationRepositoryV3Fixture(t)
		now := currentMonotonicWallClockUnix()
		docRev2 := signedClientPresentationManifestV3ForTest(
			t, privateKey, 2, now-60, now+86400, "v1internal", "1.1.13", "1113",
		)
		docRev3 := signedClientPresentationManifestV3ForTest(
			t, privateKey, 3, now-60, now+86400, "v2internal", "2.0.0", "2000",
		)
		v2, ok := verifier.verifyV3(docRev2)
		if !ok {
			t.Fatal("verifyV3 rev2 failed")
		}
		v3, ok := verifier.verifyV3(docRev3)
		if !ok {
			t.Fatal("verifyV3 rev3 failed")
		}
		store, updater := clientPresentationUpdaterForTest(
			t,
			repository,
			verifier,
			roundTripFunc(func(*http.Request) (*http.Response, error) {
				return nil, errors.New("unused")
			}),
			"https://manifest.example.test/client-presentation-v3.json",
		)
		if !store.applyPersonalV3(v3.presentation) {
			t.Fatal("applyPersonalV3 rev3 failed")
		}
		res := updater.publishCommittedV3(v2, clientPresentationCommitResult{changed: true, revision: 2}, nil)
		if res.state != clientPresentationUpdateNoChange {
			t.Fatalf("publishCommittedV3 behind store = %#v; want NoChange", res)
		}
	})

	t.Run("stale CAS reconciles strictly-higher active disk LKG", func(t *testing.T) {
		repository, verifier, privateKey, _, targetPath := clientPresentationRepositoryV3Fixture(t)
		now := currentMonotonicWallClockUnix()
		docRev2 := signedClientPresentationManifestV3ForTest(
			t, privateKey, 2, now-60, now+86400, "v1internal", "1.1.13", "1113",
		)
		docRev3 := signedClientPresentationManifestV3ForTest(
			t, privateKey, 3, now-60, now+86400, "v2internal", "2.0.0", "2000",
		)
		if err := os.WriteFile(targetPath, docRev3, 0o600); err != nil {
			t.Fatal(err)
		}
		v2, ok := verifier.verifyV3(docRev2)
		if !ok {
			t.Fatal("verifyV3 rev2 failed")
		}
		store, updater := clientPresentationUpdaterForTest(
			t,
			repository,
			verifier,
			roundTripFunc(func(*http.Request) (*http.Response, error) {
				return nil, errors.New("unused")
			}),
			"https://manifest.example.test/client-presentation-v3.json",
		)
		res := updater.handleCommitV3Result(
			context.Background(),
			context.Background(),
			v2,
			clientPresentationCommitResult{},
			errClientPresentationStale,
		)
		if res.state != clientPresentationUpdateApplied || res.revision != 3 {
			t.Fatalf("stale CAS result = %#v; want Applied rev 3", res)
		}
		if store.revision() != 3 {
			t.Fatalf("store.revision() = %d; want 3", store.revision())
		}
	})

	t.Run("disk LKG expiring during fetch does not return Applied and preserves fetch error", func(t *testing.T) {
		repository, verifier, privateKey, _, targetPath := clientPresentationRepositoryV3Fixture(t)
		currentNow := currentMonotonicWallClockUnix()
		doc := signedClientPresentationManifestV3ForTest(
			t, privateKey, 2, currentNow-60, currentNow+3, "v2internal", "2.0.0", "2000",
		)
		if err := os.WriteFile(targetPath, doc, 0o600); err != nil {
			t.Fatal(err)
		}
		store, updater := clientPresentationUpdaterForTest(
			t,
			repository,
			verifier,
			roundTripFunc(func(*http.Request) (*http.Response, error) {
				// Simulate 5s network fetch crossing the LKG expiry.
				currentNow += 5
				return nil, errors.New("network timeout")
			}),
			"https://manifest.example.test/client-presentation-v3.json",
		)
		updater.nowFunc = func() int64 { return currentNow }

		res := updater.update(context.Background())
		if res.state != clientPresentationUpdateRejected ||
			res.failure != clientPresentationUpdateFailureFetchTransport {
			t.Fatalf("update() = %#v; want Rejected FetchTransport", res)
		}
		if store.revision() != 2 {
			t.Fatalf("store.revision() = %d; want 2 (floor recorded via setInitialLKG)", store.revision())
		}
	})

	t.Run("fetch failure with concurrent higher snapshot during reconcileLocalLKG preserves fetch error instead of NoChange", func(t *testing.T) {
		repository, verifier, privateKey, _, targetPath := clientPresentationRepositoryV3Fixture(t)
		now := currentMonotonicWallClockUnix()
		docRev2 := signedClientPresentationManifestV3ForTest(
			t, privateKey, 2, now-60, now+86400, "v2internal", "2.0.0", "2000",
		)
		docRev3Expired := signedClientPresentationManifestV3ForTest(
			t, privateKey, 3, now-7200, now-60, "v2internal", "2.0.0", "2000",
		)
		if err := os.WriteFile(targetPath, docRev2, 0o600); err != nil {
			t.Fatal(err)
		}
		v3, ok := verifier.verifyV3(docRev3Expired)
		if !ok {
			t.Fatal("verifyV3 rev3 failed")
		}
		snap3, ok := v3.presentation.snapshot()
		if !ok {
			t.Fatal("snapshot rev3 failed")
		}
		store, updater := clientPresentationUpdaterForTest(
			t,
			repository,
			verifier,
			roundTripFunc(func(*http.Request) (*http.Response, error) {
				return nil, errors.New("network unavailable")
			}),
			"https://manifest.example.test/client-presentation-v3.json",
		)
		hookRan := false
		updater.beforeApplyReconciled = func() {
			// Concurrent writer installs higher inactive snapshot AFTER load and BEFORE applyCandidateV3.
			hookRan = true
			store.setInitialLKG(snap3)
		}
		res := updater.update(context.Background())
		if !hookRan {
			t.Fatal("beforeApplyReconciled hook was not reached")
		}
		if res.state != clientPresentationUpdateRejected ||
			res.failure != clientPresentationUpdateFailureFetchTransport {
			t.Fatalf("update() = %#v; want Rejected FetchTransport (not NoChange)", res)
		}
		if store.revision() != 3 {
			t.Fatalf("store.revision() = %d; want 3", store.revision())
		}
	})
}

func TestClientPresentationUpdateExpiredV3LKGPreservesRevisionFloorAcrossRestart(t *testing.T) {
	repository, verifier, privateKey, _, _ := clientPresentationRepositoryV3Fixture(t)
	now := currentMonotonicWallClockUnix()

	// 1. Commit an expired V3 manifest with revision 5 to repository (simulating prior persistence)
	expiredDoc := signedClientPresentationManifestV3ForTest(
		t, privateKey, 5, now-3600, now-10, "v2internal", "2.0.0", "1000494485",
	)
	candidateExpired, ok := verifier.verifyV3(expiredDoc)
	if !ok {
		t.Fatal("expired doc failed verifyV3")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if _, err := repository.commitV3(ctx, 0, candidateExpired); err != nil {
		t.Fatal(err)
	}

	// 2. Simulate process start: load LKG from repository
	loaded := repository.load(context.Background())
	if loaded.state != clientPresentationSignedLKG || loaded.snapshot.revision != 5 {
		t.Fatalf("loaded LKG = %#v", loaded)
	}

	// 3. Initialize store: snapshot expired, so store sets initial LKG floor
	store, ok := newClientPresentationStore()
	if !ok {
		t.Fatal("newClientPresentationStore failed")
	}
	store.setInitialLKG(loaded.snapshot)

	// Verify runtime snapshot is baseline (because revision 5 is expired)
	current, _ := store.snapshot()
	if current.revision != 0 || current.personalAPIVersion != "v1internal" {
		t.Fatalf("initial snapshot = %#v, want baseline", current)
	}

	// 4. Fetch candidate with lower revision (4) or equal revision (5): MUST be rejected / no change
	docRev5 := signedClientPresentationManifestV3ForTest(
		t, privateKey, 5, now, now+86400, "v2internal", "2.0.0", "1000494485",
	)
	target, _ := newClientPresentationFetchTarget("https://manifest.example.test/client-presentation-v3.json")
	fetcherRev5, _ := newClientPresentationFetcher(
		target,
		roundTripFunc(func(*http.Request) (*http.Response, error) {
			return clientPresentationHTTPResponse(http.StatusOK, docRev5, int64(len(docRev5))), nil
		}),
		verifier,
	)
	updaterRev5, _ := newClientPresentationUpdater(fetcherRev5, repository, store)
	res5 := updaterRev5.update(context.Background())
	if res5.state != clientPresentationUpdateNoChange {
		t.Fatalf("equal revision update result = %#v, want NoChange", res5)
	}

	// 5. Fetch candidate with higher revision (6): MUST succeed and apply
	docRev6 := signedClientPresentationManifestV3ForTest(
		t, privateKey, 6, now, now+86400, "v3internal", "3.0.0", "1000494486",
	)
	fetcherRev6, _ := newClientPresentationFetcher(
		target,
		roundTripFunc(func(*http.Request) (*http.Response, error) {
			return clientPresentationHTTPResponse(http.StatusOK, docRev6, int64(len(docRev6))), nil
		}),
		verifier,
	)
	updaterRev6, _ := newClientPresentationUpdater(fetcherRev6, repository, store)
	res6 := updaterRev6.update(context.Background())
	if res6.state != clientPresentationUpdateApplied || res6.revision != 6 {
		t.Fatalf("higher revision update result = %#v, want Applied", res6)
	}

	s6, _ := store.snapshot()
	if s6.revision != 6 || s6.personalAPIVersion != "v3internal" ||
		s6.personalDiscovery.value != "3.0.0" || s6.personalExecution.value != "3.0.0" ||
		s6.personalClientChangelist != "1000494486" {
		t.Fatalf("snapshot after rev 6 = %#v", s6)
	}
}

func TestClientPresentationUpdateTimingSingleMonotonicNowNoApplyInvariant(t *testing.T) {
	repository, verifier, privateKey, _, _ := clientPresentationRepositoryV3Fixture(t)
	now := currentMonotonicWallClockUnix()
	expiresAt := now + 5
	shortLivedDoc := signedClientPresentationManifestV3ForTest(
		t, privateKey, 2, now-10, expiresAt, "v2internal", "2.0.0", "210",
	)

	store, updater := clientPresentationUpdaterForTest(
		t,
		repository,
		verifier,
		roundTripFunc(func(request *http.Request) (*http.Response, error) {
			// Advance clock past expiry between fetch admission and apply
			observeWallClock(expiresAt + 10)
			return clientPresentationHTTPResponse(http.StatusOK, shortLivedDoc, int64(len(shortLivedDoc))), nil
		}),
		"https://manifest.example.test/client-presentation-v3.json",
	)

	result := updater.update(context.Background())
	// MUST NOT fail with ApplyInvariant! Must be applied because admission used single monotonic now
	if result.state != clientPresentationUpdateApplied || result.revision != 2 {
		t.Fatalf("update with clock advance past expiry result = %#v, want Applied revision 2", result)
	}

	// Floor is preserved as revision 2
	if store.revision() != 2 {
		t.Fatalf("store revision floor = %d, want 2", store.revision())
	}

	// But snapshot seen by provider operations is immediately embedded baseline because candidate is now expired
	current, ok := store.snapshot()
	if !ok || current.revision != 0 || current.personalAPIVersion != baselinePersonalAPIVersion {
		t.Fatalf("runtime snapshot = %#v, want baseline due to expiry", current)
	}
}

type trackingReadCloser struct {
	reader io.Reader
	closed atomic.Bool
}

func (body *trackingReadCloser) Read(p []byte) (int, error) {
	if body.reader == nil {
		return 0, io.EOF
	}
	return body.reader.Read(p)
}

func (body *trackingReadCloser) Close() error {
	body.closed.Store(true)
	return nil
}

func TestClientPresentationUpdateEnforcesAcceptEncodingIdentityExact200AndContentEncoding(t *testing.T) {
	t.Run("sends Accept-Encoding identity and accepts exact 200 with empty or identity Content-Encoding", func(t *testing.T) {
		for _, test := range []struct {
			name            string
			contentEncoding []string
		}{
			{name: "empty"},
			{name: "identity", contentEncoding: []string{"identity"}},
			{name: "uppercase identity with spaces", contentEncoding: []string{" IDENTITY "}},
			{name: "multiple identity values", contentEncoding: []string{"identity", "identity"}},
		} {
			t.Run(test.name, func(t *testing.T) {
				repository, verifier, privateKey, _, _ := clientPresentationRepositoryV3Fixture(t)
				document := signedClientPresentationManifestForTest(t, privateKey, 2, "2.0.0", "210")
				store, updater := clientPresentationUpdaterForTest(
					t,
					repository,
					verifier,
					roundTripFunc(func(request *http.Request) (*http.Response, error) {
						if got := request.Header.Get("Accept-Encoding"); got != "identity" {
							t.Fatalf("Accept-Encoding = %q, want identity", got)
						}
						if got := request.Header.Get("User-Agent"); got != "" {
							t.Fatalf("User-Agent = %q, want empty", got)
						}
						header := make(http.Header)
						for _, value := range test.contentEncoding {
							header.Add("Content-Encoding", value)
						}
						return &http.Response{
							StatusCode:    http.StatusOK,
							Header:        header,
							Body:          io.NopCloser(bytes.NewReader(document)),
							ContentLength: int64(len(document)),
						}, nil
					}),
					"https://manifest.example.test/client-presentation-v3.json",
				)
				result := updater.update(context.Background())
				if result.state != clientPresentationUpdateApplied ||
					result.failure != clientPresentationUpdateFailureNone ||
					result.revision != 2 {
					t.Fatalf("update result = %#v, want Applied rev 2", result)
				}
				if snapshot, ok := store.snapshot(); !ok || snapshot.revision != 2 {
					t.Fatalf("snapshot = %#v/%t, want rev 2", snapshot, ok)
				}
			})
		}
	})

	t.Run("rejects non-200 2xx statuses without LKG or runtime mutation", func(t *testing.T) {
		for _, status := range []int{
			http.StatusCreated,
			http.StatusAccepted,
			http.StatusNoContent,
			http.StatusPartialContent,
		} {
			t.Run(http.StatusText(status), func(t *testing.T) {
				repository, verifier, privateKey, _, targetPath := clientPresentationRepositoryV3Fixture(t)
				document := signedClientPresentationManifestForTest(t, privateKey, 2, "2.0.0", "210")
				body := &trackingReadCloser{reader: bytes.NewReader(document)}
				store, updater := clientPresentationUpdaterForTest(
					t,
					repository,
					verifier,
					roundTripFunc(func(*http.Request) (*http.Response, error) {
						return &http.Response{
							StatusCode:    status,
							Header:        make(http.Header),
							Body:          body,
							ContentLength: int64(len(document)),
						}, nil
					}),
					"https://manifest.example.test/client-presentation-v3.json",
				)
				result := updater.update(context.Background())
				if result.state != clientPresentationUpdateRejected ||
					result.failure != clientPresentationUpdateFailureFetchStatus {
					t.Fatalf("status %d result = %#v, want FetchStatus", status, result)
				}
				if !body.closed.Load() {
					t.Fatalf("status %d response body was not closed", status)
				}
				assertClientPresentationBaselineUnchanged(t, store, targetPath)
			})
		}
	})

	t.Run("rejects unsupported single, comma-separated, and multi-header Content-Encoding", func(t *testing.T) {
		for _, test := range []struct {
			name   string
			values []string
		}{
			{name: "gzip", values: []string{"gzip"}},
			{name: "br", values: []string{"br"}},
			{name: "comma list", values: []string{"identity, gzip"}},
			{name: "multi header identity then gzip", values: []string{"identity", "gzip"}},
			{name: "multi header gzip then identity", values: []string{"gzip", "identity"}},
			{name: "whitespace only", values: []string{"   "}},
		} {
			t.Run(test.name, func(t *testing.T) {
				repository, verifier, privateKey, _, targetPath := clientPresentationRepositoryV3Fixture(t)
				document := signedClientPresentationManifestForTest(t, privateKey, 2, "2.0.0", "210")
				body := &trackingReadCloser{reader: bytes.NewReader(document)}
				store, updater := clientPresentationUpdaterForTest(
					t,
					repository,
					verifier,
					roundTripFunc(func(*http.Request) (*http.Response, error) {
						header := make(http.Header)
						for _, value := range test.values {
							header.Add("Content-Encoding", value)
						}
						return &http.Response{
							StatusCode:    http.StatusOK,
							Header:        header,
							Body:          body,
							ContentLength: int64(len(document)),
						}, nil
					}),
					"https://manifest.example.test/client-presentation-v3.json",
				)
				result := updater.update(context.Background())
				if result.state != clientPresentationUpdateRejected ||
					result.failure != clientPresentationUpdateFailureFetchStatus {
					t.Fatalf("encoding %v result = %#v, want FetchStatus", test.values, result)
				}
				if !body.closed.Load() {
					t.Fatalf("encoding %v response body was not closed", test.values)
				}
				assertClientPresentationBaselineUnchanged(t, store, targetPath)
			})
		}
	})
}

func TestClientPresentationUpdateSupersededRev1SuppressionAndReconciliation(t *testing.T) {
	t.Run("missing or corrupt disk with CDN rev 1 returns NoChange without writing disk", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			corrupt []byte
		}{
			{name: "missing disk"},
			{name: "corrupt disk", corrupt: []byte("SENTINEL_CORRUPT_LKG\n")},
		} {
			t.Run(tc.name, func(t *testing.T) {
				repository, verifier, privateKey, _, targetPath := clientPresentationRepositoryV3Fixture(t)
				if tc.corrupt != nil {
					if err := os.WriteFile(targetPath, tc.corrupt, 0o600); err != nil {
						t.Fatal(err)
					}
				}
				now := currentMonotonicWallClockUnix()
				docRev1 := signedClientPresentationManifestV3ForTest(
					t, privateKey, 1, now-60, now+86400, "v1internal", "1.5.9", "1021519450",
				)
				store, updater := clientPresentationUpdaterForTest(
					t,
					repository,
					verifier,
					roundTripFunc(func(*http.Request) (*http.Response, error) {
						return clientPresentationHTTPResponse(http.StatusOK, docRev1, int64(len(docRev1))), nil
					}),
					"https://manifest.example.test/client-presentation-v3.json",
				)
				res := updater.update(context.Background())
				if res.state != clientPresentationUpdateNoChange || res.failure != 0 || res.revision != 0 {
					t.Fatalf("update() = %#v, want NoChange", res)
				}
				if floor, state := store.diagnostics(); floor != 0 || state != CompatibilityStateBaseline {
					t.Fatalf("diagnostics() = (%d, %q), want (0, baseline)", floor, state)
				}
				if tc.corrupt == nil {
					if _, statErr := os.Stat(targetPath); !errors.Is(statErr, os.ErrNotExist) {
						t.Fatalf("missing disk LKG was created: err=%v", statErr)
					}
				} else {
					after, readErr := os.ReadFile(targetPath)
					if readErr != nil || !bytes.Equal(after, tc.corrupt) {
						t.Fatal("corrupt disk LKG was rewritten for suppressed rev 1")
					}
				}
			})
		}
	})

	t.Run("disk rev 1 with CDN rev 1 returns NoChange without modifying disk", func(t *testing.T) {
		repository, verifier, privateKey, _, targetPath := clientPresentationRepositoryV3Fixture(t)
		now := currentMonotonicWallClockUnix()
		docRev1 := signedClientPresentationManifestV3ForTest(
			t, privateKey, 1, now-60, now+86400, "v1internal", "1.5.9", "1021519450",
		)
		if err := os.WriteFile(targetPath, docRev1, 0o600); err != nil {
			t.Fatal(err)
		}
		store, updater := clientPresentationUpdaterForTest(
			t,
			repository,
			verifier,
			roundTripFunc(func(*http.Request) (*http.Response, error) {
				return clientPresentationHTTPResponse(http.StatusOK, docRev1, int64(len(docRev1))), nil
			}),
			"https://manifest.example.test/client-presentation-v3.json",
		)
		res := updater.update(context.Background())
		if res.state != clientPresentationUpdateNoChange || res.failure != 0 || res.revision != 0 {
			t.Fatalf("update() = %#v, want NoChange", res)
		}
		if floor, state := store.diagnostics(); floor != 0 || state != CompatibilityStateBaseline {
			t.Fatalf("diagnostics() = (%d, %q), want (0, baseline)", floor, state)
		}
		if after, readErr := os.ReadFile(targetPath); readErr != nil || !bytes.Equal(after, docRev1) {
			t.Fatal("disk rev 1 LKG was modified")
		}
	})

	t.Run("disk active or expired rev 1 stays suppressed on fetch failure and stale CAS", func(t *testing.T) {
		now := currentMonotonicWallClockUnix()
		for _, tc := range []struct {
			name    string
			issued  int64
			expires int64
		}{
			{name: "active rev 1", issued: now - 60, expires: now + 86400},
			{name: "expired rev 1", issued: now - 7200, expires: now - 60},
		} {
			t.Run(tc.name, func(t *testing.T) {
				repository, verifier, privateKey, _, targetPath := clientPresentationRepositoryV3Fixture(t)
				docRev1 := signedClientPresentationManifestV3ForTest(
					t, privateKey, 1, tc.issued, tc.expires, "v1internal", "1.5.9", "1021519450",
				)
				if err := os.WriteFile(targetPath, docRev1, 0o600); err != nil {
					t.Fatal(err)
				}
				store, updater := clientPresentationUpdaterForTest(
					t,
					repository,
					verifier,
					roundTripFunc(func(*http.Request) (*http.Response, error) {
						return nil, errors.New("network unavailable")
					}),
					"https://manifest.example.test/client-presentation-v3.json",
				)
				fetchRes := updater.update(context.Background())
				if fetchRes.state != clientPresentationUpdateRejected ||
					fetchRes.failure != clientPresentationUpdateFailureFetchTransport {
					t.Fatalf("fetch failure result = %#v, want Rejected FetchTransport", fetchRes)
				}
				if floor, state := store.diagnostics(); floor != 0 || state != CompatibilityStateBaseline {
					t.Fatalf("post-fetch-failure diagnostics() = (%d, %q), want (0, baseline)", floor, state)
				}

				docRev2 := signedClientPresentationManifestV3ForTest(
					t, privateKey, 2, now-60, now+86400, "v2internal", "1.5.19", "1030252999",
				)
				v2, ok := verifier.verifyV3(docRev2)
				if !ok {
					t.Fatal("verifyV3 rev2 failed")
				}
				staleRes := updater.handleCommitV3Result(
					context.Background(),
					context.Background(),
					v2,
					clientPresentationCommitResult{},
					errClientPresentationStale,
				)
				if staleRes.state != clientPresentationUpdateNoChange || staleRes.revision != 0 {
					t.Fatalf("stale CAS result = %#v, want NoChange", staleRes)
				}
				if floor, state := store.diagnostics(); floor != 0 || state != CompatibilityStateBaseline {
					t.Fatalf("post-stale-CAS diagnostics() = (%d, %q), want (0, baseline)", floor, state)
				}
			})
		}
	})

	t.Run("CDN rev 1 reconciles upward when another writer placed active rev 2 on disk", func(t *testing.T) {
		repository, verifier, privateKey, _, targetPath := clientPresentationRepositoryV3Fixture(t)
		now := currentMonotonicWallClockUnix()
		docRev1 := signedClientPresentationManifestV3ForTest(
			t, privateKey, 1, now-60, now+86400, "v1internal", "1.5.9", "1021519450",
		)
		docRev2 := signedClientPresentationManifestV3ForTest(
			t, privateKey, 2, now-60, now+86400, "v2internal", "1.5.19", "1030252999",
		)
		if err := os.WriteFile(targetPath, docRev2, 0o600); err != nil {
			t.Fatal(err)
		}
		store, updater := clientPresentationUpdaterForTest(
			t,
			repository,
			verifier,
			roundTripFunc(func(*http.Request) (*http.Response, error) {
				return clientPresentationHTTPResponse(http.StatusOK, docRev1, int64(len(docRev1))), nil
			}),
			"https://manifest.example.test/client-presentation-v3.json",
		)
		res := updater.update(context.Background())
		if res.state != clientPresentationUpdateApplied || res.failure != 0 || res.revision != 2 {
			t.Fatalf("update() = %#v, want Applied rev 2", res)
		}
		if floor, state := store.diagnostics(); floor != 2 || state != CompatibilityStateActive {
			t.Fatalf("diagnostics() = (%d, %q), want (2, active)", floor, state)
		}
		if snap, ok := store.snapshot(); !ok || snap.revision != 2 || snap.personalDiscovery.value != "1.5.19" {
			t.Fatalf("snapshot() = %#v/%t", snap, ok)
		}
		if after, readErr := os.ReadFile(targetPath); readErr != nil || !bytes.Equal(after, docRev2) {
			t.Fatal("disk rev 2 LKG was modified during upward reconciliation")
		}
	})
}
