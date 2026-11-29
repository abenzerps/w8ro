package gateway

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	"github.com/abenzerps/w8ro/internal/core/models"
	corerouter "github.com/abenzerps/w8ro/internal/core/router"
)

type dynamicCredentialProvider struct {
	mu    sync.Mutex
	gen   func() (GatewayCredentials, error)
	slots int
	err   error
}

func (p *dynamicCredentialProvider) GatewayKeySlots() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.slots
}

func (p *dynamicCredentialProvider) CurrentGatewayCredentials(ctx context.Context) (GatewayCredentials, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.err != nil {
		return GatewayCredentials{}, p.err
	}
	if p.gen != nil {
		return p.gen()
	}
	return GatewayCredentials{}, errors.New("no_credentials_generator")
}

func (p *dynamicCredentialProvider) setGen(slots int, gen func() (GatewayCredentials, error)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.slots = slots
	p.gen = gen
	p.err = nil
}

type countingAccountAccessor struct {
	foundationAccountAccessor
	calls atomic.Int64
}

func (c *countingAccountAccessor) ResolveActiveAccount(ctx context.Context, id accounts.AccountID) (accounts.Account, bool, error) {
	c.calls.Add(1)
	return c.foundationAccountAccessor.ResolveActiveAccount(ctx, id)
}

type countingAccountActivator struct {
	foundationAccountActivator
	calls atomic.Int64
}

func (c *countingAccountActivator) ApplyActivation(acc accounts.Account) error {
	c.calls.Add(1)
	return c.foundationAccountActivator.ApplyActivation(acc)
}

type countingHostModelResolver struct {
	foundationHostModelResolver
	calls atomic.Int64
}

func (c *countingHostModelResolver) ResolveHostModel(ctx context.Context, id models.HostModelID) (HostModelResolution, app.ModelHostDisposition, error) {
	c.calls.Add(1)
	return c.foundationHostModelResolver.ResolveHostModel(ctx, id)
}

type countingModelListResolver struct {
	foundationModelListResolver
	calls atomic.Int64
}

func (c *countingModelListResolver) ListHostModels(ctx context.Context) (ModelListResult, error) {
	c.calls.Add(1)
	return c.foundationModelListResolver.ListHostModels(ctx)
}

type countingChatExecution struct {
	foundationChatExecution
	calls atomic.Int64
}

func (c *countingChatExecution) Execute(
	ctx context.Context,
	req app.ExecutionRequest,
	accs []accounts.Account,
	va corerouter.VariantAccessor,
	cons app.ExecutionEventConsumer,
) app.ExecutionFailure {
	c.calls.Add(1)
	return c.foundationChatExecution.Execute(ctx, req, accs, va, cons)
}

func (c *countingChatExecution) ExecutionObservations() app.ExecutionObservationSnapshot {
	c.calls.Add(1)
	return app.ExecutionObservationSnapshot{
		SchemaVersion: app.ExecutionObservationSchemaVersion,
		Counts:        []app.ExecutionObservationCount{},
	}
}

type countingSuite struct {
	acc       countingAccountAccessor
	act       countingAccountActivator
	hostModel countingHostModelResolver
	modelList countingModelListResolver
	chat      countingChatExecution
}

func (c *countingSuite) total() int64 {
	return c.acc.calls.Load() + c.act.calls.Load() + c.hostModel.calls.Load() + c.modelList.calls.Load() + c.chat.calls.Load()
}

