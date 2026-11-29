package update

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/config"
	"github.com/abenzerps/w8ro/internal/localfs"
	"golang.org/x/sys/unix"
)

const disabledBackgroundSettings = "{\n  \"schema_version\": 1,\n  \"background_checks\": false\n}\n"
const enabledBackgroundSettings = "{\n  \"schema_version\": 1,\n  \"background_checks\": true\n}\n"

func writeBackgroundSettings(t *testing.T, home, raw string) string {
	t.Helper()
	root := filepath.Join(home, config.StateDirName)
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(root, config.UpdateSettingsFileName)
	if err := os.WriteFile(target, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	return target
}

func TestUpdateBackgroundChecksDefaultTransitionsAndIdempotence(t *testing.T) {
	home := noticeHome(t)
	before := pendingDisk(t, home)
	enabled, err := ReadBackgroundChecks(context.Background(), home)
	if err != nil || !enabled || !reflect.DeepEqual(before, pendingDisk(t, home)) {
		t.Fatalf("missing setting = %t/%v or read created files", enabled, err)
	}
	for _, want := range []bool{false, false, true, true, false} {
		if err := SetBackgroundChecks(context.Background(), home, want); err != nil {
			t.Fatal(err)
		}
		enabled, err = ReadBackgroundChecks(context.Background(), home)
		if err != nil || enabled != want {
			t.Fatalf("setting = %t/%v, want %t", enabled, err, want)
		}
		target := filepath.Join(home, config.StateDirName, config.UpdateSettingsFileName)
		original, err := os.Stat(target)
		if err != nil || original.Mode().Perm() != 0o600 {
			t.Fatalf("target = %v/%v", original, err)
		}
		if err := SetBackgroundChecks(context.Background(), home, want); err != nil {
			t.Fatal(err)
		}
		after, err := os.Stat(target)
		if err != nil || !os.SameFile(original, after) || !original.ModTime().Equal(after.ModTime()) {
			t.Fatal("idempotent write replaced or touched the setting", err)
		}
		raw, err := os.ReadFile(target)
		golden := disabledBackgroundSettings
		if want {
			golden = enabledBackgroundSettings
		}
		if err != nil || string(raw) != golden {
			t.Fatalf("setting bytes = %q/%v", raw, err)
		}
	}
	root := filepath.Join(home, config.StateDirName)
	info, err := os.Stat(root)
	if err != nil || info.Mode().Perm() != 0o700 {
		t.Fatal("root mode", info, err)
	}
	if _, err := os.Lstat(filepath.Join(root, config.StateFileName)); !os.IsNotExist(err) {
		t.Fatal("setting command touched credential state", err)
	}
}

func TestUpdateBackgroundChecksNormalizeHomeForReadsWritesAndGateway(t *testing.T) {
	for _, suffix := range []string{"/", "//", "/.", "/unused/.."} {
		t.Run(suffix, func(t *testing.T) {
			home := noticeHome(t)
			noticeRoot(t, home)
			alias := home + suffix
			if enabled, err := ReadBackgroundChecks(context.Background(), alias); err != nil || !enabled {
				t.Fatalf("normalized default = %t/%v", enabled, err)
			}
			requests := 0
			updater := &Updater{Home: alias, Version: "v1.4.2", Now: func() time.Time { return noticeNow }, Do: func(*http.Request) (*http.Response, error) {
				requests++
				return nil, errors.New("SENTINEL_CHANNEL_UNAVAILABLE")
			}}
			if next := updater.RefreshChannel(context.Background()); next != NotificationInterval || requests != 1 {
				t.Fatalf("normalized gateway = %v/%d", next, requests)
			}
			for _, want := range []bool{false, true} {
				if err := SetBackgroundChecks(context.Background(), alias, want); err != nil {
					t.Fatalf("normalized write = %v", err)
				}
				if enabled, err := ReadBackgroundChecks(context.Background(), home); err != nil || enabled != want {
					t.Fatalf("canonical read = %t/%v, want %t", enabled, err, want)
				}
				if enabled, err := ReadBackgroundChecks(context.Background(), alias); err != nil || enabled != want {
					t.Fatalf("normalized read = %t/%v, want %t", enabled, err, want)
				}
			}
		})
	}
}

func TestUpdateBackgroundChecksRejectInvalidHomeWithClosedCodes(t *testing.T) {
	home := noticeHome(t)
	for _, invalid := range []string{"", " \t\n", "relative/home", home + "\x00SENTINEL_INVALID"} {
		for _, writing := range []bool{false, true} {
			var err error
			if writing {
				err = SetBackgroundChecks(context.Background(), invalid, false)
			} else {
				var enabled bool
				enabled, err = ReadBackgroundChecks(context.Background(), invalid)
				if enabled {
					t.Fatal("invalid home failed open")
				}
			}
			var classified *Error
			if !errors.As(err, &classified) || ErrorCode(err) != "permission_denied" {
				t.Fatalf("invalid home write=%t: %q => %v", writing, invalid, err)
			}
			if strings.ContainsRune(invalid, 0) {
				var cause *localfs.Error
				if !errors.As(err, &cause) || cause.Code() != localfs.CodeInvalidArgument {
					t.Fatalf("entry error cause lost: %v", err)
				}
			}
		}
	}
	if _, err := os.Lstat(filepath.Join(home, config.StateDirName)); !os.IsNotExist(err) {
		t.Fatal("invalid home created settings", err)
	}
}

func TestUpdateBackgroundChecksStrictDecodeAndExplicitReset(t *testing.T) {
	for name, raw := range map[string]string{
		"empty": "", "truncated": "{", "root null": "null\n",
		"missing schema": "{\n  \"background_checks\": false\n}\n",
		"missing flag":   "{\n  \"schema_version\": 1\n}\n",
		"null flag":      strings.Replace(disabledBackgroundSettings, "false", "null", 1),
		"string flag":    strings.Replace(disabledBackgroundSettings, "false", `"false"`, 1),
		"foreign schema": strings.Replace(disabledBackgroundSettings, ": 1", ": 2", 1),
		"null schema":    strings.Replace(disabledBackgroundSettings, ": 1", ": null", 1),
		"float schema":   strings.Replace(disabledBackgroundSettings, ": 1", ": 1.0", 1),
		"duplicate":      "{\n  \"schema_version\": 1,\n  \"background_checks\": false,\n  \"background_checks\": true\n}\n",
		"unknown":        strings.Replace(disabledBackgroundSettings, "false", "false,\n  \"extra\": true", 1),
		"trailing":       disabledBackgroundSettings + "{}",
		"noncanonical":   `{"schema_version":1,"background_checks":false}`,
		"oversize":       strings.Repeat("S", backgroundSettingsLimit+1),
	} {
		t.Run(name, func(t *testing.T) {
			for _, want := range []bool{true, false} {
				home := noticeHome(t)
				writeBackgroundSettings(t, home, raw)
				before := pendingDisk(t, home)
				if enabled, err := ReadBackgroundChecks(context.Background(), home); enabled || ErrorCode(err) != "update_settings_invalid" {
					t.Fatalf("invalid setting = %t/%v", enabled, err)
				}
				if !reflect.DeepEqual(before, pendingDisk(t, home)) {
					t.Fatal("read repaired invalid setting")
				}
				if err := SetBackgroundChecks(context.Background(), home, want); err != nil {
					t.Fatalf("explicit reset = %v", err)
				}
				if enabled, err := ReadBackgroundChecks(context.Background(), home); err != nil || enabled != want {
					t.Fatalf("reset setting = %t/%v, want %t", enabled, err, want)
				}
			}
		})
	}
}

func TestUpdateBackgroundChecksRejectUnsafePathsWithoutRepair(t *testing.T) {
	for _, name := range []string{"target mode", "target symlink", "target hardlink", "target directory", "target fifo", "root mode", "root symlink", "lock symlink"} {
		t.Run(name, func(t *testing.T) {
			home := noticeHome(t)
			target := writeBackgroundSettings(t, home, disabledBackgroundSettings)
			root := filepath.Dir(target)
			lock := filepath.Join(root, config.MutationLockFileName)
			if err := os.WriteFile(lock, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			switch name {
			case "target mode":
				if err := os.Chmod(target, 0o644); err != nil {
					t.Fatal(err)
				}
			case "target symlink", "target hardlink":
				other := filepath.Join(home, "SENTINEL_OTHER")
				if err := os.Rename(target, other); err != nil {
					t.Fatal(err)
				}
				link := os.Symlink
				if name == "target hardlink" {
					link = os.Link
				}
				if err := link(other, target); err != nil {
					t.Fatal(err)
				}
			case "target directory", "target fifo":
				if err := os.Remove(target); err != nil {
					t.Fatal(err)
				}
				if name == "target fifo" {
					if err := unix.Mkfifo(target, 0o600); err != nil {
						t.Fatal(err)
					}
				} else if err := os.Mkdir(target, 0o700); err != nil {
					t.Fatal(err)
				}
			case "root mode":
				if err := os.Chmod(root, 0o755); err != nil {
					t.Fatal(err)
				}
			case "root symlink":
				other := filepath.Join(home, "SENTINEL_ROOT")
				if err := os.Rename(root, other); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(other, root); err != nil {
					t.Fatal(err)
				}
			case "lock symlink":
				if err := os.Remove(lock); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(target, lock); err != nil {
					t.Fatal(err)
				}
			}
			before := pendingDisk(t, home)
			if name != "lock symlink" {
				if enabled, err := ReadBackgroundChecks(context.Background(), home); enabled || ErrorCode(err) != "permission_denied" {
					t.Fatalf("unsafe read = %t/%v", enabled, err)
				}
			}
			if err := SetBackgroundChecks(context.Background(), home, true); ErrorCode(err) != "permission_denied" {
				t.Fatalf("unsafe write = %v", err)
			}
			if !reflect.DeepEqual(before, pendingDisk(t, home)) {
				t.Fatal("unsafe setting was repaired or changed")
			}
		})
	}
}

func TestUpdateBackgroundChecksCancellationAndLockWait(t *testing.T) {
	home := noticeHome(t)
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := SetBackgroundChecks(canceled, home, false); ErrorCode(err) != "interrupted" || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled write = %v", err)
	}
	if _, err := os.Lstat(filepath.Join(home, config.StateDirName)); !os.IsNotExist(err) {
		t.Fatal("canceled write created root", err)
	}
	writeBackgroundSettings(t, home, enabledBackgroundSettings)
	entry, err := stateEntry(home, config.UpdateSettingsFileName)
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	lease, err := entry.AcquireExclusive(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	started := make(chan struct{})
	done := make(chan error, 1)
	waiting, stopWaiting := context.WithCancel(ctx)
	go func() { close(started); done <- SetBackgroundChecks(waiting, home, false) }()
	<-started
	stopWaiting()
	if err := <-done; ErrorCode(err) != "interrupted" || !errors.Is(err, context.Canceled) {
		t.Fatalf("lock wait cancellation = %v", err)
	}
	if enabled, err := ReadBackgroundChecks(ctx, home); err != nil || !enabled {
		t.Fatalf("canceled writer changed setting = %t/%v", enabled, err)
	}
}

func TestUpdateBackgroundChecksSuppressStampWritesAndRequests(t *testing.T) {
	for name, raw := range map[string]string{"off": disabledBackgroundSettings, "invalid": "SENTINEL_INVALID", "foreign schema": strings.Replace(enabledBackgroundSettings, ": 1", ": 2", 1), "unsafe": enabledBackgroundSettings} {
		for _, stamp := range []string{"missing", "future", "corrupt"} {
			t.Run(name+"/"+stamp, func(t *testing.T) {
				home := noticeHome(t)
				target := writeBackgroundSettings(t, home, raw)
				if name == "unsafe" {
					if err := os.Chmod(target, 0o644); err != nil {
						t.Fatal(err)
					}
				}
				stampPath := filepath.Join(filepath.Dir(target), config.ChannelCheckFileName)
				if stamp != "missing" {
					value := []byte("SENTINEL_CORRUPT")
					if stamp == "future" {
						value, _ = encodeCheckStamp(Channel(), noticeNow.Add(time.Hour))
					}
					if err := os.WriteFile(stampPath, value, 0o600); err != nil {
						t.Fatal(err)
					}
				}
				before := pendingDisk(t, home)
				updater := &Updater{Home: home, Version: "v1.4.2", Now: func() time.Time { return noticeNow }, Do: func(*http.Request) (*http.Response, error) {
					t.Error("disabled check contacted channel")
					return nil, errors.New("SENTINEL_NETWORK")
				}}
				if next := updater.RefreshChannel(context.Background()); next != NotificationInterval {
					t.Fatal(next)
				}
				if !reflect.DeepEqual(before, pendingDisk(t, home)) {
					t.Fatal("disabled check changed disk, including stamp")
				}
			})
		}
	}
}

func TestUpdateBackgroundChecksDisableWinsBeforeStampAdmission(t *testing.T) {
	home := noticeHome(t)
	writeBackgroundSettings(t, home, enabledBackgroundSettings)
	entry, err := stateEntry(home, config.UpdateSettingsFileName)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	lease, err := entry.AcquireExclusive(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	observed := make(chan struct{})
	done := make(chan struct{})
	updater := &Updater{Home: home, Version: "v1.4.2", Now: func() time.Time { close(observed); return noticeNow }, Do: func(*http.Request) (*http.Response, error) {
		t.Error("request admitted after disable")
		return nil, errors.New("SENTINEL_NETWORK")
	}}
	go func() { updater.RefreshChannel(ctx); close(done) }()
	select {
	case <-observed:
	case <-ctx.Done():
		t.Fatal("gateway did not observe initial enabled value")
	}
	if err := lease.Replace(ctx, []byte(disabledBackgroundSettings)); err != nil {
		t.Fatal(err)
	}
	if err := lease.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("gateway failed to finish")
	}
	if _, err := os.Lstat(filepath.Join(home, config.StateDirName, config.ChannelCheckFileName)); !os.IsNotExist(err) {
		t.Fatal("stamp admitted after disable", err)
	}
}

func TestUpdateBackgroundChecksAlreadyAdmittedRequestCanFinish(t *testing.T) {
	home := noticeHome(t)
	writeBackgroundSettings(t, home, enabledBackgroundSettings)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	started, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	updater := &Updater{Home: home, Version: "v1.4.2", Now: func() time.Time { return noticeNow }, Do: func(request *http.Request) (*http.Response, error) {
		close(started)
		select {
		case <-release:
		case <-request.Context().Done():
		}
		return nil, errors.New("SENTINEL_CHANNEL_UNAVAILABLE")
	}}
	go func() { updater.RefreshChannel(ctx); close(done) }()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("gateway request not admitted")
	}
	if err := SetBackgroundChecks(ctx, home, false); err != nil {
		t.Fatal("network held state lock", err)
	}
	before := pendingDisk(t, home)
	close(release)
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("admitted request failed to finish")
	}
	updater.RefreshChannel(ctx)
	if !reflect.DeepEqual(before, pendingDisk(t, home)) {
		t.Fatal("next disabled turn changed stamp")
	}
}

