package googlegemini

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func newHTTP2TestOrigin(t *testing.T) (*httptest.Server, *x509.CertPool, *atomic.Value) {
	t.Helper()
	var lastProto atomic.Value
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastProto.Store(r.Proto)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("{}"))
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	t.Cleanup(server.Close)
	pool := x509.NewCertPool()
	pool.AddCert(server.Certificate())
	return server, pool, &lastProto
}

func doGetExpectProto(t *testing.T, client *http.Client, targetURL string, lastProto *atomic.Value, wantProto string) {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, targetURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("request to %s failed: %v", targetURL, err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.Proto != wantProto {
		t.Fatalf("client observed response proto %q, want %q", resp.Proto, wantProto)
	}
	if got, _ := lastProto.Load().(string); got != wantProto {
		t.Fatalf("server observed request proto %q, want %q", got, wantProto)
	}
}

func TestHTTPTransportHTTP11WarmedDefaultCloneAndHeaderTimeout(t *testing.T) {
	origin, pool, lastProto := newHTTP2TestOrigin(t)
	defaultClone := http.DefaultTransport.(*http.Transport).Clone()
	defaultClone.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	t.Cleanup(defaultClone.CloseIdleConnections)

	// Warm the source transport on HTTP/2 before constructing HTTPTransport.
	warmClient := &http.Client{Transport: defaultClone}
	doGetExpectProto(t, warmClient, origin.URL, lastProto, "HTTP/2.0")

	transport, err := NewHTTPTransport(defaultClone)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(transport.closeOwnedIdleConnections)

	execClone, ok := transport.executionClient.Transport.(*http.Transport)
	if !ok || execClone.ResponseHeaderTimeout != 900*time.Second {
		t.Fatalf("execution ResponseHeaderTimeout = %v, want 900s", execClone.ResponseHeaderTimeout)
	}

	doGetExpectProto(t, transport.personalClient, origin.URL, lastProto, "HTTP/1.1")
	doGetExpectProto(t, transport.executionClient, origin.URL, lastProto, "HTTP/1.1")

	// Source transport must remain untouched and continue negotiating HTTP/2.0.
	if !defaultClone.ForceAttemptHTTP2 {
		t.Fatal("source ForceAttemptHTTP2 was mutated")
	}
	doGetExpectProto(t, warmClient, origin.URL, lastProto, "HTTP/2.0")
}

func TestHTTPTransportHTTP11NilTLSClientConfigNoPanic(t *testing.T) {
	plainOrigin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Proto != "HTTP/1.1" {
			t.Errorf("plain server observed proto %q, want HTTP/1.1", r.Proto)
		}
		_, _ = w.Write([]byte("{}"))
	}))
	t.Cleanup(plainOrigin.Close)

	source := &http.Transport{}
	transport, err := NewHTTPTransport(source)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(transport.closeOwnedIdleConnections)

	for name, owned := range map[string]*http.Transport{
		"personal":  transport.ownedPersonalTransport,
		"execution": transport.ownedExecutionTransport,
	} {
		if owned == nil || owned.TLSClientConfig == nil {
			t.Fatalf("%s owned transport missing TLSClientConfig", name)
		}
		if source.TLSClientConfig != nil && owned.TLSClientConfig == source.TLSClientConfig {
			t.Fatalf("%s clone shared TLSClientConfig pointer with source", name)
		}
		if owned.TLSClientConfig.MinVersion != tls.VersionTLS12 {
			t.Fatalf("%s MinVersion = %v, want TLS 1.2", name, owned.TLSClientConfig.MinVersion)
		}
		if len(owned.TLSClientConfig.NextProtos) != 1 || owned.TLSClientConfig.NextProtos[0] != "http/1.1" {
			t.Fatalf("%s NextProtos = %v, want [http/1.1]", name, owned.TLSClientConfig.NextProtos)
		}
		if owned.ForceAttemptHTTP2 || owned.Protocols == nil || !owned.Protocols.HTTP1() || owned.Protocols.HTTP2() {
			t.Fatalf("%s HTTP/1.1 enforcement incomplete", name)
		}
	}

	// Empty TLSNextProto keeps source.TLSClientConfig nil across Clone(), directly exercising
	// the nil-TLSClientConfig branch in enforceHTTP11 without mutating source.
	nilTLSSource := &http.Transport{
		TLSNextProto: make(map[string]func(string, *tls.Conn) http.RoundTripper),
	}
	nilTLSTransport, err := NewHTTPTransport(nilTLSSource)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nilTLSTransport.closeOwnedIdleConnections)
	if nilTLSSource.TLSClientConfig != nil {
		t.Fatal("nilTLSSource.TLSClientConfig was mutated from nil")
	}
	if nilTLSTransport.ownedPersonalTransport.TLSClientConfig == nil ||
		nilTLSTransport.ownedPersonalTransport.TLSClientConfig.MinVersion != tls.VersionTLS12 ||
		len(nilTLSTransport.ownedPersonalTransport.TLSClientConfig.NextProtos) != 1 ||
		nilTLSTransport.ownedPersonalTransport.TLSClientConfig.NextProtos[0] != "http/1.1" ||
		nilTLSTransport.ownedExecutionTransport.TLSClientConfig == nil ||
		nilTLSTransport.ownedExecutionTransport.TLSClientConfig.MinVersion != tls.VersionTLS12 ||
		len(nilTLSTransport.ownedExecutionTransport.TLSClientConfig.NextProtos) != 1 ||
		nilTLSTransport.ownedExecutionTransport.TLSClientConfig.NextProtos[0] != "http/1.1" {
		t.Fatal("enforceHTTP11 did not initialize nil TLSClientConfig on clones")
	}

	for _, client := range []*http.Client{transport.personalClient, transport.executionClient} {
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, plainOrigin.URL, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		if resp.Proto != "HTTP/1.1" {
			t.Fatalf("response proto = %q, want HTTP/1.1", resp.Proto)
		}
	}

	// Non-nil TLSClientConfig with MinVersion below TLS 1.2 is raised on clones only.
	lowMinSource := &http.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS10}}
	lowMinTransport, err := NewHTTPTransport(lowMinSource)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(lowMinTransport.closeOwnedIdleConnections)
	if lowMinSource.TLSClientConfig.MinVersion != tls.VersionTLS10 {
		t.Fatal("source MinVersion was mutated")
	}
	if lowMinTransport.ownedPersonalTransport.TLSClientConfig.MinVersion != tls.VersionTLS12 ||
		lowMinTransport.ownedExecutionTransport.TLSClientConfig.MinVersion != tls.VersionTLS12 {
		t.Fatal("clones did not raise MinVersion to TLS 1.2")
	}
}

