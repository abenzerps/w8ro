//go:build !channeltest

package update

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func fixtureHTTPClient(_ *testing.T, server *httptest.Server) *http.Client {
	client := NewHTTPClient()
	client.Transport.(*http.Transport).TLSClientConfig = server.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	return client
}

// Production transport wiring is replaced by origin admission in channeltest builds.
func TestProductionHTTPSProxyPolicy(t *testing.T) {
	request, _ := http.NewRequest(http.MethodGet, "https://example.invalid", nil)
	t.Setenv("HTTP_PROXY", "http://SENTINEL.invalid")
	t.Setenv("ALL_PROXY", "http://SENTINEL.invalid")
	t.Setenv("HTTPS_PROXY", "")
	t.Setenv("https_proxy", "")
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")
	client := NewHTTPClient()
	defer client.CloseIdleConnections()
	got, err := client.Transport.(*http.Transport).Proxy(request)
	if got != nil || err != nil || client.Jar != nil {
		t.Fatal("ambient credentials/proxy")
	}
}
