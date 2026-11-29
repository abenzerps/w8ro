package update

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

const channelLimit = 16 << 10

// NewHTTPClient owns an isolated, credential-free update transport.
func NewHTTPClient() *http.Client {
	proxy, bypass := environment("HTTPS_PROXY", "https_proxy"), environment("NO_PROXY", "no_proxy")
	client := &http.Client{
		Transport: &http.Transport{
			Proxy:               proxyPolicy(proxy, bypass),
			DialContext:         (&net.Dialer{Timeout: 10 * time.Second}).DialContext,
			TLSHandshakeTimeout: 10 * time.Second, ResponseHeaderTimeout: 10 * time.Second,
			DisableCompression: true, IdleConnTimeout: 30 * time.Second,
		},
		CheckRedirect: func(request *http.Request, via []*http.Request) error {
			if len(via) > 3 || !safeURL(request.URL) || (request.Response != nil && strings.Contains(request.Response.Header.Get("Location"), "#")) {
				return errors.New("redirect rejected")
			}
			for _, name := range []string{"Authorization", "Cookie", "Proxy-Authorization"} {
				request.Header.Del(name)
			}
			return nil
		},
	}
	configureHTTP(client)
	return client
}

func environment(upper, lower string) string {
	if value := os.Getenv(upper); value != "" {
		return value
	}
	return os.Getenv(lower)
}

func safeURL(value *url.URL) bool {
	return value != nil && value.Scheme == "https" && value.Hostname() != "" && value.User == nil && value.Fragment == "" && !strings.Contains(value.String(), "#") && value.Opaque == ""
}

func proxyPolicy(value, exclusions string) func(*http.Request) (*url.URL, error) {
	return func(request *http.Request) (*url.URL, error) {
		if !safeURL(request.URL) {
			return nil, errors.New("insecure request")
		}
		host := strings.ToLower(request.URL.Hostname())
		ip, _ := netip.ParseAddr(host)
		if host == "localhost" || strings.HasSuffix(host, ".localhost") || ip.IsLoopback() {
			return nil, nil
		}
		port := request.URL.Port()
		if port == "" {
			port = "443"
		}
		for _, entry := range strings.Split(exclusions, ",") {
			entry = strings.ToLower(strings.TrimSpace(entry))
			if entry == "" {
				continue
			}
			if entry == "*" {
				return nil, nil
			}
			if prefix, err := netip.ParsePrefix(entry); err == nil {
				if prefix.Contains(ip) {
					return nil, nil
				}
				continue
			}
			if excludedHost, excludedPort, err := net.SplitHostPort(entry); err == nil {
				if excludedPort != port {
					continue
				}
				entry = excludedHost
			}
			subdomainsOnly := strings.HasPrefix(entry, ".") || strings.HasPrefix(entry, "*.")
			entry = strings.TrimPrefix(entry, "*.")
			entry = strings.TrimPrefix(entry, ".")
			if entry == "" {
				continue
			}
			if (!subdomainsOnly && host == entry) || strings.HasSuffix(host, "."+entry) {
				return nil, nil
			}
		}
		if value == "" {
			return nil, nil
		}
		proxy, err := url.Parse(value)
		if err != nil || proxy.Hostname() == "" || (proxy.Scheme != "http" && proxy.Scheme != "https") || proxy.User != nil || proxy.RawQuery != "" || proxy.Fragment != "" {
			return nil, errors.New("invalid update proxy")
		}
		return proxy, nil
	}
}

func (updater *Updater) response(ctx context.Context, address, code string) (*http.Response, error) {
	parsed, err := url.Parse(address)
	if err != nil || !safeURL(parsed) || strings.Contains(address, "#") {
		return nil, failure(code)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, failure(code)
	}
	request.Header.Set("User-Agent", "w8ro/"+updater.Version+" ("+updater.Platform+"; update)")
	request.Header.Set("Accept-Encoding", "identity")
	response, err := updater.Do(request)
	if err != nil {
		if response != nil && response.Body != nil {
			_ = response.Body.Close()
		}
		if errors.Is(ctx.Err(), context.Canceled) {
			return nil, ctx.Err()
		}
		return nil, failure(code)
	}
	if response == nil || response.Body == nil {
		return nil, failure(code)
	}
	if response.StatusCode != http.StatusOK || hasUnsupportedContentEncoding(response.Header) {
		_ = response.Body.Close()
		return nil, failure(code)
	}
	return response, nil
}

func hasUnsupportedContentEncoding(header http.Header) bool {
	for _, value := range header.Values("Content-Encoding") {
		for _, token := range strings.Split(value, ",") {
			token = strings.TrimSpace(token)
			if token == "" {
				continue
			}
			if !strings.EqualFold(token, "identity") {
				return true
			}
		}
	}
	return false
}

func (updater *Updater) channel(ctx context.Context) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	response, err := updater.response(ctx, Endpoint(), "channel_unavailable")
	if err != nil {
		return nil, err
	}
	defer func() { _ = response.Body.Close() }()
	if response.ContentLength > channelLimit {
		return nil, failure("channel_invalid")
	}
	raw, err := io.ReadAll(io.LimitReader(response.Body, channelLimit+1))
	if err != nil {
		if errors.Is(ctx.Err(), context.Canceled) {
			return nil, ctx.Err()
		}
		return nil, failure("channel_unavailable")
	}
	if len(raw) > channelLimit {
		return nil, failure("channel_invalid")
	}
	return raw, nil
}

// watchDownload owns one resettable stall timer. No reader goroutine is needed:
// canceling the request interrupts a blocked transport body read.
func watchDownload(cancel context.CancelFunc) (progress func(), finish func()) {
	var mu sync.Mutex
	var timer *time.Timer
	var once sync.Once
	done := make(chan struct{})
	last := time.Now()
	stopped := false
	mu.Lock()
	timer = time.AfterFunc(30*time.Second, func() {
		mu.Lock()
		defer mu.Unlock()
		if !stopped {
			if remaining := 30*time.Second - time.Since(last); remaining > 0 {
				timer.Reset(remaining)
				return
			}
			stopped = true
			cancel()
		}
		once.Do(func() { close(done) })
	})
	mu.Unlock()
	return func() {
			mu.Lock()
			defer mu.Unlock()
			if !stopped {
				last = time.Now()
			}
		}, func() {
			mu.Lock()
			stopped = true
			if timer.Stop() {
				once.Do(func() { close(done) })
			}
			mu.Unlock()
			<-done
		}
}

type downloadSourceError struct {
	cause error
}

func (err *downloadSourceError) Error() string {
	if err == nil || err.cause == nil {
		return "download_failed"
	}
	return err.cause.Error()
}

type downloadReader struct {
	reader   io.Reader
	progress func()
	emit     func(int64)
	done     int64
}

func (reader *downloadReader) Read(buffer []byte) (int, error) {
	n, err := reader.reader.Read(buffer)
	if n > 0 {
		reader.progress()
		reader.done += int64(n)
		if reader.emit != nil {
			reader.emit(reader.done)
		}
	}
	if err != nil && err != io.EOF {
		return n, &downloadSourceError{cause: err}
	}
	return n, err
}