func TestHTTPTransportHTTP11OnlySourceNoPanic(t *testing.T) {
	origin, pool, lastProto := newHTTP2TestOrigin(t)
	source := &http.Transport{
		ForceAttemptHTTP2: false,
		TLSNextProto:      make(map[string]func(string, *tls.Conn) http.RoundTripper),
		TLSClientConfig:   &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
	}
	t.Cleanup(source.CloseIdleConnections)

	transport, err := NewHTTPTransport(source)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(transport.closeOwnedIdleConnections)

	doGetExpectProto(t, transport.personalClient, origin.URL, lastProto, "HTTP/1.1")
	doGetExpectProto(t, transport.executionClient, origin.URL, lastProto, "HTTP/1.1")
}

func pipeBidirectional(left, right net.Conn) {
	var wg sync.WaitGroup
	wg.Add(2)
	copySide := func(dst, src net.Conn) {
		defer wg.Done()
		_, _ = io.Copy(dst, src)
		if closer, ok := dst.(interface{ CloseWrite() error }); ok {
			_ = closer.CloseWrite()
		}
	}
	go copySide(left, right)
	go copySide(right, left)
	wg.Wait()
}

func startHTTPConnectProxy(t *testing.T) (string, *atomic.Int32, *atomic.Value) {
	t.Helper()
	var connects atomic.Int32
	var proxyProto atomic.Value
	var wg sync.WaitGroup
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			http.Error(w, "connect required", http.StatusMethodNotAllowed)
			return
		}
		connects.Add(1)
		proxyProto.Store(r.Proto)
		target, err := net.DialTimeout("tcp", r.Host, 5*time.Second)
		if err != nil {
			http.Error(w, "dial failed", http.StatusBadGateway)
			return
		}
		hijacker, ok := w.(http.Hijacker)
		if !ok {
			_ = target.Close()
			http.Error(w, "hijack unsupported", http.StatusInternalServerError)
			return
		}
		clientConn, _, err := hijacker.Hijack()
		if err != nil {
			_ = target.Close()
			return
		}
		_, _ = clientConn.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n"))
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer clientConn.Close()
			defer target.Close()
			pipeBidirectional(clientConn, target)
		}()
	}))
	t.Cleanup(func() {
		server.Close()
		wg.Wait()
	})
	return server.URL, &connects, &proxyProto
}

