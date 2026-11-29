package googlegemini

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/abenzerps/w8ro/internal/app"
)

func TestOAuthTokenErrorClassificationAndEndpointBoundary(t *testing.T) {
	profile := mustProfile(t, personalKind, personalProfile)
	defer profile.Dispose()
	for _, code := range []string{
		"invalid_client", "unauthorized_client", "deleted_client", "disabled_client",
		"invalid_grant", "invalid_request", "invalid_scope", "unsupported_grant_type",
		"unknown", "Invalid_Client", "UNSUPPORTED_CLIENT",
	} {
		for _, status := range []int{400, 401, 403} {
			for _, exchange := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%d/exchange=%v", code, status, exchange), func(t *testing.T) {
					body := `{"error":"` + code + `","error_description":"SENTINEL_PRIVATE_DESCRIPTION"}`
					calls := 0
					transport, err := NewHTTPTransport(roundTripFunc(func(request *http.Request) (*http.Response, error) {
						calls++
						if request.URL.String() != tokenEndpoint {
							t.Fatal("unexpected endpoint")
						}
						return response(status, body), nil
					}))
					if err != nil {
						t.Fatal(err)
					}
					if exchange {
						token, failure := transport.ExchangeCode(context.Background(), profile,
							[]byte("SENTINEL_AUTHORIZATION_CODE"), bytes.Repeat([]byte{'v'}, 43))
						if token != nil {
							token.Dispose()
							t.Fatal("failed exchange returned token")
						}
						err = failure
					} else {
						result, failure := transport.refreshToken(context.Background(), profile, []byte("SENTINEL_REFRESH"))
						if result != nil {
							result.Dispose()
							t.Fatal("failed refresh returned token")
						}
						err = failure
					}
					want := "google_oauth_failed"
					if status != 403 {
						switch code {
						case "invalid_client", "unauthorized_client", "deleted_client", "disabled_client":
							want = "client_update_required"
						case "invalid_grant":
							if status == 400 && !exchange {
								want = "reauth_required"
							}
						}
					}
					if err == nil || err.Error() != want || errors.Unwrap(err) != nil || calls != 1 ||
						strings.Contains(fmt.Sprintf("%v %+v %#v", err, err, err), "SENTINEL") {
						t.Fatalf("unsafe or incorrect classification: %v, calls=%d", err, calls)
					}
					if want == "client_update_required" {
						var typed app.ProviderLifecycleError
						if !errors.As(err, &typed) || typed.Classification() != app.ProviderLifecycleClientUpdateRequired {
							t.Fatal("lost typed lifecycle classification")
						}
					}
				})
			}
		}
	}
	for _, status := range []int{400, 401} {
		transport, _ := NewHTTPTransport(roundTripFunc(func(*http.Request) (*http.Response, error) {
			return response(status, `{"error":"invalid_client"}`), nil
		}))
		if _, err := transport.UserInfo(context.Background(), []byte("SENTINEL_ACCESS")); err == nil || err.Error() != "google_oauth_failed" {
			t.Fatal("UserInfo gained token-endpoint classification")
		}
	}
}

type tokenErrorReadCloser struct {
	reader   *strings.Reader
	retained []byte
	closed   bool
}

func (body *tokenErrorReadCloser) Read(destination []byte) (int, error) {
	n, err := body.reader.Read(destination)
	if n > 0 {
		body.retained = destination[:n]
	}
	return n, err
}

func (body *tokenErrorReadCloser) Close() error { body.closed = true; return nil }

func TestOAuthTokenErrorMalformedBoundsAndBodyCleanup(t *testing.T) {
	profile := mustProfile(t, personalKind, personalProfile)
	defer profile.Dispose()
	valid := `{"error":"invalid_client"}`
	for _, input := range []string{
		`{}`, `null`, `[]`, `{"error":null}`, `{"error":123}`,
		`{"nested":{"error":"invalid_client"}}`,
		`{"error":"invalid_client","error":"invalid_client"}`,
		`{"error":"invalid_client","error_description":"\ud800"}`,
		valid + ` trailing`, `{"error":"invalid_client"`,
		valid + strings.Repeat(" ", maxProviderResponseBytes-len(valid)),
		valid + strings.Repeat(" ", maxProviderResponseBytes+1-len(valid)),
	} {
		for _, exchange := range []bool{false, true} {
			for _, status := range []int{400, 401} {
				body := &tokenErrorReadCloser{reader: strings.NewReader(input)}
				transport, _ := NewHTTPTransport(roundTripFunc(func(*http.Request) (*http.Response, error) {
					return &http.Response{StatusCode: status, Body: body}, nil
				}))
				var err error
				if exchange {
					_, err = transport.ExchangeCode(context.Background(), profile, []byte("SENTINEL_CODE"), bytes.Repeat([]byte{'v'}, 43))
				} else {
					_, err = transport.refreshToken(context.Background(), profile, []byte("SENTINEL_REFRESH"))
				}
				want := "google_oauth_failed"
				if len(input) == maxProviderResponseBytes {
					want = "client_update_required"
				}
				if err == nil || err.Error() != want || !body.closed {
					t.Fatalf("bounded classification/close mismatch: length=%d exchange=%v status=%d err=%v", len(input), exchange, status, err)
				}
				// Small reads alias ReadAll's returned body. Large reads may be
				// consolidated into a separate buffer by the standard library.
				if len(input) < 512 && !allZero(body.retained) {
					t.Fatal("response bytes not cleared")
				}
			}
		}
	}
}
