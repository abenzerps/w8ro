package update

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

func TestHTTPSRedirectPolicy(t *testing.T) {
	requests := 0
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		var n int
		fmt.Sscanf(r.URL.Path, "/%d", &n)
		if n > 0 {
			http.Redirect(w, r, fmt.Sprintf("/%d", n-1), 302)
			return
		}
		if r.Header.Get("Cookie") != "" || r.Header.Get("Authorization") != "" {
			t.Error("credential forwarded")
		}
		w.Write([]byte("ok"))
	}))
	defer server.Close()
	client := fixtureHTTPClient(t, server)
	defer client.CloseIdleConnections()
	for _, n := range []int{3, 4} {
		requests = 0
		request, _ := http.NewRequest(http.MethodGet, fmt.Sprintf("%s/%d", server.URL, n), nil)
		request.Header.Set("Authorization", "SENTINEL")
		request.Header.Set("Cookie", "SENTINEL")
		response, err := client.Do(request)
		if response != nil {
			response.Body.Close()
		}
		if (err == nil) != (n == 3) || requests != 4 {
			t.Fatalf("redirects=%d requests=%d err=%v", n, requests, err)
		}
	}
	httpRequests := 0
	insecure := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { httpRequests++ }))
	defer insecure.Close()
	redirect := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, insecure.URL, 302) }))
	defer redirect.Close()
	client.CloseIdleConnections()
	client = fixtureHTTPClient(t, redirect)
	defer client.CloseIdleConnections()
	response, err := client.Get(redirect.URL)
	if response != nil {
		response.Body.Close()
	}
	if err == nil || httpRequests != 0 {
		t.Fatal("HTTPS downgrade followed", err)
	}
}
func TestHTTPSProxyPolicy(t *testing.T) {
	proxy := proxyPolicy("http://proxy.invalid:8080", ".excluded.invalid,*.wild.invalid,*.port.invalid:444,other.invalid:444,192.0.2.0/24,*.,.")
	for _, test := range []struct {
		address string
		proxied bool
	}{
		{"https://example.invalid", true},
		{"https://example.invalid.", true},
		{"https://localhost", false},
		{"https://a.localhost", false},
		{"https://127.8.1.2", false},
		{"https://[::1]", false},
		{"https://a.excluded.invalid", false},
		{"https://excluded.invalid", true},
		{"https://sub.wild.invalid", false},
		{"https://a.b.wild.invalid", false},
		{"https://wild.invalid", true},
		{"https://notwild.invalid", true},
		{"https://sub.port.invalid:444", false},
		{"https://port.invalid:444", true},
		{"https://sub.port.invalid", true},
		{"https://other.invalid:444", false},
		{"https://other.invalid", true},
		{"https://192.0.2.7", false},
	} {
		request, _ := http.NewRequest(http.MethodGet, test.address, nil)
		got, err := proxy(request)
		if err != nil || (got != nil) != test.proxied {
			t.Fatalf("%s: %v %v", test.address, got, err)
		}
	}
	request, _ := http.NewRequest(http.MethodGet, "https://example.invalid", nil)
	if _, err := proxyPolicy("http://user:SENTINEL@proxy.invalid", "")(request); err == nil {
		t.Fatal("proxy credentials admitted")
	}
	for _, address := range []string{"http://host.invalid", "https://user:pass@host.invalid", "https://host.invalid/#fragment"} {
		u, _ := url.Parse(address)
		if safeURL(u) {
			t.Fatal("unsafe URL")
		}
	}
}
func TestHTTPTimeoutsAndStall(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		progress, finish := watchDownload(cancel)
		for range 3 {
			time.Sleep(25 * time.Second)
			progress()
			if ctx.Err() != nil {
				t.Fatal("progress timed out")
			}
		}
		time.Sleep(31 * time.Second)
		synctest.Wait()
		if !errors.Is(ctx.Err(), context.Canceled) {
			t.Fatal("stall did not cancel")
		}
		finish()
	})
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		_, finish := watchDownload(cancel)
		finish()
		time.Sleep(time.Minute)
		if ctx.Err() != nil {
			t.Fatal("timer leaked past finish")
		}
	})
	synctest.Test(t, func(t *testing.T) {
		u := Updater{Do: func(r *http.Request) (*http.Response, error) { <-r.Context().Done(); return nil, r.Context().Err() }}
		started := time.Now()
		if _, err := u.channel(context.Background()); ErrorCode(err) != "channel_unavailable" || time.Since(started) != 30*time.Second {
			t.Fatal("channel deadline", err, time.Since(started))
		}
	})
	client := NewHTTPClient()
	defer client.CloseIdleConnections()
	transport := client.Transport.(*http.Transport)
	if transport.TLSHandshakeTimeout != 10*time.Second || transport.ResponseHeaderTimeout != 10*time.Second || !transport.DisableCompression {
		t.Fatal("transport budgets")
	}
}
func TestResponseBounds(t *testing.T) {
	for _, test := range []struct {
		name   string
		length int64
		body   string
		code   string
	}{
		{"declared oversize", 16385, "", "channel_invalid"}, {"actual oversize", -1, strings.Repeat("x", 16385), "channel_invalid"}, {"exact", 16384, strings.Repeat("x", 16384), ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			body := &trackedBody{Reader: strings.NewReader(test.body)}
			u := Updater{Do: func(r *http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: 200, Header: make(http.Header), ContentLength: test.length, Body: body}, nil
			}}
			_, err := u.channel(context.Background())
			if ErrorCode(err) != test.code || !body.closed {
				t.Fatal(err, body.closed)
			}
		})
	}
}

