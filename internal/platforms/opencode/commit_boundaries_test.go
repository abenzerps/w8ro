package opencode

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

type commitEntropyReader func([]byte) (int, error)

func (r commitEntropyReader) Read(value []byte) (int, error) { return r(value) }

func commitSource(t *testing.T, port *platformPort) sourcePrecondition {
	t.Helper()
	doc, source, err := port.readSource(context.Background())
	doc.clear()
	if err != nil {
		t.Fatal(err)
	}
	return source
}

func commitTempPath(t *testing.T, directory string) string {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(directory, ".w8ro-*"))
	if err != nil || len(paths) != 1 {
		t.Fatalf("expected one staged candidate, got %d: %v", len(paths), err)
	}
	return paths[0]
}

func TestCommitCandidatePostRenameVerificationAndErrorPriority(t *testing.T) {
	for _, selected := range configNames {
		for _, stage := range []string{"success", "same_bytes_new_inode", "wide_mode", "other_file_drift", "invalid_json", "nonregular_target", "missing_target", "missing_directory"} {
			t.Run(selected+"/"+stage, func(t *testing.T) {
				port, _, _ := fixture(t)
				path := writeFixture(t, port, selected, `{}`, 0o600)
				source := commitSource(t, port)
				candidate := []byte(`{"outside":"SENTINEL_CANDIDATE"}`)
				events := []string{}
				port.beforeCommit = func() { events = append(events, "before_commit") }
				port.beforeRename = func() {
					events = append(events, "before_rename")
					temp := commitTempPath(t, port.directory)
					info, err := os.Stat(temp)
					if err != nil || info.Mode().Perm() != 0o600 || !bytes.Equal(readFixture(t, temp), candidate) || string(readFixture(t, path)) != `{}` {
						t.Fatal("rename hook did not observe the complete private candidate and original target")
					}
				}
				err := port.commitCandidateAfterRename(context.Background(), source, candidate, func() {
					events = append(events, "after_rename")
					if !bytes.Equal(readFixture(t, path), candidate) {
						t.Fatal("publication hook ran before rename")
					}
					assertNoCommitTemp(t, port.directory)
					switch stage {
					case "same_bytes_new_inode":
						replacement := filepath.Join(port.directory, "replacement")
						if err := os.WriteFile(replacement, candidate, 0o600); err != nil {
							t.Fatal(err)
						}
						if err := os.Rename(replacement, path); err != nil {
							t.Fatal(err)
						}
					case "wide_mode":
						if err := os.Chmod(path, 0o644); err != nil {
							t.Fatal(err)
						}
					case "other_file_drift":
						writeFixture(t, port, configNames[1-source.selected], `{"foreign":"SENTINEL_CONCURRENT_CHANGE"}`, 0o600)
					case "invalid_json":
						writeFixture(t, port, selected, `{`, 0o600)
					case "nonregular_target":
						if err := os.Remove(path); err != nil {
							t.Fatal(err)
						}
						if err := os.Mkdir(path, 0o700); err != nil {
							t.Fatal(err)
						}
					case "missing_target":
						if err := os.Remove(path); err != nil {
							t.Fatal(err)
						}
					case "missing_directory":
						if err := os.Rename(port.directory, port.directory+"-moved"); err != nil {
							t.Fatal(err)
						}
					}
				})
				if !reflect.DeepEqual(events, []string{"before_commit", "before_rename", "after_rename"}) {
					t.Fatalf("hook order=%v", events)
				}
				switch stage {
				case "success", "same_bytes_new_inode":
					if err != nil {
						t.Fatal(err)
					}
				case "invalid_json", "nonregular_target", "missing_directory":
					assertCode(t, err, "opencode_apply_uncertain")
				default:
					assertCode(t, err, "opencode_apply_verification_failed")
				}
				if stage == "missing_directory" {
					assertNoCommitTemp(t, port.directory+"-moved")
				} else {
					assertNoCommitTemp(t, port.directory)
				}
				if stage == "wide_mode" || stage == "other_file_drift" {
					if !bytes.Equal(readFixture(t, path), candidate) {
						t.Fatal("verification failure rolled back the published candidate")
					}
				}
			})
		}
	}
}

