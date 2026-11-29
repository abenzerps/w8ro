package hermes

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type prevalidationCountingEntropy struct {
	reader io.Reader
	reads  int
}

func (entropy *prevalidationCountingEntropy) Read(buffer []byte) (int, error) {
	entropy.reads++
	return entropy.reader.Read(buffer)
}

func assertPrevalidationErrorIsSecretFree(t *testing.T, err error, home string) {
	t.Helper()
	message := err.Error()
	for _, forbidden := range []string{home, ".hermes", "config.yaml", "config.json", "SOUL.md"} {
		if strings.Contains(message, forbidden) {
			t.Fatalf("prevalidation error leaked %q: %q", forbidden, message)
		}
	}
}

func applyPrevalidationFixture(
	t *testing.T,
	home string,
) (*Adapter, *fakePlatformKeyCoordinator, *prevalidationCountingEntropy, *int) {
	t.Helper()
	adapter := mustAdapter(t, home)
	entropy := &prevalidationCountingEntropy{
		reader: bytes.NewReader(bytes.Repeat([]byte{0x5a}, generatedKeyEntropyBytes)),
	}
	adapter.entropy = entropy
	renames := new(int)
	adapter.rename = func(oldPath, newPath string) error {
		*renames++
		return os.Rename(oldPath, newPath)
	}
	coordinator := &fakePlatformKeyCoordinator{key: mustGatewayKey(t, applyKeySentinel)}
	return adapter, coordinator, entropy, renames
}

func assertNoPrevalidationDownstreamCalls(
	t *testing.T,
	coordinator *fakePlatformKeyCoordinator,
	entropy *prevalidationCountingEntropy,
	renames *int,
) {
	t.Helper()
	if coordinator.withCalls != 0 || coordinator.generateCalls != 0 ||
		coordinator.applyCalls != 0 || coordinator.removeCalls != 0 {
		t.Fatalf("coordinator ran on prevalidation rejection: %+v", coordinator)
	}
	if entropy.reads != 0 || *renames != 0 {
		t.Fatalf(
			"key generation or rename ran on prevalidation rejection: reads=%d renames=%d",
			entropy.reads,
			*renames,
		)
	}
}

