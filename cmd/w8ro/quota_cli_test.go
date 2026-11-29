package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	goruntime "runtime"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/config"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	"github.com/abenzerps/w8ro/internal/core/models"
	"github.com/abenzerps/w8ro/internal/providers"
)

type quotaCLIFakeService struct {
	rows  []app.QuotaPresentationRow
	err   error
	calls int
}

func (service *quotaCLIFakeService) Execute(
	context.Context,
) ([]app.QuotaPresentationRow, error) {
	service.calls++
	return append([]app.QuotaPresentationRow(nil), service.rows...), service.err
}

type quotaCLIFakeComposer struct {
	service        quotaCommandService
	err            error
	calls          int
	refreshService quotaRefreshCommandService
	refreshErr     error
	refreshCalls   int
	cleanupCalls   int
	cleanupErr     error
	nilCleanup     bool
}

func (composer *quotaCLIFakeComposer) Compose(
	context.Context,
) (quotaCommandService, error) {
	composer.calls++
	return composer.service, composer.err
}

func (composer *quotaCLIFakeComposer) ComposeRefresh(
	context.Context,
) (quotaRefreshCommandService, quotaRefreshCleanup, error) {
	composer.refreshCalls++
	if composer.nilCleanup {
		return composer.refreshService, nil, composer.refreshErr
	}
	return composer.refreshService, func(context.Context) error {
		composer.cleanupCalls++
		return composer.cleanupErr
	}, composer.refreshErr
}

type quotaCLIRefreshFakeService struct {
	result quotaRefreshResult
	calls  int
	err    error
}

func (service *quotaCLIRefreshFakeService) Refresh(
	context.Context,
) (quotaRefreshResult, error) {
	service.calls++
	return service.result, service.err
}

func TestQuotaCommandEmptyAndDispatch(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		args    []string
		wantOut string
	}{
		{name: "text", args: []string{"show"}, wantOut: "quota_empty\n"},
		{
			name: "json", args: []string{"show", "--json"},
			wantOut: "{\n  \"schema_version\": 3,\n  \"quotas\": []\n}\n",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			service := &quotaCLIFakeService{}
			composer := &quotaCLIFakeComposer{service: service}
			var stdout, stderr bytes.Buffer
			code := runQuotaCommand(test.args, &stdout, &stderr, composer)
			if code != 0 || stdout.String() != test.wantOut || stderr.Len() != 0 {
				t.Fatalf("result = %d/%q/%q", code, stdout.String(), stderr.String())
			}
			if composer.calls != 1 || service.calls != 1 {
				t.Fatalf("calls = compose:%d execute:%d", composer.calls, service.calls)
			}
		})
	}
}

func TestQuotaRefreshExactResultMatrixAndCleanup(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name       string
		result     quotaRefreshResult
		wantCode   int
		wantStdout string
		wantStderr string
	}{
		{name: "no eligible", wantStdout: "quota_refreshed\n"},
		{
			name: "all successful", result: quotaRefreshResult{succeeded: 2},
			wantStdout: "quota_refreshed\n",
		},
		{
			name: "partial", result: quotaRefreshResult{succeeded: 1, failed: 1},
			wantStdout: "quota_refreshed_partial\n",
		},
		{
			name: "all failed", result: quotaRefreshResult{failed: 2},
			wantCode: 1, wantStderr: "w8ro: quota_unavailable\n",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			service := &quotaCLIRefreshFakeService{result: test.result}
			composer := &quotaCLIFakeComposer{refreshService: service}
			var stdout, stderr bytes.Buffer
			code := runQuotaCommand([]string{"refresh"}, &stdout, &stderr, composer)
			if code != test.wantCode || stdout.String() != test.wantStdout ||
				stderr.String() != test.wantStderr {
				t.Fatalf("result = %d/%q/%q", code, stdout.String(), stderr.String())
			}
			if composer.calls != 0 || composer.refreshCalls != 1 ||
				composer.cleanupCalls != 1 || service.calls != 1 {
				t.Fatalf(
					"calls = show:%d refresh-compose:%d refresh:%d cleanup:%d",
					composer.calls,
					composer.refreshCalls,
					service.calls,
					composer.cleanupCalls,
				)
			}
		})
	}
}

func TestQuotaCommandInvalidArgumentsDoNotCompose(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{

		{"show", "--JSON"},

		{"show", "extra"},
		{"show", "--json", "--json"},
		{"show", "--json", "extra"},
		{"refresh", "--json"},

		{"refresh", "extra"},
		{"Refresh"},
	} {
		t.Run(fmt.Sprintf("%q", args), func(t *testing.T) {
			composer := &quotaCLIFakeComposer{service: &quotaCLIFakeService{}}
			var stdout, stderr bytes.Buffer
			code := runQuotaCommand(args, &stdout, &stderr, composer)
			if code != 2 || stdout.Len() != 0 ||
				stderr.String() != expectedCommandUsage("quota", args) ||
				composer.calls != 0 || composer.refreshCalls != 0 {
				t.Fatalf(
					"invalid result = %d/%q/%q/show-compose:%d/refresh-compose:%d",
					code,
					stdout.String(),
					stderr.String(),
					composer.calls,
					composer.refreshCalls,
				)
			}
		})
	}
}

type quotaCLIQuotaRepository struct {
	snapshot app.QuotaSnapshot
	loadErr  error
	loads    int
	commits  int
}

func (repository *quotaCLIQuotaRepository) Load(
	context.Context,
) (app.QuotaSnapshot, error) {
	repository.loads++
	if repository.loadErr != nil {
		return app.QuotaSnapshot{}, repository.loadErr
	}
	return repository.snapshot, nil
}

func (repository *quotaCLIQuotaRepository) Commit(
	context.Context,
	app.QuotaCommitRequest,
) (app.QuotaCommitResult, error) {
	repository.commits++
	return app.QuotaCommitResult{}, errors.New("unexpected quota mutation")
}

type quotaCLIStateRepository struct {
	snapshot app.StateSnapshot
	loadErr  error
	loads    int
	commits  int
}

