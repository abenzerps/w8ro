package main

import (
	"context"
	"io"
	"net/http"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/providers"
)

func composeOAuthAccountService(
	ctx context.Context,
	home string,
	profiles *providers.BoundProfiles,
	roundTripper http.RoundTripper,
	entropy io.Reader,
	interaction app.SetupInteraction,
) (accountCommandService, accountServiceCleanup, error) {
	return composeOAuthAccountServiceWithClock(
		ctx,
		home,
		profiles,
		roundTripper,
		entropy,
		interaction,
		time.Now,
	)
}

func composeOAuthAccountServiceWithClock(
	ctx context.Context,
	home string,
	profiles *providers.BoundProfiles,
	roundTripper http.RoundTripper,
	entropy io.Reader,
	interaction app.SetupInteraction,
	clock func() time.Time,
) (accountCommandService, accountServiceCleanup, error) {
	return composeOAuthAccountServiceWithClockAndClientPresentation(
		ctx,
		home,
		profiles,
		roundTripper,
		entropy,
		interaction,
		clock,
		false,
	)
}
