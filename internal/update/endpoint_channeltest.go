//go:build channeltest

package update

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"net/http"
	"net/url"
	"strconv"
)

// TestOrigin exists only in sentinel test builds. Tests own its lifetime.
var TestOrigin = "https://w8ro-channel-test.invalid"

// Endpoint selects the test-only TLS origin without changing channel semantics.
func Endpoint() string { return TestOrigin + "/channel/" + Channel() + ".json" }

// TestCA is a canonical base64-encoded DER CA, supplied at link time only.
var TestCA string

// ValidateTestChannel is shared by test-only build and transport composition.
// It neither reads files nor changes the machine's trust store.
func ValidateTestChannel(origin, encodedCA string) (*tls.Config, error) {
	bad := errors.New("invalid test channel configuration")
	u, err := url.Parse(origin)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.RawFragment != "" || u.Opaque != "" {
		return nil, bad
	}
	if u.Hostname() != "127.0.0.1" && u.Hostname() != "::1" {
		return nil, bad
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil || port < 1 || port > 65535 || port == 8765 || strconv.Itoa(port) != u.Port() {
		return nil, bad
	}
	host := "127.0.0.1:"
	if u.Hostname() == "::1" {
		host = "[::1]:"
	}
	if origin != "https://"+host+u.Port() {
		return nil, bad
	}
	if len(encodedCA) == 0 || len(encodedCA) > 16384 {
		return nil, bad
	}
	der, err := base64.StdEncoding.Strict().DecodeString(encodedCA)
	if err != nil || base64.StdEncoding.EncodeToString(der) != encodedCA {
		return nil, bad
	}
	ca, err := x509.ParseCertificate(der)
	if err != nil || !ca.IsCA || !ca.BasicConstraintsValid || ca.KeyUsage&x509.KeyUsageCertSign == 0 {
		return nil, bad
	}
	pool := x509.NewCertPool()
	pool.AddCert(ca)
	return &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}, nil
}

func configureHTTP(client *http.Client) {
	origin := TestOrigin
	config, configErr := ValidateTestChannel(origin, TestCA)
	transport := client.Transport.(*http.Transport)
	transport.TLSClientConfig = config
	// Transport calls Proxy for every request, including reused connections.
	// Admission therefore applies before dialing and before sending any bytes.
	transport.Proxy = func(request *http.Request) (*url.URL, error) {
		if configErr != nil || !safeURL(request.URL) || request.URL.Scheme+"://"+request.URL.Host != origin {
			return nil, errors.New("test channel request rejected")
		}
		return nil, nil
	}
}
