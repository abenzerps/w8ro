package googlegemini

import (
	"context"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	"github.com/abenzerps/w8ro/internal/core/models"
)

type modelDiscoveryTransport interface {
	fetchPersonalModels(context.Context, accounts.Account, []byte) (models.ServingVariants, error)
}

var _ app.ModelSource = (*Connector)(nil)

func (connector *Connector) modelTransport() (modelDiscoveryTransport, bool) {
	if connector == nil {
		return nil, false
	}
	transport, ok := connector.flow.transport.(modelDiscoveryTransport)
	if !ok || interfaceNil(transport) {
		return nil, false
	}
	return transport, true
}

// Discover borrows accessToken for this call only. Credential refresh and
// durable credential mutation remain owned by the application lifecycle.
func (connector *Connector) Discover(
	ctx context.Context,
	account accounts.Account,
	accessToken []byte,
) (models.ServingVariants, error) {
	if connector == nil || connector.validate() != nil || ctx == nil || account.Validate() != nil ||
		account.ProviderID.String() != providerIDValue || account.ManualInactive ||
		account.AuthenticationState != accounts.AuthenticationReady || account.SetupState != accounts.SetupReady ||
		account.SetupReason != "" || !validOAuthToken(accessToken) {
		return models.ServingVariants{}, oauthError()
	}
	transport, ok := connector.modelTransport()
	if !ok {
		return models.ServingVariants{}, oauthError()
	}
	if account.Kind.String() != personalKind || account.ScopeKey.String() != personalScope {
		return models.ServingVariants{}, oauthError()
	}
	return transport.fetchPersonalModels(ctx, account, accessToken)
}
