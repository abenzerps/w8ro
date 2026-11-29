package main

import (
	"context"
	"io"
	"os"
	"runtime"

	"github.com/abenzerps/w8ro/internal/lifecycle"
	"github.com/abenzerps/w8ro/internal/tui"
	"github.com/abenzerps/w8ro/internal/update"
	"github.com/abenzerps/w8ro/internal/version"
)

type updateComposition struct {
	updater  update.Updater
	snapshot func(io.Writer) tui.OutputSnapshot
	context  func() (context.Context, func())
}

func productionUpdateComposition() updateComposition {
	// Construction is inert; --check never creates or queries a service adapter.
	service := &installServiceComposition{}
	client := update.NewHTTPClient()
	return updateComposition{
		updater: update.Updater{
			Home: os.Getenv("HOME"), UID: os.Geteuid(), Version: version.Product(), Platform: runtime.GOOS + "/" + runtime.GOARCH,
			PlatformAdmission: installPlatformAdmission,
			Admission: func(ctx context.Context) error {
				code, ok := productionRuntimePreparation().admit(ctx)
				if !ok {
					return &lifecycle.Error{Code: code}
				}
				return nil
			},
			Engine: lifecycle.Replacement{Service: service, Load: installServiceLoader(service), Probe: newInstallHealthProbe()},
			Do:     client.Do,
		},
		snapshot: installOutputSnapshot, context: installSignalContext,
	}
}
