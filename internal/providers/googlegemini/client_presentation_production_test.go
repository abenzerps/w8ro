package googlegemini

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/providers/googlegemini/clientpresentationtrust"
	"github.com/abenzerps/w8ro/internal/testhome"
)

func TestProductionClientPresentationTrustPinsAndRejectsFixtureSignature(t *testing.T) {
	verifier, ok := newProductionClientPresentationVerifier()
	if !ok {
		t.Fatal("production verifier construction failed")
	}
	target, ok := productionClientPresentationFetchTarget()
	if !ok || target.value != clientpresentationtrust.ManifestURLV3 {
		t.Fatal("production target mismatch")
	}
	_, key := clientPresentationSigningFixture(t)
	document := signedClientPresentationManifestV3ForTest(t, key, 1, 1770000000, 1770086400, "v1internal", "1.2.3", "123")
	if _, ok := verifier.verifyV3(document); ok {
		t.Fatal("production pin accepted fixture signature")
	}
}

func TestProductionClientPresentationPublicKeyIsValueOwnedAndNotFixture(t *testing.T) {
	first := productionClientPresentationPublicKey()
	fixturePrivate := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{0x42}, ed25519.SeedSize))
	defer clear(fixturePrivate)
	if bytes.Equal(first[:], fixturePrivate.Public().(ed25519.PublicKey)) ||
		bytes.Equal(first[:], make([]byte, ed25519.PublicKeySize)) {
		t.Fatal("production key is a fixture or empty pin")
	}
	first[0] ^= 0xff
	second := productionClientPresentationPublicKey()
	if first == second {
		t.Fatal("caller mutation changed production pin")
	}
}

