package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/config"
	"github.com/abenzerps/w8ro/internal/gateway"
)

type gatewayCLIFakeComposer struct {
	service            gatewayCommandService
	err                error
	calls              int
	statusService      gatewayStatusService
	statusErr          error
	statusComposeCalls int
}

func (composer *gatewayCLIFakeComposer) Compose(
	context.Context,
) (gatewayCommandService, error) {
	composer.calls++
	return composer.service, composer.err
}

func (composer *gatewayCLIFakeComposer) ComposeStatus(
	context.Context,
) (gatewayStatusService, error) {
	composer.statusComposeCalls++
	return composer.statusService, composer.statusErr
}

type gatewayCLIFakeService struct {
	err   error
	calls int
}

func (service *gatewayCLIFakeService) Serve(ctx context.Context) error {
	service.calls++
	if ctx == nil {
		return errors.New("missing context")
	}
	return service.err
}

type gatewayCLIFakeStatusService struct {
	status gatewayRuntimeStatus
	err    error
	calls  int
}

func (service *gatewayCLIFakeStatusService) Probe(
	context.Context,
) (gatewayRuntimeStatus, error) {
	service.calls++
	return service.status, service.err
}

type gatewayCLIStatusTransport struct {
	roundTrip func(*http.Request) (*http.Response, error)
	calls     int
}

func (transport *gatewayCLIStatusTransport) RoundTrip(
	request *http.Request,
) (*http.Response, error) {
	transport.calls++
	return transport.roundTrip(request)
}

func TestGatewayCommandDispatchIsHarnessOnly(t *testing.T) {
	for _, test := range []struct {
		name        string
		args        []string
		serviceErr  error
		composeErr  error
		wantCode    int
		wantError   string
		wantCompose int
		wantServe   int
	}{
		{
			name: "serve", args: []string{"serve"},
			wantCompose: 1, wantServe: 1,
		},
		{
			name: "managed serve", args: []string{"serve", "--managed"},
			wantCompose: 1, wantServe: 1,
		},
		{
			name: "bind conflict", args: []string{"serve"},
			serviceErr: fmt.Errorf(
				"SENTINEL_PRIVATE_BIND_DETAIL: %w",
				gateway.ErrBindConflict,
			),
			wantCode: 1, wantError: "w8ro: gateway_bind_conflict\n",
			wantCompose: 1, wantServe: 1,
		},
		{
			name: "serve failure", args: []string{"serve"},
			serviceErr: errors.New("SENTINEL_PRIVATE_SERVE_DETAIL"),
			wantCode:   1, wantError: "w8ro: runtime_unavailable\n",
			wantCompose: 1, wantServe: 1,
		},
		{
			name: "composition failure", args: []string{"serve"},
			composeErr: errors.New("SENTINEL_PRIVATE_COMPOSITION_DETAIL"),
			wantCode:   1, wantError: "w8ro: runtime_unavailable\n",
			wantCompose: 1,
		},
		{
			name: "missing", wantCode: 2,
			wantError: "w8ro: invalid_arguments\nRun 'w8ro gateway --help' for usage.\n",
		},
		{
			name: "extra", args: []string{"serve", "--json"}, wantCode: 2,
			wantError: "w8ro: invalid_arguments\nRun 'w8ro gateway serve --help' for usage.\n",
		},
		{
			name: "managed extra", args: []string{"serve", "--managed", "extra"}, wantCode: 2,
			wantError: "w8ro: invalid_arguments\nRun 'w8ro gateway serve --help' for usage.\n",
		},
		{
			name: "status belongs to CLI wrapper", args: []string{"status"},
			wantCode: 2, wantError: "w8ro: invalid_arguments\nRun 'w8ro gateway status --help' for usage.\n",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			service := &gatewayCLIFakeService{err: test.serviceErr}
			composer := &gatewayCLIFakeComposer{
				service: service,
				err:     test.composeErr,
			}
			var stderr bytes.Buffer
			code := runGatewayCommand(test.args, &stderr, composer)
			if code != test.wantCode || stderr.String() != test.wantError {
				t.Fatalf("result = %d/%q", code, stderr.String())
			}
			if composer.calls != test.wantCompose || service.calls != test.wantServe {
				t.Fatalf(
					"calls = compose:%d serve:%d, want %d/%d",
					composer.calls,
					service.calls,
					test.wantCompose,
					test.wantServe,
				)
			}
			if bytes.Contains(stderr.Bytes(), []byte("SENTINEL_PRIVATE")) {
				t.Fatal("gateway command leaked private failure detail")
			}
		})
	}
}