type trackedBody struct {
	io.Reader
	closed bool
}

func (b *trackedBody) Close() error { b.closed = true; return nil }

func TestResponseContentEncoding(t *testing.T) {
	for _, tc := range []struct {
		name    string
		headers []string
		want    string
	}{
		{name: "absent", headers: nil, want: ""},
		{name: "empty", headers: []string{""}, want: ""},
		{name: "identity", headers: []string{"identity"}, want: ""},
		{name: "identity-mixed-case", headers: []string{"Identity"}, want: ""},
		{name: "identity-repeated", headers: []string{"identity", "identity"}, want: ""},
		{name: "identity-then-gzip-multi-header", headers: []string{"identity", "gzip"}, want: "channel_unavailable"},
		{name: "empty-then-gzip-multi-header", headers: []string{"", "gzip"}, want: "channel_unavailable"},
		{name: "comma-identity-gzip", headers: []string{"identity, gzip"}, want: "channel_unavailable"},
		{name: "comma-gzip-identity", headers: []string{"gzip, identity"}, want: "channel_unavailable"},
		{name: "uppercase-gzip", headers: []string{"GZIP"}, want: "channel_unavailable"},
		{name: "brotli", headers: []string{"br"}, want: "channel_unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := &trackedBody{Reader: strings.NewReader("ok")}
			header := make(http.Header)
			for _, value := range tc.headers {
				header.Add("Content-Encoding", value)
			}
			u := Updater{Do: func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusOK, Header: header, Body: body}, nil
			}}
			resp, err := u.response(context.Background(), "https://dl.w8ro.com/channel/v1/stable.json", "channel_unavailable")
			if resp != nil {
				_ = resp.Body.Close()
			}
			if ErrorCode(err) != tc.want {
				t.Fatalf("code = %q (err=%v); want %q", ErrorCode(err), err, tc.want)
			}
			if !body.closed {
				t.Fatal("response body was not closed")
			}
		})
	}
}

func TestWatchDownloadConcurrentLifecycle(t *testing.T) {
	for range 16 {
		ctx, cancel := context.WithCancel(context.Background())
		progress, finish := watchDownload(cancel)
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			for range 8 {
				progress()
			}
		}()
		go func() {
			defer wg.Done()
			finish()
		}()
		wg.Wait()
		if ctx.Err() != nil {
			t.Fatalf("unexpected cancellation: %v", ctx.Err())
		}
		cancel()
	}
}
