package main

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/platforms/hermes"
	"github.com/abenzerps/w8ro/internal/platforms/openclaw"
)

func testPlatformAllowlist(t testing.TB, descriptor app.PlatformDescriptor) app.PlatformSyncCodeAllowlist {
	t.Helper()
	allowlist, err := descriptor.SyncCodeAllowlist()
	if err != nil {
		t.Fatal(err)
	}
	return allowlist
}

type modelSyncRoundTrip func(*http.Request) (*http.Response, error)

func (f modelSyncRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func FuzzPlatformModelSyncStatus(f *testing.F) {
	openclawAllowlist := testPlatformAllowlist(f, openclaw.PlatformRegistration("").Descriptor)
	for _, seed := range [][]byte{
		[]byte(`{"result":"not_attempted"}`),
		[]byte(`{"result":"success","models":"current","completed_at":"2026-11-14T05:00:00Z"}`),
		[]byte(`{"result":"failed","models":"pending","code":"openclaw_validation_unavailable","completed_at":"2026-11-14T05:00:00Z"}`),
		[]byte(`{"result":"success","res\u0075lt":"not_attempted"}`),
		[]byte(`{"result":"SENTINEL_PRIVATE"}`), {0xff, 0x00},
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, raw []byte) {
		if len(raw) > 4096 {
			return
		}
		status := decodePlatformModelSyncStatus(openclaw.PlatformID, openclawAllowlist, raw)
		if status.ValidateForPlatform(openclaw.PlatformID, openclawAllowlist) != nil {
			t.Fatal("decoder returned an unsafe public fact")
		}
		if status.Result == "unavailable" && status != unavailablePlatformModelSyncStatus() {
			t.Fatal("failure retained untrusted metadata")
		}
	})
}

func TestPlatformModelSyncClientRejectsUnsafeOrIncompleteResponses(t *testing.T) {
	openclawAllowlist := testPlatformAllowlist(t, openclaw.PlatformRegistration("").Descriptor)
	hermesAllowlist := testPlatformAllowlist(t, hermes.PlatformRegistration().Descriptor)
	valid := `{"result":"failed","models":"pending","code":"openclaw_validation_unavailable","completed_at":"2026-11-14T05:00:00Z"}`
	for _, tc := range []struct {
		name, body, result string
		code               int
	}{
		{"failed", valid, "failed", 200},
		{"success", `{"result":"success","models":"current","completed_at":"2026-11-14T05:00:00Z"}`, "success", 200},
		{"skipped", `{"result":"skipped","models":"unavailable","completed_at":"2026-11-14T05:00:00Z"}`, "skipped", 200},
		{"not_attempted", `{"result":"not_attempted"}`, "not_attempted", 200},
		{"duplicate", strings.Replace(valid, `"result":"failed"`, `"result":"success","result":"failed"`, 1), "unavailable", 200},
		{"unknown", strings.Replace(valid, `"result":"failed"`, `"SENTINEL":"PRIVATE","result":"failed"`, 1), "unavailable", 200},
		{"unknown_code", strings.ReplaceAll(valid, "openclaw_validation_unavailable", "sentinel_private"), "unavailable", 200},
		{"foreign_platform_code", strings.ReplaceAll(valid, "openclaw_validation_unavailable", "hermes_apply_stale"), "unavailable", 200},
		{"missing_code", strings.Replace(valid, `,"code":"openclaw_validation_unavailable"`, "", 1), "unavailable", 200},
		{"null", `{"result":null}`, "unavailable", 200},
		{"empty_optional", `{"result":"not_attempted","code":""}`, "unavailable", 200},
		{"wrong_type", `{"result":[]}`, "unavailable", 200},
		{"fractional_time", strings.Replace(valid, "05:00:00Z", "05:00:00.1Z", 1), "unavailable", 200},
		{"non_utc", strings.Replace(valid, "05:00:00Z", "05:00:00+01:00", 1), "unavailable", 200},
		{"trailing", valid + ` {}`, "unavailable", 200},
		{"malformed", `{`, "unavailable", 200},
		{"oversize", valid + strings.Repeat(" ", 4096), "unavailable", 200},
		{"old_gateway", `SENTINEL_PRIVATE`, "unavailable", 404},
		{"starting_gateway", `{"error":"runtime_unavailable"}`, "unavailable", 503},
		{"unauthorized", `SENTINEL_PRIVATE`, "unavailable", 401},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			transport := modelSyncRoundTrip(func(r *http.Request) (*http.Response, error) {
				calls++
				deadline, bounded := r.Context().Deadline()
				if !bounded || time.Until(deadline) > 2*time.Second || r.URL.Host != "127.0.0.1:12345" || r.URL.Path != platformModelSyncPath+"openclaw" {
					t.Error("unbounded or misdirected status read")
				}
				return &http.Response{StatusCode: tc.code, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
			})
			client := newPlatformModelSyncHTTPClient(transport, "127.0.0.1:12345")
			got := client.read(context.Background(), openclaw.PlatformID, openclawAllowlist, bytes.Repeat([]byte("S"), 43))
			if calls != 1 || got.Result != tc.result || got.ValidateForPlatform(openclaw.PlatformID, openclawAllowlist) != nil {
				t.Fatalf("status = %+v, calls=%d", got, calls)
			}
		})
	}
	if got := decodePlatformModelSyncStatus(openclaw.PlatformID, hermesAllowlist, []byte(valid)); got != unavailablePlatformModelSyncStatus() {
		t.Fatalf("mismatched allowlist decoded as %+v", got)
	}
}

