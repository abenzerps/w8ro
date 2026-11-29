//go:build bootstraptest

package main

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/abenzerps/w8ro/internal/lifecycle"
	w8runtime "github.com/abenzerps/w8ro/internal/runtime"
	"github.com/abenzerps/w8ro/internal/update"
	"github.com/abenzerps/w8ro/internal/version"
)

// The alternate entry never selects a production adapter, admission or health
// client. State and identity observations are confined to the fixture's HOME.
func bootstrapUpdateComposition() updateComposition {
	home := os.Getenv("HOME")
	service := &bootstrapUpdateService{bootstrapTestService{running: true}}
	probe := func(ctx context.Context) lifecycle.Health {
		if !service.running {
			return lifecycle.Health{Refused: true}
		}
		identity, legacy, err := lifecycle.InspectInstalled(ctx, filepath.Join(home, ".local/bin/w8ro"), nil)
		if err != nil || legacy {
			return lifecycle.Health{}
		}
		return lifecycle.Health{Valid: true, Ready: true, Serving: true, Identity: identity}
	}
	client := update.NewHTTPClient()
	return updateComposition{updater: update.Updater{
		Home: home, UID: os.Geteuid(), Version: version.Product(), Platform: runtime.GOOS + "/" + runtime.GOARCH,
		PlatformAdmission: func(ctx context.Context) error { return ctx.Err() },
		Admission:         func(ctx context.Context) error { return ctx.Err() }, Do: client.Do,
		Engine: lifecycle.Replacement{Service: service, Probe: probe, Load: func(ctx context.Context) (w8runtime.StatusReport, error) {
			_, err := service.Start(ctx)
			status, _ := service.Status(ctx)
			return status, err
		}, Wait: func(ctx context.Context, _ time.Duration) error { return ctx.Err() }},
	}, snapshot: installOutputSnapshot, context: installSignalContext}
}

// macOS has no enablement field in lifecycle transactions.
type bootstrapUpdateService struct{ bootstrapTestService }

func (s *bootstrapUpdateService) Status(ctx context.Context) (w8runtime.StatusReport, error) {
	status, err := s.bootstrapTestService.Status(ctx)
	if runtime.GOOS == "darwin" {
		status.Enablement = ""
	}
	return status, err
}
