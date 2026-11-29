package lifecycle

import (
	"context"
	"errors"
	w8runtime "github.com/abenzerps/w8ro/internal/runtime"
	"time"
)

func (installer *Installer) preflightService(ctx context.Context) (w8runtime.StatusReport, Health, error) {
	status, err := installer.Service.Status(ctx)
	if err != nil {
		if errors.Is(ctx.Err(), context.Canceled) {
			return status, Health{}, ctx.Err()
		}
		return status, Health{}, &Error{Code: "service_failed", Cause: err}
	}
	health := installer.Probe(ctx)
	if err := ctx.Err(); err != nil {
		if errors.Is(err, context.Canceled) {
			return status, health, err
		}
		return status, health, failure("service_failed")
	}
	if status.Lifecycle != w8runtime.StatusInstalledLoadedRunning && !health.Refused {
		return status, health, failure("foreign_gateway")
	}
	if status.Lifecycle == w8runtime.StatusInstalledLoadedRunning && !health.Valid && !health.Refused {
		return status, health, failure("service_failed")
	}
	return status, health, nil
}

func (installer *Installer) converge(ctx context.Context, prior w8runtime.StatusReport, health Health) error {
	started := prior.Lifecycle != w8runtime.StatusInstalledLoadedRunning
	if err := installer.Service.AdmitBinary(ctx); err != nil {
		return err
	}
	switch prior.Lifecycle {
	case w8runtime.StatusNotInstalled:
		if _, err := installer.Service.Install(ctx); err != nil {
			return err
		}
	case w8runtime.StatusInstalledLoadedRunning:
		if health.Valid && health.Identity != installer.Candidate {
			started = true
			if _, err := installer.Service.Restart(ctx); err != nil {
				return err
			}
		} else if installer.Platform == "linux/amd64" {
			// Start's already-running path proves MainPID/NRestarts stability
			// without changing enablement or sending a start to a steady unit.
			if _, err := installer.Service.Start(ctx); err != nil {
				return err
			}
		}
	case w8runtime.StatusInstalledLoadedNotRunning, w8runtime.StatusInstalledNotLoaded:
	default:
		return failure("service_failed")
	}
	if prior.Lifecycle != w8runtime.StatusInstalledLoadedRunning {
		if _, err := installer.Service.Start(ctx); err != nil {
			return err
		}
	}
	for {
		status, err := installer.Service.Status(ctx)
		if err != nil {
			return err
		}
		if status.Lifecycle != w8runtime.StatusInstalledLoadedRunning {
			return failure("service_failed")
		}
		health = installer.Probe(ctx)
		if health.Valid && health.Ready && health.Serving {
			if health.Identity != installer.Candidate {
				return failure("service_failed")
			}
			break
		}
		if !health.Refused && (!health.Valid || !health.Starting) {
			return failure("service_failed")
		}
		if err := installer.Wait(ctx, 250*time.Millisecond); err != nil {
			return err
		}
	}
	if installer.Platform == "darwin/arm64" {
		if err := installer.Wait(ctx, time.Second); err != nil {
			return err
		}
	}
	final, err := installer.Service.Status(ctx)
	if err != nil {
		return err
	}
	if final.Lifecycle != w8runtime.StatusInstalledLoadedRunning {
		return failure("service_failed")
	}
	if installer.Platform == "linux/amd64" && prior.Lifecycle != w8runtime.StatusNotInstalled && final.Enablement != prior.Enablement {
		return failure("service_failed")
	}
	if installer.Platform == "linux/amd64" && prior.Lifecycle == w8runtime.StatusNotInstalled && final.Enablement != w8runtime.EnablementEnabled {
		return failure("service_failed")
	}
	health = installer.Probe(ctx)
	if !health.Valid || !health.Ready || !health.Serving || health.Identity != installer.Candidate {
		return failure("service_failed")
	}
	text := "Background service running (http://127.0.0.1:8765)"
	if started {
		text = "Started background service (http://127.0.0.1:8765)"
	}
	installer.emit("done", text)
	return ctx.Err()
}
