package googlegemini

import (
	"context"
	"io"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
)

type Connector struct {
	binding *PersonalProfileBinding
	flow    oauthFlow
}

func NewConnector(
	binding *PersonalProfileBinding,
	transport OAuthTransport,
	entropy io.Reader,
) (*Connector, error) {
	if binding == nil || binding.Validate() != nil || interfaceNil(transport) || interfaceNil(entropy) {
		return nil, oauthError()
	}
	owned, err := binding.clone()
	if err != nil {
		return nil, oauthError()
	}
	connector := &Connector{binding: owned}
	connector.flow = oauthFlow{binding: owned, transport: transport, entropy: entropy}
	return connector, nil
}

func (connector *Connector) Dispose() {
	if connector == nil {
		return
	}
	connector.binding.Dispose()
	connector.binding = nil
	connector.flow.binding = nil
}

func (connector *Connector) validate() error {
	if connector == nil || connector.binding == nil || connector.binding.Validate() != nil ||
		connector.flow.binding != connector.binding || interfaceNil(connector.flow.transport) ||
		interfaceNil(connector.flow.entropy) {
		return oauthError()
	}
	return nil
}

func (connector *Connector) Add(
	ctx context.Context,
	request app.AddAccountRequest,
	interaction app.SetupInteraction,
) (*app.AccountConnection, error) {
	if connector == nil || connector.validate() != nil || request.Validate() != nil || ctx == nil ||
		request.Kind().String() != personalKind {
		return nil, oauthError()
	}
	result, err := connector.flow.authorize(ctx, request.Kind(), interaction)
	if err != nil {
		return nil, err
	}
	defer result.Dispose()
	scope, err := connector.resolveScope(ctx, request, result)
	if err != nil {
		return nil, err
	}
	return connector.connection(request.Kind(), scope, result)
}

func (connector *Connector) Reauthenticate(
	ctx context.Context,
	account accounts.Account,
	interaction app.SetupInteraction,
) (*app.AccountConnection, error) {
	if connector == nil || connector.validate() != nil || ctx == nil || account.Validate() != nil ||
		account.ProviderID.String() != providerIDValue {
		return nil, oauthError()
	}
	if account.Kind.String() != personalKind || account.ScopeKey.String() != personalScope {
		return nil, oauthError()
	}
	result, err := connector.flow.authorize(ctx, account.Kind, interaction)
	if err != nil {
		return nil, err
	}
	defer result.Dispose()
	derived, err := accounts.DeriveAccountID(
		account.ProviderID, account.Kind, result.info.Identity(), account.ScopeKey,
	)
	if err != nil || derived != account.ID {
		return nil, oauthError()
	}
	return connector.connection(account.Kind, account.ScopeKey, result)
}

// resolveScope returns the canonical Personal scope. The provider has a single
// account kind, so no scope is ever supplied or negotiated.
func (connector *Connector) resolveScope(
	ctx context.Context,
	request app.AddAccountRequest,
	result *authorizationResult,
) (accounts.ScopeKey, error) {
	if ctx == nil || result == nil || request.Kind().String() != personalKind {
		return accounts.ScopeKey{}, oauthError()
	}
	return accounts.ParseScopeKey(personalScope)
}

func (connector *Connector) connection(
	kind accounts.AccountKind,
	scope accounts.ScopeKey,
	result *authorizationResult,
) (*app.AccountConnection, error) {
	refreshToken, err := result.token.takeRefreshToken()
	if err != nil {
		return nil, oauthError()
	}
	defer clear(refreshToken)
	credential, err := NewCredential(kind, result.info.Identity(), refreshToken)
	if err != nil {
		return nil, oauthError()
	}
	connection, err := app.NewAccountConnection(
		result.info.Identity(), scope, result.info.DisplayLabel(), credential,
	)
	if err != nil {
		credential.Dispose()
		return nil, oauthError()
	}
	return connection, nil
}
