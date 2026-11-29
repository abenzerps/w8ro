package googlegemini

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	corecatalog "github.com/abenzerps/w8ro/internal/core/catalog"
	"github.com/abenzerps/w8ro/internal/core/models"
)

func registeredQuotaReader(t *testing.T, roundTripper http.RoundTripper) app.QuotaReader {
	t.Helper()
	transport, err := NewHTTPTransport(roundTripper)
	if err != nil {
		t.Fatal(err)
	}
	binding := testPersonalBinding(t)
	defer binding.Dispose()
	connector, err := NewConnector(
		binding,
		transport,
		bytes.NewReader(bytes.Repeat([]byte{5}, 96)),
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { connector.Dispose() })
	registration, err := NewLifecycleRegistration(connector, testExecutorForTransport(t, transport))
	if err != nil {
		t.Fatal(err)
	}
	registry, err := app.NewProviderRegistry([]app.ProviderRegistration{registration})
	if err != nil {
		t.Fatal(err)
	}
	personal, err := accounts.ParseAccountKind(personalKind)
	if err != nil {
		t.Fatal(err)
	}
	reader, err := registry.ResolveQuotaReader(registration.ProviderID, personal)
	if err != nil || reader == nil {
		t.Fatalf("failed to resolve quota reader: %v", err)
	}
	return reader
}

func TestRegisteredPersonalQuotaReaderSuccess(t *testing.T) {
	calls := 0
	reader := registeredQuotaReader(t, roundTripFunc(func(request *http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			if request.URL.String() != personalLoadCodeAssistEndpoint {
				t.Fatalf("expected project load endpoint, got %s", request.URL.String())
			}
			return response(http.StatusOK, `{"cloudaicompanionProject":"sentinel-personal-project"}`), nil
		}
		if request.URL.String() != personalQuotaEndpoint {
			t.Fatalf("expected quota endpoint, got %s", request.URL.String())
		}
		body, readErr := io.ReadAll(request.Body)
		if readErr != nil || string(body) != `{"project":"sentinel-personal-project"}` {
			t.Fatalf("expected quota project body, got %q err=%v", body, readErr)
		}
		return response(
			http.StatusOK,
			`{"groups":[{"buckets":[{"bucketId":"gemini-pro","remainingFraction":0.5}]}]}`,
		), nil
	}))

	account := testAccount(t, mustKind(t, personalKind), mustSubject(t, "quota-subject"), personalScope)
	accessToken := []byte("SENTINEL_ACCESS_TOKEN")
	accessTokenCopy := append([]byte(nil), accessToken...)

	envelope, err := reader.ReadQuota(context.Background(), account, accessToken)
	if err != nil {
		t.Fatalf("expected success, got err: %v", err)
	}
	if err := envelope.Validate(); err != nil {
		t.Fatalf("envelope validation failed: %v", err)
	}
	if len(envelope.Buckets) != 1 || envelope.Buckets[0].BucketID.String() != "gemini-pro" {
		t.Fatalf("expected bucket gemini-pro, got %v", envelope.Buckets)
	}
	if envelope.Buckets[0].RemainingMicros == nil || *envelope.Buckets[0].RemainingMicros != 500000 {
		t.Fatalf("expected remaining micros 500000, got %v", envelope.Buckets[0].RemainingMicros)
	}
	if envelope.Buckets[0].GroupOrdinal == nil || *envelope.Buckets[0].GroupOrdinal != 0 {
		t.Fatalf("expected group ordinal 0, got %v", envelope.Buckets[0].GroupOrdinal)
	}
	if calls != 2 {
		t.Fatalf("expected 2 transport calls, got %d", calls)
	}
	if !bytes.Equal(accessToken, accessTokenCopy) {
		t.Fatal("caller access token was mutated")
	}
}

