package main

import (
	"context"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
)

type accountRefreshTrigger interface {
	AfterAccountSuccess(context.Context, accounts.Account) app.AccountReadinessOutcome
}

type composedAccountService struct {
	lifecycle   *app.AccountLifecycle
	management  *app.AccountManagement
	readiness   *app.AccountReadinessProjection
	interaction app.SetupInteraction
	activation  *activationHTTPClient
	refresh     accountRefreshTrigger
}

func (service *composedAccountService) Add(
	ctx context.Context,
	providerID accounts.ProviderID,
	request app.AddAccountRequest,
) (app.AccountLifecycleOutcome, error) {
	if service == nil || service.lifecycle == nil || service.interaction == nil ||
		service.refresh == nil {
		return app.AccountLifecycleOutcome{}, commandError(codeAccountUnavailable)
	}
	outcome, err := service.lifecycle.AddWithReadiness(
		ctx,
		providerID,
		request,
		service.interaction,
	)
	if err != nil {
		return outcome, err
	}
	return completeAccountReadiness(ctx, service.refresh, outcome), nil
}

func (service *composedAccountService) Reauthenticate(
	ctx context.Context,
	accountID accounts.AccountID,
) (app.AccountLifecycleOutcome, error) {
	if service == nil || service.lifecycle == nil || service.interaction == nil ||
		service.refresh == nil {
		return app.AccountLifecycleOutcome{}, commandError(codeAccountUnavailable)
	}
	outcome, err := service.lifecycle.ReauthenticateWithReadiness(
		ctx,
		accountID,
		service.interaction,
	)
	if err != nil {
		return outcome, err
	}
	return completeAccountReadiness(ctx, service.refresh, outcome), nil
}

func completeAccountReadiness(
	ctx context.Context,
	refresh accountRefreshTrigger,
	outcome app.AccountLifecycleOutcome,
) app.AccountLifecycleOutcome {
	terminal := app.AccountModelsNotReady
	account, persisted := outcome.Account()
	if persisted {
		terminal = refresh.AfterAccountSuccess(ctx, account)
	}
	completed, err := outcome.WithCatalogOutcome(terminal)
	if err != nil {
		completed, _ = outcome.WithCatalogOutcome(app.AccountModelsNotReady)
	}
	return completed
}

func (service *composedAccountService) List(ctx context.Context) ([]app.AccountFact, error) {
	if service == nil || service.management == nil {
		return nil, commandError(codeAccountUnavailable)
	}
	return service.management.List(ctx)
}

func (service *composedAccountService) Readiness(
	ctx context.Context,
) ([]app.AccountReadinessFact, error) {
	if service == nil || service.readiness == nil {
		return nil, commandError(codeAccountUnavailable)
	}
	return service.readiness.Readiness(ctx)
}

func (service *composedAccountService) Delete(
	ctx context.Context,
	accountID accounts.AccountID,
) error {
	if service == nil || service.management == nil {
		return commandError(codeAccountUnavailable)
	}
	return service.management.Delete(ctx, accountID)
}

func (service *composedAccountService) Enable(
	ctx context.Context,
	accountID accounts.AccountID,
) error {
	if service == nil || service.management == nil {
		return commandError(codeAccountUnavailable)
	}
	return service.management.Enable(ctx, accountID)
}

func (service *composedAccountService) Disable(
	ctx context.Context,
	accountID accounts.AccountID,
) error {
	if service == nil || service.management == nil {
		return commandError(codeAccountUnavailable)
	}
	return service.management.Disable(ctx, accountID)
}

func (service *composedAccountService) Activate(
	ctx context.Context,
	accountID accounts.AccountID,
) error {
	if service == nil || service.management == nil || service.activation == nil {
		return commandError(codeRuntimeUnavailable)
	}
	return service.management.Activate(ctx, accountID, service.activation.Activate)
}