func TestProductionClientPresentationLoadsSignedLKGIntoSharedStoreReadOnly(t *testing.T) {
	verifier, privateKey := clientPresentationSigningFixture(t)
	parent := testhome.PrivateDir(t, ".w8ro-client-presentation-test-")
	root := filepath.Join(parent, "state")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	targetPath := filepath.Join(root, clientpresentationtrust.LKGFileNameV3)
	now := currentMonotonicWallClockUnix()
	document := signedClientPresentationManifestV3ForTest(
		t, privateKey, 2, now, now+86400, "v2internal", "2.0.0", "1000494486",
	)
	if err := os.WriteFile(targetPath, document, 0o600); err != nil {
		t.Fatal(err)
	}
	readOnlyTransport, err := NewHTTPTransport(roundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("read-only LKG load performed network I/O")
		return nil, nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	if _, revision, loaded := loadProductionClientPresentationLKGWithVerifier(
		context.Background(),
		root,
		readOnlyTransport,
		verifier,
	); !loaded || revision != 2 {
		t.Fatalf("read-only production LKG = %d/%t", revision, loaded)
	}
	requestTransport, err := NewHTTPTransport(roundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("provider request transport used for manifest traffic")
		return nil, nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	var manifestCalls atomic.Int32
	presentation, err := newProductionClientPresentationWithVerifier(
		context.Background(),
		root,
		requestTransport,
		roundTripFunc(func(request *http.Request) (*http.Response, error) {
			manifestCalls.Add(1)
			if request.Method != http.MethodGet ||
				request.URL.String() != clientpresentationtrust.ManifestURLV3 ||
				request.Header.Get("Authorization") != "" ||
				request.Header.Get("User-Agent") != "" || request.Body != nil {
				t.Fatal("production manifest request escaped fixed credential-free contract")
			}
			return &http.Response{
				StatusCode:    http.StatusOK,
				Body:          io.NopCloser(bytes.NewReader(document)),
				ContentLength: int64(len(document)),
				Header:        make(http.Header),
			}, nil
		}),
		verifier,
	)
	if err != nil {
		t.Fatal(err)
	}
	if revision, ok := presentation.InitialRevision(); !ok || revision != 2 {
		t.Fatalf("initial revision = %d/%t", revision, ok)
	}
	snapshot, ok := requestTransport.clientPresentation.snapshot()
	if !ok || snapshot.revision != 2 ||
		snapshot.personalDiscovery.value != "2.0.0" ||
		snapshot.personalExecution.value != "2.0.0" {
		t.Fatalf("shared presentation snapshot = %#v/%t", snapshot, ok)
	}
	persisted, err := os.ReadFile(targetPath)
	if err != nil || !bytes.Equal(persisted, document) {
		t.Fatal("composition read changed signed LKG")
	}
	if manifestCalls.Load() != 0 {
		t.Fatalf("composition performed network calls = %d", manifestCalls.Load())
	}
	if revision, applied := presentation.Update(context.Background()); applied || revision != 0 {
		t.Fatalf("same revision update = %d/%t", revision, applied)
	}
	if manifestCalls.Load() != 1 {
		t.Fatalf("bounded update calls = %d", manifestCalls.Load())
	}
}

func TestProductionClientPresentationMissingAndInvalidLKGStayBaselineWithoutRewrite(t *testing.T) {
	for _, test := range []struct {
		name    string
		content []byte
	}{
		{name: "missing"},
		{name: "invalid", content: []byte("{SENTINEL_INVALID_LKG")},
	} {
		t.Run(test.name, func(t *testing.T) {
			parent := testhome.PrivateDir(t, ".w8ro-client-presentation-test-")
			root := filepath.Join(parent, "state")
			if err := os.Mkdir(root, 0o700); err != nil {
				t.Fatal(err)
			}
			targetPath := filepath.Join(root, clientpresentationtrust.LKGFileNameV3)
			if test.content != nil {
				if err := os.WriteFile(targetPath, test.content, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			requestTransport, err := NewHTTPTransport(roundTripFunc(func(*http.Request) (*http.Response, error) {
				t.Fatal("read-only baseline load performed network I/O")
				return nil, nil
			}))
			if err != nil {
				t.Fatal(err)
			}
			revision, loaded := LoadProductionClientPresentationLKG(
				context.Background(),
				root,
				requestTransport,
			)
			if loaded || revision != 0 {
				t.Fatalf("baseline initial revision = %d/%t", revision, loaded)
			}
			snapshot, ok := requestTransport.clientPresentation.snapshot()
			if !ok || snapshot.revision != 0 {
				t.Fatalf("baseline snapshot = %#v/%t", snapshot, ok)
			}
			persisted, readErr := os.ReadFile(targetPath)
			if test.content == nil {
				if !os.IsNotExist(readErr) {
					t.Fatalf("missing LKG was created: %v", readErr)
				}
			} else if readErr != nil || !bytes.Equal(persisted, test.content) {
				t.Fatal("invalid LKG was rewritten during composition")
			}
		})
	}
}

func TestProductionClientPresentationOldDomainLKGUsesBaselineWithoutRewrite(t *testing.T) {
	_, verifier, key, root, target := clientPresentationRepositoryV3Fixture(t)
	now := currentMonotonicWallClockUnix()
	document := signedClientPresentationManifestV3ForTest(t, key, 99, now-60, now+86400, "v2internal", "2.0.0", "123")
	document = resignClientPresentationV3ForTest(t, key, document, oldClientPresentationDomainForTest())
	if err := os.WriteFile(target, document, 0o600); err != nil {
		t.Fatal(err)
	}
	transport, err := NewHTTPTransport(roundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("read-only LKG load performed network I/O")
		return nil, nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	_, revision, ok := loadProductionClientPresentationLKGWithVerifier(context.Background(), root, transport, verifier)
	if !ok || revision != 0 {
		t.Fatalf("old-domain load=%d/%t", revision, ok)
	}
	if floor, state := transport.clientPresentation.diagnostics(); floor != 0 || state != CompatibilityStateBaseline {
		t.Fatalf("old-domain diagnostics=%d/%s", floor, state)
	}
	baseline, _ := baselineClientPresentation()
	if snapshot, ok := transport.clientPresentation.snapshot(); !ok || snapshot != baseline {
		t.Fatal("old-domain LKG activated runtime presentation")
	}
	after, err := os.ReadFile(target)
	if err != nil || !bytes.Equal(after, document) {
		t.Fatal("old-domain read rewrote LKG")
	}
}

func TestProductionClientPresentationStrictHigherFloorAndExpiryIsolation(t *testing.T) {
	verifier, privateKey := clientPresentationSigningFixture(t)
	parent := testhome.PrivateDir(t, ".w8ro-client-presentation-test-")
	root := filepath.Join(parent, "state")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	targetPath := filepath.Join(root, clientpresentationtrust.LKGFileNameV3)
	now := currentMonotonicWallClockUnix()

	// 1. Prepare store with active revision 10
	store, ok := newClientPresentationStore()
	if !ok {
		t.Fatal("newClientPresentationStore failed")
	}
	activeRev10 := personalPresentationV3{
		compatibilityGeneration: 3,
		revision:                10,
		issuedAtUnix:            now - 100,
		expiresAtUnix:           now + 86400,
		personalAPIVersion:      "v2internal",
		clientVersion:           clientVersion{value: "2.0.0"},
		clientChangelist:        "1000494486",
	}
	if !store.applyPersonalV3(activeRev10) {
		t.Fatal("apply revision 10 failed")
	}
	snap10, _ := store.snapshot()
	endpoint10, _ := snap10.endpoint(clientPresentationPersonalExecution)
	ua10, _ := snap10.userAgent(clientPresentationPersonalExecution)

	// 2. Disk has expired revision 5
	expiredRev5 := signedClientPresentationManifestV3ForTest(
		t, privateKey, 5, now-3600, now-10, "v1internal", "1.4.0", "1000494485",
	)
	if err := os.WriteFile(targetPath, expiredRev5, 0o600); err != nil {
		t.Fatal(err)
	}

	transport := &HTTPTransport{clientPresentation: store}
	_, rev, ok := loadProductionClientPresentationLKGWithVerifier(context.Background(), root, transport, verifier)
	if !ok || rev != 0 {
		t.Fatalf("loading lower expired revision 5 = %d/%t, want 0/true", rev, ok)
	}

	// Active revision 10 must NOT be altered
	snapAfter, _ := store.snapshot()
	endpointAfter, _ := snapAfter.endpoint(clientPresentationPersonalExecution)
	uaAfter, _ := snapAfter.userAgent(clientPresentationPersonalExecution)
	if snapAfter.revision != 10 || endpointAfter != endpoint10 || uaAfter != ua10 {
		t.Fatalf("active revision 10 mutated by disk rev 5: %#v", snapAfter)
	}

	// 3. Disk has future revision 5
	futureRev5 := signedClientPresentationManifestV3ForTest(
		t, privateKey, 5, now+1000, now+86400, "v1internal", "1.4.0", "1000494485",
	)
	if err := os.WriteFile(targetPath, futureRev5, 0o600); err != nil {
		t.Fatal(err)
	}
	_, revFuture, okFuture := loadProductionClientPresentationLKGWithVerifier(context.Background(), root, transport, verifier)
	if !okFuture || revFuture != 0 {
		t.Fatalf("loading lower future revision 5 = %d/%t, want 0/true", revFuture, okFuture)
	}
	snapFuture, _ := store.snapshot()
	if snapFuture.revision != 10 {
		t.Fatalf("active revision 10 mutated by future rev 5: %#v", snapFuture)
	}

	// 4. Fresh store: disk has expired valid V3 LKG with revision 5
	freshStore, _ := newClientPresentationStore()
	freshTransport := &HTTPTransport{clientPresentation: freshStore}
	if err := os.WriteFile(targetPath, expiredRev5, 0o600); err != nil {
		t.Fatal(err)
	}
	_, revExpired, okExpired := loadProductionClientPresentationLKGWithVerifier(context.Background(), root, freshTransport, verifier)
	if !okExpired || revExpired != 0 {
		t.Fatalf("fresh store expired rev 5 load = %d/%t, want 0/true", revExpired, okExpired)
	}
	// Floor is 5
	if freshStore.revision() != 5 {
		t.Fatalf("revision floor = %d, want 5", freshStore.revision())
	}
	// Provider operations see embedded baseline
	freshSnap, _ := freshStore.snapshot()
	if freshSnap.revision != 0 || freshSnap.personalAPIVersion != baselinePersonalAPIVersion {
		t.Fatalf("fresh store snapshot = %#v, want baseline", freshSnap)
	}
}

func TestNewProductionClientPresentationOwnsDedicatedTransportAndFailsClosed(t *testing.T) {
	_, _, _, root, _ := clientPresentationRepositoryV3Fixture(t)
	requestTransport, err := NewHTTPTransport(roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	presentation, err := NewProductionClientPresentation(context.Background(), root, requestTransport, http.DefaultTransport)
	if err != nil || presentation == nil || presentation.transport == nil ||
		presentation.transport == http.DefaultTransport {
		t.Fatalf("dedicated production transport = %#v/%v", presentation, err)
	}
	presentation.Close()
	presentation.Close()

	invalidTransport, ok := cloneProductionClientPresentationTransport(roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, nil
	}))
	if ok || invalidTransport != nil {
		t.Fatalf("non-transport source accepted = %#v/%t", invalidTransport, ok)
	}
}

func TestNewProductionClientPresentationManifestTransportFailsClosed(t *testing.T) {
	_, _, _, root, _ := clientPresentationRepositoryV3Fixture(t)
	requestTransport, err := NewHTTPTransport(roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	manifest := roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("SENTINEL_MANIFEST_FETCH_DENIED")
	})
	var typedNilManifest roundTripFunc
	var typedNilHTTPTransport *http.Transport
	for _, test := range []struct {
		name     string
		ctx      context.Context
		root     string
		request  *HTTPTransport
		manifest http.RoundTripper
	}{
		{
			name: "nil context", root: root,
			request: requestTransport, manifest: manifest,
		},
		{
			name: "empty root", ctx: context.Background(),
			request: requestTransport, manifest: manifest,
		},
		{
			name: "nil request transport", ctx: context.Background(), root: root,
			manifest: manifest,
		},
		{
			name: "nil manifest transport", ctx: context.Background(), root: root,
			request: requestTransport,
		},
		{
			name: "typed nil manifest transport", ctx: context.Background(), root: root,
			request: requestTransport, manifest: typedNilManifest,
		},
		{
			name: "typed nil http transport", ctx: context.Background(), root: root,
			request: requestTransport, manifest: typedNilHTTPTransport,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			presentation, seamErr := NewProductionClientPresentation(
				test.ctx,
				test.root,
				test.request,
				test.manifest,
			)
			if seamErr == nil || presentation != nil {
				t.Fatalf("result = %#v/%v", presentation, seamErr)
			}
		})
	}

	manifestCalls := 0
	presentation, err := NewProductionClientPresentation(
		context.Background(),
		root,
		requestTransport,
		roundTripFunc(func(*http.Request) (*http.Response, error) {
			manifestCalls++
			return nil, errors.New("SENTINEL_MANIFEST_FETCH_DENIED")
		}),
	)
	if err != nil || presentation == nil || presentation.transport != nil {
		t.Fatalf("seam presentation = %#v/%v", presentation, err)
	}
	if _, applied := presentation.Update(context.Background()); applied {
		t.Fatal("denied manifest fetch applied a revision")
	}
	if manifestCalls != 1 {
		t.Fatalf("seam manifest transport calls = %d, want 1", manifestCalls)
	}
	presentation.Close()
}

func productionClientPresentationPublicKey() [ed25519.PublicKeySize]byte {
	return clientpresentationtrust.PublicKey()
}

func TestCloneProductionClientPresentationTransportHardensTLSCompressionAndTimeout(t *testing.T) {
	t.Run("defaults nil TLS, bounds zero timeout, disables compression, preserves nil proxy", func(t *testing.T) {
		source := &http.Transport{}
		clone, ok := cloneProductionClientPresentationTransport(source)
		if !ok || clone == nil {
			t.Fatal("cloneProductionClientPresentationTransport failed")
		}
		if !clone.DisableCompression {
			t.Fatal("DisableCompression was not enabled")
		}
		if clone.TLSClientConfig == nil || clone.TLSClientConfig.MinVersion != tls.VersionTLS12 {
			t.Fatalf("TLSClientConfig = %#v, want MinVersion TLS 1.2", clone.TLSClientConfig)
		}
		if clone.ResponseHeaderTimeout != clientPresentationRequestTimeout {
			t.Fatalf("ResponseHeaderTimeout = %v, want %v", clone.ResponseHeaderTimeout, clientPresentationRequestTimeout)
		}
		if clone.Proxy != nil {
			t.Fatal("nil source Proxy unexpectedly became non-nil")
		}
		if source.DisableCompression || source.ResponseHeaderTimeout != 0 ||
			(source.TLSClientConfig != nil && (source.TLSClientConfig == clone.TLSClientConfig || source.TLSClientConfig.MinVersion != 0)) {
			t.Fatal("clone mutated source transport")
		}
	})

	t.Run("upgrades lower TLS MinVersion while preserving RootCAs and caps excessive timeout", func(t *testing.T) {
		pool := x509.NewCertPool()
		source := &http.Transport{
			TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS10, RootCAs: pool},
			ResponseHeaderTimeout: 30 * time.Second,
		}
		clone, ok := cloneProductionClientPresentationTransport(source)
		if !ok || clone == nil {
			t.Fatal("cloneProductionClientPresentationTransport failed")
		}
		if clone.TLSClientConfig == nil ||
			clone.TLSClientConfig.MinVersion != tls.VersionTLS12 ||
			clone.TLSClientConfig.RootCAs != pool {
			t.Fatalf("TLSClientConfig = %#v, want MinVersion TLS 1.2 with preserved RootCAs", clone.TLSClientConfig)
		}
		if source.TLSClientConfig.MinVersion != tls.VersionTLS10 {
			t.Fatal("clone mutated source TLSClientConfig")
		}
		if clone.ResponseHeaderTimeout != clientPresentationRequestTimeout {
			t.Fatalf("ResponseHeaderTimeout = %v, want %v", clone.ResponseHeaderTimeout, clientPresentationRequestTimeout)
		}
	})

	t.Run("preserves TLS 1.3 and tighter ResponseHeaderTimeout", func(t *testing.T) {
		source := &http.Transport{
			TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS13},
			ResponseHeaderTimeout: 2 * time.Second,
		}
		clone, ok := cloneProductionClientPresentationTransport(source)
		if !ok || clone == nil {
			t.Fatal("cloneProductionClientPresentationTransport failed")
		}
		if clone.TLSClientConfig.MinVersion != tls.VersionTLS13 {
			t.Fatalf("MinVersion = %#x, want TLS 1.3", clone.TLSClientConfig.MinVersion)
		}
		if clone.ResponseHeaderTimeout != 2*time.Second {
			t.Fatalf("ResponseHeaderTimeout = %v, want 2s", clone.ResponseHeaderTimeout)
		}
	})
}