func TestGatewayCLIWrapperPreservesServeBehavior(t *testing.T) {
	for _, args := range [][]string{
		{"serve"},
		{"serve", "--managed"},
	} {
		service := &gatewayCLIFakeService{}
		composer := &gatewayCLIFakeComposer{service: service}
		var stdout, stderr bytes.Buffer
		code := runGatewayCLICommand(args, &stdout, &stderr, composer)
		if code != 0 || stdout.Len() != 0 || stderr.Len() != 0 ||
			composer.calls != 1 || service.calls != 1 ||
			composer.statusComposeCalls != 0 {
			t.Fatalf(
				"serve = %d/%q/%q calls:%d/%d/%d",
				code,
				stdout.String(),
				stderr.String(),
				composer.calls,
				service.calls,
				composer.statusComposeCalls,
			)
		}
	}
}

func TestGatewayCLIStatusPassesThroughBodyServingAndRendersCanonicalOutput(t *testing.T) {
	tests := []struct {
		name       string
		args       []string
		httpStatus int
		body       string
		wantOut    string
	}{
		{
			name: "starting true text",
			args: []string{"status"}, httpStatus: http.StatusOK,
			body:    `{"status":"starting","serving":true}`,
			wantOut: "gateway status=starting serving=true compatibility_revision_floor=0 compatibility_state=unavailable\n",
		},
		{
			name: "ready false JSON",
			args: []string{"status", "--json"}, httpStatus: http.StatusOK,
			body: `{"status":"ready","serving":false}`,
			wantOut: "{\n  \"schema_version\": 1,\n" +
				"  \"status\": \"ready\",\n  \"serving\": false,\n" +
				"  \"compatibility_revision_floor\": 0,\n" +
				"  \"compatibility_state\": \"unavailable\"\n}\n",
		},
		{
			name: "degraded false additive fields",
			args: []string{"status"}, httpStatus: http.StatusOK,
			body: `{"status":"degraded","serving":false,` +
				`"reason":"future_safe_reason","account_count":99,` +
				`"path":"SENTINEL_PRIVATE_PATH"}`,
			wantOut: "gateway status=degraded serving=false compatibility_revision_floor=0 compatibility_state=unavailable\n",
		},
		{
			name:       "stopping true HTTP 503",
			args:       []string{"status", "--json"},
			httpStatus: http.StatusServiceUnavailable,
			body:       `{"status":"stopping","serving":true}`,
			wantOut: "{\n  \"schema_version\": 1,\n" +
				"  \"status\": \"stopping\",\n  \"serving\": true,\n" +
				"  \"compatibility_revision_floor\": 0,\n" +
				"  \"compatibility_state\": \"unavailable\"\n}\n",
		},
		{
			name: "ready true active text",
			args: []string{"status"}, httpStatus: http.StatusOK,
			body:    `{"status":"ready","serving":true,"compatibility_revision_floor":2,"compatibility_state":"active"}`,
			wantOut: "gateway status=ready serving=true compatibility_revision_floor=2 compatibility_state=active\n",
		},
		{
			name: "ready true fallback JSON",
			args: []string{"status", "--json"}, httpStatus: http.StatusOK,
			body: `{"status":"ready","serving":true,"compatibility_revision_floor":5,"compatibility_state":"fallback"}`,
			wantOut: "{\n  \"schema_version\": 1,\n" +
				"  \"status\": \"ready\",\n  \"serving\": true,\n" +
				"  \"compatibility_revision_floor\": 5,\n" +
				"  \"compatibility_state\": \"fallback\"\n}\n",
		},
		{
			name: "ready true baseline text",
			args: []string{"status"}, httpStatus: http.StatusOK,
			body:    `{"status":"ready","serving":true,"compatibility_revision_floor":0,"compatibility_state":"baseline"}`,
			wantOut: "gateway status=ready serving=true compatibility_revision_floor=0 compatibility_state=baseline\n",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			transport := &gatewayCLIStatusTransport{
				roundTrip: func(request *http.Request) (*http.Response, error) {
					if request.Method != http.MethodGet ||
						request.URL.String() != "http://127.0.0.1:8765/healthz" ||
						request.Header.Get("Authorization") != "" {
						t.Fatalf(
							"request = %s %s authorization=%q",
							request.Method,
							request.URL,
							request.Header.Get("Authorization"),
						)
					}
					return gatewayCLIStatusResponse(test.httpStatus, test.body), nil
				},
			}
			client, err := newGatewayStatusHTTPClient(
				transport,
				time.Second,
				"127.0.0.1:8765",
			)
			if err != nil {
				t.Fatal(err)
			}
			composer := &gatewayCLIFakeComposer{statusService: client}
			var stdout, stderr bytes.Buffer
			code := runGatewayCLICommand(
				test.args,
				&stdout,
				&stderr,
				composer,
			)
			if code != 0 || stdout.String() != test.wantOut ||
				stderr.Len() != 0 {
				t.Fatalf(
					"result = %d/%q/%q",
					code,
					stdout.String(),
					stderr.String(),
				)
			}
			if composer.calls != 0 || composer.statusComposeCalls != 1 ||
				transport.calls != 1 {
				t.Fatalf(
					"calls = serve-compose:%d status-compose:%d transport:%d",
					composer.calls,
					composer.statusComposeCalls,
					transport.calls,
				)
			}
			for _, forbidden := range []string{
				"future_safe_reason",
				"account_count",
				"SENTINEL_PRIVATE_PATH",
			} {
				if strings.Contains(stdout.String(), forbidden) {
					t.Fatalf("status output reflected unknown field %q", forbidden)
				}
			}
		})
	}
}