func TestPrevalidateApplyHomeCodesMatrix(t *testing.T) {
	t.Parallel()

	t.Run("fresh_missing_home_yields_home_missing", func(t *testing.T) {
		home := t.TempDir()
		adapter, coordinator, entropy, renames := applyPrevalidationFixture(t, home)
		plan := mustPlanFromCurrent(t, adapter, DesiredConnected)

		_, err := adapter.Apply(context.Background(), plan, coordinator)
		assertCode(t, err, CodeHomeMissing)
		assertPrevalidationErrorIsSecretFree(t, err, home)
		assertNoPrevalidationDownstreamCalls(t, coordinator, entropy, renames)

		if _, statErr := os.Lstat(filepath.Join(home, ".hermes")); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("prevalidation created the home directory: %v", statErr)
		}
		if _, statErr := os.Lstat(filepath.Join(home, ".w8ro")); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("prevalidation created durable state: %v", statErr)
		}
	})

	t.Run("drift_to_missing_home_with_present_source_is_stale", func(t *testing.T) {
		home := t.TempDir()
		writeHermesConfig(t, home, "config.yaml", "providers: {}\n")
		adapter, coordinator, entropy, renames := applyPrevalidationFixture(t, home)
		plan := mustPlanFromCurrent(t, adapter, DesiredConnected)

		var removeErr error
		adapter.beforePrevalidation = func() {
			removeErr = os.RemoveAll(filepath.Join(home, ".hermes"))
		}

		_, err := adapter.Apply(context.Background(), plan, coordinator)
		if removeErr != nil {
			t.Fatal(removeErr)
		}
		assertCode(t, err, CodeApplyStale)
		assertPrevalidationErrorIsSecretFree(t, err, home)
		assertNoPrevalidationDownstreamCalls(t, coordinator, entropy, renames)
	})

	t.Run("drift_to_unsafe_home_yields_home_unsafe", func(t *testing.T) {
		home := t.TempDir()
		configPath := writeHermesConfig(t, home, "config.yaml", "providers: {}\n")
		adapter, coordinator, entropy, renames := applyPrevalidationFixture(t, home)
		configDir := filepath.Join(home, ".hermes")
		plan := mustPlanFromCurrent(t, adapter, DesiredConnected)

		var chmodErr error
		adapter.beforePrevalidation = func() {
			chmodErr = os.Chmod(configDir, 0o755)
		}

		_, err := adapter.Apply(context.Background(), plan, coordinator)
		if chmodErr != nil {
			t.Fatal(chmodErr)
		}
		assertCode(t, err, CodeHomeUnsafe)
		assertPrevalidationErrorIsSecretFree(t, err, home)
		assertNoPrevalidationDownstreamCalls(t, coordinator, entropy, renames)

		raw := mustReadFile(t, configPath)
		defer clear(raw)
		if string(raw) != "providers: {}\n" {
			t.Fatalf("prevalidation rejection mutated the config: %q", raw)
		}
		info, statErr := os.Lstat(configDir)
		if statErr != nil {
			t.Fatal(statErr)
		}
		if info.Mode().Perm() != 0o755 {
			t.Fatalf("w8ro repaired the directory mode: %v", info.Mode())
		}
	})

	t.Run("drift_to_symlinked_home_yields_home_unsafe", func(t *testing.T) {
		home := t.TempDir()
		writeHermesConfig(t, home, "config.yaml", "providers: {}\n")
		adapter, coordinator, entropy, renames := applyPrevalidationFixture(t, home)
		configDir := filepath.Join(home, ".hermes")
		plan := mustPlanFromCurrent(t, adapter, DesiredConnected)

		var driftErr error
		adapter.beforePrevalidation = func() {
			moved := filepath.Join(home, ".hermes-drifted")
			if err := os.Rename(configDir, moved); err != nil {
				driftErr = err
				return
			}
			driftErr = os.Symlink(moved, configDir)
		}

		_, err := adapter.Apply(context.Background(), plan, coordinator)
		if driftErr != nil {
			t.Fatal(driftErr)
		}
		assertCode(t, err, CodeHomeUnsafe)
		assertPrevalidationErrorIsSecretFree(t, err, home)
		assertNoPrevalidationDownstreamCalls(t, coordinator, entropy, renames)
	})

	t.Run("directory_io_failure_stays_unavailable", func(t *testing.T) {
		home := t.TempDir()
		writeHermesConfig(t, home, "config.yaml", "providers: {}\n")
		adapter, coordinator, entropy, renames := applyPrevalidationFixture(t, home)
		configDir := filepath.Join(home, ".hermes")
		plan := mustPlanFromCurrent(t, adapter, DesiredConnected)

		adapter.beforePrevalidation = func() {
			adapter.lstatFn = func(path string) (os.FileInfo, error) {
				if path == configDir {
					return nil, errors.New("simulated directory stat io error")
				}
				return os.Lstat(path)
			}
		}

		_, err := adapter.Apply(context.Background(), plan, coordinator)
		assertCode(t, err, CodeApplyUnavailable)
		assertPrevalidationErrorIsSecretFree(t, err, home)
		assertNoPrevalidationDownstreamCalls(t, coordinator, entropy, renames)
	})

	for _, test := range []struct {
		name      string
		homeCode  Code
		directory string
	}{
		{"unsafe_mode_before_file_drift", CodeHomeUnsafe, "mode"},
		{"symlink_before_file_drift", CodeHomeUnsafe, "symlink"},
		{"directory_io_before_file_drift", CodeApplyUnavailable, "io"},
		{"missing_directory_before_file_drift", CodeApplyStale, "missing"},
		{"safe_directory_file_drift_is_stale", CodeApplyStale, "safe"},
	} {
		t.Run(test.name, func(t *testing.T) {
			home := t.TempDir()
			configPath := writeHermesConfig(t, home, "config.yaml", "providers: {}\n")
			adapter, coordinator, entropy, renames := applyPrevalidationFixture(t, home)
			configDir := filepath.Dir(configPath)
			plan := mustPlanFromCurrent(t, adapter, DesiredConnected)
			directoryCalls, fileCalls := 0, 0
			adapter.beforePrevalidation = func() {
				if err := os.Chmod(configPath, 0o644); err != nil {
					t.Fatal(err)
				}
				switch test.directory {
				case "mode":
					if err := os.Chmod(configDir, 0o755); err != nil {
						t.Fatal(err)
					}
				case "symlink":
					moved := configDir + "-moved"
					if err := os.Rename(configDir, moved); err != nil {
						t.Fatal(err)
					}
					if err := os.Symlink(moved, configDir); err != nil {
						t.Fatal(err)
					}
				}
				adapter.lstatFn = func(path string) (os.FileInfo, error) {
					if path == configDir {
						directoryCalls++
						if test.directory == "io" {
							return nil, os.ErrPermission
						}
						if test.directory == "missing" {
							return nil, os.ErrNotExist
						}
					} else if path == configPath {
						fileCalls++
					}
					return os.Lstat(path)
				}
			}
			_, err := adapter.Apply(context.Background(), plan, coordinator)
			assertCode(t, err, test.homeCode)
			assertPrevalidationErrorIsSecretFree(t, err, home)
			assertNoPrevalidationDownstreamCalls(t, coordinator, entropy, renames)
			if directoryCalls == 0 || test.directory != "safe" && fileCalls != 0 {
				t.Fatalf("home admission order: directory=%d file=%d", directoryCalls, fileCalls)
			}
			assertNoOwnedTempFiles(t, configDir)
			if string(mustReadFile(t, configPath)) != "providers: {}\n" {
				t.Fatal("admission mutated config")
			}
		})
	}

	t.Run("absent_remove_skips_target_directory_admission", func(t *testing.T) {
		home := t.TempDir()
		configDir := filepath.Join(home, ".hermes")
		if err := os.Mkdir(configDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(configDir, 0o755); err != nil {
			t.Fatal(err)
		}
		adapter, coordinator, entropy, renames := applyPrevalidationFixture(t, home)
		plan := mustPlanFromCurrent(t, adapter, DesiredDisconnected)
		checks := 0
		adapter.lstatFn = func(string) (os.FileInfo, error) { checks++; return nil, os.ErrPermission }
		if err := adapter.prevalidateApplySource(context.Background(), plan); err != nil || checks != 0 {
			t.Fatalf("absent remove entered target admission: %v checks=%d", err, checks)
		}
		adapter.lstatFn = nil
		result, err := adapter.Apply(context.Background(), plan, coordinator)
		if err != nil || result.PlatformKeyAction != PlatformKeyRemoved || result.Status != ApplyChanged || coordinator.removeCalls != 1 || coordinator.withCalls != 0 || coordinator.generateCalls != 0 || entropy.reads != 0 || *renames != 0 {
			t.Fatalf("absent remove exception changed: %+v %v", result, err)
		}
		entries, err := os.ReadDir(configDir)
		if err != nil || len(entries) != 0 {
			t.Fatal("absent remove mutated directory contents")
		}
		info, err := os.Stat(configDir)
		if err != nil || info.Mode().Perm() != 0o755 {
			t.Fatal("absent remove changed target directory")
		}
	})

	t.Run("unsafe_soul_is_not_relabeled_as_home_unsafe", func(t *testing.T) {
		home := t.TempDir()
		writeHermesConfig(t, home, "config.yaml", "providers: {}\n")
		soulTarget := filepath.Join(home, "soul-target.md")
		if err := os.WriteFile(soulTarget, []byte("sentinel soul"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(soulTarget, filepath.Join(home, ".hermes", "SOUL.md")); err != nil {
			t.Fatal(err)
		}

		adapter := mustAdapter(t, home)
		inspected, err := adapter.Inspect(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := adapter.Plan(inspected, DesiredConnected); err != nil {
			t.Fatalf("unsafe SOUL blocked planning: %v", err)
		}
	})
}

func TestDualWriteDirectoryValidationKeepsExistingErrorPrecedence(t *testing.T) {
	t.Parallel()

	dualFixture := func(t *testing.T) (*Adapter, *fakePlatformKeyCoordinator, string) {
		t.Helper()
		home := t.TempDir()
		writeHermesConfig(t, home, "config.yaml", "providers: {}\n")
		writeHermesConfig(t, home, "config.json", `{"providers": {}}`)
		adapter := mustAdapter(t, home)
		coordinator := &fakePlatformKeyCoordinator{key: mustGatewayKey(t, applyKeySentinel)}
		return adapter, coordinator, home
	}

	t.Run("pre_rename_missing_directory_is_unavailable", func(t *testing.T) {
		adapter, coordinator, home := dualFixture(t)
		configDir := filepath.Join(home, ".hermes")
		plan := mustPlanFromCurrent(t, adapter, DesiredConnected)
		adapter.beforeRename = func() {
			adapter.lstatFn = func(path string) (os.FileInfo, error) {
				if path == configDir {
					return nil, os.ErrNotExist
				}
				return os.Lstat(path)
			}
		}

		_, err := adapter.Apply(context.Background(), plan, coordinator)
		assertCode(t, err, CodeApplyUnavailable)
		assertPrevalidationErrorIsSecretFree(t, err, home)
		assertNoOwnedTempFiles(t, configDir)
	})

	t.Run("intermediate_missing_directory_is_partial_mutation", func(t *testing.T) {
		adapter, coordinator, home := dualFixture(t)
		configDir := filepath.Join(home, ".hermes")
		plan := mustPlanFromCurrent(t, adapter, DesiredConnected)
		adapter.intermediateCheck = func() {
			adapter.lstatFn = func(path string) (os.FileInfo, error) {
				if path == configDir {
					return nil, os.ErrNotExist
				}
				return os.Lstat(path)
			}
		}

		_, err := adapter.Apply(context.Background(), plan, coordinator)
		assertCode(t, err, CodeApplyPartialMutation)
		assertPrevalidationErrorIsSecretFree(t, err, home)
		assertNoOwnedTempFiles(t, configDir)
	})

	t.Run("intermediate_unsafe_directory_is_partial_mutation", func(t *testing.T) {
		adapter, coordinator, home := dualFixture(t)
		configDir := filepath.Join(home, ".hermes")
		plan := mustPlanFromCurrent(t, adapter, DesiredConnected)
		var chmodErr error
		adapter.intermediateCheck = func() {
			chmodErr = os.Chmod(configDir, 0o755)
		}

		_, err := adapter.Apply(context.Background(), plan, coordinator)
		if chmodErr != nil {
			t.Fatal(chmodErr)
		}
		assertCode(t, err, CodeApplyPartialMutation)
		assertPrevalidationErrorIsSecretFree(t, err, home)
	})

	t.Run("intermediate_io_failure_is_uncertain", func(t *testing.T) {
		adapter, coordinator, home := dualFixture(t)
		configDir := filepath.Join(home, ".hermes")
		plan := mustPlanFromCurrent(t, adapter, DesiredConnected)
		adapter.intermediateCheck = func() {
			adapter.lstatFn = func(path string) (os.FileInfo, error) {
				if path == configDir {
					return nil, errors.New("simulated intermediate stat io error")
				}
				return os.Lstat(path)
			}
		}

		_, err := adapter.Apply(context.Background(), plan, coordinator)
		assertCode(t, err, CodeApplyUncertain)
		assertPrevalidationErrorIsSecretFree(t, err, home)
		assertNoOwnedTempFiles(t, configDir)
	})
}

func TestApplyRemoveScenariosKeepCoordinatorOrderAndHomeRejection(t *testing.T) {
	t.Parallel()

	t.Run("absent_config_absent_key_is_noop", func(t *testing.T) {
		home := t.TempDir()
		adapter := mustAdapter(t, home)
		plan := mustPlanFromCurrent(t, adapter, DesiredDisconnected)
		coordinator := &fakePlatformKeyCoordinator{}

		result, err := adapter.Apply(context.Background(), plan, coordinator)
		if err != nil {
			t.Fatal(err)
		}
		if result != (ApplyResult{
			Status:             ApplyNoOp,
			EndpointVisibility: EndpointAbsent,
			PlatformKeyAction:  PlatformKeyUnchanged,
		}) {
			t.Fatalf("absent remove result = %+v", result)
		}
		if coordinator.removeCalls != 1 || coordinator.withCalls != 0 {
			t.Fatalf(
				"absent remove coordinator calls = remove:%d with:%d",
				coordinator.removeCalls,
				coordinator.withCalls,
			)
		}
	})

	t.Run("absent_config_present_key_removes_key", func(t *testing.T) {
		home := t.TempDir()
		adapter := mustAdapter(t, home)
		plan := mustPlanFromCurrent(t, adapter, DesiredDisconnected)
		coordinator := &fakePlatformKeyCoordinator{key: mustGatewayKey(t, applyKeySentinel)}

		result, err := adapter.Apply(context.Background(), plan, coordinator)
		if err != nil {
			t.Fatal(err)
		}
		if result.Status != ApplyChanged ||
			result.EndpointVisibility != EndpointAbsent ||
			result.PlatformKeyAction != PlatformKeyRemoved {
			t.Fatalf("absent remove with key result = %+v", result)
		}
		if coordinator.key != nil || !coordinator.deleteAfterApply {
			t.Fatalf("key not removed: key=%v deleteAfterApply=%v", coordinator.key, coordinator.deleteAfterApply)
		}
		if _, statErr := os.Lstat(filepath.Join(home, ".hermes")); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("absent remove created the home directory: %v", statErr)
		}
	})

	t.Run("present_config_unsafe_home_preserves_key", func(t *testing.T) {
		home := t.TempDir()
		configPath := writeHermesConfig(t, home, "config.yaml", "providers: {}\n")
		adapter := mustAdapter(t, home)
		configDir := filepath.Join(home, ".hermes")
		plan := mustPlanFromCurrent(t, adapter, DesiredDisconnected)
		coordinator := &fakePlatformKeyCoordinator{key: mustGatewayKey(t, applyKeySentinel)}

		var chmodErr error
		adapter.beforePrevalidation = func() {
			chmodErr = os.Chmod(configDir, 0o755)
		}

		_, err := adapter.Apply(context.Background(), plan, coordinator)
		if chmodErr != nil {
			t.Fatal(chmodErr)
		}
		assertCode(t, err, CodeHomeUnsafe)
		if coordinator.removeCalls != 0 || coordinator.withCalls != 0 {
			t.Fatalf(
				"unsafe remove reached the coordinator: remove:%d with:%d",
				coordinator.removeCalls,
				coordinator.withCalls,
			)
		}
		if coordinator.key == nil {
			t.Fatal("unsafe remove dropped the durable key")
		}
		raw := mustReadFile(t, configPath)
		defer clear(raw)
		if string(raw) != "providers: {}\n" {
			t.Fatalf("unsafe remove mutated the config: %q", raw)
		}
	})
}

func TestApplyHomeAdmissionPrecedesRealSourceDrift(t *testing.T) {
	for _, format := range []string{"yaml", "json", "dual"} {
		for _, desired := range []DesiredState{DesiredConnected, DesiredDisconnected} {
			for _, drift := range []string{"content_unsafe", "metadata_unsafe", "symlink", "non_directory", "mode_zero", "missing", "io", "content_safe", "metadata_safe"} {
				t.Run(format+"/"+string(desired)+"/"+drift, func(t *testing.T) {
					home := t.TempDir()
					adapter, coordinator, entropy, renames := applyPrevalidationFixture(t, home)
					name, raw := "config.yaml", "providers: {}\n"
					if format == "json" {
						name, raw = "config.json", `{"providers":{}}`
					}
					path := writeHermesConfig(t, home, name, raw)
					if format == "dual" {
						writeHermesConfig(t, home, "config.json", `{"providers":{}}`)
					}
					plan := mustPlanFromCurrent(t, adapter, desired)
					dir := filepath.Dir(path)
					want := CodeHomeUnsafe
					// All drift is between Plan and the actual Apply call, without phase hooks.
					switch drift {
					case "content_unsafe", "content_safe":
						changed := raw + " \n"
						if name == "config.yaml" {
							changed = raw + "# changed\n"
						}
						if err := os.WriteFile(path, []byte(changed), 0o600); err != nil {
							t.Fatal(err)
						}
						if drift == "content_unsafe" {
							if err := os.Chmod(dir, 0o755); err != nil {
								t.Fatal(err)
							}
						} else {
							want = CodeApplyStale
						}
					case "metadata_unsafe", "metadata_safe":
						if err := os.Chmod(path, 0o644); err != nil {
							t.Fatal(err)
						}
						if drift == "metadata_unsafe" {
							if err := os.Chmod(dir, 0o755); err != nil {
								t.Fatal(err)
							}
						} else {
							want = CodeApplyStale
						}
					case "symlink", "non_directory", "missing":
						moved := dir + "-moved"
						if err := os.Rename(dir, moved); err != nil {
							t.Fatal(err)
						}
						if drift == "symlink" {
							if err := os.Symlink(moved, dir); err != nil {
								t.Fatal(err)
							}
						}
						if drift == "non_directory" {
							if err := os.WriteFile(dir, []byte("SENTINEL_NOT_A_DIRECTORY"), 0o600); err != nil {
								t.Fatal(err)
							}
						}
						if drift == "missing" {
							want = CodeApplyStale
						}
					case "mode_zero":
						if err := os.Chmod(dir, 0); err != nil {
							t.Fatal(err)
						}
						t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
					case "io":
						want = CodeApplyUnavailable
					}
					configStats := 0
					adapter.lstatFn = func(p string) (os.FileInfo, error) {
						if p == dir && drift == "io" {
							return nil, errors.New("SENTINEL_DIRECTORY_IO")
						}
						if p == filepath.Join(dir, "config.yaml") || p == filepath.Join(dir, "config.json") {
							configStats++
						}
						return os.Lstat(p)
					}
					_, err := adapter.Apply(context.Background(), plan, coordinator)
					assertCode(t, err, want)
					assertPrevalidationErrorIsSecretFree(t, err, home)
					assertNoPrevalidationDownstreamCalls(t, coordinator, entropy, renames)
					if !strings.HasSuffix(drift, "_safe") && configStats != 0 {
						t.Fatalf("source accessed before home rejection: config stats=%d", configStats)
					}
					if drift == "mode_zero" {
						if err := os.Chmod(dir, 0o700); err != nil {
							t.Fatal(err)
						}
					}
					// Inspect every test-owned directory, including moved/symlink targets, for temps.
					if err := filepath.WalkDir(home, func(p string, entry os.DirEntry, err error) error {
						if err != nil {
							return err
						}
						if strings.Contains(entry.Name(), ".tmp") || strings.HasPrefix(entry.Name(), ".w8ro-") {
							t.Fatalf("temp created on early rejection: %s", p)
						}
						return nil
					}); err != nil {
						t.Fatal(err)
					}
				})
			}
		}
	}
}

func TestApplyAbsentSourceHomeAdmissionKeepsRemoveException(t *testing.T) {
	for _, state := range []string{"missing", "wide", "zero", "symlink", "non_directory"} {
		for _, desired := range []DesiredState{DesiredConnected, DesiredDisconnected} {
			t.Run(state+"/"+string(desired), func(t *testing.T) {
				home := t.TempDir()
				adapter, coordinator, entropy, renames := applyPrevalidationFixture(t, home)
				plan := mustPlanFromCurrent(t, adapter, desired)
				dir := filepath.Join(home, ".hermes")
				switch state {
				case "wide", "zero":
					if err := os.Mkdir(dir, 0o700); err != nil {
						t.Fatal(err)
					}
					mode := os.FileMode(0o755)
					if state == "zero" {
						mode = 0
					}
					if err := os.Chmod(dir, mode); err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
				case "symlink":
					target := filepath.Join(home, "target")
					if err := os.Mkdir(target, 0o700); err != nil {
						t.Fatal(err)
					}
					if err := os.Symlink(target, dir); err != nil {
						t.Fatal(err)
					}
				case "non_directory":
					if err := os.WriteFile(dir, []byte("SENTINEL_NOT_A_DIRECTORY"), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				_, err := adapter.Apply(context.Background(), plan, coordinator)
				if desired == DesiredConnected {
					want := CodeHomeUnsafe
					if state == "missing" {
						want = CodeHomeMissing
					}
					assertCode(t, err, want)
					assertNoPrevalidationDownstreamCalls(t, coordinator, entropy, renames)
				} else if state == "missing" || state == "wide" || state == "symlink" {
					// Existing discovery still applies after the target admission exception.
					if err != nil {
						t.Fatal(err)
					}
					if coordinator.removeCalls != 1 || coordinator.withCalls != 0 || entropy.reads != 0 || *renames != 0 {
						t.Fatal("absent remove changed config or generated key")
					}
				} else {
					// The exception does not promise source discovery can read a 0000 or non-directory target.
					if isCode(err, CodeHomeUnsafe) || isCode(err, CodeHomeMissing) {
						t.Fatal("absent remove incorrectly entered target admission")
					}
				}
			})
		}
	}
}