func TestCloneProductionClientPresentationTransportEnvironmentProxyPolicy(t *testing.T) {
	mustReq := func(t *testing.T, rawURL string) *http.Request {
		t.Helper()
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, rawURL, nil)
		if err != nil {
			t.Fatal(err)
		}
		return req
	}

	t.Run("valid proxy, target validation, loopback, NO_PROXY, and snapshot isolation", func(t *testing.T) {
		t.Setenv("HTTPS_PROXY", "http://proxy.example.test:8080")
		t.Setenv("https_proxy", "")
		t.Setenv("NO_PROXY", "203.0.113.0/24,bypass.example.test:443,.internal.test,*.wild.test,*.,.")
		t.Setenv("no_proxy", "")

		clone, ok := cloneProductionClientPresentationTransport(&http.Transport{Proxy: http.ProxyFromEnvironment})
		if !ok || clone == nil || clone.Proxy == nil {
			t.Fatal("cloned environment proxy transport missing Proxy")
		}

		// Mutate env after clone to verify snapshot-at-clone behavior.
		t.Setenv("HTTPS_PROXY", "socks5://mutated.example.test:1080")

		proxyURL, err := clone.Proxy(mustReq(t, clientpresentationtrust.ManifestURLV3))
		if err != nil || proxyURL == nil || proxyURL.String() != "http://proxy.example.test:8080" {
			t.Fatalf("valid HTTPS target proxy = %v/%v, want http://proxy.example.test:8080", proxyURL, err)
		}

		// Nil request and nil URL fail closed without panic.
		if _, err := clone.Proxy(nil); err == nil {
			t.Fatal("nil request accepted by proxy policy")
		}
		if _, err := clone.Proxy(&http.Request{}); err == nil {
			t.Fatal("nil URL accepted by proxy policy")
		}

		// Non-HTTPS or unsafe targets fail closed.
		for _, rawTarget := range []string{
			"http://compat.w8ro.com/manifest.json",
			"https://user@compat.w8ro.com/manifest.json",
			"https://compat.w8ro.com/manifest.json#frag",
		} {
			if _, err := clone.Proxy(mustReq(t, rawTarget)); err == nil {
				t.Fatalf("unsafe target %q accepted by proxy policy", rawTarget)
			}
		}

		// Loopback and NO_PROXY rules bypass proxy.
		for _, rawTarget := range []string{
			"https://localhost/manifest.json",
			"https://api.localhost/manifest.json",
			"https://127.0.0.1/manifest.json",
			"https://[::1]/manifest.json",
			"https://203.0.113.42/manifest.json",
			"https://bypass.example.test/manifest.json",
			"https://sub.internal.test/manifest.json",
			"https://api.wild.test/manifest.json",
		} {
			got, err := clone.Proxy(mustReq(t, rawTarget))
			if err != nil || got != nil {
				t.Fatalf("bypass target %q = %v/%v, want nil/nil", rawTarget, got, err)
			}
		}

		// Bare domain for leading-dot or *. entries, trailing-dot host with empty
		// wildcard entries, and non-matching port must still use the proxy.
		for _, rawTarget := range []string{
			"https://internal.test/manifest.json",
			"https://wild.test/manifest.json",
			"https://notwild.test/manifest.json",
			"https://compat.w8ro.com./manifest.json",
			"https://bypass.example.test:8443/manifest.json",
		} {
			got, err := clone.Proxy(mustReq(t, rawTarget))
			if err != nil || got == nil || got.String() != "http://proxy.example.test:8080" {
				t.Fatalf("proxied target %q = %v/%v, want proxy", rawTarget, got, err)
			}
		}

		if clientPresentationProxyBypassed(&url.URL{Scheme: "https"}, "*,*.wild.test,.") {
			t.Fatal("empty host unexpectedly bypassed proxy")
		}
	})

	t.Run("wildcard NO_PROXY bypasses proxy", func(t *testing.T) {
		t.Setenv("HTTPS_PROXY", "https://proxy.example.test:8443")
		t.Setenv("https_proxy", "")
		t.Setenv("NO_PROXY", "*")
		t.Setenv("no_proxy", "")
		clone, ok := cloneProductionClientPresentationTransport(&http.Transport{Proxy: http.ProxyFromEnvironment})
		if !ok || clone == nil || clone.Proxy == nil {
			t.Fatal("clone failed")
		}
		got, err := clone.Proxy(mustReq(t, clientpresentationtrust.ManifestURLV3))
		if err != nil || got != nil {
			t.Fatalf("wildcard NO_PROXY = %v/%v, want nil/nil", got, err)
		}
	})

	t.Run("rejects unsafe proxy URLs from environment", func(t *testing.T) {
		for _, unsafeProxy := range []string{
			"socks5://proxy.example.test:1080",
			"http://user:pass@proxy.example.test:8080",
			"https://user@proxy.example.test:8443",
			"http://proxy.example.test:8080?token=1",
			"http://proxy.example.test:8080#frag",
			"http:opaque",
			"http://:8080",
		} {
			t.Run(unsafeProxy, func(t *testing.T) {
				t.Setenv("HTTPS_PROXY", unsafeProxy)
				t.Setenv("https_proxy", "")
				t.Setenv("NO_PROXY", "")
				t.Setenv("no_proxy", "")
				clone, ok := cloneProductionClientPresentationTransport(&http.Transport{Proxy: http.ProxyFromEnvironment})
				if !ok || clone == nil || clone.Proxy == nil {
					t.Fatal("clone failed")
				}
				if got, err := clone.Proxy(mustReq(t, clientpresentationtrust.ManifestURLV3)); err == nil || got != nil {
					t.Fatalf("unsafe proxy %q accepted: %v/%v", unsafeProxy, got, err)
				}
			})
		}
	})
}