func (repository *quotaCLIStateRepository) Load(
	context.Context,
) (app.StateSnapshot, error) {
	repository.loads++
	if repository.loadErr != nil {
		return app.StateSnapshot{}, repository.loadErr
	}
	snapshot := repository.snapshot
	hasContent := len(snapshot.Accounts) > 0 || len(snapshot.PlatformCredentials) > 0 || len(snapshot.GenericAPIKeys) > 0 || snapshot.ManagementCredential != nil
	if hasContent && snapshot.Revision == 0 {
		snapshot.Revision = 1
	}
	if snapshot.Revision > 0 && snapshot.SchemaVersion == 0 {
		snapshot.SchemaVersion = 1
	}
	snapshot.Accounts = append([]app.StateAccount(nil), snapshot.Accounts...)
	snapshot.PlatformCredentials = append([]app.PlatformCredential(nil), snapshot.PlatformCredentials...)
	snapshot.GenericAPIKeys = append([]app.GenericAPIKey(nil), snapshot.GenericAPIKeys...)
	return snapshot, nil
}

func (repository *quotaCLIStateRepository) Commit(
	context.Context,
	app.CommitRequest,
) (app.CommitResult, error) {
	repository.commits++
	return app.CommitResult{}, errors.New("unexpected state mutation")
}

type quotaCLICredential struct{}

func (*quotaCLICredential) String() string   { return "[REDACTED]" }
func (*quotaCLICredential) GoString() string { return "[REDACTED]" }
func (*quotaCLICredential) Format(state fmt.State, _ rune) {
	_, _ = io.WriteString(state, "[REDACTED]")
}
func (*quotaCLICredential) MarshalJSON() ([]byte, error) {
	return nil, errors.New("sensitive_value_not_serializable")
}
func (*quotaCLICredential) Dispose() {}

type quotaCLITransportProbe struct{ calls int }

func (transport *quotaCLITransportProbe) RoundTrip(
	*http.Request,
) (*http.Response, error) {
	transport.calls++
	return nil, errors.New("unexpected network")
}

type quotaCLIResolverReader struct{}

func (quotaCLIResolverReader) ReadQuota(
	context.Context,
	accounts.Account,
	[]byte,
) (app.QuotaOwnerEnvelope, error) {
	return app.QuotaOwnerEnvelope{}, errors.New("unexpected quota read")
}

type quotaCLIRefreshResolver struct {
	kinds []string
}

func (resolver *quotaCLIRefreshResolver) ResolveQuotaReader(
	_ accounts.ProviderID,
	kind accounts.AccountKind,
) (app.QuotaReader, error) {
	resolver.kinds = append(resolver.kinds, kind.String())
	if kind.String() == "personal" {
		return quotaCLIResolverReader{}, nil
	}
	return nil, errors.New("capability unavailable")
}

type quotaCLIAccountRefresher struct {
	accountIDs    []string
	refreshErr    error
	refreshErrs   map[string]error
	shutdownCalls int
}

func (refresher *quotaCLIAccountRefresher) RefreshAccountQuota(
	_ context.Context,
	accountID accounts.AccountID,
) (app.QuotaSnapshot, error) {
	accountValue := accountID.String()
	refresher.accountIDs = append(refresher.accountIDs, accountValue)
	if err := refresher.refreshErrs[accountValue]; err != nil {
		return app.QuotaSnapshot{}, err
	}
	return app.QuotaSnapshot{}, refresher.refreshErr
}

func (refresher *quotaCLIAccountRefresher) Shutdown(context.Context) error {
	refresher.shutdownCalls++
	return nil
}

type quotaCLIProbeComposer struct {
	service   quotaCommandService
	transport *quotaCLITransportProbe
	calls     int
	enqueues  int
	workers   int
}

func (composer *quotaCLIProbeComposer) Compose(
	context.Context,
) (quotaCommandService, error) {
	composer.calls++
	return composer.service, nil
}

func (composer *quotaCLIProbeComposer) ComposeRefresh(
	context.Context,
) (quotaRefreshCommandService, quotaRefreshCleanup, error) {
	composer.calls++
	return nil, nil, errors.New("unexpected refresh composition")
}

