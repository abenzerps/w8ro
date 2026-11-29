package main

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/productchannel"
	"github.com/abenzerps/w8ro/internal/providers"
	"github.com/abenzerps/w8ro/internal/providers/googlegemini/clientpresentationtrust"
	"github.com/abenzerps/w8ro/scripts/internal/releasetrust"
	"golang.org/x/sys/unix"
)

func TestVerifyBackupRequiresAllThreeProofsBeforeRecordWrite(t *testing.T) {
	t.Parallel()
	for _, condition := range []string{"create", "update", "primary", "backup", "compatibility", "missing compatibility", "unsafe compatibility", "unsafe record"} {
		t.Run(condition, func(t *testing.T) {
			t.Parallel()
			cfg, tty, home := testConfiguration(t)
			createTestKey(t, cfg)
			*tty = terminalHarness{}
			root := filepath.Join(home, ".w8ro-release")
			record := filepath.Join(root, releasetrust.RecordName)
			old := []byte("OLD PUBLIC RECORD\n")
			if err := os.WriteFile(record, old, 0o600); err != nil {
				t.Fatal(err)
			}
			_, backup := testSeeds()
			defer clear(backup)
			tty.input = []byte(base64.StdEncoding.EncodeToString(backup))
			expected := ""
			switch condition {
			case "create":
				if err := os.Remove(record); err != nil {
					t.Fatal(err)
				}
			case "primary":
				cfg.pins[0][0] ^= 1
				expected = "primary_pin_mismatch"
			case "backup":
				cfg.pins[1][0] ^= 1
				expected = "backup does not match backup pin"
			case "compatibility":
				cfg.compatibilityPin[0] ^= 1
				expected = "compatibility_pin_mismatch"
			case "missing compatibility":
				if err := os.Remove(filepath.Join(root, releasetrust.CompatibilityKeyName)); err != nil {
					t.Fatal(err)
				}
				expected = "compatibility_key_invalid"
			case "unsafe compatibility":
				if err := os.Chmod(filepath.Join(root, releasetrust.CompatibilityKeyName), 0o640); err != nil {
					t.Fatal(err)
				}
				expected = "compatibility_key_invalid"
			case "unsafe record":
				if err := os.Link(record, record+".link"); err != nil {
					t.Fatal(err)
				}
				expected = "pin_record_write_failed"
			}
			before := rootTree(t, home)
			var output bytes.Buffer
			err := run([]string{"verify-backup"}, &output, cfg)
			if expected != "" {
				assertOperationCode(t, err, expected)
				after, readErr := os.ReadFile(record)
				if readErr != nil || !bytes.Equal(after, old) {
					t.Fatal("failed proof/write replaced record")
				}
				if condition != "unsafe record" && !reflect.DeepEqual(before, rootTree(t, home)) {
					t.Fatal("failed proof wrote lock/temp")
				}
				if condition == "primary" && (tty.writeCalls != 0 || tty.readCalls != 0) {
					t.Fatal("primary mismatch prompted for backup")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			opened, err := keyRoot(cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = opened.Close() }()
			if checkPinRecord(cfg, opened) != nil || output.String() != "Backup verified.\n" {
				t.Fatal("ceremony did not install matching record")
			}
			info, err := os.Stat(record)
			if err != nil || info.Mode().Perm() != 0o600 {
				t.Fatal("record mode")
			}
			for _, entry := range mustReadDir(t, root) {
				if strings.Contains(entry.Name(), ".tmp") {
					t.Fatal("temporary record survived")
				}
			}
		})
	}
}
func mustReadDir(t *testing.T, path string) []os.DirEntry {
	t.Helper()
	entries, err := os.ReadDir(path)
	if err != nil {
		t.Fatal(err)
	}
	return entries
}

func TestProductRecordRejectionPrecedesPrivateWork(t *testing.T) {
	t.Parallel()
	for _, command := range []string{"build", "sign", "sign-backup"} {
		for _, condition := range []string{"missing", "invalid", "different", "mode", "symlink", "hardlink", "fifo", "oversize"} {
			t.Run(command+"/"+condition, func(t *testing.T) {
				t.Parallel()
				h := newBuildHarness(t)
				cfg := h.cfg
				args := buildArgs(h.options)
				if command != "build" {
					o := testOptions(t, h.home)
					o.backup = command == "sign-backup"
					args = signArgs(o)
				}
				record := filepath.Join(h.home, ".w8ro-release", releasetrust.RecordName)
				switch condition {
				case "missing":
					if err := os.Remove(record); err != nil {
						t.Fatal(err)
					}
				case "invalid":
					if err := os.WriteFile(record, []byte("SENTINEL INVALID RECORD"), 0o600); err != nil {
						t.Fatal(err)
					}
				case "different":
					cfg.pins[0][0] ^= 1
				case "mode":
					if err := os.Chmod(record, 0o640); err != nil {
						t.Fatal(err)
					}
				case "symlink":
					if err := os.Rename(record, record+".other"); err != nil {
						t.Fatal(err)
					}
					if err := os.Symlink(record+".other", record); err != nil {
						t.Fatal(err)
					}
				case "hardlink":
					if err := os.Link(record, record+".other"); err != nil {
						t.Fatal(err)
					}
				case "fifo":
					if err := os.Remove(record); err != nil {
						t.Fatal(err)
					}
					if err := unix.Mkfifo(record, 0o600); err != nil {
						t.Fatal(err)
					}
				case "oversize":
					if err := os.Truncate(record, 1025); err != nil {
						t.Fatal(err)
					}
				}
				// There is no primary key. Accessing it would produce a different error;
				// touching the terminal, lock, build tool or output is also forbidden.
				cfg.openTerminal = func() (terminal, error) { t.Fatal("record rejection opened terminal"); return terminal{}, nil }
				cfg.files.write = func(*os.File, []byte) error { t.Fatal("record rejection wrote output"); return nil }
				original := cfg.build.run
				cfg.build.run = func(c buildCommand) (buildResult, error) {
					if c.executable != "git" {
						t.Fatal("record rejection ran compiler/binder")
					}
					return original(c)
				}
				before := rootTree(t, h.home)
				var output bytes.Buffer
				assertOperationCode(t, run(args, &output, cfg), "pin_record_invalid")
				if output.Len() != 0 || !reflect.DeepEqual(before, rootTree(t, h.home)) {
					t.Fatal("record rejection mutated fixture")
				}
			})
		}
	}
}

func preflightFixture(t *testing.T) (configuration, preflightOptions, string) {
	t.Helper()
	cfg, tty, home := testConfiguration(t)
	createTestKey(t, cfg)
	*tty = terminalHarness{}
	profiles := filepath.Join(home, "profiles")
	if err := os.Mkdir(profiles, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, spec := range providers.Specs() {
		if err := os.WriteFile(filepath.Join(profiles, spec.Provider+".json"), []byte("SENTINEL NOT JSON"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cfg.openTerminal = func() (terminal, error) { t.Fatal("preflight opened terminal"); return terminal{}, nil }
	cfg.files.write = func(*os.File, []byte) error { t.Fatal("preflight wrote file"); return nil }
	return cfg, preflightOptions{profiles: profiles}, home
}
func TestPreflightReadOnlyAndProfileMetadataOnly(t *testing.T) {
	t.Parallel()
	cfg, o, home := preflightFixture(t)
	before := rootTree(t, home)
	var output bytes.Buffer
	if err := preflight(cfg, o, &output); err != nil {
		t.Fatal(err)
	}
	expected := "release_root OK\nprimary_key OK\npin_record OK\ncompatibility_key OK\nprofiles OK\nprevious_stable SKIP\nprevious_rc SKIP\nprevious_manifest SKIP\n"
	if output.String() != expected || !reflect.DeepEqual(before, rootTree(t, home)) {
		t.Fatal("preflight output/readonly contract")
	}
	for _, condition := range []string{"extra", "missing", "empty", "file mode", "directory mode", "symlink", "hardlink", "fifo", "oversize", "ancestor"} {
		t.Run(condition, func(t *testing.T) {
			t.Parallel()
			cfg, o, home := preflightFixture(t)
			file := filepath.Join(o.profiles, providers.Specs()[0].Provider+".json")
			var err error
			switch condition {
			case "extra":
				err = os.WriteFile(filepath.Join(o.profiles, "extra"), nil, 0o600)
			case "missing":
				err = os.Remove(file)
			case "empty":
				err = os.Truncate(file, 0)
			case "file mode":
				err = os.Chmod(file, 0o640)
			case "directory mode":
				err = os.Chmod(o.profiles, 0o750)
			case "symlink":
				err = os.Remove(file)
				if err == nil {
					err = os.Symlink("missing", file)
				}
			case "hardlink":
				err = os.Link(file, filepath.Join(home, "alias"))
			case "fifo":
				err = os.Remove(file)
				if err == nil {
					err = unix.Mkfifo(file, 0o600)
				}
			case "oversize":
				err = os.Truncate(file, 4097)
			case "ancestor":
				link := filepath.Join(home, "alias")
				err = os.Symlink(o.profiles, link)
				o.profiles = link
			}
			if err != nil {
				t.Fatal(err)
			}
			before := rootTree(t, home)
			var output bytes.Buffer
			assertOperationCode(t, preflight(cfg, o, &output), "preflight_failed")
			if !strings.Contains(output.String(), "profiles FAIL preflight_profiles_invalid\n") || strings.Contains(output.String(), providers.Specs()[0].Provider) || !reflect.DeepEqual(before, rootTree(t, home)) {
				t.Fatal("profile rejection leaked or mutated")
			}
		})
	}
}
func TestPreflightValidityAndSignatures(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"stable", "rc", "manifest-v3"} {
		for _, days := range []int{-1, 0, 16, 17} {
			t.Run(kind+"/"+strconv.Itoa(days), func(t *testing.T) {
				t.Parallel()
				cfg, o, home := preflightFixture(t)
				expiry := cfg.now().Add(time.Duration(days) * 24 * time.Hour)
				issued := cfg.now()
				if days <= 0 {
					issued = expiry.Add(-24 * time.Hour)
				}
				path := filepath.Join(home, "previous.json")
				var raw []byte
				var err error
				if strings.HasPrefix(kind, "manifest") {
					dto := releasetrust.ManifestV3DTO{SchemaVersion: 3, CompatibilityGeneration: 3, Revision: 1, IssuedAtUnix: issued.Unix(), ExpiresAtUnix: expiry.Unix(), PersonalAPIVersion: "v1internal", PersonalClientVersion: "1.2.3", PersonalClientChangelist: "123"}
					unsigned, ok := releasetrust.CanonicalJSON(releasetrust.UnsignedManifestV3DTO{SchemaVersion: dto.SchemaVersion, CompatibilityGeneration: dto.CompatibilityGeneration, Revision: dto.Revision, IssuedAtUnix: dto.IssuedAtUnix, ExpiresAtUnix: dto.ExpiresAtUnix, PersonalAPIVersion: dto.PersonalAPIVersion, PersonalClientVersion: dto.PersonalClientVersion, PersonalClientChangelist: dto.PersonalClientChangelist})
					if !ok {
						t.Fatal("unsigned fixture")
					}
					key := ed25519.NewKeyFromSeed(compatibilitySeed())
					dto.Signature = base64.StdEncoding.EncodeToString(ed25519.Sign(key, append([]byte(clientpresentationtrust.SigningDomainV3), unsigned...)))
					clear(key)
					raw, ok = releasetrust.CanonicalJSON(dto)
					if !ok {
						t.Fatal("signed fixture")
					}
					o.manifest = path
				} else {
					options := testOptions(t, home)
					darwin, _ := artifactFromFile(options.darwin, artifactURL(options.root, options.version, "darwin"))
					linux, _ := artifactFromFile(options.linux, artifactURL(options.root, options.version, "linux"))
					seed, _ := testSeeds()
					key := ed25519.NewKeyFromSeed(seed)
					clear(seed)
					raw, err = productchannel.Sign(productchannel.SigningInput{Channel: kind, Sequence: 1, Issued: issued.Unix(), Expires: expiry.Unix(), Version: "v1.0.0", MinimumVersion: "v0.1.0", DarwinARM64: darwin, LinuxAMD64: linux, Notices: []string{}, NotesURL: options.notesURL}, key)
					clear(key)
					if kind == "stable" {
						o.stable = path
					} else {
						o.rc = path
					}
				}
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, raw, 0o644); err != nil {
					t.Fatal(err)
				}
				var output bytes.Buffer
				err = preflight(cfg, o, &output)
				if days <= 0 {
					assertOperationCode(t, err, "preflight_failed")
					if !strings.Contains(output.String(), "FAIL preflight_previous_expired") {
						t.Fatal(output.String())
					}
				} else {
					if err != nil {
						t.Fatal(err, output.String())
					}
					status := "OK"
					if days == 16 {
						status = "DUE"
					}
					if !strings.Contains(output.String(), status+" remaining_days="+strconv.Itoa(days)) {
						t.Fatal(output.String())
					}
				}
				// A changed signed expiry must never be trusted, even when it looks future-valid.
				tampered := bytes.Replace(raw, []byte("\"signature\": \""), []byte("\"signature\": \"!"), 1)
				if bytes.Equal(raw, tampered) {
					tampered = append(raw, '!')
				}
				if err := os.WriteFile(path, tampered, 0o644); err != nil {
					t.Fatal(err)
				}
				output.Reset()
				assertOperationCode(t, preflight(cfg, o, &output), "preflight_failed")
				if !strings.Contains(output.String(), "FAIL preflight_previous_invalid") {
					t.Fatal("tampered metadata trusted")
				}
			})
		}
	}
}

func TestPreflightArgumentAndOutputFailures(t *testing.T) {
	t.Parallel()
	cfg, o, home := preflightFixture(t)
	for _, args := range [][]string{nil, {"--profiles-dir", "relative"}, {"--profiles-dir", o.profiles, "--profiles-dir", o.profiles}, {"--profiles-dir", o.profiles, "--previous-manifest", "relative"}, {"--unknown", "SENTINEL"}} {
		_, err := parsePreflight(args)
		assertOperationCode(t, err, "preflight_invalid_arguments")
	}
	if _, err := parsePreflight([]string{"--profiles-dir", o.profiles}); err != nil {
		t.Fatal(err)
	}
	assertOperationCode(t, preflight(cfg, o, errorWriter{}), "preflight_output_failed")
	cfg.statVolume = nil
	before := rootTree(t, home)
	var output bytes.Buffer
	assertOperationCode(t, preflight(cfg, o, &output), "preflight_failed")
	if !strings.Contains(output.String(), "release_root FAIL release_root_not_separate_volume\nprimary_key SKIP\npin_record SKIP\ncompatibility_key SKIP") || !reflect.DeepEqual(before, rootTree(t, home)) {
		t.Fatal("root rejection violated readonly sequence")
	}
}

type errorWriter struct{}

func (errorWriter) Write([]byte) (int, error) { return 0, errors.New("SENTINEL PRIVATE CAUSE") }

var _ io.Writer = errorWriter{}

func TestPreflightTrustFailuresStayReadOnly(t *testing.T) {
	t.Parallel()
	for _, condition := range []string{"primary", "record", "compatibility", "missing primary", "missing compatibility"} {
		t.Run(condition, func(t *testing.T) {
			t.Parallel()
			cfg, o, home := preflightFixture(t)
			want := ""
			switch condition {
			case "primary":
				cfg.pins[0][0] ^= 1
				want = "primary_key FAIL primary_pin_mismatch"
			case "record":
				if err := os.Remove(filepath.Join(home, ".w8ro-release", releasetrust.RecordName)); err != nil {
					t.Fatal(err)
				}
				want = "pin_record FAIL pin_record_invalid"
			case "compatibility":
				cfg.compatibilityPin[0] ^= 1
				want = "compatibility_key FAIL compatibility_pin_mismatch"
			case "missing primary":
				if err := os.Remove(filepath.Join(home, ".w8ro-release", privateKeyName)); err != nil {
					t.Fatal(err)
				}
				want = "primary_key FAIL key unavailable"
			case "missing compatibility":
				if err := os.Remove(filepath.Join(home, ".w8ro-release", releasetrust.CompatibilityKeyName)); err != nil {
					t.Fatal(err)
				}
				want = "compatibility_key FAIL compatibility_key_invalid"
			}
			before := rootTree(t, home)
			var output bytes.Buffer
			assertOperationCode(t, preflight(cfg, o, &output), "preflight_failed")
			if !strings.Contains(output.String(), want) || !reflect.DeepEqual(before, rootTree(t, home)) {
				t.Fatal("trust failure output/side effects")
			}
		})
	}
}

func TestPreflightManifestRejectsOldDomainAndUnsupportedSchemaReadOnly(t *testing.T) {
	t.Parallel()
	for _, condition := range []string{"old domain", "schema 1", "schema 2"} {
		t.Run(condition, func(t *testing.T) {
			t.Parallel()
			cfg, _, home := preflightFixture(t)
			unsignedDTO := releasetrust.UnsignedManifestV3DTO{SchemaVersion: 3, CompatibilityGeneration: 3, Revision: 1, IssuedAtUnix: cfg.now().Unix(), ExpiresAtUnix: cfg.now().Add(24 * time.Hour).Unix(), PersonalAPIVersion: "v1internal", PersonalClientVersion: "1.2.3", PersonalClientChangelist: "123"}
			domain := "w8ro.google-gemini.client-presentation.v3\x00"
			switch condition {
			case "old domain":
				domain = "w" + "8router.google-gemini.client-presentation.v3\x00"
			case "schema 1":
				unsignedDTO.SchemaVersion = 1
				unsignedDTO.CompatibilityGeneration = 1
			case "schema 2":
				unsignedDTO.SchemaVersion = 2
				unsignedDTO.CompatibilityGeneration = 2
			}
			unsigned, ok := releasetrust.CanonicalJSON(unsignedDTO)
			if !ok {
				t.Fatal("canonical fixture")
			}
			key := ed25519.NewKeyFromSeed(compatibilitySeed())
			defer clear(key)
			dto := releasetrust.ManifestV3DTO{SchemaVersion: unsignedDTO.SchemaVersion, CompatibilityGeneration: unsignedDTO.CompatibilityGeneration, Revision: unsignedDTO.Revision, IssuedAtUnix: unsignedDTO.IssuedAtUnix, ExpiresAtUnix: unsignedDTO.ExpiresAtUnix, PersonalAPIVersion: unsignedDTO.PersonalAPIVersion, PersonalClientVersion: unsignedDTO.PersonalClientVersion, PersonalClientChangelist: unsignedDTO.PersonalClientChangelist, Signature: base64.StdEncoding.EncodeToString(ed25519.Sign(key, append([]byte(domain), unsigned...)))}
			raw, ok := releasetrust.CanonicalJSON(dto)
			if !ok {
				t.Fatal("signed fixture")
			}
			path := filepath.Join(home, "previous.json")
			if err := os.WriteFile(path, raw, 0o644); err != nil {
				t.Fatal(err)
			}
			before := rootTree(t, home)
			pin := clientpresentationtrust.PublicKey()
			copy(pin[:], key.Public().(ed25519.PublicKey))
			_, err := preflightManifest(path, cfg.now(), pin)
			assertOperationCode(t, err, "preflight_previous_invalid")
			if !reflect.DeepEqual(before, rootTree(t, home)) {
				t.Fatal("preflight mutated input")
			}
		})
	}
}

func TestPreflightManifestFutureIssuedBoundary(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		offset time.Duration
		valid  bool
	}{
		{"exact 300s", 300 * time.Second, true},
		{"over 300s", 301 * time.Second, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg, o, home := preflightFixture(t)
			issued := cfg.now().Add(tc.offset)
			expiry := issued.Add(20 * 24 * time.Hour)
			dto := releasetrust.ManifestV3DTO{
				SchemaVersion: 3, CompatibilityGeneration: 3, Revision: 1,
				IssuedAtUnix: issued.Unix(), ExpiresAtUnix: expiry.Unix(),
				PersonalAPIVersion: "v1internal", PersonalClientVersion: "1.2.3", PersonalClientChangelist: "123",
			}
			unsigned, ok := releasetrust.CanonicalJSON(releasetrust.UnsignedManifestV3DTO{
				SchemaVersion: dto.SchemaVersion, CompatibilityGeneration: dto.CompatibilityGeneration, Revision: dto.Revision,
				IssuedAtUnix: dto.IssuedAtUnix, ExpiresAtUnix: dto.ExpiresAtUnix,
				PersonalAPIVersion: dto.PersonalAPIVersion, PersonalClientVersion: dto.PersonalClientVersion, PersonalClientChangelist: dto.PersonalClientChangelist,
			})
			if !ok {
				t.Fatal("canonical fixture")
			}
			key := ed25519.NewKeyFromSeed(compatibilitySeed())
			defer clear(key)
			dto.Signature = base64.StdEncoding.EncodeToString(ed25519.Sign(key, append([]byte(clientpresentationtrust.SigningDomainV3), unsigned...)))
			raw, ok := releasetrust.CanonicalJSON(dto)
			if !ok {
				t.Fatal("signed fixture")
			}
			path := filepath.Join(home, "future-manifest.json")
			if err := os.WriteFile(path, raw, 0o644); err != nil {
				t.Fatal(err)
			}
			o.manifest = path
			var output bytes.Buffer
			err := preflight(cfg, o, &output)
			if tc.valid {
				if err != nil || !strings.Contains(output.String(), "previous_manifest OK ") {
					t.Fatalf("expected valid future-tolerance manifest, got err=%v out=%q", err, output.String())
				}
			} else {
				assertOperationCode(t, err, "preflight_failed")
				if !strings.Contains(output.String(), "previous_manifest FAIL preflight_previous_invalid\n") {
					t.Fatalf("expected future manifest rejection, got out=%q", output.String())
				}
			}
		})
	}
}