func TestHTTPTransportHTTP11HTTPProxyConnect(t *testing.T) {
	origin, pool, lastProto := newHTTP2TestOrigin(t)
	proxyAddr, connects, proxyProto := startHTTPConnectProxy(t)
	proxyURL, err := url.Parse(proxyAddr)
	if err != nil {
		t.Fatal(err)
	}

	source := &http.Transport{
		Proxy:             http.ProxyURL(proxyURL),
		ForceAttemptHTTP2: true,
		TLSClientConfig:   &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
	}
	t.Cleanup(source.CloseIdleConnections)

	transport, err := NewHTTPTransport(source)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(transport.closeOwnedIdleConnections)

	doGetExpectProto(t, transport.personalClient, origin.URL, lastProto, "HTTP/1.1")
	doGetExpectProto(t, transport.executionClient, origin.URL, lastProto, "HTTP/1.1")

	if connects.Load() < 2 {
		t.Fatalf("HTTP proxy CONNECT count = %d, want >= 2", connects.Load())
	}
	if got, _ := proxyProto.Load().(string); got != "HTTP/1.1" {
		t.Fatalf("HTTP proxy CONNECT proto = %q, want HTTP/1.1", got)
	}
}

func startHTTPSConnectProxy(t *testing.T) (string, *x509.Certificate, *atomic.Int32, *atomic.Value, *atomic.Value) {
	t.Helper()
	// Mint a loopback TLS certificate via httptest and close the helper immediately.
	certHelper := httptest.NewTLSServer(http.NotFoundHandler())
	cert := certHelper.Certificate()
	tlsCert := certHelper.TLS.Certificates[0]
	certHelper.Close()

	rawListener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	tlsListener := tls.NewListener(rawListener, &tls.Config{
		Certificates: []tls.Certificate{tlsCert},
		NextProtos:   []string{"h2", "http/1.1"},
		MinVersion:   tls.VersionTLS12,
	})

	var connects atomic.Int32
	var proxyALPN atomic.Value
	var proxyProto atomic.Value
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			conn, acceptErr := tlsListener.Accept()
			if acceptErr != nil {
				return
			}
			wg.Add(1)
			go func(c net.Conn) {
				defer wg.Done()
				defer c.Close()
				tlsConn, ok := c.(*tls.Conn)
				if !ok {
					return
				}
				if hsErr := tlsConn.Handshake(); hsErr != nil {
					return
				}
				proxyALPN.Store(tlsConn.ConnectionState().NegotiatedProtocol)
				reader := bufio.NewReader(tlsConn)
				req, readErr := http.ReadRequest(reader)
				if readErr != nil || req.Method != http.MethodConnect {
					return
				}
				connects.Add(1)
				proxyProto.Store(req.Proto)
				target, dialErr := net.DialTimeout("tcp", req.Host, 5*time.Second)
				if dialErr != nil {
					_, _ = tlsConn.Write([]byte("HTTP/1.1 502 Bad Gateway\r\n\r\n"))
					return
				}
				defer target.Close()
				_, _ = tlsConn.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n"))
				pipeBidirectional(tlsConn, target)
			}(conn)
		}
	}()
	t.Cleanup(func() {
		_ = tlsListener.Close()
		wg.Wait()
	})
	return "https://" + rawListener.Addr().String(), cert, &connects, &proxyALPN, &proxyProto
}

