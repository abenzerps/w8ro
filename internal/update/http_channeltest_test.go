//go:build channeltest

package update

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"math/big"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func fixtureHTTPClient(t *testing.T, server *httptest.Server) *http.Client {
	t.Helper()
	beforeOrigin, beforeCA := TestOrigin, TestCA
	TestOrigin, TestCA = server.URL, base64.StdEncoding.EncodeToString(server.Certificate().Raw)
	t.Cleanup(func() { TestOrigin, TestCA = beforeOrigin, beforeCA })
	return NewHTTPClient()
}
func TestChannelTestTrust(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok")) }))
	defer server.Close()
	client := fixtureHTTPClient(t, server)
	defer client.CloseIdleConnections()
	response, err := client.Get(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	other := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Error("cross-origin reached") }))
	defer other.Close()
	if response, err := client.Get(other.URL); err == nil {
		response.Body.Close()
		t.Fatal("cross origin admitted")
	}
	originalCA := TestCA
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign, NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	TestCA = base64.StdEncoding.EncodeToString(der)
	untrusted := NewHTTPClient()
	defer untrusted.CloseIdleConnections()
	if response, err := untrusted.Get(server.URL); err == nil {
		response.Body.Close()
		t.Fatal("wrong CA trusted")
	}
	TestCA = originalCA
	redirect := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, server.URL, 302) }))
	defer redirect.Close()
	cross := fixtureHTTPClient(t, redirect)
	defer cross.CloseIdleConnections()
	if response, err := cross.Get(redirect.URL); err == nil {
		response.Body.Close()
		t.Fatal("cross-origin redirect admitted")
	}

	for _, origin := range []string{"https://localhost:18443", "http://127.0.0.1:18443", "https://127.0.0.1:8765", "https://127.0.0.1:01", "https://[::1]:18443/path", "https://user@127.0.0.1:18443", "https://127.0.0.1:18443#", "https://127.0.0.1:18443?"} {
		if _, err := ValidateTestChannel(origin, TestCA); err == nil {
			t.Fatal("origin accepted", origin)
		}
	}
	for _, ca := range []string{"", TestCA + "\n", "SENTINEL"} {
		if _, err := ValidateTestChannel(server.URL, ca); err == nil {
			t.Fatal("CA accepted")
		}
	}
	if _, err := ValidateTestChannel("https://[::1]:18443", TestCA); err != nil {
		t.Fatal("IPv6 rejected", err)
	}
	TestOrigin = "https://127.0.0.1:18443"
	TestCA = ""
	closed := NewHTTPClient()
	defer closed.CloseIdleConnections()
	if response, err := closed.Get(server.URL); err == nil {
		response.Body.Close()
		t.Fatal("missing config admitted")
	}
}

func TestChannelTestProxyPolicy(t *testing.T) {
	t.Setenv("HTTP_PROXY", "http://SENTINEL.invalid:8080")
	t.Setenv("ALL_PROXY", "http://SENTINEL.invalid:8080")
	t.Setenv("HTTPS_PROXY", "http://SENTINEL.invalid:8080")
	server := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("proxy policy test unexpectedly sent a request")
	}))
	defer server.Close()
	client := fixtureHTTPClient(t, server)
	defer client.CloseIdleConnections()
	proxy := client.Transport.(*http.Transport).Proxy
	request, _ := http.NewRequest(http.MethodGet, server.URL, nil)
	if got, err := proxy(request); got != nil || err != nil {
		t.Fatalf("accepted test origin used ambient proxy: %v %v", got, err)
	}
	request, _ = http.NewRequest(http.MethodGet, "https://foreign.invalid", nil)
	if got, err := proxy(request); got != nil || err == nil {
		t.Fatalf("foreign origin admitted: %v %v", got, err)
	}
}