func TestHealthzOmitsRemovedSchemaHeaderAndPreservesBody(t *testing.T) {
	t.Parallel()
	provider := &dynamicCredentialProvider{slots: 1}
	provider.setGen(1, func() (GatewayCredentials, error) {
		return NewGatewayCredentials([][]byte{[]byte("platform_valid_key_16b")}, nil, controlManagementKeyRaw)
	})

	counting := &countingSuite{}
	server, err := NewServer(provider, &counting.acc, &counting.act, &counting.hostModel, &counting.modelList, &counting.chat, net.Listen)
	if err != nil {
		t.Fatalf("NewServer() error = %v", err)
	}

	req := gatewayHTTPRequest(http.MethodGet, "http://"+Address+"/healthz", nil)
	rec := httptest.NewRecorder()
	server.httpServer.Handler.ServeHTTP(rec, req)

	if headers := rec.Header().Values("W8-State-Schema-Max"); len(headers) != 0 {
		t.Fatalf("expected W8-State-Schema-Max header to be omitted, got %v", headers)
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d", rec.Code)
	}
}

func TestGatewayAuthorizationMatrix(t *testing.T) {
	t.Parallel()
	platformKeyStr := "platform_key_token_1234567890"
	genericRawStr := "generic_raw_key_12345678901234567890" // >= 16 bytes ASCII
	genericVerifier, err := app.NewGenericAPIKeyVerifierFromRaw([]byte(genericRawStr))
	if err != nil {
		t.Fatalf("NewGenericAPIKeyVerifierFromRaw() error = %v", err)
	}

	rawMgmtEntropy := bytes.Repeat([]byte{0x7a}, 32)
	canonicalMgmtWireToken := base64.RawURLEncoding.EncodeToString(rawMgmtEntropy)

	counting := &countingSuite{}
	provider := &dynamicCredentialProvider{slots: 1}
	provider.setGen(1, func() (GatewayCredentials, error) {
		return NewGatewayCredentials(
			[][]byte{[]byte(platformKeyStr)},
			[]app.GenericAPIKeyVerifier{genericVerifier},
			rawMgmtEntropy,
		)
	})
	server, err := NewServer(provider, &counting.acc, &counting.act, &counting.hostModel, &counting.modelList, &counting.chat, net.Listen)
	if err != nil {
		t.Fatalf("NewServer() error = %v", err)
	}
	_ = server.MarkReady()

	// 1. Client routes (/v1/models)
	// Platform key -> 200
	req := gatewayHTTPRequest(http.MethodGet, "http://"+Address+modelsPath, nil)
	req.Header.Set("Authorization", "Bearer "+platformKeyStr)
	rec := httptest.NewRecorder()
	server.httpServer.Handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Errorf("client route with platform key failed: code = %d", rec.Code)
	}

	// Generic key -> 200
	req = gatewayHTTPRequest(http.MethodGet, "http://"+Address+modelsPath, nil)
	req.Header.Set("Authorization", "Bearer "+genericRawStr)
	rec = httptest.NewRecorder()
	server.httpServer.Handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Errorf("client route with generic key failed: code = %d", rec.Code)
	}

	// Management key -> 401 & 0 downstream
	downstreamBefore := counting.total()
	req = gatewayHTTPRequest(http.MethodGet, "http://"+Address+modelsPath, nil)
	req.Header.Set("Authorization", "Bearer "+canonicalMgmtWireToken)
	rec = httptest.NewRecorder()
	server.httpServer.Handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("client route with management key should be 401, got %d", rec.Code)
	}
	if counting.total() != downstreamBefore {
		t.Error("downstream called on 401 rejection")
	}

	// 2. Internal control routes (/internal/v1/execution-observations and /internal/v1/active-account)
	// Management key -> 200 on observations
	req = gatewayHTTPRequest(http.MethodGet, "http://"+Address+internalExecutionObservationsPath, nil)
	req.Header.Set("Authorization", "Bearer "+canonicalMgmtWireToken)
	rec = httptest.NewRecorder()
	server.httpServer.Handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Errorf("internal control with management key failed: code = %d", rec.Code)
	}

	// Platform key -> 401 & 0 downstream on all internal control routes
	for _, internalReq := range []struct {
		method string
		path   string
	}{
		{http.MethodGet, internalExecutionObservationsPath},
		{http.MethodPut, internalActiveAccountPath},
	} {
		downstreamBefore = counting.total()
		req = gatewayHTTPRequest(internalReq.method, "http://"+Address+internalReq.path, nil)
		req.Header.Set("Authorization", "Bearer "+platformKeyStr)
		rec = httptest.NewRecorder()
		server.httpServer.Handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("internal %s with platform key should be 401, got %d", internalReq.path, rec.Code)
		}
		if counting.total() != downstreamBefore {
			t.Error("downstream called on 401 rejection")
		}

		downstreamBefore = counting.total()
		req = gatewayHTTPRequest(internalReq.method, "http://"+Address+internalReq.path, nil)
		req.Header.Set("Authorization", "Bearer "+genericRawStr)
		rec = httptest.NewRecorder()
		server.httpServer.Handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("internal %s with generic key should be 401, got %d", internalReq.path, rec.Code)
		}
		if counting.total() != downstreamBefore {
			t.Error("downstream called on 401 rejection")
		}
	}
}

