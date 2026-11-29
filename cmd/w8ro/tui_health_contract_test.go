package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/config"
	"github.com/abenzerps/w8ro/internal/tui"
)

func TestParseHealthJSONStrictRejectsMalformedDocuments(t *testing.T) {
	for _, raw := range []string{
		``, ` `, `null`, `[]`, `"ready"`, `{`, `{"status"`, `{"status":`,
		`{"serving":`, `{"compatibility_state":`, `{"compatibility_revision_floor":`, `{"version":`,
		`{1:true}`, `{"status":"ready",}`, `{"status":"ready"`,
		`{}`, `{"status":"ready"}`, `{"serving":true}`,
		`{"status":true,"serving":true}`, `{"status":null,"serving":true}`,
		`{"status":"ready","serving":"true"}`, `{"status":"ready","serving":null}`,
		`{"status":"starting","serving":true}`, `{"status":"ready","serving":false}`,
		`{"status":"degraded","serving":false}`, `{"status":"ready","serving":true,"other":0}`,
		`{"status":"ready","status":"ready","serving":true}`,
		`{"status":"ready","serving":true,"serving":true}`,
		`{"status":"ready","serving":true,"revision":[]}`,
		`{"status":"ready","serving":true,"version":false}`,
		`{"status":"ready","serving":true,"version":"a","version":"b"}`,
		`{"status":"ready","serving":true,"compatibility_revision_floor":0}`,
		`{"status":"ready","serving":true,"compatibility_state":"baseline"}`,
		`{"status":"ready","serving":true,"compatibility_revision_floor":null,"compatibility_state":"baseline"}`,
		`{"status":"ready","serving":true,"compatibility_revision_floor":-1,"compatibility_state":"active"}`,
		`{"status":"ready","serving":true,"compatibility_revision_floor":0.5,"compatibility_state":"active"}`,
		`{"status":"ready","serving":true,"compatibility_revision_floor":"1","compatibility_state":"active"}`,
		`{"status":"ready","serving":true,"compatibility_revision_floor":1e400,"compatibility_state":"active"}`,
		`{"status":"ready","serving":true,"compatibility_revision_floor":0,"compatibility_state":false}`,
		`{"status":"ready","serving":true,"compatibility_revision_floor":1,"compatibility_state":"baseline"}`,
		`{"status":"ready","serving":true,"compatibility_revision_floor":1,"compatibility_state":"unavailable"}`,
		`{"status":"ready","serving":true,"compatibility_revision_floor":0,"compatibility_state":"fallback"}`,
		`{"status":"ready","serving":true,"compatibility_revision_floor":0,"compatibility_state":"unknown"}`,
		`{"status":"ready","serving":true} {}`, `{"status":"ready","serving":true} true`,
		`{"status":"ready","serving":true} x`, `{"status":"ready","serving":true}]`,
	} {
		t.Run(raw, func(t *testing.T) {
			status, serving, err := parseHealthJSONStrict([]byte(raw))
			if status != "" || serving || !errors.Is(err, errTUIFactUnavailable) {
				t.Fatalf("got (%q,%t,%v)", status, serving, err)
			}
		})
	}
}

func TestParseHealthJSONStrictAcceptsCompatibilityStatesAndNumericRepresentation(t *testing.T) {
	for _, status := range []string{"ready", "degraded"} {
		for _, fields := range []string{
			``, `,"version":"","revision":"opaque"`,
			`,"compatibility_state":"baseline","compatibility_revision_floor":0`,
			`,"compatibility_state":"unavailable","compatibility_revision_floor":-0`,
			`,"compatibility_state":"active","compatibility_revision_floor":1.0`,
			`,"compatibility_state":"fallback","compatibility_revision_floor":1e2`,
			// The current decoder uses float64 and accepts rounded large integers.
			`,"compatibility_state":"active","compatibility_revision_floor":9007199254740993`,
		} {
			raw := " \n" + `{"serving":true,"status":"` + status + `"` + fields + "}\t\r\n"
			got, serving, err := parseHealthJSONStrict([]byte(raw))
			if err != nil || got != status || !serving {
				t.Fatalf("fields=%s got (%q,%t,%v)", fields, got, serving, err)
			}
		}
	}
}