func TestCommitCandidateTempIdentityAndCleanupOwnership(t *testing.T) {
	for _, stage := range []string{"missing", "mode", "hardlink", "replacement"} {
		t.Run(stage, func(t *testing.T) {
			port, _, _ := fixture(t)
			path := writeFixture(t, port, "opencode.jsonc", `{}`, 0o600)
			source := commitSource(t, port)
			var temp string
			port.beforeRename = func() {
				temp = commitTempPath(t, port.directory)
				switch stage {
				case "missing":
					if err := os.Remove(temp); err != nil {
						t.Fatal(err)
					}
				case "mode":
					if err := os.Chmod(temp, 0o644); err != nil {
						t.Fatal(err)
					}
				case "hardlink":
					if err := os.Link(temp, filepath.Join(port.directory, "user-link")); err != nil {
						t.Fatal(err)
					}
				case "replacement":
					replacement := filepath.Join(port.directory, "replacement")
					if err := os.WriteFile(replacement, []byte("SENTINEL_FOREIGN_TEMP"), 0o600); err != nil {
						t.Fatal(err)
					}
					if err := os.Rename(replacement, temp); err != nil {
						t.Fatal(err)
					}
				}
			}
			err := port.commitCandidateAfterRename(context.Background(), source, []byte(`{"new":true}`), func() { t.Fatal("invalid candidate reached rename") })
			assertCode(t, err, "opencode_apply_stale")
			if string(readFixture(t, path)) != `{}` {
				t.Fatal("temp identity failure changed the target")
			}
			if stage == "replacement" {
				if string(readFixture(t, temp)) != "SENTINEL_FOREIGN_TEMP" {
					t.Fatal("cleanup removed a different inode")
				}
			} else {
				assertNoCommitTemp(t, port.directory)
			}
		})
	}
}

func TestCommitCandidatePreCommitFailuresPreserveTargetAndCollidingTemp(t *testing.T) {
	for _, stage := range []string{"empty", "oversize", "conflict", "unsafe_directory", "entropy", "temp_collision"} {
		t.Run(stage, func(t *testing.T) {
			port, _, _ := fixture(t)
			path := writeFixture(t, port, "opencode.jsonc", `{}`, 0o600)
			if stage == "conflict" {
				writeFixture(t, port, "opencode.jsonc", `{"provider":{"w8ro.com":{}}}`, 0o600)
			}
			if stage == "unsafe_directory" {
				if err := os.Chmod(port.directory, 0o777); err != nil {
					t.Fatal(err)
				}
			}
			source := commitSource(t, port)
			original := readFixture(t, path)
			before, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			candidate := []byte(`{"new":true}`)
			want := "opencode_apply_unavailable"
			var collision string
			switch stage {
			case "empty":
				candidate, want = nil, "opencode_apply_invalid"
			case "oversize":
				candidate, want = make([]byte, maxConfigBytes+1), "opencode_apply_invalid"
			case "conflict":
				want = "opencode_apply_invalid"
			case "entropy":
				port.entropy = bytes.NewReader(nil)
			case "temp_collision":
				random := make([]byte, 16)
				port.entropy = bytes.NewReader(random)
				collision = filepath.Join(port.directory, fmtTempName(random))
				if err := os.WriteFile(collision, []byte("SENTINEL_EXISTING_TEMP"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			port.beforeRename = func() { t.Fatal("failed admission reached rename") }
			err = port.commitCandidate(context.Background(), source, candidate)
			assertCode(t, err, want)
			after, statErr := os.Stat(path)
			if statErr != nil || !os.SameFile(before, after) || !bytes.Equal(original, readFixture(t, path)) {
				t.Fatal("pre-commit failure changed target")
			}
			if stage == "entropy" && !errors.Is(err, io.EOF) {
				t.Fatal("entropy failure cause was lost")
			}
			if collision != "" {
				if string(readFixture(t, collision)) != "SENTINEL_EXISTING_TEMP" {
					t.Fatal("colliding temp was modified")
				}
			} else {
				assertNoCommitTemp(t, port.directory)
			}
		})
	}
}

func TestCommitCandidateFailureRemovesOnlyOwnedEmptyCreatedDirectories(t *testing.T) {
	for _, stage := range []string{"empty", "nonempty", "replaced"} {
		t.Run(stage, func(t *testing.T) {
			port, _, _ := fixture(t)
			source := commitSource(t, port)
			port.entropy = commitEntropyReader(func([]byte) (int, error) {
				switch stage {
				case "nonempty":
					if err := os.WriteFile(filepath.Join(port.directory, "user-file"), []byte("SENTINEL_USER_FILE"), 0o600); err != nil {
						t.Fatal(err)
					}
				case "replaced":
					if err := os.Rename(port.directory, port.directory+"-original"); err != nil {
						t.Fatal(err)
					}
					if err := os.Mkdir(port.directory, 0o700); err != nil {
						t.Fatal(err)
					}
				}
				return 0, io.ErrUnexpectedEOF
			})
			err := port.commitCandidate(context.Background(), source, []byte(`{}`))
			assertCode(t, err, "opencode_apply_unavailable")
			if !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Fatal("cleanup hid original entropy error")
			}
			_, statErr := os.Stat(port.directory)
			if stage == "empty" {
				if !os.IsNotExist(statErr) {
					t.Fatal("empty created directory was retained")
				}
				if _, err := os.Stat(filepath.Dir(port.directory)); !os.IsNotExist(err) {
					t.Fatal("cleanup did not remove created parents in reverse order")
				}
			} else if statErr != nil {
				t.Fatal("cleanup removed a nonempty or replaced directory")
			}
			if stage == "nonempty" && string(readFixture(t, filepath.Join(port.directory, "user-file"))) != "SENTINEL_USER_FILE" {
				t.Fatal("cleanup removed user content")
			}
		})
	}
}
