package main

import (
	"context"
	"crypto/rand"
	"net/http"
	"os"
	"time"
)

// composeBoundRefresh owns the profiles only for the synchronous composition
// call. The returned runtime retains its existing independent cleanup owner.
func composeBoundRefresh[T any](
	ctx context.Context,
	jobTimeout time.Duration,
	unavailable error,
	compose func(modelsRefreshCompositionInput) (T, error),
) (T, error) {
	var empty T
	if ctx == nil || ctx.Err() != nil {
		return empty, unavailable
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return empty, unavailable
	}
	profiles, present := resolveBoundProfiles()
	if !present || profiles == nil || profiles.Validate() != nil {
		profiles.Dispose()
		return empty, unboundCompositionError{sentinel: unavailable}
	}
	defer profiles.Dispose()
	runtime, err := compose(modelsRefreshCompositionInput{
		ctx: ctx, home: home, profiles: profiles,
		roundTripper: http.DefaultTransport, entropy: rand.Reader, clock: time.Now,
		jobTimeout: jobTimeout, clientPresentationLKG: true,
	})
	if err != nil {
		return empty, unavailable
	}
	return runtime, nil
}