func TestPlatformModelSyncStatusDecodesHermesCodes(t *testing.T) {
	hermesAllowlist := testPlatformAllowlist(t, hermes.PlatformRegistration().Descriptor)
	openclawAllowlist := testPlatformAllowlist(t, openclaw.PlatformRegistration("").Descriptor)
	for _, code := range []string{
		"hermes_inspect_unavailable", "hermes_inspect_invalid", "hermes_inspect_too_large", "hermes_inspect_unsupported",
		"hermes_directory_unsafe", "hermes_home_unsafe", "hermes_apply_stale", "hermes_apply_unavailable",
		"hermes_apply_unsupported", "hermes_apply_uncertain", "hermes_apply_verification_failed", "hermes_apply_partial_mutation",
	} {
		valid := `{"result":"failed","models":"pending","code":"` + code + `","completed_at":"2026-11-14T05:00:00Z"}`
		got := decodePlatformModelSyncStatus(hermes.PlatformID, hermesAllowlist, []byte(valid))
		if got.Result != "failed" || got.Code != app.PlatformErrorCode(code) || got.Models != app.PlatformModelListPending {
			t.Fatalf("code %s decoded as %+v", code, got)
		}
		if foreign := decodePlatformModelSyncStatus(openclaw.PlatformID, openclawAllowlist, []byte(valid)); foreign != unavailablePlatformModelSyncStatus() {
			t.Fatalf("openclaw decoder accepted hermes code %s: %+v", code, foreign)
		}
	}
	for _, field := range []string{
		`"code":"hermes_home_missing"`, `"code":"hermes_unknown"`, `"code":"openclaw_validation_unavailable"`, `"code":null`,
		`"code":"hermes_apply_stale","code":"hermes_apply_stale"`,
	} {
		raw := `{"result":"failed","models":"pending",` + field + `,"completed_at":"2026-11-14T05:00:00Z"}`
		if got := decodePlatformModelSyncStatus(hermes.PlatformID, hermesAllowlist, []byte(raw)); got != unavailablePlatformModelSyncStatus() {
			t.Fatalf("invalid code field decoded as %+v", got)
		}
	}
}

func TestPlatformModelSyncClientUsesOnlyManagementCredentialAndNoRedirect(t *testing.T) {
	openclawAllowlist := testPlatformAllowlist(t, openclaw.PlatformRegistration("").Descriptor)
	management, err := app.NewManagementCredential(bytes.Repeat([]byte("SENTINEL"), 4))
	if err != nil {
		t.Fatal(err)
	}
	defer management.Dispose()
	for _, schema := range []uint64{1, 2} {
		calls := 0
		client := newPlatformModelSyncHTTPClient(modelSyncRoundTrip(func(r *http.Request) (*http.Response, error) {
			calls++
			return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"result":"not_attempted"}`))}, nil
		}), "127.0.0.1:12345")
		repo := &platformCoordinatorRepository{snapshot: app.StateSnapshot{SchemaVersion: schema, Revision: 1}}
		if schema == 2 {
			repo.snapshot.ManagementCredential = management
		}
		got := readPlatformModelSyncStatus(context.Background(), repo, client, openclaw.PlatformID, openclawAllowlist)
		if schema == 1 && (calls != 0 || got.Result != "unavailable") || schema == 2 && (calls != 1 || got.Result != "not_attempted") {
			t.Fatalf("schema=%d calls=%d result=%s", schema, calls, got.Result)
		}
	}
	calls := 0
	client := newPlatformModelSyncHTTPClient(modelSyncRoundTrip(func(r *http.Request) (*http.Response, error) {
		calls++
		return &http.Response{StatusCode: 302, Header: http.Header{"Location": {"http://sentinel.invalid/private"}}, Body: io.NopCloser(strings.NewReader(""))}, nil
	}), "127.0.0.1:12345")
	if got := client.read(context.Background(), openclaw.PlatformID, openclawAllowlist, bytes.Repeat([]byte("S"), 43)); got.Result != "unavailable" || calls != 1 {
		t.Fatal("followed redirect")
	}
	production := newPlatformModelSyncHTTPClient(nil, "")
	if production.client.Transport.(*http.Transport).Proxy != nil || production.client.Timeout != 2*time.Second {
		t.Fatal("production client permits proxy or lacks timeout")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if got := client.read(ctx, openclaw.PlatformID, openclawAllowlist, bytes.Repeat([]byte("S"), 43)); got.Result != "unavailable" || calls != 1 {
		t.Fatal("dispatched canceled request")
	}
}