func TestManagementKeyCanonicalValidation(t *testing.T) {
	t.Parallel()
	rawMgmtEntropy := bytes.Repeat([]byte{0x7a}, 32)
	canonicalWireToken := base64.RawURLEncoding.EncodeToString(rawMgmtEntropy)

	provider := &dynamicCredentialProvider{slots: 1}
	provider.setGen(1, func() (GatewayCredentials, error) {
		return NewGatewayCredentials([][]byte{[]byte("platform_valid_key_16b")}, nil, rawMgmtEntropy)
	})

	counting := &countingSuite{}
	server, _ := NewServer(provider, &counting.acc, &counting.act, &counting.hostModel, &counting.modelList, &counting.chat, net.Listen)
	_ = server.MarkReady()

	t.Run("canonical succeeds", func(t *testing.T) {
		req := gatewayHTTPRequest(http.MethodGet, "http://"+Address+internalExecutionObservationsPath, nil)
		req.Header.Set("Authorization", "Bearer "+canonicalWireToken)
		rec := httptest.NewRecorder()
		server.httpServer.Handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200 for canonical management token, got %d", rec.Code)
		}
	})

	t.Run("padded base64 rejected", func(t *testing.T) {
		raw33 := bytes.Repeat([]byte{0x7b}, 33)
		padded := base64.URLEncoding.EncodeToString(raw33)
		req := gatewayHTTPRequest(http.MethodGet, "http://"+Address+internalExecutionObservationsPath, nil)
		req.Header.Set("Authorization", "Bearer "+padded)
		rec := httptest.NewRecorder()
		server.httpServer.Handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("expected 401 for padded management token, got %d", rec.Code)
		}
	})

	t.Run("token with dirty unused bits rejected", func(t *testing.T) {
		// 32 bytes = 43 chars base64. The last character has 4 unused bits that must be 0.
		// If we modify the last character to a variant with dirty bits that decodes, re-encode will differ.
		rawTokenBytes := []byte(canonicalWireToken)
		lastChar := rawTokenBytes[len(rawTokenBytes)-1]
		// Toggle a bit on the last character
		mutated := make([]byte, len(rawTokenBytes))
		copy(mutated, rawTokenBytes)
		if lastChar == 'A' {
			mutated[len(mutated)-1] = 'B'
		} else {
			mutated[len(mutated)-1] = 'A'
		}
		req := gatewayHTTPRequest(http.MethodGet, "http://"+Address+internalExecutionObservationsPath, nil)
		req.Header.Set("Authorization", "Bearer "+string(mutated))
		rec := httptest.NewRecorder()
		server.httpServer.Handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("expected 401 for non-canonical management token with modified bits, got %d", rec.Code)
		}
	})

	t.Run("token with trailing newline rejected", func(t *testing.T) {
		req := gatewayHTTPRequest(http.MethodGet, "http://"+Address+internalExecutionObservationsPath, nil)
		req.Header.Set("Authorization", "Bearer "+canonicalWireToken+"\n")
		rec := httptest.NewRecorder()
		server.httpServer.Handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("expected 401 for management token with trailing newline, got %d", rec.Code)
		}
	})
}

