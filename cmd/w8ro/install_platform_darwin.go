//go:build darwin

package main

import (
	"context"
	"errors"
	"github.com/abenzerps/w8ro/internal/lifecycle"
	"github.com/abenzerps/w8ro/internal/localfs"
	w8runtime "github.com/abenzerps/w8ro/internal/runtime"
	"golang.org/x/sys/unix"
	"runtime"
	"strconv"
	"strings"
)

const syscallNoCTTY = unix.O_NOCTTY

func installPlatformAdmission(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if runtime.GOARCH != "arm64" {
		return errors.New("unsupported platform")
	}
	product, err := unix.Sysctl("kern.osproductversion")
	if err != nil || !installMacOSVersion(product) {
		return errors.New("unsupported platform")
	}
	return nil
}

func installMacOSVersion(value string) bool {
	parts := strings.Split(value, ".")
	if len(parts) < 2 || len(parts) > 3 {
		return false
	}
	for _, part := range parts {
		if part == "" {
			return false
		}
		for _, c := range part {
			if c < '0' || c > '9' {
				return false
			}
		}
	}
	major, err := strconv.Atoi(parts[0])
	return err == nil && major >= 13
}

func platformBootPreparation(string) func(context.Context, *localfs.LifecycleLease, func(lifecycle.Event)) {
	return nil
}
func platformBootRemoval(string) func(context.Context, *localfs.LifecycleLease, func(lifecycle.Event)) {
	return nil
}
func platformDoctorLinger(string) func(context.Context) bool { return nil }

func installServiceLoader(service *installServiceComposition) func(context.Context) (w8runtime.StatusReport, error) {
	return func(ctx context.Context) (w8runtime.StatusReport, error) {
		adapter, err := service.get()
		if err != nil {
			return w8runtime.StatusReport{}, err
		}
		return adapter.Load(ctx)
	}
}