func TestQuotaRefreshUsesCapabilityGateAndDeterministicAccountOrder(t *testing.T) {
	t.Parallel()
	inactive := quotaCLIStateAccount(t, "account-c", "personal")
	inactive.Account.ManualInactive = true
	stateRepository := &quotaCLIStateRepository{snapshot: app.StateSnapshot{
		Revision: 1,
		Accounts: []app.StateAccount{
			quotaCLIStateAccount(t, "account-z", "other-kind"),
			inactive,
			quotaCLIStateAccount(t, "account-a", "personal"),
		},
		PlatformCredentials: []app.PlatformCredential{},
	}}
	resolver := &quotaCLIRefreshResolver{}
	refresher := &quotaCLIAccountRefresher{}
	runtime := &quotaRefreshRuntime{
		state: stateRepository, registry: resolver, coordinator: refresher,
	}
	result, err := runtime.Refresh(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if result != (quotaRefreshResult{succeeded: 2}) {
		t.Fatalf("refresh result = %#v", result)
	}
	if !reflect.DeepEqual(
		resolver.kinds,
		[]string{"personal", "personal", "other-kind"},
	) {
		t.Fatalf("capability resolution order = %v", resolver.kinds)
	}
	if !reflect.DeepEqual(
		refresher.accountIDs,
		[]string{"account-a", "account-c"},
	) {
		t.Fatalf("refresh account order = %v", refresher.accountIDs)
	}
	if stateRepository.loads != 1 || stateRepository.commits != 0 {
		t.Fatalf(
			"state calls = loads:%d commits:%d",
			stateRepository.loads,
			stateRepository.commits,
		)
	}
	if err := runtime.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := runtime.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if refresher.shutdownCalls != 1 {
		t.Fatalf("coordinator shutdown calls = %d", refresher.shutdownCalls)
	}
}

func TestQuotaRefreshContinuesAfterAccountFailure(t *testing.T) {
	t.Parallel()
	stateRepository := &quotaCLIStateRepository{snapshot: app.StateSnapshot{
		Revision: 1,
		Accounts: []app.StateAccount{
			quotaCLIStateAccount(t, "account-c", "personal"),
			quotaCLIStateAccount(t, "account-a", "personal"),
			quotaCLIStateAccount(t, "account-b", "personal"),
		},
		PlatformCredentials: []app.PlatformCredential{},
	}}
	refresher := &quotaCLIAccountRefresher{refreshErrs: map[string]error{
		"account-a": errors.New("SENTINEL account-a failure"),
	}}
	runtime := &quotaRefreshRuntime{
		state: stateRepository, registry: &quotaCLIRefreshResolver{},
		coordinator: refresher,
	}
	result, err := runtime.Refresh(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if result != (quotaRefreshResult{succeeded: 2, failed: 1}) {
		t.Fatalf("refresh result = %#v", result)
	}
	if !reflect.DeepEqual(
		refresher.accountIDs,
		[]string{"account-a", "account-b", "account-c"},
	) {
		t.Fatalf("refresh account order = %v", refresher.accountIDs)
	}
}

func TestQuotaShowUsesRealReadUseCaseOrderingAndOmitsUnsupportedKinds(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		args    []string
		wantOut string
	}{
		{
			name: "text",
			args: []string{"show"},
			wantOut: "quota google-gemini account-a gemini-flash account_label=\"alice@example.com\" window=\"weekly\" group_label=\"Group \\\"A\\\"\" group_ordinal=0 remaining_micros=250000 reset_at=2026-08-01T00:00:00Z\n" +
				"quota google-gemini account-a gemini-pro account_label=\"alice@example.com\" remaining_micros=0\n" +
				"quota google-gemini account-b gemini-flash account_label=\"bob@example.com\" group_ordinal=0 reset_at=2026-08-02T00:00:00Z\n" +
				"quota google-gemini account-b gemini-pro account_label=\"bob@example.com\" remaining_micros=500000\n",
		},
		{
			name: "json",
			args: []string{"show", "--json"},
			wantOut: "{\n  \"schema_version\": 3,\n  \"quotas\": [\n" +
				"    {\n      \"provider_id\": \"google-gemini\",\n" +
				"      \"account_id\": \"account-a\",\n" +
				"      \"account_label\": \"alice@example.com\",\n" +
				"      \"bucket_id\": \"gemini-flash\",\n" +
				"      \"window\": \"weekly\",\n" +
				"      \"group_label\": \"Group \\\"A\\\"\",\n" +
				"      \"group_ordinal\": 0,\n" +
				"      \"remaining_micros\": 250000,\n" +
				"      \"reset_at\": \"2026-08-01T00:00:00Z\",\n" +
				"      \"freshness\": \"fresh\",\n" +
				"      \"captured_at\": \"2026-07-30T00:00:00Z\"\n    },\n" +
				"    {\n      \"provider_id\": \"google-gemini\",\n" +
				"      \"account_id\": \"account-a\",\n" +
				"      \"account_label\": \"alice@example.com\",\n" +
				"      \"bucket_id\": \"gemini-pro\",\n" +
				"      \"remaining_micros\": 0,\n" +
				"      \"freshness\": \"fresh\",\n" +
				"      \"captured_at\": \"2026-07-30T00:00:00Z\"\n    },\n" +
				"    {\n      \"provider_id\": \"google-gemini\",\n" +
				"      \"account_id\": \"account-b\",\n" +
				"      \"account_label\": \"bob@example.com\",\n" +
				"      \"bucket_id\": \"gemini-flash\",\n" +
				"      \"group_ordinal\": 0,\n" +
				"      \"reset_at\": \"2026-08-02T00:00:00Z\",\n" +
				"      \"freshness\": \"fresh\",\n" +
				"      \"captured_at\": \"2026-07-30T00:00:00Z\"\n    },\n" +
				"    {\n      \"provider_id\": \"google-gemini\",\n" +
				"      \"account_id\": \"account-b\",\n" +
				"      \"account_label\": \"bob@example.com\",\n" +
				"      \"bucket_id\": \"gemini-pro\",\n" +
				"      \"remaining_micros\": 500000,\n" +
				"      \"freshness\": \"fresh\",\n" +
				"      \"captured_at\": \"2026-07-30T00:00:00Z\"\n    }\n  ]\n}\n",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			service, stateRepository, quotaRepository := quotaCLIReadFixture(t)
			transport := &quotaCLITransportProbe{}
			composer := &quotaCLIProbeComposer{
				service: service, transport: transport,
			}
			var stdout, stderr bytes.Buffer
			code := runQuotaCommand(test.args, &stdout, &stderr, composer)
			if code != 0 || stdout.String() != test.wantOut || stderr.Len() != 0 {
				t.Fatalf("result = %d/%q/%q", code, stdout.String(), stderr.String())
			}
			if strings.Contains(stdout.String(), "account-other") ||
				strings.Contains(stdout.String(), "gemini-other") ||
				strings.Contains(stdout.String(), "unknown") ||
				strings.Contains(stdout.String(), "null") ||
				!strings.Contains(stdout.String(), "alice@example.com") ||
				!strings.Contains(stdout.String(), "bob@example.com") {
				t.Fatal("Unsupported/placeholder output or missing full account label")
			}
			if quotaRepository.loads != 1 || stateRepository.loads != 1 ||
				quotaRepository.commits != 0 || stateRepository.commits != 0 ||
				transport.calls != 0 || composer.enqueues != 0 || composer.workers != 0 {
				t.Fatalf(
					"read-only calls = quota-load:%d state-load:%d quota-commit:%d state-commit:%d network:%d enqueue:%d worker:%d",
					quotaRepository.loads,
					stateRepository.loads,
					quotaRepository.commits,
					stateRepository.commits,
					transport.calls,
					composer.enqueues,
					composer.workers,
				)
			}
		})
	}
}