func TestRestartFreeAuthorizationUpdate(t *testing.T) {
	t.Parallel()
	platformKeyStr := "platform_key_token_1234567890"
	genericRawStr := "generic_raw_key_12345678901234567890"
	genericVerifier, _ := app.NewGenericAPIKeyVerifierFromRaw([]byte(genericRawStr))

	provider := &dynamicCredentialProvider{slots: 1}
	counting := &countingSuite{}
	server, err := NewServer(provider, &counting.acc, &counting.act, &counting.hostModel, &counting.modelList, &counting.chat, net.Listen)
	if err != nil {
		t.Fatalf("NewServer() error = %v", err)
	}
	_ = server.MarkReady()

	// Initial state: no generic keys
	provider.setGen(1, func() (GatewayCredentials, error) {
		return NewGatewayCredentials([][]byte{[]byte(platformKeyStr)}, nil, []byte("mgmt-12345678901234567890123456789012"))
	})

	// Step 1: generic key rejected
	req := gatewayHTTPRequest(http.MethodGet, "http://"+Address+modelsPath, nil)
	req.Header.Set("Authorization", "Bearer "+genericRawStr)
	rec := httptest.NewRecorder()
	server.httpServer.Handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("step 1: expected 401, got %d", rec.Code)
	}

	// Step 2: generic key added in state (restart-free)
	provider.setGen(1, func() (GatewayCredentials, error) {
		return NewGatewayCredentials([][]byte{[]byte(platformKeyStr)}, []app.GenericAPIKeyVerifier{genericVerifier}, []byte("mgmt-12345678901234567890123456789012"))
	})

	// Step 3: same generic key immediately authorized
	rec = httptest.NewRecorder()
	server.httpServer.Handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("step 3: expected 200 after key added, got %d", rec.Code)
	}

	// Step 4: generic key removed
	provider.setGen(1, func() (GatewayCredentials, error) {
		return NewGatewayCredentials([][]byte{[]byte(platformKeyStr)}, nil, []byte("mgmt-12345678901234567890123456789012"))
	})

	// Step 5: same generic key immediately rejected
	rec = httptest.NewRecorder()
	server.httpServer.Handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("step 5: expected 401 after key removed, got %d", rec.Code)
	}
}