func TestCloneProductionClientPresentationTransportCustomProxyWrapper(t *testing.T) {
	mustReq := func(rawURL string) *http.Request {
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, rawURL, nil)
		if err != nil {
			t.Fatal(err)
		}
		return req
	}

	var returnURL *url.URL
	var returnErr error
	calls := 0
	source := &http.Transport{
		Proxy: func(*http.Request) (*url.URL, error) {
			calls++
			return returnURL, returnErr
		},
	}
	clone, ok := cloneProductionClientPresentationTransport(source)
	if !ok || clone == nil || clone.Proxy == nil {
		t.Fatal("clone failed")
	}

	if _, err := clone.Proxy(nil); err == nil || calls != 0 {
		t.Fatalf("nil request = %v calls=%d", err, calls)
	}
	if _, err := clone.Proxy(&http.Request{}); err == nil || calls != 0 {
		t.Fatalf("nil URL = %v calls=%d", err, calls)
	}
	if _, err := clone.Proxy(mustReq("http://compat.w8ro.com/manifest.json")); err == nil || calls != 0 {
		t.Fatalf("http target = %v calls=%d", err, calls)
	}

	returnURL, returnErr = nil, nil
	if got, err := clone.Proxy(mustReq(clientpresentationtrust.ManifestURLV3)); err != nil || got != nil {
		t.Fatalf("nil proxy = %v/%v", got, err)
	}

	validProxy, _ := url.Parse("https://proxy.example.test:8443")
	returnURL, returnErr = validProxy, nil
	if got, err := clone.Proxy(mustReq(clientpresentationtrust.ManifestURLV3)); err != nil || got != validProxy {
		t.Fatalf("valid custom proxy = %v/%v", got, err)
	}

	for _, rawProxy := range []string{
		"socks5://proxy.example.test:1080",
		"http://user:pass@proxy.example.test:8080",
		"http://proxy.example.test:8080?q=1",
		"http://proxy.example.test:8080#frag",
		"http:opaque",
		"http://:8080",
	} {
		parsed, _ := url.Parse(rawProxy)
		returnURL, returnErr = parsed, nil
		if got, err := clone.Proxy(mustReq(clientpresentationtrust.ManifestURLV3)); err == nil || got != nil {
			t.Fatalf("unsafe custom proxy %q accepted: %v/%v", rawProxy, got, err)
		}
	}

	sentinelErr := errors.New("SENTINEL_PROXY_ERROR")
	returnURL, returnErr = nil, sentinelErr
	if _, err := clone.Proxy(mustReq(clientpresentationtrust.ManifestURLV3)); !errors.Is(err, sentinelErr) {
		t.Fatalf("custom proxy error = %v, want %v", err, sentinelErr)
	}
}

