package googlegemini

import (
	"context"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	"github.com/abenzerps/w8ro/internal/core/models"
)

type quotaTransport interface {
	fetchPersonalQuota(context.Context, accounts.Account, []byte) ([]app.QuotaBucketRow, error)
}

var _ app.QuotaReader = (*Connector)(nil)

func (connector *Connector) quotaTransport() (quotaTransport, bool) {
	if connector == nil {
		return nil, false
	}
	transport, ok := connector.flow.transport.(quotaTransport)
	if !ok || interfaceNil(transport) {
		return nil, false
	}
	return transport, true
}

// ReadQuota borrows accessToken for this call only. It performs no durable credential
// or account state mutation.
func (connector *Connector) ReadQuota(
	ctx context.Context,
	account accounts.Account,
	accessToken []byte,
) (app.QuotaOwnerEnvelope, error) {
	if connector == nil || connector.validate() != nil || ctx == nil || account.Validate() != nil ||
		account.ProviderID.String() != providerIDValue || account.ManualInactive ||
		account.AuthenticationState != accounts.AuthenticationReady || account.SetupState != accounts.SetupReady ||
		account.SetupReason != "" || !validOAuthToken(accessToken) {
		return app.QuotaOwnerEnvelope{}, oauthError()
	}
	switch account.Kind.String() {
	case personalKind:
		if account.ScopeKey.String() != personalScope {
			return app.QuotaOwnerEnvelope{}, oauthError()
		}
		transport, ok := connector.quotaTransport()
		if !ok {
			return app.QuotaOwnerEnvelope{}, oauthError()
		}
		rows, err := transport.fetchPersonalQuota(ctx, account, accessToken)
		if err != nil {
			return app.QuotaOwnerEnvelope{}, err
		}
		capturedAt, err := accounts.ParseTimestamp(time.Now().UTC().Format(time.RFC3339Nano))
		if err != nil {
			return app.QuotaOwnerEnvelope{}, oauthError()
		}
		envelope := app.QuotaOwnerEnvelope{
			ProviderID:           account.ProviderID,
			AccountID:            account.ID,
			CredentialGeneration: account.CredentialGeneration,
			CapturedAt:           capturedAt,
			Freshness:            models.FreshnessFresh,
			Buckets:              rows,
		}
		if err := envelope.Validate(); err != nil {
			return app.QuotaOwnerEnvelope{}, oauthError()
		}
		return envelope, nil
	default:
		return app.QuotaOwnerEnvelope{}, oauthError()
	}
}