func TestHTTPTransportHTTP11HTTPSProxyConnect(t *testing.T) {
	origin, pool, lastProto := newHTTP2TestOrigin(t)
	proxyAddr, proxyCert, connects, proxyALPN, proxyProto := startHTTPSConnectProxy(t)
	pool.AddCert(proxyCert)
	proxyURL, err := url.Parse(proxyAddr)
	if err != nil {
		t.Fatal(err)
	}

	source := &http.Transport{
		Proxy:             http.ProxyURL(proxyURL),
		ForceAttemptHTTP2: true,
		TLSClientConfig:   &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
	}
	t.Cleanup(source.CloseIdleConnections)

	transport, err := NewHTTPTransport(source)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(transport.closeOwnedIdleConnections)

	doGetExpectProto(t, transport.personalClient, origin.URL, lastProto, "HTTP/1.1")
	doGetExpectProto(t, transport.executionClient, origin.URL, lastProto, "HTTP/1.1")

	if connects.Load() < 2 {
		t.Fatalf("HTTPS proxy CONNECT count = %d, want >= 2", connects.Load())
	}
	if alpn, _ := proxyALPN.Load().(string); alpn != "http/1.1" {
		t.Fatalf("HTTPS proxy negotiated ALPN = %q, want http/1.1", alpn)
	}
	if proto, _ := proxyProto.Load().(string); proto != "HTTP/1.1" {
		t.Fatalf("HTTPS proxy CONNECT proto = %q, want HTTP/1.1", proto)
	}
}

