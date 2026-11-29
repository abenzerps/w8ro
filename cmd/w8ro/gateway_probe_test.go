package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"syscall"
	"testing"
	"time"
)

type gatewayProbeErrorBody struct{}

func (gatewayProbeErrorBody) Read([]byte) (int, error) {
	return 0, errors.New("SENTINEL_PROBE_READ_FAILURE")
}

func (gatewayProbeErrorBody) Close() error { return nil }

func newProbeTestClient(
	t *testing.T,
	roundTrip func(*http.Request) (*http.Response, error),
) *gatewayStatusHTTPClient {
	t.Helper()
	client, err := newGatewayStatusHTTPClient(
		&gatewayCLIStatusTransport{roundTrip: roundTrip},
		time.Second,
		"127.0.0.1:8765",
	)
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func probeJSONResponse(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

const probeValidReadyBody = `{"status":"ready","serving":true,` +
	`"compatibility_revision_floor":0,"compatibility_state":"baseline"}` + "\n"

// The internal probe classification separates accepted responses, explicit
// connection refusal, contract violations and transport ambiguity; the public
// Probe surface keeps mapping every non-accepted observation to the single
// unavailable error.
func TestGatewayProbeClassificationMatrix(t *testing.T) {
	connectionRefused := fmt.Errorf(
		"Get \"http://127.0.0.1:8765/healthz\": dial tcp 127.0.0.1:8765: %w",
		syscall.ECONNREFUSED,
	)
	for name, test := range map[string]struct {
		roundTrip func(*http.Request) (*http.Response, error)
		wantClass gatewayProbeClass
	}{
		"valid ready": {
			roundTrip: func(*http.Request) (*http.Response, error) {
				return probeJSONResponse(http.StatusOK, probeValidReadyBody), nil
			},
			wantClass: gatewayProbeValid,
		},
		"valid stopping": {
			roundTrip: func(*http.Request) (*http.Response, error) {
				return probeJSONResponse(
					http.StatusServiceUnavailable,
					`{"status":"stopping","serving":false,`+
						`"compatibility_revision_floor":0,`+
						`"compatibility_state":"baseline"}`+"\n",
				), nil
			},
			wantClass: gatewayProbeValid,
		},
		"connection refused": {
			roundTrip: func(*http.Request) (*http.Response, error) {
				return nil, connectionRefused
			},
			wantClass: gatewayProbeRefused,
		},
		"post-connect timeout": {
			roundTrip: func(*http.Request) (*http.Response, error) {
				return nil, fmt.Errorf("read tcp 127.0.0.1:8765: i/o timeout")
			},
			wantClass: gatewayProbeUnresolved,
		},
		"broken body": {
			roundTrip: func(*http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       gatewayProbeErrorBody{},
				}, nil
			},
			wantClass: gatewayProbeUnresolved,
		},
		"malformed body": {
			roundTrip: func(*http.Request) (*http.Response, error) {
				return probeJSONResponse(http.StatusOK, "{not-json"), nil
			},
			wantClass: gatewayProbeInvalid,
		},
		"trailing document": {
			roundTrip: func(*http.Request) (*http.Response, error) {
				return probeJSONResponse(
					http.StatusOK,
					probeValidReadyBody+probeValidReadyBody,
				), nil
			},
			wantClass: gatewayProbeInvalid,
		},
		"unknown status token": {
			roundTrip: func(*http.Request) (*http.Response, error) {
				return probeJSONResponse(
					http.StatusOK,
					`{"status":"sprinting","serving":true,`+
						`"compatibility_revision_floor":0,`+
						`"compatibility_state":"baseline"}`+"\n",
				), nil
			},
			wantClass: gatewayProbeInvalid,
		},
		"status code mismatch": {
			roundTrip: func(*http.Request) (*http.Response, error) {
				return probeJSONResponse(
					http.StatusOK,
					`{"status":"stopping","serving":false,`+
						`"compatibility_revision_floor":0,`+
						`"compatibility_state":"baseline"}`+"\n",
				), nil
			},
			wantClass: gatewayProbeInvalid,
		},
		"oversized body": {
			roundTrip: func(*http.Request) (*http.Response, error) {
				return probeJSONResponse(
					http.StatusOK,
					strings.Repeat("x", maxGatewayStatusResponseBytes+1),
				), nil
			},
			wantClass: gatewayProbeInvalid,
		},
		"partial compatibility pair": {
			roundTrip: func(*http.Request) (*http.Response, error) {
				return probeJSONResponse(
					http.StatusOK,
					`{"status":"ready","serving":true,`+
						`"compatibility_revision_floor":4}`+"\n",
				), nil
			},
			wantClass: gatewayProbeInvalid,
		},
	} {
		t.Run(name, func(t *testing.T) {
			client := newProbeTestClient(t, test.roundTrip)
			observation := client.inspect(context.Background())
			if observation.class != test.wantClass {
				t.Fatalf(
					"class = %d; want %d",
					observation.class,
					test.wantClass,
				)
			}
			status, err := client.Probe(context.Background())
			if test.wantClass == gatewayProbeValid {
				if err != nil || status.Status != observation.status.Status ||
					status.Serving != observation.status.Serving {
					t.Fatalf("probe = %+v/%v", status, err)
				}
				return
			}
			if !errors.Is(err, errGatewayStatusUnavailable) {
				t.Fatalf("probe error = %v; want unavailable", err)
			}
		})
	}
}

func TestGatewayProbeCanceledContextIsUnresolved(t *testing.T) {
	client := newProbeTestClient(t, func(*http.Request) (*http.Response, error) {
		t.Fatal("canceled probe performed a request")
		return nil, errors.New("unreachable")
	})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if observation := client.inspect(ctx); observation.class != gatewayProbeUnresolved {
		t.Fatalf("canceled probe class = %d", observation.class)
	}
	if _, err := client.Probe(ctx); !errors.Is(err, errGatewayStatusUnavailable) {
		t.Fatalf("canceled probe error = %v", err)
	}
}