func TestUnsupportedKindQuotaReaderExclusion(t *testing.T) {
	calls := 0
	transport, err := NewHTTPTransport(roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls++
		return response(http.StatusOK, `{}`), nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	binding := testPersonalBinding(t)
	defer binding.Dispose()
	connector, err := NewConnector(
		binding,
		transport,
		bytes.NewReader(bytes.Repeat([]byte{5}, 96)),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer connector.Dispose()

	unsupported := testAccount(t, mustKind(t, "other-kind"), mustSubject(t, "other-subject"), "scope-123")
	_, err = connector.ReadQuota(context.Background(), unsupported, []byte("SENTINEL_ACCESS_TOKEN"))
	if err == nil || err.Error() != "google_oauth_failed" {
		t.Fatalf("expected google_oauth_failed for an unsupported kind, got %v", err)
	}
	if calls != 0 {
		t.Fatalf("expected 0 calls for an unsupported kind, got %d", calls)
	}
}

func TestQuotaReaderIneligibleAccountRejection(t *testing.T) {
	calls := 0
	reader := registeredQuotaReader(t, roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls++
		return response(http.StatusOK, `{}`), nil
	}))

	baseAccount := testAccount(t, mustKind(t, personalKind), mustSubject(t, "ineligible-subject"), personalScope)

	// Manual inactive
	inactiveAccount := baseAccount
	inactiveAccount.ManualInactive = true
	if _, err := reader.ReadQuota(context.Background(), inactiveAccount, []byte("SENTINEL_ACCESS_TOKEN")); err == nil {
		t.Fatal("expected error for manual inactive account")
	}

	// Auth not ready
	authNotReadyAccount := baseAccount
	authNotReadyAccount.AuthenticationState = accounts.AuthenticationReauthRequired
	if _, err := reader.ReadQuota(context.Background(), authNotReadyAccount, []byte("SENTINEL_ACCESS_TOKEN")); err == nil {
		t.Fatal("expected error for auth not ready account")
	}

	// Setup not ready
	setupNotReadyAccount := baseAccount
	setupNotReadyAccount.SetupState = accounts.SetupIncomplete
	setupNotReadyAccount.SetupReason = accounts.SetupReasonScopeUnavailable
	if _, err := reader.ReadQuota(context.Background(), setupNotReadyAccount, []byte("SENTINEL_ACCESS_TOKEN")); err == nil {
		t.Fatal("expected error for setup not ready account")
	}

	// Empty OAuth token
	if _, err := reader.ReadQuota(context.Background(), baseAccount, []byte("")); err == nil {
		t.Fatal("expected error for empty OAuth token")
	}

	if calls != 0 {
		t.Fatalf("ineligible account checks triggered %d transport calls, expected 0", calls)
	}
}

func TestQuotaReaderSentinelLeakageAndPanicSafety(t *testing.T) {
	calls := 0
	reader := registeredQuotaReader(t, roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls++
		return response(http.StatusForbidden, `{"error":"SENTINEL_PRIVATE_CREDENTIAL_DATA"}`), nil
	}))

	account := testAccount(t, mustKind(t, personalKind), mustSubject(t, "sentinel-subject"), personalScope)
	_, err := reader.ReadQuota(context.Background(), account, []byte("SENTINEL_ACCESS_TOKEN"))
	if err == nil {
		t.Fatal("expected error")
	}
	if strings.Contains(err.Error(), "SENTINEL_PRIVATE_CREDENTIAL_DATA") {
		t.Fatalf("error leaked private data: %v", err)
	}
	if errors.Unwrap(err) != nil {
		t.Fatalf("error leaked inner cause: %v", err)
	}

	// Panic transport propagates instead of being swallowed
	panicReader := registeredQuotaReader(t, roundTripFunc(func(*http.Request) (*http.Response, error) {
		panic("transport_panic")
	}))
	panicked := false
	func() {
		defer func() {
			if recover() != nil {
				panicked = true
			}
		}()
		_, _ = panicReader.ReadQuota(context.Background(), account, []byte("SENTINEL_ACCESS_TOKEN"))
	}()
	if !panicked {
		t.Fatal("expected transport panic to propagate")
	}
}

type quotaBucketBoundaryCatalogRepository struct{}

func (quotaBucketBoundaryCatalogRepository) Load(
	context.Context,
) (app.CatalogSnapshot, error) {
	provenance, err := app.NewCatalogProvenance(
		app.CatalogProvenanceDocumentValid,
		nil,
	)
	if err != nil {
		return app.CatalogSnapshot{}, err
	}
	return app.CatalogSnapshot{
		Revision:   1,
		Catalog:    corecatalog.NewCatalog(),
		Provenance: provenance,
	}, nil
}