func TestProductionClientPresentationSupersededRev1AndRev2Lifecycle(t *testing.T) {
	verifier, privateKey := clientPresentationSigningFixture(t)
	baseline, ok := baselineClientPresentation()
	if !ok {
		t.Fatal("baselineClientPresentation failed")
	}

	newRoot := func(t *testing.T) (string, string) {
		t.Helper()
		parent := testhome.PrivateDir(t, ".w8ro-cp-rev1-test-")
		root := filepath.Join(parent, "state")
		if err := os.Mkdir(root, 0o700); err != nil {
			t.Fatal(err)
		}
		return root, filepath.Join(root, clientpresentationtrust.LKGFileNameV3)
	}

	t.Run("disk active rev 1 suppressed to baseline without mutating disk", func(t *testing.T) {
		root, targetPath := newRoot(t)
		now := currentMonotonicWallClockUnix()
		docRev1 := signedClientPresentationManifestV3ForTest(
			t, privateKey, 1, now-60, now+86400, "v2internal", "1.5.9", "1021519450",
		)
		if err := os.WriteFile(targetPath, docRev1, 0o600); err != nil {
			t.Fatal(err)
		}
		transport, err := NewHTTPTransport(roundTripFunc(func(*http.Request) (*http.Response, error) {
			t.Fatal("unexpected network I/O")
			return nil, nil
		}))
		if err != nil {
			t.Fatal(err)
		}
		presentation, err := newProductionClientPresentationWithVerifier(
			context.Background(),
			root,
			transport,
			roundTripFunc(func(*http.Request) (*http.Response, error) {
				t.Fatal("unexpected manifest network I/O")
				return nil, nil
			}),
			verifier,
		)
		if err != nil {
			t.Fatal(err)
		}
		if rev, hasInit := presentation.InitialRevision(); hasInit || rev != 0 {
			t.Fatalf("InitialRevision() = (%d, %t), want (0, false)", rev, hasInit)
		}
		if floor, state := presentation.CompatibilityDiagnostics(); floor != 0 || state != CompatibilityStateBaseline {
			t.Fatalf("diagnostics() = (%d, %q), want (0, baseline)", floor, state)
		}
		if snap, snapOK := transport.clientPresentation.snapshot(); !snapOK || snap != baseline {
			t.Fatalf("snapshot() = %#v/%t, want embedded baseline", snap, snapOK)
		}
		if after, readErr := os.ReadFile(targetPath); readErr != nil || !bytes.Equal(after, docRev1) {
			t.Fatal("disk rev 1 LKG was modified on startup")
		}
	})

	t.Run("disk expired and future rev 1 stay baseline without recording rev 1 floor", func(t *testing.T) {
		now := currentMonotonicWallClockUnix()
		cases := []struct {
			name    string
			issued  int64
			expires int64
		}{
			{name: "expired", issued: now - 7200, expires: now - 60},
			{name: "future", issued: now + maxFutureStartSecs + 60, expires: now + maxFutureStartSecs + 3660},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				root, targetPath := newRoot(t)
				docRev1 := signedClientPresentationManifestV3ForTest(
					t, privateKey, 1, tc.issued, tc.expires, "v2internal", "1.5.9", "1021519450",
				)
				if err := os.WriteFile(targetPath, docRev1, 0o600); err != nil {
					t.Fatal(err)
				}
				transport, err := NewHTTPTransport(roundTripFunc(func(*http.Request) (*http.Response, error) {
					t.Fatal("unexpected network I/O")
					return nil, nil
				}))
				if err != nil {
					t.Fatal(err)
				}
				presentation, err := newProductionClientPresentationWithVerifier(
					context.Background(),
					root,
					transport,
					roundTripFunc(func(*http.Request) (*http.Response, error) {
						t.Fatal("unexpected manifest network I/O")
						return nil, nil
					}),
					verifier,
				)
				if err != nil {
					t.Fatal(err)
				}
				if rev, hasInit := presentation.InitialRevision(); hasInit || rev != 0 {
					t.Fatalf("InitialRevision() = (%d, %t), want (0, false)", rev, hasInit)
				}
				if floor, state := presentation.CompatibilityDiagnostics(); floor != 0 || state != CompatibilityStateBaseline {
					t.Fatalf("diagnostics() = (%d, %q), want (0, baseline)", floor, state)
				}
				if transport.clientPresentation.revision() != 0 {
					t.Fatalf("store.revision() = %d, want 0", transport.clientPresentation.revision())
				}
				if after, readErr := os.ReadFile(targetPath); readErr != nil || !bytes.Equal(after, docRev1) {
					t.Fatal("disk rev 1 LKG was modified on startup")
				}
			})
		}
	})

	t.Run("disk rev 1 upgrades to CDN rev 2 via expectedRevision 1 CAS", func(t *testing.T) {
		root, targetPath := newRoot(t)
		now := currentMonotonicWallClockUnix()
		docRev1 := signedClientPresentationManifestV3ForTest(
			t, privateKey, 1, now-60, now+86400, "v1internal", "1.5.9", "1021519450",
		)
		docRev2 := signedClientPresentationManifestV3ForTest(
			t, privateKey, 2, now-60, now+86400, "v2internal", "1.5.19", "1030252999",
		)
		if err := os.WriteFile(targetPath, docRev1, 0o600); err != nil {
			t.Fatal(err)
		}
		transport, err := NewHTTPTransport(roundTripFunc(func(*http.Request) (*http.Response, error) {
			t.Fatal("unexpected provider request")
			return nil, nil
		}))
		if err != nil {
			t.Fatal(err)
		}
		presentation, err := newProductionClientPresentationWithVerifier(
			context.Background(),
			root,
			transport,
			roundTripFunc(func(*http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode:    http.StatusOK,
					Body:          io.NopCloser(bytes.NewReader(docRev2)),
					ContentLength: int64(len(docRev2)),
					Header:        make(http.Header),
				}, nil
			}),
			verifier,
		)
		if err != nil {
			t.Fatal(err)
		}
		if rev, hasInit := presentation.InitialRevision(); hasInit || rev != 0 {
			t.Fatalf("startup InitialRevision() = (%d, %t), want (0, false)", rev, hasInit)
		}
		if floor, state := presentation.CompatibilityDiagnostics(); floor != 0 || state != CompatibilityStateBaseline {
			t.Fatalf("startup diagnostics() = (%d, %q), want (0, baseline)", floor, state)
		}

		updatedRev, applied := presentation.Update(context.Background())
		if !applied || updatedRev != 2 {
			t.Fatalf("Update() = (%d, %t), want (2, true)", updatedRev, applied)
		}
		if rev, hasInit := presentation.InitialRevision(); hasInit || rev != 0 {
			t.Fatalf("post-update InitialRevision() = (%d, %t), want unchanged (0, false)", rev, hasInit)
		}
		if floor, state := presentation.CompatibilityDiagnostics(); floor != 2 || state != CompatibilityStateActive {
			t.Fatalf("post-update diagnostics() = (%d, %q), want (2, active)", floor, state)
		}
		if snap, snapOK := transport.clientPresentation.snapshot(); !snapOK ||
			snap.revision != 2 || snap.personalDiscovery.value != "1.5.19" ||
			snap.personalClientChangelist != "1030252999" {
			t.Fatalf("post-update snapshot() = %#v/%t", snap, snapOK)
		}
		if persisted, readErr := os.ReadFile(targetPath); readErr != nil || !bytes.Equal(persisted, docRev2) {
			t.Fatal("disk LKG was not atomically replaced with rev 2")
		}
	})

	t.Run("active rev 2 startup expires in-process then restarts into fallback", func(t *testing.T) {
		root, targetPath := newRoot(t)
		now := currentMonotonicWallClockUnix()
		expiresAt := now + 10
		docRev2 := signedClientPresentationManifestV3ForTest(
			t, privateKey, 2, now-60, expiresAt, "v2internal", "1.5.19", "1030252999",
		)
		if err := os.WriteFile(targetPath, docRev2, 0o600); err != nil {
			t.Fatal(err)
		}
		transport1, err := NewHTTPTransport(roundTripFunc(func(*http.Request) (*http.Response, error) {
			t.Fatal("unexpected network I/O")
			return nil, nil
		}))
		if err != nil {
			t.Fatal(err)
		}
		presentation1, err := newProductionClientPresentationWithVerifier(
			context.Background(),
			root,
			transport1,
			roundTripFunc(func(*http.Request) (*http.Response, error) {
				t.Fatal("unexpected manifest network I/O")
				return nil, nil
			}),
			verifier,
		)
		if err != nil {
			t.Fatal(err)
		}
		if rev, hasInit := presentation1.InitialRevision(); !hasInit || rev != 2 {
			t.Fatalf("active startup InitialRevision() = (%d, %t), want (2, true)", rev, hasInit)
		}
		if floor, state := presentation1.CompatibilityDiagnostics(); floor != 2 || state != CompatibilityStateActive {
			t.Fatalf("active startup diagnostics() = (%d, %q), want (2, active)", floor, state)
		}

		// Advance monotonic wall clock past expiresAt to observe in-process expiry.
		observeWallClock(expiresAt + 1)

		if rev, hasInit := presentation1.InitialRevision(); !hasInit || rev != 2 {
			t.Fatalf("post-expiry InitialRevision() = (%d, %t), want unchanged (2, true)", rev, hasInit)
		}
		if floor, state := presentation1.CompatibilityDiagnostics(); floor != 2 || state != CompatibilityStateFallback {
			t.Fatalf("post-expiry diagnostics() = (%d, %q), want (2, fallback)", floor, state)
		}
		if snap, snapOK := transport1.clientPresentation.snapshot(); !snapOK || snap != baseline {
			t.Fatalf("post-expiry snapshot() = %#v/%t, want baseline", snap, snapOK)
		}

		// Simulate a fresh process restart reading the now-expired rev 2 LKG.
		transport2, err := NewHTTPTransport(roundTripFunc(func(*http.Request) (*http.Response, error) {
			t.Fatal("unexpected network I/O")
			return nil, nil
		}))
		if err != nil {
			t.Fatal(err)
		}
		presentation2, err := newProductionClientPresentationWithVerifier(
			context.Background(),
			root,
			transport2,
			roundTripFunc(func(*http.Request) (*http.Response, error) {
				t.Fatal("unexpected manifest network I/O")
				return nil, nil
			}),
			verifier,
		)
		if err != nil {
			t.Fatal(err)
		}
		if rev, hasInit := presentation2.InitialRevision(); hasInit || rev != 0 {
			t.Fatalf("restart InitialRevision() = (%d, %t), want (0, false)", rev, hasInit)
		}
		if floor, state := presentation2.CompatibilityDiagnostics(); floor != 2 || state != CompatibilityStateFallback {
			t.Fatalf("restart diagnostics() = (%d, %q), want (2, fallback)", floor, state)
		}
		if snap, snapOK := transport2.clientPresentation.snapshot(); !snapOK || snap != baseline {
			t.Fatalf("restart snapshot() = %#v/%t, want baseline", snap, snapOK)
		}
	})
}