type healthObservedBody struct {
	io.Reader
	closed  int
	onClose func()
}

func (body *healthObservedBody) Close() error {
	body.closed++
	if body.onClose != nil {
		body.onClose()
	}
	return nil
}

type healthErrorReader struct{}

func (healthErrorReader) Read([]byte) (int, error) { return 0, errors.New("SENTINEL_READ_FAILURE") }

type healthObservedStateSource struct {
	load func(context.Context) (app.StateSnapshot, error)
}

func (source healthObservedStateSource) Load(ctx context.Context) (app.StateSnapshot, error) {
	return source.load(ctx)
}

func TestActivationAvailabilityEarlyRejectionsDoNotReadState(t *testing.T) {
	for _, failure := range []string{"nil-source", "nil-context", "canceled", "bad-address", "transport", "nil-response", "status", "read", "oversize", "malformed"} {
		t.Run(failure, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			calls := 0
			body := &healthObservedBody{Reader: strings.NewReader(`{"status":"ready","serving":true}`)}
			adapter := tuiActivationAvailabilityAdapter{
				stateSource: healthObservedStateSource{load: func(context.Context) (app.StateSnapshot, error) {
					t.Fatal("state read after failed health")
					return app.StateSnapshot{}, nil
				}},
				httpClient: &http.Client{Transport: testTransportFunc(func(*http.Request) (*http.Response, error) {
					calls++
					if failure == "transport" {
						return nil, errors.New("SENTINEL_TRANSPORT")
					}
					if failure == "nil-response" {
						return nil, nil
					}
					response := stubHealthResponse(200, "")
					response.Body = body
					if failure == "status" {
						response.StatusCode = 204
					}
					return response, nil
				})},
			}
			wantCalls := 1
			switch failure {
			case "nil-source":
				adapter.stateSource = nil
				wantCalls = 0
			case "nil-context":
				ctx = nil
				wantCalls = 0
			case "canceled":
				cancel()
				wantCalls = 0
			case "bad-address":
				adapter.address = "%"
				wantCalls = 0
			case "read":
				body.Reader = healthErrorReader{}
			case "oversize":
				body.Reader = strings.NewReader(strings.Repeat(" ", maxGatewayStatusResponseBytes+1))
			case "malformed":
				body.Reader = strings.NewReader(`{"status":"ready"}`)
			}
			got, err := adapter.ReadActivationAvailability(ctx)
			if got != (tui.ActivationAvailability{}) || !errors.Is(err, errTUIFactUnavailable) || calls != wantCalls {
				t.Fatalf("got=%v err=%v calls=%d", got, err, calls)
			}
			wantClosed := 0
			if failure == "status" || failure == "read" || failure == "oversize" || failure == "malformed" {
				wantClosed = 1
			}
			if body.closed != wantClosed {
				t.Fatalf("body closed=%d want=%d", body.closed, wantClosed)
			}
		})
	}
}

