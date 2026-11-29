package googlegemini

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"reflect"
	"strings"
	"sync"

	"github.com/abenzerps/w8ro/internal/localfs"
	"github.com/abenzerps/w8ro/internal/providers/googlegemini/clientpresentationtrust"
)

const clientPresentationMutationLockFileName = "mutation.lock"

var errProductionClientPresentation = errors.New("google_client_presentation_unavailable")

// ProductionClientPresentation is the provider-owned runtime boundary for the
// fixed, signed Personal client-presentation manifest. It exposes no target,
// trust, transport, or manifest material to its caller.
type ProductionClientPresentation struct {
	updater         *clientPresentationUpdater
	transport       *http.Transport
	initialRevision uint64
	closeOnce       sync.Once
}

func newProductionClientPresentationVerifier() (*clientPresentationVerifier, bool) {
	publicKey := clientpresentationtrust.PublicKey()
	return newClientPresentationVerifier(publicKey[:])
}

func productionClientPresentationFetchTarget() (clientPresentationFetchTarget, bool) {
	return newClientPresentationFetchTarget(clientpresentationtrust.ManifestURLV3)
}

// NewProductionClientPresentation binds the exact production trust anchors to
// the request transport's presentation store and fetches the fixed manifest
// over manifestTransport. When manifestTransport is an *http.Transport it is
// cloned so Close releases only this presentation's idle connections. Missing
// or invalid LKG content is a safe baseline condition; the read path never
// repairs or rewrites it.
func NewProductionClientPresentation(
	ctx context.Context,
	root string,
	requestTransport *HTTPTransport,
	manifestTransport http.RoundTripper,
) (*ProductionClientPresentation, error) {
	if ctx == nil || ctx.Err() != nil || root == "" || requestTransport == nil ||
		requestTransport.clientPresentation == nil || interfaceNil(manifestTransport) {
		return nil, errProductionClientPresentation
	}
	var ownedTransport *http.Transport
	fetchTransport := manifestTransport
	if cloned, ok := cloneProductionClientPresentationTransport(manifestTransport); ok {
		ownedTransport = cloned
		fetchTransport = cloned
	}
	production, err := newProductionClientPresentation(
		ctx,
		root,
		requestTransport,
		fetchTransport,
	)
	if err != nil {
		if ownedTransport != nil {
			ownedTransport.CloseIdleConnections()
		}
		return nil, err
	}
	production.transport = ownedTransport
	return production, nil
}

func cloneProductionClientPresentationTransport(
	source http.RoundTripper,
) (*http.Transport, bool) {
	transport, ok := source.(*http.Transport)
	if !ok || transport == nil {
		return nil, false
	}
	clone := transport.Clone()
	if clone == nil {
		return nil, false
	}
	clone.DisableCompression = true
	if clone.TLSClientConfig == nil {
		clone.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	} else if clone.TLSClientConfig.MinVersion < tls.VersionTLS12 {
		clone.TLSClientConfig.MinVersion = tls.VersionTLS12
	}
	if clone.ResponseHeaderTimeout <= 0 ||
		clone.ResponseHeaderTimeout > clientPresentationRequestTimeout {
		clone.ResponseHeaderTimeout = clientPresentationRequestTimeout
	}
	if clone.Proxy != nil {
		if isEnvironmentProxyFunc(clone.Proxy) {
			proxyValue := envFirstNonEmpty("HTTPS_PROXY", "https_proxy")
			exclusions := envFirstNonEmpty("NO_PROXY", "no_proxy")
			clone.Proxy = clientPresentationEnvProxyPolicy(proxyValue, exclusions)
		} else {
			clone.Proxy = wrapClientPresentationProxy(clone.Proxy)
		}
	}
	return clone, true
}

func isEnvironmentProxyFunc(fn func(*http.Request) (*url.URL, error)) bool {
	return reflect.ValueOf(fn).Pointer() == reflect.ValueOf(http.ProxyFromEnvironment).Pointer()
}

func envFirstNonEmpty(upper, lower string) string {
	if value := os.Getenv(upper); value != "" {
		return value
	}
	return os.Getenv(lower)
}

