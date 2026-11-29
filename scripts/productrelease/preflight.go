package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"github.com/abenzerps/w8ro/internal/productchannel"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/abenzerps/w8ro/internal/providers"
	"github.com/abenzerps/w8ro/scripts/internal/releasetrust"
	"golang.org/x/sys/unix"
)

type preflightOptions struct{ profiles, stable, rc, manifest string }

func parsePreflight(args []string) (preflightOptions, error) {
	var o preflightOptions
	flags := flag.NewFlagSet("preflight", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	for name, target := range map[string]*string{"profiles-dir": &o.profiles, "previous-stable": &o.stable, "previous-rc": &o.rc, "previous-manifest": &o.manifest} {
		flags.StringVar(target, name, "", "")
	}
	seen := map[string]bool{}
	for _, arg := range args {
		if strings.HasPrefix(arg, "-") {
			name, _, _ := strings.Cut(strings.TrimLeft(arg, "-"), "=")
			if seen[name] {
				return o, failure("preflight_invalid_arguments", nil)
			}
			seen[name] = true
		}
	}
	if flags.Parse(args) != nil || flags.NArg() != 0 || o.profiles == "" {
		return o, failure("preflight_invalid_arguments", nil)
	}
	for _, path := range []string{o.profiles, o.stable, o.rc, o.manifest} {
		if path != "" && !canonicalAbsolute(path) {
			return o, failure("preflight_invalid_arguments", nil)
		}
	}
	return o, nil
}

// profileFiles admits metadata only. No profile descriptor is read or hashed.
func profileFiles(path string) error {
	invalid := func() error { return failure("preflight_profiles_invalid", nil) }
	directory, err := openDirectory(path)
	if err != nil {
		return invalid()
	}
	defer func() { _ = directory.Close() }()
	if !ownedDirectory(directory, 0o700) {
		return invalid()
	}
	specs := providers.Specs()
	names, err := directory.Readdirnames(len(specs) + 1)
	if (err != nil && !errors.Is(err, io.EOF)) || len(names) != len(specs) {
		return invalid()
	}
	expected := map[string]bool{}
	for _, spec := range specs {
		expected[spec.Provider+".json"] = true
	}
	for _, name := range names {
		if !expected[name] {
			return invalid()
		}
		var before unix.Stat_t
		if unix.Fstatat(int(directory.Fd()), name, &before, unix.AT_SYMLINK_NOFOLLOW) != nil || !safeRegular(before, 0o600) || before.Size <= 0 || before.Size > 4096 {
			return invalid()
		}
		fd, err := unix.Openat(int(directory.Fd()), name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
		if err != nil {
			return invalid()
		}
		var opened unix.Stat_t
		statErr := unix.Fstat(fd, &opened)
		_ = unix.Close(fd)
		if statErr != nil || !safeRegular(opened, 0o600) || opened.Size <= 0 || opened.Size > 4096 || before.Dev != opened.Dev || before.Ino != opened.Ino {
			return invalid()
		}
	}
	return nil
}

func preflightManifest(path string, now time.Time, pin [32]byte) (int64, error) {
	raw, exists, err := readPublicManifestInput(path, 4096)
	if err != nil || !exists {
		return 0, failure("preflight_previous_invalid", nil)
	}
	if dto, ok := releasetrust.VerifyManifestV3(raw, pin); ok && !time.Unix(dto.IssuedAtUnix, 0).After(now.Add(300*time.Second)) {
		return dto.ExpiresAtUnix, nil
	}
	return 0, failure("preflight_previous_invalid", nil)
}
func readPublicManifestInput(path string, limit int64) ([]byte, bool, error) {
	dir, err := openDirectory(filepath.Dir(path))
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = dir.Close() }()
	fd, err := unix.Openat(int(dir.Fd()), filepath.Base(path), unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, false, err
	}
	file := os.NewFile(uintptr(fd), path)
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > limit {
		return nil, false, failure("preflight_previous_invalid", nil)
	}
	raw, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil || int64(len(raw)) > limit {
		return nil, false, failure("preflight_previous_invalid", nil)
	}
	return raw, true, nil
}

func preflight(cfg configuration, o preflightOptions, output io.Writer) error {
	failed, writeFailed := false, false
	line := func(name, result string) {
		if _, err := io.WriteString(output, name+" "+result+"\n"); err != nil {
			writeFailed = true
		}
	}
	check := func(name string, err error) {
		if err == nil {
			line(name, "OK")
			return
		}
		failed = true
		code := "preflight_failed"
		var safe *operationError
		if errors.As(err, &safe) {
			code = safe.code
		}
		line(name, "FAIL "+code)
	}
	now := cfg.now()
	root, err := keyRoot(cfg)
	check("release_root", err)
	if err != nil {
		for _, name := range []string{"primary_key", "pin_record", "compatibility_key"} {
			line(name, "SKIP")
		}
	} else {
		defer func() { _ = root.Close() }()
		primary, keyErr := readPrimary(cfg)
		if keyErr == nil && (len(cfg.pins) != 2 || !bytes.Equal(primary[32:], cfg.pins[0][:])) {
			keyErr = failure("primary_pin_mismatch", nil)
		}
		clear(primary)
		check("primary_key", keyErr)
		check("pin_record", checkPinRecord(cfg, root))
		_, keyErr = compatibilityPublic(cfg, root)
		check("compatibility_key", keyErr)
	}
	check("profiles", profileFiles(o.profiles))
	for _, previous := range []struct{ name, path, channel string }{{"previous_stable", o.stable, "stable"}, {"previous_rc", o.rc, "rc"}, {"previous_manifest", o.manifest, ""}} {
		if previous.path == "" {
			line(previous.name, "SKIP")
			continue
		}
		var expires int64
		var err error
		if previous.channel == "" {
			expires, err = preflightManifest(previous.path, now, cfg.compatibilityPin)
		} else {
			// previousChannel already authenticates expired history at its signed issue time.
			var raw []byte
			raw, _, err = readPublicManifestInput(previous.path, 16384)
			if err == nil {
				// Authenticate exactly the bounded snapshot whose expiry is reported.
				expires, err = preflightChannelExpiry(raw, previous.channel, now, cfg.pins)
			}
		}
		if err != nil {
			check(previous.name, failure("preflight_previous_invalid", nil))
			continue
		}
		remaining := time.Unix(expires, 0).Sub(now)
		if remaining <= 0 {
			check(previous.name, failure("preflight_previous_expired", nil))
			continue
		}
		days := int64(remaining / (24 * time.Hour))
		if remaining%(24*time.Hour) != 0 {
			days++
		}
		status := "OK"
		if remaining <= 16*24*time.Hour {
			status = "DUE"
		}
		line(previous.name, status+" remaining_days="+strconv.FormatInt(days, 10))
	}
	if writeFailed {
		return failure("preflight_output_failed", nil)
	}
	if failed {
		return failure("preflight_failed", nil)
	}
	return nil
}

func preflightChannelExpiry(raw []byte, channel string, now time.Time, pins [][32]byte) (int64, error) {
	verified, reason := productchannel.Verify(raw, channel, productchannel.Floor{}, now, pins)
	if reason == productchannel.Expired {
		var stamp struct {
			Issued int64 `json:"issued"`
		}
		if json.Unmarshal(raw, &stamp) != nil {
			return 0, failure("preflight_previous_invalid", nil)
		}
		verified, reason = productchannel.Verify(raw, channel, productchannel.Floor{}, time.Unix(stamp.Issued, 0), pins)
	}
	if reason != "" {
		return 0, failure("preflight_previous_invalid", nil)
	}
	var stamp struct {
		Expires int64 `json:"expires"`
	}
	if json.Unmarshal(verified.Canonical(), &stamp) != nil {
		return 0, failure("preflight_previous_invalid", nil)
	}
	return stamp.Expires, nil
}