func TestGatewayStatusJSONV1StrictProducerAllowlist(t *testing.T) {
	service := &gatewayCLIFakeStatusService{
		status: gatewayRuntimeStatus{
			Status:                     "degraded",
			Serving:                    false,
			CompatibilityRevisionFloor: 0,
			CompatibilityState:         "baseline",
		},
	}
	composer := &gatewayCLIFakeComposer{statusService: service}
	var stdout, stderr bytes.Buffer
	code := runGatewayCLICommand(
		[]string{"status", "--json"},
		&stdout,
		&stderr,
		composer,
	)
	if code != 0 || stderr.Len() != 0 {
		t.Fatalf("result = %d/%q", code, stderr.String())
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(stdout.Bytes(), &fields); err != nil {
		t.Fatal(err)
	}
	keys := make([]string, 0, len(fields))
	for key := range fields {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	if !reflect.DeepEqual(keys, []string{"compatibility_revision_floor", "compatibility_state", "schema_version", "serving", "status"}) {
		t.Fatalf("fields = %v", keys)
	}
	if string(fields["schema_version"]) != "1" ||
		string(fields["serving"]) != "false" ||
		string(fields["status"]) != `"degraded"` ||
		string(fields["compatibility_revision_floor"]) != "0" ||
		string(fields["compatibility_state"]) != `"baseline"` ||
		bytes.Contains(stdout.Bytes(), []byte("null")) {
		t.Fatalf("JSON = %s", stdout.Bytes())
	}
}

func TestGatewayCLIStatusFailuresAreRuntimeUnavailable(t *testing.T) {
	const sentinel = "SENTINEL_PRIVATE_RUNTIME_DETAIL"
	tests := []struct {
		name      string
		timeout   time.Duration
		roundTrip func(*http.Request) (*http.Response, error)
	}{
		{
			name: "connection refused",
			roundTrip: func(*http.Request) (*http.Response, error) {
				return nil, errors.New(sentinel)
			},
		},
		{
			name:    "timeout",
			timeout: 10 * time.Millisecond,
			roundTrip: func(request *http.Request) (*http.Response, error) {
				<-request.Context().Done()
				return nil, request.Context().Err()
			},
		},
		{
			name: "malformed",
			roundTrip: func(*http.Request) (*http.Response, error) {
				return gatewayCLIStatusResponse(http.StatusOK, `{`), nil
			},
		},
		{
			name: "oversize",
			roundTrip: func(*http.Request) (*http.Response, error) {
				return gatewayCLIStatusResponse(
					http.StatusOK,
					strings.Repeat("x", maxGatewayStatusResponseBytes+1),
				), nil
			},
		},
		{
			name: "missing status",
			roundTrip: func(*http.Request) (*http.Response, error) {
				return gatewayCLIStatusResponse(
					http.StatusOK,
					`{"serving":true}`,
				), nil
			},
		},
		{
			name: "missing serving",
			roundTrip: func(*http.Request) (*http.Response, error) {
				return gatewayCLIStatusResponse(
					http.StatusOK,
					`{"status":"ready"}`,
				), nil
			},
		},
		{
			name: "wrong type",
			roundTrip: func(*http.Request) (*http.Response, error) {
				return gatewayCLIStatusResponse(
					http.StatusOK,
					`{"status":"ready","serving":"true"}`,
				), nil
			},
		},
		{
			name: "unknown status",
			roundTrip: func(*http.Request) (*http.Response, error) {
				return gatewayCLIStatusResponse(
					http.StatusOK,
					`{"status":"unknown","serving":true}`,
				), nil
			},
		},
		{
			name: "trailing JSON",
			roundTrip: func(*http.Request) (*http.Response, error) {
				return gatewayCLIStatusResponse(
					http.StatusOK,
					`{"status":"ready","serving":true}{}`,
				), nil
			},
		},
		{
			name: "HTTP 200 stopping",
			roundTrip: func(*http.Request) (*http.Response, error) {
				return gatewayCLIStatusResponse(
					http.StatusOK,
					`{"status":"stopping","serving":false}`,
				), nil
			},
		},
		{
			name: "HTTP 503 ready",
			roundTrip: func(*http.Request) (*http.Response, error) {
				return gatewayCLIStatusResponse(
					http.StatusServiceUnavailable,
					`{"status":"ready","serving":true}`,
				), nil
			},
		},
		{
			name: "unsupported HTTP status",
			roundTrip: func(*http.Request) (*http.Response, error) {
				return gatewayCLIStatusResponse(
					http.StatusInternalServerError,
					`{"status":"degraded","serving":false}`,
				), nil
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			timeout := test.timeout
			if timeout == 0 {
				timeout = time.Second
			}
			transport := &gatewayCLIStatusTransport{roundTrip: test.roundTrip}
			client, err := newGatewayStatusHTTPClient(
				transport,
				timeout,
				"127.0.0.1:8765",
			)
			if err != nil {
				t.Fatal(err)
			}
			composer := &gatewayCLIFakeComposer{statusService: client}
			var stdout, stderr bytes.Buffer
			code := runGatewayCLICommand(
				[]string{"status"},
				&stdout,
				&stderr,
				composer,
			)
			if code != 1 || stdout.Len() != 0 ||
				stderr.String() != "w8ro: runtime_unavailable\n" ||
				strings.Contains(stderr.String(), sentinel) {
				t.Fatalf(
					"failure = %d/%q/%q",
					code,
					stdout.String(),
					stderr.String(),
				)
			}
		})
	}
}

func TestProductionGatewayStatusClientUsesCanonicalAddress(t *testing.T) {
	client, err := newProductionGatewayStatusHTTPClient()
	if err != nil {
		t.Fatal(err)
	}
	if client.address != config.GatewayAddress() {
		t.Fatalf(
			"production gateway status address = %q, want %q",
			client.address,
			config.GatewayAddress(),
		)
	}
}

func TestGatewayCLIStatusCompositionAndProbeFailuresAreContained(t *testing.T) {
	const sentinel = "SENTINEL_PRIVATE_COMPOSITION_DETAIL"
	for _, composer := range []*gatewayCLIFakeComposer{
		{statusErr: errors.New(sentinel)},
		{
			statusService: &gatewayCLIFakeStatusService{
				err: errors.New(sentinel),
			},
		},
		{
			statusService: &gatewayCLIFakeStatusService{
				status: gatewayRuntimeStatus{Status: sentinel, Serving: true},
			},
		},
	} {
		var stdout, stderr bytes.Buffer
		code := runGatewayCLICommand(
			[]string{"status", "--json"},
			&stdout,
			&stderr,
			composer,
		)
		if code != 1 || stdout.Len() != 0 ||
			stderr.String() != "w8ro: runtime_unavailable\n" ||
			strings.Contains(stderr.String(), sentinel) {
			t.Fatalf("failure = %d/%q/%q", code, stdout.String(), stderr.String())
		}
	}
}

func TestGatewayCLIInvalidArgumentsDoNotComposeOrProbe(t *testing.T) {
	for _, args := range [][]string{

		{"status", "--JSON"},

		{"status", "extra"},
		{"status", "--json", "--json"},
		{"status", "--json", "extra"},
		{"serve", "--json"},
		{"serve", "--managed", "extra"},
		{"show"},
	} {
		t.Run(fmt.Sprintf("%q", args), func(t *testing.T) {
			serve := &gatewayCLIFakeService{}
			status := &gatewayCLIFakeStatusService{}
			composer := &gatewayCLIFakeComposer{
				service: serve, statusService: status,
			}
			var stdout, stderr bytes.Buffer
			code := runGatewayCLICommand(args, &stdout, &stderr, composer)
			if code != 2 || stdout.Len() != 0 ||
				stderr.String() != expectedCommandUsage("gateway", args) ||
				composer.calls != 0 || composer.statusComposeCalls != 0 ||
				serve.calls != 0 || status.calls != 0 {
				t.Fatalf(
					"invalid = %d/%q/%q calls:%d/%d/%d/%d",
					code,
					stdout.String(),
					stderr.String(),
					composer.calls,
					composer.statusComposeCalls,
					serve.calls,
					status.calls,
				)
			}
		})
	}
}

func TestGatewayStatusUnavailableIsReadOnly(t *testing.T) {
	statusServer := httptest.NewServer(http.HandlerFunc(
		func(response http.ResponseWriter, request *http.Request) {
			if request.URL.Path != gatewayStatusPath ||
				request.Header.Get("Authorization") != "" {
				t.Fatalf(
					"status request = %s authorization=%q",
					request.URL,
					request.Header.Get("Authorization"),
				)
			}
			response.WriteHeader(http.StatusInternalServerError)
		},
	))
	defer statusServer.Close()
	client, err := newGatewayStatusHTTPClient(
		http.DefaultTransport,
		time.Second,
		strings.TrimPrefix(statusServer.URL, "http://"),
	)
	if err != nil {
		t.Fatal(err)
	}
	composer := &gatewayCLIFakeComposer{statusService: client}
	home := accountCLITestHome(t)
	for _, args := range [][]string{
		{"status"},
		{"status", "--json"},
	} {
		before := captureProcessTree(t, home)
		var stdout, stderr bytes.Buffer
		code := runGatewayCLICommand(
			args,
			&stdout,
			&stderr,
			composer,
		)
		if code != 1 || stdout.Len() != 0 ||
			stderr.String() != "w8ro: runtime_unavailable\n" {
			t.Fatalf(
				"result = %d/%q/%q",
				code,
				stdout.String(),
				stderr.String(),
			)
		}
		if after := captureProcessTree(t, home); !reflect.DeepEqual(before, after) {
			t.Fatal("gateway status mutated HOME")
		}
	}
}

func TestProductionGatewayCompositionFailsClosedWhenProfileIsUnbound(t *testing.T) {
	service, err := (productionGatewayComposer{}).Compose(context.Background())
	if err == nil || service != nil || err.Error() != errGatewayComposition.Error() {
		t.Fatalf("unbound production composition = %T/%v", service, err)
	}
	statusService, err := (productionGatewayComposer{}).ComposeStatus(
		context.Background(),
	)
	if err != nil || statusService == nil {
		t.Fatalf("status composition = %T/%v", statusService, err)
	}
	client, ok := statusService.(*gatewayStatusHTTPClient)
	if !ok || client.client == nil ||
		client.client.Timeout != gatewayStatusRequestTimeout {
		t.Fatalf("status client = %T/%#v", statusService, statusService)
	}
	if statusService, err := (productionGatewayComposer{}).ComposeStatus(nil); err == nil ||
		statusService != nil || err.Error() != errGatewayComposition.Error() {
		t.Fatalf("nil status composition = %T/%v", statusService, err)
	}
}

func gatewayCLIStatusResponse(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func TestGatewayStatusWireBackwardForwardCompatibilityAndSecretRedaction(t *testing.T) {
	// 1. Backward compatibility: New CLI accepts old health body (without compatibility fields)
	// and defaults compatibility_revision_floor to 0 and compatibility_state to "unavailable".
	oldBody := `{"status":"ready","serving":true}`
	client, err := newGatewayStatusHTTPClient(
		&gatewayCLIStatusTransport{
			roundTrip: func(*http.Request) (*http.Response, error) {
				return gatewayCLIStatusResponse(http.StatusOK, oldBody), nil
			},
		},
		time.Second,
		config.GatewayAddress(),
	)
	if err != nil {
		t.Fatal(err)
	}
	status, err := client.Probe(context.Background())
	if err != nil {
		t.Fatalf("Probe old body failed: %v", err)
	}
	if status.Status != "ready" || !status.Serving || status.CompatibilityRevisionFloor != 0 || status.CompatibilityState != "unavailable" {
		t.Fatalf("unexpected probe result for old body: %+v", status)
	}

	// 2. Forward compatibility: Old wire decoder ignores additive compatibility fields without error
	type oldWireDecoder struct {
		Status  *string `json:"status"`
		Serving *bool   `json:"serving"`
	}
	newBody := `{"status":"ready","serving":true,"compatibility_revision_floor":42,"compatibility_state":"active"}`
	var oldDecoded oldWireDecoder
	if err := json.Unmarshal([]byte(newBody), &oldDecoded); err != nil {
		t.Fatalf("old wire decoder failed to unmarshal new body: %v", err)
	}
	if oldDecoded.Status == nil || *oldDecoded.Status != "ready" || oldDecoded.Serving == nil || !*oldDecoded.Serving {
		t.Fatalf("unexpected old wire decoded values: %+v", oldDecoded)
	}

	// 3. Negative matrix: invalid floor/state pairs, partial wire, unknown states
	// Must fail closed: Probe returns errGatewayStatusUnavailable, CLI prints no stdout and exits with code 1 / w8ro: runtime_unavailable\n.
	negativeWireBodies := []struct {
		name string
		body string
	}{
		{
			name: "invalid zero floor with active state",
			body: `{"status":"ready","serving":true,"compatibility_revision_floor":0,"compatibility_state":"active"}`,
		},
		{
			name: "invalid zero floor with fallback state",
			body: `{"status":"ready","serving":true,"compatibility_revision_floor":0,"compatibility_state":"fallback"}`,
		},
		{
			name: "invalid positive floor with baseline state",
			body: `{"status":"ready","serving":true,"compatibility_revision_floor":10,"compatibility_state":"baseline"}`,
		},
		{
			name: "invalid positive floor with unavailable state",
			body: `{"status":"ready","serving":true,"compatibility_revision_floor":10,"compatibility_state":"unavailable"}`,
		},
		{
			name: "partial wire with floor only",
			body: `{"status":"ready","serving":true,"compatibility_revision_floor":5}`,
		},
		{
			name: "partial wire with active state only",
			body: `{"status":"ready","serving":true,"compatibility_state":"active"}`,
		},
		{
			name: "partial wire with baseline state only",
			body: `{"status":"ready","serving":true,"compatibility_state":"baseline"}`,
		},
		{
			name: "partial wire with unavailable state only",
			body: `{"status":"ready","serving":true,"compatibility_state":"unavailable"}`,
		},
		{
			name: "unknown state corrupted",
			body: `{"status":"ready","serving":true,"compatibility_revision_floor":1,"compatibility_state":"corrupted"}`,
		},
		{
			name: "unknown state active_v2",
			body: `{"status":"ready","serving":true,"compatibility_revision_floor":1,"compatibility_state":"active_v2"}`,
		},
		{
			name: "unknown state ENABLED uppercase",
			body: `{"status":"ready","serving":true,"compatibility_revision_floor":1,"compatibility_state":"ENABLED"}`,
		},
		{
			name: "empty string state with zero floor",
			body: `{"status":"ready","serving":true,"compatibility_revision_floor":0,"compatibility_state":""}`,
		},
		{
			name: "empty string state with positive floor",
			body: `{"status":"ready","serving":true,"compatibility_revision_floor":1,"compatibility_state":""}`,
		},
	}

	for _, tc := range negativeWireBodies {
		t.Run("negative_wire/"+tc.name, func(t *testing.T) {
			invClient, err := newGatewayStatusHTTPClient(
				&gatewayCLIStatusTransport{
					roundTrip: func(*http.Request) (*http.Response, error) {
						return gatewayCLIStatusResponse(http.StatusOK, tc.body), nil
					},
				},
				time.Second,
				config.GatewayAddress(),
			)
			if err != nil {
				t.Fatal(err)
			}
			_, probeErr := invClient.Probe(context.Background())
			if !errors.Is(probeErr, errGatewayStatusUnavailable) {
				t.Fatalf("expected errGatewayStatusUnavailable for %s, got %v", tc.name, probeErr)
			}

			// Verify CLI consumer: stdout empty, exit 1, w8ro: runtime_unavailable\n
			composer := &gatewayCLIFakeComposer{statusService: invClient}
			for _, args := range [][]string{{"status"}, {"status", "--json"}} {
				var stdout, stderr bytes.Buffer
				code := runGatewayCLICommand(args, &stdout, &stderr, composer)
				if code != 1 || stdout.Len() != 0 || stderr.String() != "w8ro: runtime_unavailable\n" {
					t.Fatalf("CLI negative wire %s (%v) = code:%d stdout:%q stderr:%q", tc.name, args, code, stdout.String(), stderr.String())
				}
			}
		})
	}

	// 4. Matrix of 4 states: baseline, active, fallback, unavailable
	// Verify text and JSON rendering, secret redaction, and numeric floor (no binary revision).
	matrix := []struct {
		name     string
		floor    uint64
		state    string
		wantText string
		wantJSON string
	}{
		{
			name:     "baseline",
			floor:    0,
			state:    "baseline",
			wantText: "gateway status=ready serving=true compatibility_revision_floor=0 compatibility_state=baseline\n",
			wantJSON: "{\n  \"schema_version\": 1,\n  \"status\": \"ready\",\n  \"serving\": true,\n  \"compatibility_revision_floor\": 0,\n  \"compatibility_state\": \"baseline\"\n}\n",
		},
		{
			name:     "active",
			floor:    10,
			state:    "active",
			wantText: "gateway status=ready serving=true compatibility_revision_floor=10 compatibility_state=active\n",
			wantJSON: "{\n  \"schema_version\": 1,\n  \"status\": \"ready\",\n  \"serving\": true,\n  \"compatibility_revision_floor\": 10,\n  \"compatibility_state\": \"active\"\n}\n",
		},
		{
			name:     "fallback",
			floor:    15,
			state:    "fallback",
			wantText: "gateway status=ready serving=true compatibility_revision_floor=15 compatibility_state=fallback\n",
			wantJSON: "{\n  \"schema_version\": 1,\n  \"status\": \"ready\",\n  \"serving\": true,\n  \"compatibility_revision_floor\": 15,\n  \"compatibility_state\": \"fallback\"\n}\n",
		},
		{
			name:     "unavailable",
			floor:    0,
			state:    "unavailable",
			wantText: "gateway status=ready serving=true compatibility_revision_floor=0 compatibility_state=unavailable\n",
			wantJSON: "{\n  \"schema_version\": 1,\n  \"status\": \"ready\",\n  \"serving\": true,\n  \"compatibility_revision_floor\": 0,\n  \"compatibility_state\": \"unavailable\"\n}\n",
		},
	}

	for _, tc := range matrix {
		t.Run(tc.name, func(t *testing.T) {
			st := gatewayRuntimeStatus{
				Status:                     "ready",
				Serving:                    true,
				CompatibilityRevisionFloor: tc.floor,
				CompatibilityState:         tc.state,
			}
			textOut, err := renderGatewayStatusText(st)
			if err != nil {
				t.Fatalf("render text: %v", err)
			}
			if string(textOut) != tc.wantText {
				t.Fatalf("text output mismatch: got %q, want %q", string(textOut), tc.wantText)
			}
			jsonOut, err := renderGatewayStatusJSON(st)
			if err != nil {
				t.Fatalf("render json: %v", err)
			}
			if string(jsonOut) != tc.wantJSON {
				t.Fatalf("json output mismatch: got %q, want %q", string(jsonOut), tc.wantJSON)
			}

			// Secret-redaction scan on text and JSON:
			// No URL, endpoint, API/UA version, timestamp, path, manifest byte, signature, key, provider payload.
			// No binary revision field.
			for _, out := range []string{string(textOut), string(jsonOut)} {
				for _, forbidden := range []string{
					"http://", "https://", "githubusercontent", "compatibility/",
					"/api/", "v1internal", "token", "bearer", "ed25519", "pem",
					"signature", "personal_discovery_version", "personal_execution_version",
					"issued_at_unix", "expires_at_unix",
				} {
					if strings.Contains(strings.ToLower(out), forbidden) {
						t.Fatalf("output leaked forbidden pattern %q: %s", forbidden, out)
					}
				}
				// Verify binary revision is not present
				if strings.Contains(out, "\"revision\"") || strings.Contains(out, " revision=") {
					t.Fatalf("output contained binary revision field: %s", out)
				}
			}
		})
	}
}

func TestGatewayServeUnboundProfilesEmitGuidanceAndKeepGenericErrorsBare(t *testing.T) {
	wantGuidance := "w8ro: runtime_unavailable: " + buildProfilesUnboundGuidance + "\n"
	for _, args := range [][]string{
		{"serve"},
		{"serve", "--managed"},
	} {
		var stdout, stderr bytes.Buffer
		code := runGatewayCLICommand(args, &stdout, &stderr, productionGatewayComposer{})
		if code != 1 || stdout.Len() != 0 || stderr.String() != wantGuidance {
			t.Fatalf("production unbound gateway %v = %d/%q/%q", args, code, stdout.String(), stderr.String())
		}

		var genericOut, genericErr bytes.Buffer
		code = runGatewayCLICommand(
			args,
			&genericOut,
			&genericErr,
			&gatewayCLIFakeComposer{err: errGatewayComposition},
		)
		if code != 1 || genericOut.Len() != 0 || genericErr.String() != "w8ro: runtime_unavailable\n" {
			t.Fatalf("generic gateway %v = %d/%q/%q", args, code, genericOut.String(), genericErr.String())
		}
	}

	var statusOut, statusErr bytes.Buffer
	code := runGatewayCLICommand(
		[]string{"status"},
		&statusOut,
		&statusErr,
		&gatewayCLIFakeComposer{statusErr: errGatewayComposition},
	)
	if code != 1 || statusOut.Len() != 0 || statusErr.String() != "w8ro: runtime_unavailable\n" {
		t.Fatalf("gateway status generic error = %d/%q/%q", code, statusOut.String(), statusErr.String())
	}
}
