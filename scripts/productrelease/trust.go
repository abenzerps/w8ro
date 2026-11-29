package main

import (
	"context"
	"os"
	"time"

	"github.com/abenzerps/w8ro/scripts/internal/releasetrust"
	"golang.org/x/sys/unix"
)

func trustAdmission(cfg configuration) func(int, int) error {
	return func(homeFD, rootFD int) error {
		stat := cfg.statVolume
		if stat == nil {
			stat = unix.Fstat
		}
		var home, root unix.Stat_t
		if stat(homeFD, &home) != nil || stat(rootFD, &root) != nil {
			return failure("release_root_stat_failed", nil)
		}
		if home.Dev == root.Dev {
			return failure("release_root_not_separate_volume", nil)
		}
		return nil
	}
}
func expectedPins(cfg configuration) (releasetrust.Pins, error) {
	return releasetrust.Expected(cfg.pins, cfg.compatibilityPin)
}
func checkPinRecord(cfg configuration, root *os.File) error {
	expected, err := expectedPins(cfg)
	if err != nil {
		return failure("pin_record_invalid", nil)
	}
	entry, err := releasetrust.RecordEntry(root.Name(), trustAdmission(cfg))
	if err != nil {
		return failure("pin_record_invalid", nil)
	}
	if releasetrust.Match(context.Background(), entry, expected) != nil {
		return failure("pin_record_invalid", nil)
	}
	return nil
}
func compatibilityPublic(cfg configuration, root *os.File) ([32]byte, error) {
	entry, err := releasetrust.CompatibilityEntry(root.Name(), trustAdmission(cfg))
	if err != nil {
		return [32]byte{}, failure("compatibility_key_invalid", nil)
	}
	public, err := releasetrust.CompatibilityPublic(context.Background(), entry)
	if err != nil {
		return public, failure("compatibility_key_invalid", nil)
	}
	if public != cfg.compatibilityPin {
		return public, failure("compatibility_pin_mismatch", nil)
	}
	return public, nil
}
func storePinRecord(cfg configuration, root *os.File) error {
	expected, err := expectedPins(cfg)
	if err != nil {
		return failure("pin_record_write_failed", nil)
	}
	entry, err := releasetrust.RecordEntry(root.Name(), trustAdmission(cfg))
	if err != nil {
		return failure("pin_record_write_failed", nil)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if releasetrust.Store(ctx, entry, expected) != nil {
		return failure("pin_record_write_failed", nil)
	}
	return nil
}
