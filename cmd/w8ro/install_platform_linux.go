//go:build linux

package main

import (
	"context"
	"errors"
	"github.com/abenzerps/w8ro/internal/lifecycle"
	"github.com/abenzerps/w8ro/internal/localfs"
	w8runtime "github.com/abenzerps/w8ro/internal/runtime"
	"golang.org/x/sys/unix"
	"os"
	"runtime"
	"strconv"
	"time"
)

const syscallNoCTTY = unix.O_NOCTTY

func installPlatformAdmission(ctx context.Context) error {
	euid := os.Geteuid()
	return admitLinuxSystemdUser(ctx, runtime.GOARCH, euid, "/run/user/"+strconv.Itoa(euid), "/usr/bin/systemctl")
}

func admitLinuxSystemdUser(ctx context.Context, goarch string, euid int, runtimeDir, systemctlPath string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if goarch != "amd64" {
		return errors.New("unsupported platform")
	}

	if err := w8runtime.ValidateUserBus(ctx, runtimeDir, euid); err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		return &lifecycle.Error{Code: "systemd_user_unavailable"}
	}
	var st unix.Stat_t
	if unix.Stat(systemctlPath, &st) != nil || st.Uid != 0 || st.Mode&unix.S_IFMT != unix.S_IFREG || st.Mode&0022 != 0 || st.Mode&0111 == 0 {
		return &lifecycle.Error{Code: "systemd_user_unavailable"}
	}
	return nil
}

func platformBootPreparation(home string) func(context.Context, *localfs.LifecycleLease, func(lifecycle.Event)) {
	return lifecycle.NewBootLinger(home).Enable
}

func platformBootRemoval(home string) func(context.Context, *localfs.LifecycleLease, func(lifecycle.Event)) {
	return lifecycle.NewBootLinger(home).Disable
}

func platformDoctorLinger(home string) func(context.Context) bool {
	adapter := w8runtime.NewLinger(home)
	return func(ctx context.Context) bool {
		ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		if !adapter.ServiceInstalled(ctx) {
			return false
		}
		state, err := adapter.Snapshot(ctx)
		return err == nil && !state.Enabled
	}
}

func installServiceLoader(*installServiceComposition) func(context.Context) (w8runtime.StatusReport, error) {
	return nil
}