func safeClientPresentationProxyTarget(target *url.URL) bool {
	return target != nil && target.Scheme == "https" && target.Hostname() != "" &&
		target.User == nil && target.Fragment == "" &&
		!strings.Contains(target.String(), "#") && target.Opaque == ""
}

func validClientPresentationProxyURL(proxy *url.URL) bool {
	return proxy != nil && proxy.Hostname() != "" &&
		(proxy.Scheme == "http" || proxy.Scheme == "https") &&
		proxy.User == nil && proxy.RawQuery == "" &&
		proxy.Fragment == "" && proxy.Opaque == ""
}

func clientPresentationProxyBypassed(target *url.URL, exclusions string) bool {
	host := strings.ToLower(target.Hostname())
	if host == "" {
		return false
	}
	ip, _ := netip.ParseAddr(host)
	if host == "localhost" || strings.HasSuffix(host, ".localhost") || ip.IsLoopback() {
		return true
	}
	port := target.Port()
	if port == "" {
		port = "443"
	}
	for _, entry := range strings.Split(exclusions, ",") {
		entry = strings.ToLower(strings.TrimSpace(entry))
		if entry == "" {
			continue
		}
		if entry == "*" {
			return true
		}
		if prefix, err := netip.ParsePrefix(entry); err == nil {
			if ip.IsValid() && prefix.Contains(ip) {
				return true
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
			return true
		}
	}
	return false
}

func clientPresentationEnvProxyPolicy(
	value string,
	exclusions string,
) func(*http.Request) (*url.URL, error) {
	return func(request *http.Request) (*url.URL, error) {
		if request == nil || !safeClientPresentationProxyTarget(request.URL) {
			return nil, errProductionClientPresentation
		}
		if clientPresentationProxyBypassed(request.URL, exclusions) {
			return nil, nil
		}
		if value == "" {
			return nil, nil
		}
		proxy, err := url.Parse(value)
		if err != nil || !validClientPresentationProxyURL(proxy) {
			return nil, errProductionClientPresentation
		}
		return proxy, nil
	}
}

func wrapClientPresentationProxy(
	delegate func(*http.Request) (*url.URL, error),
) func(*http.Request) (*url.URL, error) {
	return func(request *http.Request) (*url.URL, error) {
		if request == nil || !safeClientPresentationProxyTarget(request.URL) {
			return nil, errProductionClientPresentation
		}
		proxy, err := delegate(request)
		if err != nil {
			return nil, err
		}
		if proxy == nil {
			return nil, nil
		}
		if !validClientPresentationProxyURL(proxy) {
			return nil, errProductionClientPresentation
		}
		return proxy, nil
	}
}

func newProductionClientPresentation(
	ctx context.Context,
	root string,
	requestTransport *HTTPTransport,
	manifestRoundTripper http.RoundTripper,
) (*ProductionClientPresentation, error) {
	verifier, ok := newProductionClientPresentationVerifier()
	if !ok {
		return nil, errProductionClientPresentation
	}
	return newProductionClientPresentationWithVerifier(
		ctx,
		root,
		requestTransport,
		manifestRoundTripper,
		verifier,
	)
}

func newProductionClientPresentationWithVerifier(
	ctx context.Context,
	root string,
	requestTransport *HTTPTransport,
	manifestRoundTripper http.RoundTripper,
	verifier *clientPresentationVerifier,
) (*ProductionClientPresentation, error) {
	if ctx == nil || ctx.Err() != nil || root == "" || requestTransport == nil ||
		requestTransport.clientPresentation == nil || interfaceNil(manifestRoundTripper) || verifier == nil {
		return nil, errProductionClientPresentation
	}
	repository, initialRevision, ok := loadProductionClientPresentationLKGWithVerifier(
		ctx,
		root,
		requestTransport,
		verifier,
	)
	if !ok {
		return nil, errProductionClientPresentation
	}
	target, ok := productionClientPresentationFetchTarget()
	if !ok {
		return nil, errProductionClientPresentation
	}
	fetcher, ok := newClientPresentationFetcher(target, manifestRoundTripper, verifier)
	if !ok {
		return nil, errProductionClientPresentation
	}
	updater, ok := newClientPresentationUpdater(
		fetcher,
		repository,
		requestTransport.clientPresentation,
	)
	if !ok {
		return nil, errProductionClientPresentation
	}

	return &ProductionClientPresentation{
		updater:         updater,
		initialRevision: initialRevision,
	}, nil
}

// LoadProductionClientPresentationLKG applies only a strict signed production
// LKG to the supplied request transport. Baseline outcomes are non-fatal and
// the function never performs network or filesystem mutation.
func LoadProductionClientPresentationLKG(
	ctx context.Context,
	root string,
	requestTransport *HTTPTransport,
) (uint64, bool) {
	_, revision, ok := loadProductionClientPresentationLKG(
		ctx,
		root,
		requestTransport,
	)
	if !ok || revision == 0 {
		return 0, false
	}
	return revision, true
}

func loadProductionClientPresentationLKG(
	ctx context.Context,
	root string,
	requestTransport *HTTPTransport,
) (*clientPresentationRepository, uint64, bool) {
	verifier, ok := newProductionClientPresentationVerifier()
	if !ok {
		return nil, 0, false
	}
	return loadProductionClientPresentationLKGWithVerifier(ctx, root, requestTransport, verifier)
}

func loadProductionClientPresentationLKGWithVerifier(
	ctx context.Context,
	root string,
	requestTransport *HTTPTransport,
	verifier *clientPresentationVerifier,
) (*clientPresentationRepository, uint64, bool) {
	if ctx == nil || ctx.Err() != nil || root == "" || requestTransport == nil ||
		requestTransport.clientPresentation == nil || verifier == nil {
		return nil, 0, false
	}
	targetName, err := localfs.NewEntryName(clientpresentationtrust.LKGFileNameV3)
	if err != nil {
		return nil, 0, false
	}
	lockName, err := localfs.NewEntryName(clientPresentationMutationLockFileName)
	if err != nil {
		return nil, 0, false
	}
	entry, err := localfs.NewScopedEntry(root, targetName, lockName)
	if err != nil {
		return nil, 0, false
	}
	repository, ok := newClientPresentationRepositoryV3(entry, verifier)
	if !ok {
		return nil, 0, false
	}
	loaded := repository.load(ctx)
	if loaded.state == clientPresentationSignedLKG {
		now := currentMonotonicWallClockUnix()
		candidate := loaded.snapshot.personalV3()
		if !candidate.valid() {
			return nil, 0, false
		}
		floor := requestTransport.clientPresentation.effectiveFloor()
		if candidate.revision <= floor {
			return repository, 0, true
		}
		if candidate.isExpired(now) || candidate.issuedAtUnix > now+maxFutureStartSecs {
			requestTransport.clientPresentation.setInitialLKG(loaded.snapshot)
			return repository, 0, true
		}
		if !requestTransport.clientPresentation.applyPersonalV3(candidate) {
			if requestTransport.clientPresentation.effectiveFloor() >= candidate.revision {
				return repository, 0, true
			}
			return nil, 0, false
		}
		return repository, candidate.revision, true
	}
	return repository, 0, true
}

// InitialRevision reports a signed LKG applied during composition.
func (production *ProductionClientPresentation) InitialRevision() (uint64, bool) {
	if production == nil || production.initialRevision == 0 {
		return 0, false
	}
	return production.initialRevision, true
}

// Update performs one bounded reconciliation. Only a newly applied signed
// revision is observable; all remote and repository failures remain private.
func (production *ProductionClientPresentation) Update(ctx context.Context) (uint64, bool) {
	if production == nil || production.updater == nil || ctx == nil || ctx.Err() != nil {
		return 0, false
	}
	result := production.updater.update(ctx)
	if result.state != clientPresentationUpdateApplied || result.revision == 0 {
		return 0, false
	}
	return result.revision, true
}

// Close releases only the dedicated manifest transport's idle resources.
func (production *ProductionClientPresentation) Close() {
	if production == nil {
		return
	}
	production.closeOnce.Do(func() {
		if production.transport != nil {
			production.transport.CloseIdleConnections()
		}
	})
}

// CompatibilityDiagnostics reports the current compatibility revision floor and
// state without secret, manifest, or network leakage.
func (production *ProductionClientPresentation) CompatibilityDiagnostics() (uint64, string) {
	if production == nil || production.updater == nil || production.updater.store == nil {
		return 0, CompatibilityStateUnavailable
	}
	return production.updater.store.diagnostics()
}