func TestQuotaJSONV3StrictFieldAllowlistAndNullOmission(t *testing.T) {
	t.Parallel()
	service, _, _ := quotaCLIReadFixture(t)
	composer := &quotaCLIFakeComposer{service: service}
	var stdout, stderr bytes.Buffer
	if code := runQuotaCommand(
		[]string{"show", "--json"},
		&stdout,
		&stderr,
		composer,
	); code != 0 || stderr.Len() != 0 {
		t.Fatalf("result = %d/%q", code, stderr.String())
	}
	if bytes.Contains(stdout.Bytes(), []byte("null")) {
		t.Fatal("quota JSON emitted null")
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(stdout.Bytes(), &top); err != nil {
		t.Fatal(err)
	}
	if got := sortedJSONKeys(top); !reflect.DeepEqual(got, []string{"quotas", "schema_version"}) {
		t.Fatalf("top-level keys = %v", got)
	}
	var schemaVersion int
	if err := json.Unmarshal(top["schema_version"], &schemaVersion); err != nil ||
		schemaVersion != 3 {
		t.Fatalf("schema version = %d/%v", schemaVersion, err)
	}
	var rows []map[string]json.RawMessage
	if err := json.Unmarshal(top["quotas"], &rows); err != nil {
		t.Fatal(err)
	}
	wantKeys := [][]string{
		{"account_id", "account_label", "bucket_id", "captured_at", "freshness", "group_label", "group_ordinal", "provider_id", "remaining_micros", "reset_at", "window"},
		{"account_id", "account_label", "bucket_id", "captured_at", "freshness", "provider_id", "remaining_micros"},
		{"account_id", "account_label", "bucket_id", "captured_at", "freshness", "group_ordinal", "provider_id", "reset_at"},
		{"account_id", "account_label", "bucket_id", "captured_at", "freshness", "provider_id", "remaining_micros"},
	}
	if len(rows) != len(wantKeys) {
		t.Fatalf("row count = %d", len(rows))
	}
	for index := range rows {
		if got := sortedJSONKeys(rows[index]); !reflect.DeepEqual(got, wantKeys[index]) {
			t.Fatalf("row %d keys = %v, want %v", index, got, wantKeys[index])
		}
	}
	var zero int64
	if err := json.Unmarshal(rows[1]["remaining_micros"], &zero); err != nil || zero != 0 {
		t.Fatalf("zero remaining_micros = %d/%v", zero, err)
	}
}

func TestQuotaShowStaleMarkerInTextAndJSONFieldOrder(t *testing.T) {
	t.Parallel()
	service, _, quotaRepo := quotaCLIReadFixture(t)
	for index := range quotaRepo.snapshot.Owners {
		if quotaRepo.snapshot.Owners[index].AccountID.String() == "account-b" {
			quotaRepo.snapshot.Owners[index].Freshness = models.FreshnessStale
			quotaRepo.snapshot.Owners[index].CapturedAt = quotaCLITimestamp(t, "2026-07-29T18:45:00Z")
		}
	}
	composer := &quotaCLIFakeComposer{service: service}

	var textOut, textErr bytes.Buffer
	if code := runQuotaCommand([]string{"show"}, &textOut, &textErr, composer); code != 0 || textErr.Len() != 0 {
		t.Fatalf("text result = %d/%q", code, textErr.String())
	}
	wantText := "quota google-gemini account-a gemini-flash account_label=\"alice@example.com\" window=\"weekly\" group_label=\"Group \\\"A\\\"\" group_ordinal=0 remaining_micros=250000 reset_at=2026-08-01T00:00:00Z\n" +
		"quota google-gemini account-a gemini-pro account_label=\"alice@example.com\" remaining_micros=0\n" +
		"quota google-gemini account-b gemini-flash account_label=\"bob@example.com\" group_ordinal=0 reset_at=2026-08-02T00:00:00Z freshness=stale captured_at=2026-07-29T18:45:00Z\n" +
		"quota google-gemini account-b gemini-pro account_label=\"bob@example.com\" remaining_micros=500000 freshness=stale captured_at=2026-07-29T18:45:00Z\n"
	if textOut.String() != wantText {
		t.Fatalf("text mismatch:\ngot:\n%s\nwant:\n%s", textOut.String(), wantText)
	}

	var jsonOut, jsonErr bytes.Buffer
	if code := runQuotaCommand([]string{"show", "--json"}, &jsonOut, &jsonErr, composer); code != 0 || jsonErr.Len() != 0 {
		t.Fatalf("json result = %d/%q", code, jsonErr.String())
	}
	wantJSON := "{\n  \"schema_version\": 3,\n  \"quotas\": [\n" +
		"    {\n      \"provider_id\": \"google-gemini\",\n" +
		"      \"account_id\": \"account-a\",\n" +
		"      \"account_label\": \"alice@example.com\",\n" +
		"      \"bucket_id\": \"gemini-flash\",\n" +
		"      \"window\": \"weekly\",\n" +
		"      \"group_label\": \"Group \\\"A\\\"\",\n" +
		"      \"group_ordinal\": 0,\n" +
		"      \"remaining_micros\": 250000,\n" +
		"      \"reset_at\": \"2026-08-01T00:00:00Z\",\n" +
		"      \"freshness\": \"fresh\",\n" +
		"      \"captured_at\": \"2026-07-30T00:00:00Z\"\n    },\n" +
		"    {\n      \"provider_id\": \"google-gemini\",\n" +
		"      \"account_id\": \"account-a\",\n" +
		"      \"account_label\": \"alice@example.com\",\n" +
		"      \"bucket_id\": \"gemini-pro\",\n" +
		"      \"remaining_micros\": 0,\n" +
		"      \"freshness\": \"fresh\",\n" +
		"      \"captured_at\": \"2026-07-30T00:00:00Z\"\n    },\n" +
		"    {\n      \"provider_id\": \"google-gemini\",\n" +
		"      \"account_id\": \"account-b\",\n" +
		"      \"account_label\": \"bob@example.com\",\n" +
		"      \"bucket_id\": \"gemini-flash\",\n" +
		"      \"group_ordinal\": 0,\n" +
		"      \"reset_at\": \"2026-08-02T00:00:00Z\",\n" +
		"      \"freshness\": \"stale\",\n" +
		"      \"captured_at\": \"2026-07-29T18:45:00Z\"\n    },\n" +
		"    {\n      \"provider_id\": \"google-gemini\",\n" +
		"      \"account_id\": \"account-b\",\n" +
		"      \"account_label\": \"bob@example.com\",\n" +
		"      \"bucket_id\": \"gemini-pro\",\n" +
		"      \"remaining_micros\": 500000,\n" +
		"      \"freshness\": \"stale\",\n" +
		"      \"captured_at\": \"2026-07-29T18:45:00Z\"\n    }\n  ]\n}\n"
	if jsonOut.String() != wantJSON {
		t.Fatalf("json mismatch:\ngot:\n%s\nwant:\n%s", jsonOut.String(), wantJSON)
	}
}

func TestQuotaFailuresAreAllowlistedAndDetailFree(t *testing.T) {
	t.Parallel()
	const sentinel = "SENTINEL quota_presentation_row: remaining_micros out of bounds 0..1000000"
	tests := []struct {
		name     string
		composer quotaComposer
	}{
		{
			name: "composition",
			composer: &quotaCLIFakeComposer{
				err: errors.New(sentinel),
			},
		},
		{
			name: "repository",
			composer: func() quotaComposer {
				quotaRepository := &quotaCLIQuotaRepository{
					loadErr: errors.New(sentinel),
				}
				stateRepository := &quotaCLIStateRepository{}
				descriptors, err := providers.LifecycleDescriptors()
				if err != nil {
					t.Fatal(err)
				}
				service, err := app.NewQuotaReadUseCase(quotaRepository, stateRepository, descriptors)
				if err != nil {
					t.Fatal(err)
				}
				return &quotaCLIFakeComposer{service: service}
			}(),
		},
		{
			name: "invalid row",
			composer: &quotaCLIFakeComposer{service: &quotaCLIFakeService{
				rows: []app.QuotaPresentationRow{{}},
			}},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := runQuotaCommand([]string{"show", "--json"}, &stdout, &stderr, test.composer)
			if code != 1 || stdout.Len() != 0 ||
				stderr.String() != "w8ro: quota_unavailable\n" ||
				strings.Contains(stderr.String(), "SENTINEL") ||
				strings.Contains(stderr.String(), "quota_presentation_row") {
				t.Fatalf("safe error result = %d/%q/%q", code, stdout.String(), stderr.String())
			}
		})
	}
}