func TestActivationAvailabilityDefaultAddressBudgetAndDisposalOrder(t *testing.T) {
	mgmt := makeTestManagementCredential(t)
	defer mgmt.Dispose()
	body := &healthObservedBody{Reader: strings.NewReader(`{"status":"ready","serving":true}`)}
	body.onClose = func() {
		if mgmt.Validate() == nil {
			t.Error("body closed before snapshot disposal")
		}
	}
	var requestCtx context.Context
	var events []string
	start := time.Now()
	client := &http.Client{Transport: testTransportFunc(func(request *http.Request) (*http.Response, error) {
		requestCtx = request.Context()
		events = append(events, "health")
		if request.Method != http.MethodGet || request.URL.String() != "http://"+config.GatewayAddress()+gatewayStatusPath {
			t.Fatal("default request changed")
		}
		deadline, ok := requestCtx.Deadline()
		if !ok || deadline.Before(start) || deadline.After(time.Now().Add(2*time.Second)) {
			t.Fatal("missing two second budget")
		}
		response := stubHealthResponse(200, "")
		response.Body = body
		return response, nil
	})}
	source := healthObservedStateSource{load: func(ctx context.Context) (app.StateSnapshot, error) {
		events = append(events, "state")
		if ctx != requestCtx || body.closed != 0 || mgmt.Validate() != nil {
			t.Fatal("budget or resource lifetime changed")
		}
		return app.StateSnapshot{SchemaVersion: 2, Revision: 1, ManagementCredential: mgmt}, nil
	}}
	got, err := (tuiActivationAvailabilityAdapter{stateSource: source, httpClient: client}).ReadActivationAvailability(t.Context())
	if err != nil || got != (tui.ActivationAvailability{GatewayServing: true, ManagementReady: true}) || !reflect.DeepEqual(events, []string{"health", "state"}) || body.closed != 1 || mgmt.Validate() == nil || !errors.Is(requestCtx.Err(), context.Canceled) {
		t.Fatalf("got=%v err=%v events=%v closed=%d", got, err, events, body.closed)
	}
}

func TestActivationAvailabilityClientClonesTransportAndDisablesProxy(t *testing.T) {
	transport := &http.Transport{Proxy: http.ProxyFromEnvironment}
	client := newTUIActivationAvailabilityClient(transport)
	cloned, ok := client.Transport.(*http.Transport)
	if !ok || cloned == transport || cloned.Proxy != nil || transport.Proxy == nil || client.Timeout != 2*time.Second || client.CheckRedirect == nil {
		t.Fatal("health client transport isolation changed")
	}
	defaultClient := newTUIActivationAvailabilityClient(nil)
	defaultTransport, ok := defaultClient.Transport.(*http.Transport)
	if !ok || defaultTransport == http.DefaultTransport || defaultTransport.Proxy != nil || defaultClient.Timeout != 2*time.Second {
		t.Fatal("default loopback transport changed")
	}
}

func TestActivationAvailabilityRefusalStillReadsStateAndSchemaValidity(t *testing.T) {
	for _, schema := range []string{"absent", "legacy-empty", "invalid", "load-error", "management"} {
		t.Run(schema, func(t *testing.T) {
			mgmt := makeTestManagementCredential(t)
			defer mgmt.Dispose()
			source := &stubStateSource{}
			switch schema {
			case "legacy-empty":
				source.snapshot = app.StateSnapshot{SchemaVersion: 1, Revision: 1}
			case "invalid":
				source.snapshot = app.StateSnapshot{SchemaVersion: 3, Revision: 1, ManagementCredential: mgmt}
			case "load-error":
				source.snapshot = app.StateSnapshot{SchemaVersion: 2, Revision: 1, ManagementCredential: mgmt}
				source.err = errors.New("SENTINEL_LOAD")
			case "management":
				source.snapshot = app.StateSnapshot{SchemaVersion: 2, Revision: 1, ManagementCredential: mgmt}
			}
			client := &http.Client{Transport: testTransportFunc(func(*http.Request) (*http.Response, error) { return nil, syscall.ECONNREFUSED })}
			got, err := (tuiActivationAvailabilityAdapter{stateSource: source, httpClient: client}).ReadActivationAvailability(t.Context())
			wantErr := schema == "invalid" || schema == "load-error"
			if !source.loaded || got != (tui.ActivationAvailability{}) || (err != nil) != wantErr {
				t.Fatalf("got=%v err=%v loaded=%t", got, err, source.loaded)
			}
			if wantErr && !errors.Is(err, errTUIFactUnavailable) {
				t.Fatalf("error=%v", err)
			}
			if schema == "management" && mgmt.Validate() == nil {
				t.Fatal("management credential not disposed")
			}
		})
	}
}
