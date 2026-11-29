package main

import (
	"context"
	"io"
	"os"
	"runtime"

	"github.com/abenzerps/w8ro/internal/lifecycle"
	w8runtime "github.com/abenzerps/w8ro/internal/runtime"
	"github.com/abenzerps/w8ro/internal/tui"
	"github.com/abenzerps/w8ro/internal/version"
	"golang.org/x/sys/unix"
)

func productionInstallComposition() installComposition {
	// Construction is inert: no service manager, profile or health access.
	home := os.Getenv("HOME")
	source, _ := os.Executable()
	directory, _ := os.Getwd()
	zdotdir, zdotdirSet := os.LookupEnv("ZDOTDIR")
	service := &installServiceComposition{}
	return installComposition{
		installer: lifecycle.Installer{Home: home, Source: source, UID: os.Geteuid(), Platform: runtime.GOOS + "/" + runtime.GOARCH,
			PathEnvironment:   lifecycle.PathEnvironment{Shell: os.Getenv("SHELL"), ZDOTDIR: zdotdir, ZDOTDIRSet: zdotdirSet, ConfigHome: os.Getenv("XDG_CONFIG_HOME"), Path: os.Getenv("PATH"), Directory: directory},
			Candidate:         lifecycle.Identity{Version: version.Product(), Revision: version.Revision()},
			PlatformAdmission: installPlatformAdmission,
			PrepareBoot:       platformBootPreparation(home),
			Admission: func(ctx context.Context) error {
				code, ok := productionRuntimePreparation().admit(ctx)
				if !ok {
					return &lifecycle.Error{Code: code}
				}
				return nil
			},
			Service: service, Load: installServiceLoader(service), Probe: newInstallHealthProbe(),
		},
		eligibility: installTUIEligible, snapshot: installOutputSnapshot, launch: runProductionTUI, context: installSignalContext,
	}
}

type installServiceComposition struct {
	adapter *w8runtime.Adapter
	command w8runtime.CommandPort
}

func (service *installServiceComposition) get() (*w8runtime.Adapter, error) {
	if service.adapter == nil {
		adapter, err := w8runtime.New(service.commandPort())
		if err != nil {
			return nil, err
		}
		service.adapter = adapter
	}
	return service.adapter, nil
}
func (service *installServiceComposition) AdmitBinary(ctx context.Context) error {
	adapter, err := service.get()
	if err != nil {
		return err
	}
	return adapter.AdmitBinary(ctx)
}
func (service *installServiceComposition) Status(ctx context.Context) (w8runtime.StatusReport, error) {
	adapter, err := service.get()
	if err != nil {
		return w8runtime.StatusReport{}, err
	}
	return adapter.Status(ctx)
}
func (service *installServiceComposition) Install(ctx context.Context) (w8runtime.Result, error) {
	adapter, err := service.get()
	if err != nil {
		return w8runtime.Result{}, err
	}
	return adapter.Install(ctx)
}
func (service *installServiceComposition) Start(ctx context.Context) (w8runtime.Result, error) {
	adapter, err := service.get()
	if err != nil {
		return w8runtime.Result{}, err
	}
	return adapter.Start(ctx)
}
func (service *installServiceComposition) Stop(ctx context.Context) (w8runtime.Result, error) {
	adapter, err := service.get()
	if err != nil {
		return w8runtime.Result{}, err
	}
	return adapter.Stop(ctx)
}
func (service *installServiceComposition) Restart(ctx context.Context) (w8runtime.Result, error) {
	adapter, err := service.get()
	if err != nil {
		return w8runtime.Result{}, err
	}
	return adapter.Restart(ctx)
}

func installOutputSnapshot(output io.Writer) tui.OutputSnapshot {
	snapshot := tui.OutputSnapshot{Environ: os.Environ()}
	if file, ok := output.(*os.File); ok && isTerminalFile(file) {
		snapshot.StdoutTTY = true
		if size, err := unix.IoctlGetWinsize(int(file.Fd()), unix.TIOCGWINSZ); err == nil {
			snapshot.Width = int(size.Col)
		}
	}
	return snapshot
}

func installTUIEligible(input io.Reader, output io.Writer) bool {
	in, ok := input.(*os.File)
	if !ok || !isTerminalFile(in) {
		return false
	}
	out, ok := output.(*os.File)
	if !ok || !isTerminalFile(out) {
		return false
	}
	group, err := unix.IoctlGetInt(int(in.Fd()), unix.TIOCGPGRP)
	if err != nil || group != unix.Getpgrp() {
		return false
	}
	tty, err := os.OpenFile("/dev/tty", os.O_RDWR|syscallNoCTTY, 0)
	if err != nil {
		return false
	}
	return tty.Close() == nil
}

func (service *installServiceComposition) commandPort() w8runtime.CommandPort {
	if service.command != nil {
		return service.command
	}
	return w8runtime.NewExecCommandPort()
}