func TestQuotaRefreshFailuresAreAllowlistedAndAlwaysCleanedUp(t *testing.T) {
	t.Parallel()
	const sentinel = "SENTINEL /private/quota.json raw provider body credential"
	tests := []struct {
		name         string
		service      quotaRefreshCommandService
		composeErr   error
		cleanupErr   error
		wantExecutes int
	}{
		{
			name:       "composition",
			service:    &quotaCLIRefreshFakeService{},
			composeErr: errors.New(sentinel),
		},
		{
			name:         "refresh",
			service:      &quotaCLIRefreshFakeService{err: errors.New(sentinel)},
			wantExecutes: 1,
		},
		{
			name: "invalid result",
			service: &quotaCLIRefreshFakeService{
				result: quotaRefreshResult{succeeded: -1},
			},
			wantExecutes: 1,
		},
		{
			name: "shutdown",
			service: &quotaCLIRefreshFakeService{
				result: quotaRefreshResult{succeeded: 1},
			},
			cleanupErr:   errors.New(sentinel),
			wantExecutes: 1,
		},
		{
			name: "nil service",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			composer := &quotaCLIFakeComposer{
				refreshService: test.service,
				refreshErr:     test.composeErr,
				cleanupErr:     test.cleanupErr,
			}
			var stdout, stderr bytes.Buffer
			code := runQuotaCommand([]string{"refresh"}, &stdout, &stderr, composer)
			if code != 1 || stdout.Len() != 0 ||
				stderr.String() != "w8ro: quota_unavailable\n" ||
				strings.Contains(stderr.String(), "SENTINEL") ||
				strings.Contains(stderr.String(), "/private/") {
				t.Fatalf("safe failure = %d/%q/%q", code, stdout.String(), stderr.String())
			}
			executes := 0
			if service, ok := test.service.(*quotaCLIRefreshFakeService); ok {
				executes = service.calls
			}
			if composer.refreshCalls != 1 || composer.cleanupCalls != 1 ||
				executes != test.wantExecutes {
				t.Fatalf(
					"calls = compose:%d execute:%d cleanup:%d",
					composer.refreshCalls,
					executes,
					composer.cleanupCalls,
				)
			}
		})
	}
}

func TestQuotaCLICleanupFailureRemainsQuotaUnavailableWithoutUncertainClass(t *testing.T) {
	t.Parallel()
	composer := &quotaCLIFakeComposer{
		refreshService: &quotaCLIRefreshFakeService{
			result: quotaRefreshResult{succeeded: 1},
		},
		cleanupErr: errors.New("SENTINEL cleanup failure"),
	}
	var stdout, stderr bytes.Buffer
	code := runQuotaCommand([]string{"refresh"}, &stdout, &stderr, composer)
	if code != 1 || stdout.Len() != 0 ||
		stderr.String() != "w8ro: quota_unavailable\n" ||
		strings.Contains(stderr.String(), "uncertain") ||
		composer.refreshCalls != 1 || composer.cleanupCalls != 1 {
		t.Fatalf(
			"CLI cleanup result=%d/%q/%q calls=%d/%d",
			code,
			stdout.String(),
			stderr.String(),
			composer.refreshCalls,
			composer.cleanupCalls,
		)
	}
}