func TestUpdateBackgroundChecksConcurrentWriters(t *testing.T) {
	home := noticeHome(t)
	writeBackgroundSettings(t, home, enabledBackgroundSettings)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	done := make(chan error, 8)
	for index := range 8 {
		go func() { done <- SetBackgroundChecks(ctx, home, index%2 == 0) }()
	}
	for range 8 {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	raw, err := os.ReadFile(filepath.Join(home, config.StateDirName, config.UpdateSettingsFileName))
	if err != nil || (!bytes.Equal(raw, []byte(enabledBackgroundSettings)) && !bytes.Equal(raw, []byte(disabledBackgroundSettings))) {
		t.Fatalf("torn concurrent value = %q/%v", raw, err)
	}
	if err := SetBackgroundChecks(ctx, home, false); err != nil {
		t.Fatal(err)
	}
	if enabled, err := ReadBackgroundChecks(ctx, home); enabled || err != nil {
		t.Fatal("last writer did not win", enabled, err)
	}
}

func TestUpdateBackgroundChecksReenablePreservesDailyStamp(t *testing.T) {
	home := noticeHome(t)
	writeBackgroundSettings(t, home, enabledBackgroundSettings)
	now := noticeNow
	requests := 0
	updater := &Updater{Home: home, Version: "v1.4.2", Now: func() time.Time { return now }, Do: func(*http.Request) (*http.Response, error) {
		requests++
		return nil, errors.New("SENTINEL_CHANNEL_UNAVAILABLE")
	}}
	updater.RefreshChannel(context.Background())
	stampPath := filepath.Join(home, config.StateDirName, config.ChannelCheckFileName)
	before, err := os.ReadFile(stampPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := SetBackgroundChecks(context.Background(), home, false); err != nil {
		t.Fatal(err)
	}
	now = now.Add(12 * time.Hour)
	updater.RefreshChannel(context.Background())
	if err := SetBackgroundChecks(context.Background(), home, true); err != nil {
		t.Fatal(err)
	}
	if next := updater.RefreshChannel(context.Background()); next != 12*time.Hour {
		t.Fatal("daily interval reset", next)
	}
	after, err := os.ReadFile(stampPath)
	if err != nil || requests != 1 || !bytes.Equal(before, after) {
		t.Fatal("reenable changed prior stamp or issued early request", requests, err)
	}
}

func FuzzBackgroundUpdateSettings(f *testing.F) {
	for _, raw := range []string{enabledBackgroundSettings, disabledBackgroundSettings, "null", "{}", "{\"schema_version\":1,\"background_checks\":null}", strings.Repeat("S", 257)} {
		f.Add([]byte(raw))
	}
	f.Fuzz(func(t *testing.T, raw []byte) {
		enabled, err := decodeBackgroundSettings(raw)
		if err != nil {
			if enabled {
				t.Fatal("invalid input failed open")
			}
			return
		}
		want := disabledBackgroundSettings
		if enabled {
			want = enabledBackgroundSettings
		}
		if string(raw) != want {
			t.Fatal("accepted a foreign document")
		}
	})
}