func (quotaBucketBoundaryCatalogRepository) Commit(
	context.Context,
	app.CatalogCommitRequest,
) (app.CatalogCommitResult, error) {
	return app.CatalogCommitResult{}, app.ErrCatalogUnavailable
}

type quotaBucketBoundaryCredentialUse struct {
	account accounts.Account
	token   []byte
}

func (use quotaBucketBoundaryCredentialUse) UseCredential(
	ctx context.Context,
	accountID accounts.AccountID,
	consumer app.CredentialUseConsumer,
) error {
	if ctx == nil || ctx.Err() != nil || accountID != use.account.ID || consumer == nil {
		return app.ErrQuotaUnavailable
	}
	return consumer(
		ctx,
		use.account,
		use.account.CredentialGeneration,
		append([]byte(nil), use.token...),
	)
}

type quotaBucketBoundaryRepository struct {
	mutex            sync.Mutex
	revision         uint64
	owners           []app.QuotaOwnerEnvelope
	finalizationErr  error
	freshCommitCalls int
	staleCommitCalls int
}

func (repository *quotaBucketBoundaryRepository) Load(
	ctx context.Context,
) (app.QuotaSnapshot, error) {
	if ctx == nil || ctx.Err() != nil {
		return app.QuotaSnapshot{}, app.ErrQuotaUnavailable
	}
	repository.mutex.Lock()
	defer repository.mutex.Unlock()
	return app.QuotaSnapshot{
		Revision: repository.revision,
		Owners:   append([]app.QuotaOwnerEnvelope(nil), repository.owners...),
	}, nil
}

func (repository *quotaBucketBoundaryRepository) Commit(
	ctx context.Context,
	request app.QuotaCommitRequest,
) (app.QuotaCommitResult, error) {
	if ctx == nil || ctx.Err() != nil {
		return app.QuotaCommitResult{}, app.ErrQuotaUnavailable
	}
	if err := request.Validate(); err != nil {
		return app.QuotaCommitResult{}, err
	}
	repository.mutex.Lock()
	defer repository.mutex.Unlock()
	if request.Envelope.Freshness != models.FreshnessStale {
		repository.freshCommitCalls++
		return app.QuotaCommitResult{}, app.ErrQuotaUnavailable
	}
	repository.staleCommitCalls++
	if request.ExpectedRevision != repository.revision {
		return app.QuotaCommitResult{}, app.ErrQuotaStaleRevision
	}
	if len(request.OwnerPreconditions) != 1 {
		return app.QuotaCommitResult{}, app.ErrQuotaPreconditionFailed
	}
	precondition := request.OwnerPreconditions[0]
	if !precondition.ExpectedPresence || precondition.ExpectedGeneration == nil {
		return app.QuotaCommitResult{}, app.ErrQuotaPreconditionFailed
	}
	ownerIndex := -1
	for index, owner := range repository.owners {
		if owner.ProviderID == precondition.ProviderID &&
			owner.AccountID == precondition.AccountID {
			ownerIndex = index
			if owner.CredentialGeneration != *precondition.ExpectedGeneration {
				return app.QuotaCommitResult{}, app.ErrQuotaPreconditionFailed
			}
			break
		}
	}
	if ownerIndex < 0 || repository.finalizationErr != nil {
		if repository.finalizationErr != nil {
			return app.QuotaCommitResult{}, repository.finalizationErr
		}
		return app.QuotaCommitResult{}, app.ErrQuotaPreconditionFailed
	}
	repository.owners[ownerIndex] = request.Envelope
	repository.revision++
	snapshot := app.QuotaSnapshot{
		Revision: repository.revision,
		Owners:   append([]app.QuotaOwnerEnvelope(nil), repository.owners...),
	}
	return app.QuotaCommitResult{QuotaSnapshot: snapshot, Changed: true}, nil
}