func TestHTTPTransportPersonalClientNoRedirectFailClosed(t *testing.T) {
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.URL.Path == "/followed" {
			t.Error("personalClient followed redirect")
			w.WriteHeader(http.StatusOK)
			return
		}
		http.Redirect(w, r, "/followed", http.StatusFound)
	}))
	t.Cleanup(server.Close)

	source := &http.Transport{}
	transport, err := NewHTTPTransport(source)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(transport.closeOwnedIdleConnections)

	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, server.URL+"/start", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := transport.personalClient.Do(req)
	if err != nil {
		t.Fatalf("personalClient.Do unexpected error: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusFound || hits.Load() != 1 {
		t.Fatalf("status=%d hits=%d, want 302 and 1 hit", resp.StatusCode, hits.Load())
	}

	// Verify Personal control methods treat 302 fail-closed with zero redirect hops.
	var rtCalls atomic.Int32
	rtTransport, err := NewHTTPTransport(roundTripFunc(func(*http.Request) (*http.Response, error) {
		rtCalls.Add(1)
		header := make(http.Header)
		header.Set("Location", "https://example.test/redirected")
		return &http.Response{
			StatusCode: http.StatusFound,
			Header:     header,
			Body:       io.NopCloser(bytes.NewReader(nil)),
		}, nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	account := executionTestAccount(t, personalKind, personalScope)
	if _, err := rtTransport.fetchPersonalModels(context.Background(), account, []byte("SENTINEL_TOKEN")); err == nil {
		t.Fatal("fetchPersonalModels accepted 302 redirect")
	}
	if rtCalls.Load() != 1 {
		t.Fatalf("fetchPersonalModels redirect calls = %d, want 1", rtCalls.Load())
	}
	if _, err := rtTransport.fetchPersonalQuota(context.Background(), account, []byte("SENTINEL_TOKEN")); err == nil {
		t.Fatal("fetchPersonalQuota accepted 302 redirect")
	}
	if rtCalls.Load() != 2 {
		t.Fatalf("fetchPersonalQuota redirect calls = %d, want 2", rtCalls.Load())
	}
}

func TestHTTPTransportOAuthAndManifestClientsPreserveHTTP2(t *testing.T) {
	origin, pool, lastProto := newHTTP2TestOrigin(t)
	source := &http.Transport{
		ForceAttemptHTTP2: true,
		TLSClientConfig:   &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
	}
	t.Cleanup(source.CloseIdleConnections)

	transport, err := NewHTTPTransport(source)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(transport.closeOwnedIdleConnections)

	// OAuth client keeps caller transport and negotiates HTTP/2.0.
	doGetExpectProto(t, transport.client, origin.URL, lastProto, "HTTP/2.0")

	// Production manifest client transport keeps HTTP/2.0.
	manifestClone, ok := cloneProductionClientPresentationTransport(source)
	if !ok || manifestClone == nil {
		t.Fatal("cloneProductionClientPresentationTransport returned nil")
	}
	t.Cleanup(manifestClone.CloseIdleConnections)
	manifestClient := &http.Client{Transport: manifestClone}
	doGetExpectProto(t, manifestClient, origin.URL, lastProto, "HTTP/2.0")
}

type closeIdleTrackingWrapper struct {
	closeIdleCalls atomic.Int32
}

func (*closeIdleTrackingWrapper) RoundTrip(*http.Request) (*http.Response, error) {
	return response(http.StatusOK, "{}"), nil
}

func (w *closeIdleTrackingWrapper) CloseIdleConnections() {
	w.closeIdleCalls.Add(1)
}

func TestHTTPTransportDisposeClosesOnlyOwnedClonesAndPreservesWrapper(t *testing.T) {
	t.Run("concrete transport closes owned clones without closing borrowed source", func(t *testing.T) {
		var mu sync.Mutex
		closedAddrs := make(map[string]struct{})
		closedNotify := make(chan struct{}, 8)
		server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-Remote-Addr", r.RemoteAddr)
			_, _ = w.Write([]byte("{}"))
		}))
		server.Config.ConnState = func(conn net.Conn, state http.ConnState) {
			if state == http.StateClosed {
				mu.Lock()
				closedAddrs[conn.RemoteAddr().String()] = struct{}{}
				mu.Unlock()
				select {
				case closedNotify <- struct{}{}:
				default:
				}
			}
		}
		server.Start()
		t.Cleanup(server.Close)

		source := &http.Transport{}
		t.Cleanup(source.CloseIdleConnections)

		profiles := &BoundProfiles{binding: testPersonalBinding(t)}
		defer profiles.Dispose()
		assembly, err := Assemble(context.Background(), AssemblyInputs{
			Home:          t.TempDir(),
			Profiles:      profiles,
			RoundTripper:  source,
			Entropy:       bytes.NewReader(bytes.Repeat([]byte{7}, 96)),
			Clock:         time.Now,
			CredentialUse: &testExecutionCredentialPort{},
		})
		if err != nil {
			t.Fatal(err)
		}
		transport := assembly.diagnostics

		getRemoteAddr := func(client *http.Client) string {
			t.Helper()
			req, reqErr := http.NewRequestWithContext(context.Background(), http.MethodGet, server.URL, nil)
			if reqErr != nil {
				t.Fatal(reqErr)
			}
			resp, doErr := client.Do(req)
			if doErr != nil {
				t.Fatal(doErr)
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			return resp.Header.Get("X-Remote-Addr")
		}

		sourceAddr := getRemoteAddr(transport.client)
		personalAddr := getRemoteAddr(transport.personalClient)
		execAddr := getRemoteAddr(transport.executionClient)

		assembly.Dispose()

		deadline := time.After(3 * time.Second)
		for {
			mu.Lock()
			_, personalClosed := closedAddrs[personalAddr]
			_, execClosed := closedAddrs[execAddr]
			mu.Unlock()
			if personalClosed && execClosed {
				break
			}
			select {
			case <-closedNotify:
			case <-deadline:
				t.Fatalf("owned idle connections did not close: personal=%t exec=%t", personalClosed, execClosed)
			}
		}

		// Borrowed source connection must still be reusable (not closed by Dispose).
		if reused := getRemoteAddr(transport.client); reused != sourceAddr {
			t.Fatalf("borrowed source idle connection was closed: before=%s after=%s", sourceAddr, reused)
		}
	})

	t.Run("wrapper transport is never closed by Dispose", func(t *testing.T) {
		wrapper := &closeIdleTrackingWrapper{}
		profiles := &BoundProfiles{binding: testPersonalBinding(t)}
		defer profiles.Dispose()
		assembly, err := Assemble(context.Background(), AssemblyInputs{
			Home:          t.TempDir(),
			Profiles:      profiles,
			RoundTripper:  wrapper,
			Entropy:       bytes.NewReader(bytes.Repeat([]byte{7}, 96)),
			Clock:         time.Now,
			CredentialUse: &testExecutionCredentialPort{},
		})
		if err != nil {
			t.Fatal(err)
		}
		if assembly.diagnostics.ownedPersonalTransport != nil || assembly.diagnostics.ownedExecutionTransport != nil {
			t.Fatal("wrapper transport was unexpectedly recorded as owned")
		}
		assembly.Dispose()
		if wrapper.closeIdleCalls.Load() != 0 {
			t.Fatalf("wrapper CloseIdleConnections called %d times, want 0", wrapper.closeIdleCalls.Load())
		}
	})
}