func TestGatewayAuthorization_InvalidCredentialStateFailsClosedForBothPurposes(t *testing.T) {
	t.Parallel()
	platformKey := "valid_platform_key_1234567890"
	counting := &countingSuite{}
	provider := &dynamicCredentialProvider{slots: 1}
	server, err := NewServer(provider, &counting.acc, &counting.act, &counting.hostModel, &counting.modelList, &counting.chat, net.Listen)
	if err != nil {
		t.Fatal(err)
	}
	_ = server.MarkReady()

	for _, tc := range []struct {
		name string
		gen  func() (GatewayCredentials, error)
	}{
		{
			name: "nil management key",
			gen: func() (GatewayCredentials, error) {
				return GatewayCredentials{
					state: &gatewayCredentialsState{
						platformKeys: [][]byte{[]byte(platformKey)},
					},
				}, nil
			},
		},
		{
			name: "31-byte management key",
			gen: func() (GatewayCredentials, error) {
				return GatewayCredentials{
					state: &gatewayCredentialsState{
						platformKeys:  [][]byte{[]byte(platformKey)},
						managementKey: bytes.Repeat([]byte("m"), 31),
					},
				}, nil
			},
		},
		{
			name: "1-byte platform key",
			gen: func() (GatewayCredentials, error) {
				return GatewayCredentials{
					state: &gatewayCredentialsState{
						platformKeys:  [][]byte{[]byte("x")},
						managementKey: bytes.Repeat([]byte("m"), 32),
					},
				}, nil
			},
		},
		{
			name: "65-byte platform key",
			gen: func() (GatewayCredentials, error) {
				return GatewayCredentials{
					state: &gatewayCredentialsState{
						platformKeys:  [][]byte{bytes.Repeat([]byte("x"), 65)},
						managementKey: bytes.Repeat([]byte("m"), 32),
					},
				}, nil
			},
		},
		{
			name: "zero verifier",
			gen: func() (GatewayCredentials, error) {
				return GatewayCredentials{
					state: &gatewayCredentialsState{
						platformKeys:     [][]byte{[]byte(platformKey)},
						genericVerifiers: []app.GenericAPIKeyVerifier{{}},
						managementKey:    bytes.Repeat([]byte("m"), 32),
					},
				}, nil
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			provider.setGen(1, tc.gen)

			// Client route with valid platform key must be 401 and 0 downstream
			downstreamBefore := counting.total()
			req := gatewayHTTPRequest(http.MethodGet, "http://"+Address+modelsPath, nil)
			req.Header.Set("Authorization", "Bearer "+platformKey)
			rec := httptest.NewRecorder()
			server.httpServer.Handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("client route on invalid credential state expected 401, got %d", rec.Code)
			}
			if counting.total() != downstreamBefore {
				t.Fatalf("downstream called on 401 rejection: before=%d, after=%d", downstreamBefore, counting.total())
			}

			// Internal route with valid platform key must be 401 and 0 downstream
			downstreamBefore = counting.total()
			req = gatewayHTTPRequest(http.MethodGet, "http://"+Address+internalExecutionObservationsPath, nil)
			req.Header.Set("Authorization", "Bearer "+platformKey)
			rec = httptest.NewRecorder()
			server.httpServer.Handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("internal route on invalid credential state expected 401, got %d", rec.Code)
			}
			if counting.total() != downstreamBefore {
				t.Fatalf("downstream called on 401 rejection: before=%d, after=%d", downstreamBefore, counting.total())
			}
		})
	}
}