func Test65thValidQuotaBucketFlowsIntoFailureStaleFinalization(t *testing.T) {
	for _, test := range []struct {
		name               string
		finalizationErr    error
		wantRevision       uint64
		wantFreshness      models.Freshness
		wantStaleCommitted bool
	}{
		{
			name:               "valid LKG commits stale after verified CAS and finalization",
			wantRevision:       2,
			wantFreshness:      models.FreshnessStale,
			wantStaleCommitted: true,
		},
		{
			name:            "failed finalization preserves fresh LKG and primary failure",
			finalizationErr: app.ErrQuotaPreconditionFailed,
			wantRevision:    1,
			wantFreshness:   models.FreshnessFresh,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			calls := 0
			transport, err := NewHTTPTransport(roundTripFunc(func(request *http.Request) (*http.Response, error) {
				calls++
				if request.URL.String() == personalLoadCodeAssistEndpoint {
					return response(http.StatusOK, `{"cloudaicompanionProject":"sentinel-project"}`), nil
				}
				return response(
					http.StatusOK,
					string(personalQuotaValidBucketsPayload(65)),
				), nil
			}))
			if err != nil {
				t.Fatal(err)
			}
			binding := testPersonalBinding(t)
			connector, err := NewConnector(
				binding,
				transport,
				bytes.NewReader(bytes.Repeat([]byte{5}, 96)),
			)
			binding.Dispose()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(connector.Dispose)
			registration, err := NewLifecycleRegistration(
				connector,
				testExecutorForTransport(t, transport),
			)
			if err != nil {
				t.Fatal(err)
			}
			registry, err := app.NewProviderRegistry([]app.ProviderRegistration{registration})
			if err != nil {
				t.Fatal(err)
			}
			account := testAccount(
				t,
				mustKind(t, personalKind),
				mustSubject(t, "bucket-boundary-subject"),
				personalScope,
			)
			capturedAt, err := accounts.ParseTimestamp("2026-08-25T10:00:00Z")
			if err != nil {
				t.Fatal(err)
			}
			bucketID, err := models.ParseQuotaBucketID("exact-valid-lkg")
			if err != nil {
				t.Fatal(err)
			}
			remaining := int64(800_000)
			lkg := app.QuotaOwnerEnvelope{
				ProviderID:           account.ProviderID,
				AccountID:            account.ID,
				CredentialGeneration: account.CredentialGeneration,
				CapturedAt:           capturedAt,
				Freshness:            models.FreshnessFresh,
				Buckets: []app.QuotaBucketRow{{
					BucketID:        bucketID,
					RemainingMicros: &remaining,
				}},
			}
			if err := lkg.Validate(); err != nil {
				t.Fatal(err)
			}
			repository := &quotaBucketBoundaryRepository{
				revision:        1,
				owners:          []app.QuotaOwnerEnvelope{lkg},
				finalizationErr: test.finalizationErr,
			}
			coordinator, err := app.NewCatalogCoordinator(
				quotaBucketBoundaryCatalogRepository{},
				repository,
				quotaBucketBoundaryCredentialUse{
					account: account,
					token:   []byte("SENTINEL_ACCESS_TOKEN"),
				},
				registry,
				app.CatalogCoordinatorOptions{},
			)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := coordinator.Shutdown(context.Background()); err != nil {
					t.Errorf("coordinator shutdown: %v", err)
				}
			})

			snapshot, refreshErr := coordinator.RefreshAccountQuota(
				context.Background(),
				account.ID,
			)
			if refreshErr == nil || refreshErr.Error() != "provider_quota_failed" ||
				errors.Is(refreshErr, app.ErrQuotaPreconditionFailed) ||
				snapshot.Revision != 0 || snapshot.Owners != nil {
				t.Fatalf("primary 65-bucket failure was lost: snapshot=%#v err=%v", snapshot, refreshErr)
			}
			finalSnapshot, err := repository.Load(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if calls != 2 || repository.freshCommitCalls != 0 ||
				repository.staleCommitCalls != 1 ||
				finalSnapshot.Revision != test.wantRevision ||
				len(finalSnapshot.Owners) != 1 ||
				finalSnapshot.Owners[0].Freshness != test.wantFreshness ||
				len(finalSnapshot.Owners[0].Buckets) != 1 ||
				finalSnapshot.Owners[0].Buckets[0].BucketID != bucketID {
				t.Fatalf(
					"failure-stale result calls=%d commits=%d/%d snapshot=%#v",
					calls,
					repository.freshCommitCalls,
					repository.staleCommitCalls,
					finalSnapshot,
				)
			}
			staleCommitted := finalSnapshot.Owners[0].Freshness == models.FreshnessStale
			if staleCommitted != test.wantStaleCommitted {
				t.Fatalf("stale commit claim = %t, want %t", staleCommitted, test.wantStaleCommitted)
			}
		})
	}
}