func TestQuotaRefreshCleanupDeadlineIsBoundedByCommandBudget(t *testing.T) {
	t.Parallel()
	if quotaRefreshCommandTimeout != 40*time.Second ||
		quotaRefreshJobTimeout != 30*time.Second ||
		quotaRefreshShutdownTimeout != 6*time.Second {
		t.Fatal("quota refresh timeout constants changed")
	}
	commandContext, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()
	commandDeadline, _ := commandContext.Deadline()
	var cleanupDeadline time.Time
	err := runQuotaRefreshCleanup(commandContext, func(ctx context.Context) error {
		var present bool
		cleanupDeadline, present = ctx.Deadline()
		if !present {
			return errors.New("missing cleanup deadline")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if cleanupDeadline.After(commandDeadline) {
		t.Fatalf(
			"cleanup deadline %s exceeds command deadline %s",
			cleanupDeadline,
			commandDeadline,
		)
	}
}

func TestBuiltBinaryQuotaShowIsReadOnly(t *testing.T) {
	t.Parallel()
	binary := buildBinary(t, "")
	home := accountCLITestHome(t)
	environment := replaceEnvironmentValue(os.Environ(), "HOME", home)
	tests := []struct {
		name       string
		args       []string
		wantStdout string
	}{
		{
			name: "text", args: []string{"quota", "show"},
			wantStdout: "quota_empty\n",
		},
		{
			name: "json", args: []string{"quota", "show", "--json"},
			wantStdout: "{\n  \"schema_version\": 3,\n  \"quotas\": []\n}\n",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			before := captureProcessTree(t, home)
			code, stdout, stderr := runBinary(
				t,
				binary,
				test.args,
				t.TempDir(),
				environment,
			)
			if code != 0 || stdout != test.wantStdout || stderr != "" {
				t.Fatalf("result = %d/%q/%q", code, stdout, stderr)
			}
			if after := captureProcessTree(t, home); !reflect.DeepEqual(before, after) {
				t.Fatal("quota show mutated HOME")
			}
		})
	}
}

func TestBuiltBinaryQuotaRefreshUnavailableIsSafeAndReadOnly(t *testing.T) {
	t.Parallel()
	binary := buildBinary(t, "")
	home := accountCLITestHome(t)
	environment := replaceEnvironmentValue(os.Environ(), "HOME", home)
	for _, test := range []struct {
		name       string
		args       []string
		wantCode   int
		wantStderr string
	}{
		{
			name:     "runtime unavailable",
			args:     []string{"quota", "refresh"},
			wantCode: 1, wantStderr: "w8ro: quota_unavailable: " + buildProfilesUnboundGuidance + "\n",
		},
		{
			name:     "JSON unsupported",
			args:     []string{"quota", "refresh", "--json"},
			wantCode: 2, wantStderr: "w8ro: invalid_arguments\nRun 'w8ro quota refresh --help' for usage.\n",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			before := captureProcessTree(t, home)
			code, stdout, stderr := runBinary(
				t,
				binary,
				test.args,
				t.TempDir(),
				environment,
			)
			if code != test.wantCode || stdout != "" || stderr != test.wantStderr {
				t.Fatalf("result = %d/%q/%q", code, stdout, stderr)
			}
			if after := captureProcessTree(t, home); !reflect.DeepEqual(before, after) {
				t.Fatal("failed quota refresh mutated HOME")
			}
		})
	}
}

// A durable legacy record now fails the runtime composition closed: the state
// repository refuses the whole document, so no upstream call and no durable
// mutation can happen before the offline migration runs.
func TestQuotaRefreshCompositionRefusesLegacyStateWithZeroUpstreamAndMutation(t *testing.T) {
	t.Parallel()
	const profileVersion = "53c9069f175f373fcaa32b2814508c0e569252b2:7f039227486c7294c3da93377c33030cef716dea"
	providerID, _ := accounts.ParseProviderID("google-gemini")
	kind, _ := accounts.ParseAccountKind("other-kind")
	identity, _ := accounts.ParseProviderIdentityKey("subject-other-refresh-test")
	scope, _ := accounts.ParseScopeKey("scope-other-refresh")
	accountID, err := accounts.DeriveAccountID(providerID, kind, identity, scope)
	if err != nil {
		t.Fatal(err)
	}
	fixture := []byte(fmt.Sprintf(
		`{"schema_version":1,"revision":1,"accounts":[{"account_id":%q,"provider_id":"google-gemini","account_kind":"other-kind","scope_key":"scope-other-refresh","display_label":"Google Other","manual_inactive":false,"authentication_state":"ready","setup_state":"ready","setup_reason":null,"created_at":"2026-07-13T12:00:00Z","updated_at":"2026-07-13T12:00:00Z","credential_generation":1,"credential":{"version":1,"payload":{"subject":"subject-other-refresh-test","profile_id":"antigravity-unsupported","profile_version":%q,"refresh_token":"SENTINEL_OTHER_REFRESH_TOKEN"}}}],"platform_credentials":[]}`,
		accountID.String(),
		profileVersion,
	))
	home := accountCLITestHome(t)
	writeStateFixture(t, home, fixture, 0o600)
	before := captureProcessTree(t, home)
	profiles := accountCLITestProfiles(t)
	defer profiles.Dispose()
	transport := &quotaCLITransportProbe{}
	runtime, err := composeQuotaRefresh(quotaRefreshCompositionInput{
		ctx:          context.Background(),
		home:         home,
		profiles:     profiles,
		roundTripper: transport,
		entropy:      bytes.NewReader(bytes.Repeat([]byte{7}, 192)),
		clock:        time.Now,
		jobTimeout:   100 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, refreshErr := runtime.Refresh(context.Background()); refreshErr == nil {
		t.Fatal("legacy durable state produced a successful quota refresh")
	}
	shutdownContext, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := runtime.Shutdown(shutdownContext); err != nil {
		t.Fatal(err)
	}
	if transport.calls != 0 {
		t.Fatalf("refused refresh made %d upstream calls", transport.calls)
	}
	if after := captureProcessTree(t, home); !reflect.DeepEqual(before, after) {
		t.Fatal("refused refresh changed durable state")
	}
}

func TestQuotaRefreshCompositionLoadsLKGReadOnlyBeforeUpstreamAndCommits(t *testing.T) {
	t.Parallel()
	const profileVersion = "53c9069f175f373fcaa32b2814508c0e569252b2:7f039227486c7294c3da93377c33030cef716dea"
	accountID := processGoogleAccountID(t)
	fixture := []byte(fmt.Sprintf(
		`{"schema_version":1,"revision":1,"accounts":[{"account_id":%q,"provider_id":"google-gemini","account_kind":"personal","scope_key":"personal","display_label":"Google Personal","manual_inactive":false,"authentication_state":"ready","setup_state":"ready","setup_reason":null,"created_at":"2026-07-13T12:00:00Z","updated_at":"2026-07-13T12:00:00Z","credential_generation":1,"credential":{"version":1,"payload":{"subject":"subject-process-test","profile_id":"antigravity-personal","profile_version":%q,"refresh_token":"SENTINEL_PERSONAL_REFRESH_TOKEN"}}}],"platform_credentials":[]}`,
		accountID,
		profileVersion,
	))
	home := accountCLITestHome(t)
	writeStateFixture(t, home, fixture, 0o600)
	profiles := accountCLITestProfiles(t)
	defer profiles.Dispose()
	paths, err := config.PathsForHome(home)
	if err != nil {
		t.Fatal(err)
	}
	lkgPath := filepath.Join(paths.Root, "google-gemini-client-presentation-v3.json")
	lkgDocument := []byte("INVALID_SIGNED_LKG_SENTINEL")
	if err := os.WriteFile(lkgPath, lkgDocument, 0600); err != nil {
		t.Fatal(err)
	}
	lkgInfo, err := os.Stat(lkgPath)
	if err != nil {
		t.Fatal(err)
	}
	loaded := false
	tokenCalls := 0
	quotaCalls := 0
	transport := activationRoundTripperFunc(func(request *http.Request) (*http.Response, error) {
		if !loaded {
			t.Fatal("upstream began before LKG loading")
		}
		var body string
		switch request.URL.Host {
		case "oauth2.googleapis.com":
			if request.Header.Get("User-Agent") != "" {
				t.Fatal("OAuth received Personal identity")
			}
			tokenCalls++
			body = `{"access_token":"SENTINEL_PERSONAL_ACCESS_TOKEN","expires_in":3600,"token_type":"Bearer"}`
		case "daily-cloudcode-pa.googleapis.com":
			if request.Method != http.MethodPost {
				return nil, errors.New("unexpected Personal quota method")
			}
			if request.Header.Get("User-Agent") != "antigravity/cli/1.5.18 (aidev_client; os_type="+goruntime.GOOS+"; arch="+goruntime.GOARCH+"; cl=1030252320; auth_method=consumer)" {
				t.Fatal("quota baseline UA mismatch")
			}
			switch {
			case strings.Contains(request.URL.Path, "loadCodeAssist"):
				body = `{"cloudaicompanionProject":"sentinel-personal-project"}`
			case strings.Contains(request.URL.Path, "retrieveUserQuotaSummary"):
				reqBody, readErr := io.ReadAll(request.Body)
				if readErr != nil || string(reqBody) != `{"project":"sentinel-personal-project"}` {
					return nil, errors.New("unexpected Personal quota request body")
				}
				quotaCalls++
				body = `{"groups":[{"buckets":[{"bucketId":"gemini-pro","remainingFraction":0.5}]}]}`
			default:
				return nil, errors.New("unexpected Personal quota endpoint")
			}
		default:
			return nil, errors.New("unexpected endpoint")
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(body)),
			Header:     make(http.Header),
		}, nil
	})
	runtime, err := composeQuotaRefresh(quotaRefreshCompositionInput{
		ctx:                   context.Background(),
		clientPresentationLKG: true,
		clientPresentationLoad: func(ctx context.Context, inputs providers.AssemblyInputs) ([]providers.Assembly, error) {
			if loaded || inputs.Home != home || !inputs.ClientPresentationLKG || tokenCalls != 0 || quotaCalls != 0 {
				t.Fatal("LKG load ordering/root mismatch")
			}
			before := captureProcessTree(t, home)
			assemblies, err := providers.Assemble(ctx, inputs)
			if after := captureProcessTree(t, home); !reflect.DeepEqual(before, after) {
				t.Fatal("LKG load mutated files")
			}
			loaded = true
			return assemblies, err
		},
		home:         home,
		profiles:     profiles,
		roundTripper: transport,
		entropy:      bytes.NewReader(bytes.Repeat([]byte{8}, 192)),
		clock:        time.Now,
		jobTimeout:   compositionTestJobTimeout,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !loaded {
		t.Fatal("LKG loader not called during composition")
	}
	afterLKG, err := os.ReadFile(lkgPath)
	if err != nil || !bytes.Equal(afterLKG, lkgDocument) {
		t.Fatal("LKG changed")
	}
	afterInfo, err := os.Stat(lkgPath)
	if err != nil || !lkgInfo.ModTime().Equal(afterInfo.ModTime()) {
		t.Fatal("LKG rewritten")
	}
	result, err := runtime.Refresh(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if result != (quotaRefreshResult{succeeded: 1}) {
		t.Fatalf("refresh result = %#v", result)
	}
	shutdownContext, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := runtime.Shutdown(shutdownContext); err != nil {
		t.Fatal(err)
	}
	if tokenCalls != 1 || quotaCalls != 1 {
		t.Fatalf(
			"Personal refresh calls = token:%d quota:%d",
			tokenCalls,
			quotaCalls,
		)
	}
	quotaPath := filepath.Join(home, ".w8ro", "quota.json")
	quotaBytes, err := os.ReadFile(quotaPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(quotaBytes, []byte(`"account_id": "`+accountID+`"`)) ||
		!bytes.Contains(quotaBytes, []byte(`"schema_version": 3`)) ||
		!bytes.Contains(quotaBytes, []byte(`"group_ordinal": 0`)) ||
		!bytes.Contains(quotaBytes, []byte(`"bucket_id": "gemini-pro"`)) ||
		bytes.Contains(quotaBytes, []byte(`"family_id"`)) ||
		bytes.Contains(quotaBytes, []byte("SENTINEL_PERSONAL_REFRESH_TOKEN")) {
		t.Fatalf("unexpected durable quota content: %s", quotaBytes)
	}
}

func quotaCLIReadFixture(
	t *testing.T,
) (*app.QuotaReadUseCase, *quotaCLIStateRepository, *quotaCLIQuotaRepository) {
	t.Helper()
	remainingA := int64(250_000)
	remainingZero := int64(0)
	remainingB := int64(500_000)
	remainingOther := int64(999_999)
	groupOrdinal := uint16(0)
	resetA := quotaCLITimestamp(t, "2026-08-01T00:00:00Z")
	resetB := quotaCLITimestamp(t, "2026-08-02T00:00:00Z")
	window, _ := models.ParseQuotaWindow("weekly")
	groupLabel, _ := models.ParseQuotaLabel(`Group "A"`)
	bucketLabel, _ := models.ParseQuotaLabel("not projected by CLI")
	stateRepository := &quotaCLIStateRepository{snapshot: app.StateSnapshot{
		Revision: 1,
		Accounts: []app.StateAccount{
			quotaCLIStateAccount(t, "account-other", "other-kind"),
			quotaCLIStateAccount(t, "account-b", "personal"),
			quotaCLIStateAccount(t, "account-a", "personal"),
		},
		PlatformCredentials: []app.PlatformCredential{},
	}}
	quotaRepository := &quotaCLIQuotaRepository{snapshot: app.QuotaSnapshot{
		Revision: 1,
		Owners: []app.QuotaOwnerEnvelope{
			quotaCLIOwner(t, "account-other", []app.QuotaBucketRow{{
				BucketID:        quotaCLIBucketID(t, "gemini-other"),
				RemainingMicros: &remainingOther,
			}}),
			quotaCLIOwner(t, "account-b", []app.QuotaBucketRow{
				{
					BucketID:        quotaCLIBucketID(t, "gemini-pro"),
					RemainingMicros: &remainingB,
				},
				{
					BucketID:     quotaCLIBucketID(t, "gemini-flash"),
					GroupOrdinal: &groupOrdinal,
					ResetAt:      &resetB,
				},
			}),
			quotaCLIOwner(t, "account-a", []app.QuotaBucketRow{
				{
					BucketID:        quotaCLIBucketID(t, "gemini-pro"),
					RemainingMicros: &remainingZero,
				},
				{
					BucketID:        quotaCLIBucketID(t, "gemini-flash"),
					Window:          &window,
					GroupLabel:      &groupLabel,
					GroupOrdinal:    &groupOrdinal,
					BucketLabel:     &bucketLabel,
					RemainingMicros: &remainingA,
					ResetAt:         &resetA,
				},
			}),
		},
	}}
	descriptors, err := providers.LifecycleDescriptors()
	if err != nil {
		t.Fatal(err)
	}
	service, err := app.NewQuotaReadUseCase(quotaRepository, stateRepository, descriptors)
	if err != nil {
		t.Fatal(err)
	}
	return service, stateRepository, quotaRepository
}

func quotaCLIStateAccount(t *testing.T, accountValue, kindValue string) app.StateAccount {
	t.Helper()
	accountID, err := accounts.ParseAccountID(accountValue)
	if err != nil {
		t.Fatal(err)
	}
	providerID, err := accounts.ParseProviderID("google-gemini")
	if err != nil {
		t.Fatal(err)
	}
	kind, err := accounts.ParseAccountKind(kindValue)
	if err != nil {
		t.Fatal(err)
	}
	scopeValue := "personal"
	if kindValue == "other-kind" {
		scopeValue = "project-12345"
	}
	scope, err := accounts.ParseScopeKey(scopeValue)
	if err != nil {
		t.Fatal(err)
	}
	displayStr := "Quota CLI fixture"
	switch accountValue {
	case "account-a":
		displayStr = "alice@example.com"
	case "account-b":
		displayStr = "bob@example.com"
	case "account-other":
		displayStr = "other@example.com"
	}
	display, err := accounts.ParseDisplayLabel(displayStr)
	if err != nil {
		t.Fatal(err)
	}
	generation, err := accounts.NewGeneration(1)
	if err != nil {
		t.Fatal(err)
	}
	timestamp := quotaCLITimestamp(t, "2026-07-30T00:00:00Z")
	return app.StateAccount{
		Account: accounts.Account{
			ID: accountID, ProviderID: providerID, Kind: kind, ScopeKey: scope,
			DisplayLabel: display, AuthenticationState: accounts.AuthenticationReady,
			SetupState: accounts.SetupReady, CredentialGeneration: generation,
			CreatedAt: timestamp, UpdatedAt: timestamp,
		},
		Credential: &quotaCLICredential{},
	}
}

func quotaCLIOwner(
	t *testing.T,
	accountValue string,
	buckets []app.QuotaBucketRow,
) app.QuotaOwnerEnvelope {
	t.Helper()
	providerID, err := accounts.ParseProviderID("google-gemini")
	if err != nil {
		t.Fatal(err)
	}
	accountID, err := accounts.ParseAccountID(accountValue)
	if err != nil {
		t.Fatal(err)
	}
	generation, err := accounts.NewGeneration(1)
	if err != nil {
		t.Fatal(err)
	}
	return app.QuotaOwnerEnvelope{
		ProviderID: providerID, AccountID: accountID,
		CredentialGeneration: generation,
		CapturedAt:           quotaCLITimestamp(t, "2026-07-30T00:00:00Z"),
		Freshness:            models.FreshnessFresh,
		Buckets:              buckets,
	}
}

func quotaCLIBucketID(t *testing.T, value string) models.QuotaBucketID {
	t.Helper()
	bucketID, err := models.ParseQuotaBucketID(value)
	if err != nil {
		t.Fatal(err)
	}
	return bucketID
}

func quotaCLITimestamp(t *testing.T, value string) accounts.Timestamp {
	t.Helper()
	timestamp, err := accounts.ParseTimestamp(value)
	if err != nil {
		t.Fatal(err)
	}
	return timestamp
}

func sortedJSONKeys[T any](values map[string]T) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func (*quotaCLICredential) Usable() bool { return true }

func TestQuotaRefreshDistinguishesUnboundProfilesFromGenericErrors(t *testing.T) {
	wantGuidance := "w8ro: quota_unavailable: " + buildProfilesUnboundGuidance + "\n"

	var prodOut, prodErr bytes.Buffer
	code := runQuotaCommand([]string{"refresh"}, &prodOut, &prodErr, productionQuotaComposer{})
	if code != 1 || prodOut.Len() != 0 || prodErr.String() != wantGuidance {
		t.Fatalf("production unbound quota refresh = %d/%q/%q", code, prodOut.String(), prodErr.String())
	}

	var genericOut, genericErr bytes.Buffer
	code = runQuotaCommand(
		[]string{"refresh"},
		&genericOut,
		&genericErr,
		&quotaCLIFakeComposer{refreshErr: errQuotaComposition},
	)
	if code != 1 || genericOut.Len() != 0 || genericErr.String() != "w8ro: quota_unavailable\n" {
		t.Fatalf("generic quota refresh = %d/%q/%q", code, genericOut.String(), genericErr.String())
	}

	var showOut, showErr bytes.Buffer
	code = runQuotaCommand(
		[]string{"show"},
		&showOut,
		&showErr,
		&quotaCLIFakeComposer{err: errQuotaComposition},
	)
	if code != 1 || showOut.Len() != 0 || showErr.String() != "w8ro: quota_unavailable\n" {
		t.Fatalf("generic quota show = %d/%q/%q", code, showOut.String(), showErr.String())
	}

	t.Run("cleanup_failure_masks_unbound_guidance_to_bare_error", func(t *testing.T) {
		composer := &quotaCLIFakeComposer{
			refreshErr: unboundCompositionError{sentinel: errQuotaComposition},
			cleanupErr: errors.New("SENTINEL_QUOTA_CLEANUP_FAILED"),
		}
		var out, errOut bytes.Buffer
		code := runQuotaCommand([]string{"refresh"}, &out, &errOut, composer)
		if code != 1 || out.Len() != 0 || errOut.String() != "w8ro: quota_unavailable\n" || composer.cleanupCalls != 1 {
			t.Fatalf("cleanup failure with unbound err = %d/%q/%q cleanups=%d", code, out.String(), errOut.String(), composer.cleanupCalls)
		}
	})
}