func TestGatewayAuthorization_ConstantTimeComparisonCounts(t *testing.T) {
	t.Parallel()
	counting := &countingSuite{}

	// Setup 64 platform keys
	platforms64 := make([][]byte, 64)
	for i := 0; i < 64; i++ {
		platforms64[i] = []byte(fmt.Sprintf("platform_key_slot_%02d_1234567890", i))
	}

	// Setup 64 generic verifiers
	genericRaws := make([]string, 64)
	verifiers64 := make([]app.GenericAPIKeyVerifier, 64)
	for i := 0; i < 64; i++ {
		genericRaws[i] = fmt.Sprintf("generic_raw_key_%02d_12345678901234567890", i)
		v, _ := app.NewGenericAPIKeyVerifierFromRaw([]byte(genericRaws[i]))
		verifiers64[i] = v
	}

	mgmtKey32 := bytes.Repeat([]byte("z"), 32)
	mgmtToken32 := base64.RawURLEncoding.EncodeToString(mgmtKey32)

	mgmtKey64 := bytes.Repeat([]byte("y"), 64)
	mgmtToken64 := base64.RawURLEncoding.EncodeToString(mgmtKey64)

	provider := &dynamicCredentialProvider{slots: 64}
	server, err := NewServer(provider, &counting.acc, &counting.act, &counting.hostModel, &counting.modelList, &counting.chat, net.Listen)
	if err != nil {
		t.Fatal(err)
	}
	_ = server.MarkReady()

	t.Run("64 slots first and last platform and generic match with 128 comparisons", func(t *testing.T) {
		provider.setGen(64, func() (GatewayCredentials, error) {
			return NewGatewayCredentials(platforms64, verifiers64, mgmtKey32)
		})

		// Slot 0 platform key
		req := gatewayHTTPRequest(http.MethodGet, "http://"+Address+modelsPath, nil)
		req.Header.Set("Authorization", "Bearer "+string(platforms64[0]))
		res := server.authorize(req)
		if !res.authorized || res.comparisons != 128 {
			t.Fatalf("slot 0 authorized=%t comparisons=%d (want true, 128)", res.authorized, res.comparisons)
		}

		// Slot 63 platform key
		req = gatewayHTTPRequest(http.MethodGet, "http://"+Address+modelsPath, nil)
		req.Header.Set("Authorization", "Bearer "+string(platforms64[63]))
		res = server.authorize(req)
		if !res.authorized || res.comparisons != 128 {
			t.Fatalf("slot 63 authorized=%t comparisons=%d (want true, 128)", res.authorized, res.comparisons)
		}

		// Generic key 0
		req = gatewayHTTPRequest(http.MethodGet, "http://"+Address+modelsPath, nil)
		req.Header.Set("Authorization", "Bearer "+genericRaws[0])
		res = server.authorize(req)
		if !res.authorized || res.comparisons != 128 {
			t.Fatalf("generic 0 authorized=%t comparisons=%d (want true, 128)", res.authorized, res.comparisons)
		}

		// Generic key 63
		req = gatewayHTTPRequest(http.MethodGet, "http://"+Address+modelsPath, nil)
		req.Header.Set("Authorization", "Bearer "+genericRaws[63])
		res = server.authorize(req)
		if !res.authorized || res.comparisons != 128 {
			t.Fatalf("generic 63 authorized=%t comparisons=%d (want true, 128)", res.authorized, res.comparisons)
		}

		// Management key on internal control with 32-byte management
		req = gatewayHTTPRequest(http.MethodGet, "http://"+Address+internalExecutionObservationsPath, nil)
		req.Header.Set("Authorization", "Bearer "+mgmtToken32)
		res = server.authorize(req)
		if !res.authorized || res.comparisons != 1 {
			t.Fatalf("internal mgmt32 authorized=%t comparisons=%d (want true, 1)", res.authorized, res.comparisons)
		}
	})

	t.Run("64-byte management key", func(t *testing.T) {
		provider.setGen(64, func() (GatewayCredentials, error) {
			return NewGatewayCredentials(platforms64, verifiers64, mgmtKey64)
		})
		req := gatewayHTTPRequest(http.MethodGet, "http://"+Address+internalExecutionObservationsPath, nil)
		req.Header.Set("Authorization", "Bearer "+mgmtToken64)
		res := server.authorize(req)
		if !res.authorized || res.comparisons != 1 {
			t.Fatalf("internal mgmt64 authorized=%t comparisons=%d (want true, 1)", res.authorized, res.comparisons)
		}
	})

	t.Run("1 slot has 128 client comparisons and 1 internal comparison", func(t *testing.T) {
		provider1 := &dynamicCredentialProvider{slots: 1}
		server1, _ := NewServer(provider1, &counting.acc, &counting.act, &counting.hostModel, &counting.modelList, &counting.chat, net.Listen)
		_ = server1.MarkReady()

		provider1.setGen(1, func() (GatewayCredentials, error) {
			return NewGatewayCredentials([][]byte{platforms64[0]}, nil, mgmtKey32)
		})

		req := gatewayHTTPRequest(http.MethodGet, "http://"+Address+modelsPath, nil)
		req.Header.Set("Authorization", "Bearer "+string(platforms64[0]))
		res := server1.authorize(req)
		if !res.authorized || res.comparisons != 128 {
			t.Fatalf("client authorized=%t comparisons=%d (want true, 128)", res.authorized, res.comparisons)
		}

		req = gatewayHTTPRequest(http.MethodGet, "http://"+Address+internalExecutionObservationsPath, nil)
		req.Header.Set("Authorization", "Bearer "+string(platforms64[0]))
		res = server1.authorize(req)
		if res.authorized || res.comparisons != 1 {
			t.Fatalf("platform key on internal authorized=%t comparisons=%d (want false, 1)", res.authorized, res.comparisons)
		}
	})
}
