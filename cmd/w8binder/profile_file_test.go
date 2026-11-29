package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/abenzerps/w8ro/internal/providers"
)

const fileSentinelID = "SENTINEL_PROFILE_FILE_CLIENT_ID"
const fileSentinelSecret = "SENTINEL_PROFILE_FILE_CLIENT_SECRET"

func sentinelProfileDocument(t testing.TB) []byte {
	t.Helper()
	spec := providers.Specs()[0]
	value, err := json.Marshal(map[string]any{
		"schema_version": 1, "provider": spec.Provider, "profile_id": spec.ProfileID,
		"profile_version": spec.ProfileVersion,
		"values":          map[string]string{"client_id": fileSentinelID, "client_secret": fileSentinelSecret},
	})
	if err != nil {
		t.Fatal("sentinel document construction failed")
	}
	return value
}

func TestProfileSpecMatchesCatalog(t *testing.T) {
	specs := providers.Specs()
	registrations, err := providers.Registrations()
	if err != nil || len(specs) != len(registrations) {
		t.Fatal("catalog entries differ")
	}
	for index, spec := range specs {
		if spec.Provider != registrations[index].ProviderID.String() || spec.ProfileID != "antigravity-personal" ||
			spec.ProfileVersion != "53c9069f175f373fcaa32b2814508c0e569252b2:7f039227486c7294c3da93377c33030cef716dea" {
			t.Fatal("profile spec differs from catalog")
		}
		if index > 0 && specs[index-1].Provider >= spec.Provider {
			t.Fatal("specs are not in stable order")
		}
		if !reflect.DeepEqual([]string{spec.Values[0].Name, spec.Values[1].Name}, []string{"client_id", "client_secret"}) {
			t.Fatal("required value names differ")
		}
	}
	original := providers.Specs()
	specs[0].Values[0].MaxBytes = 0
	if !reflect.DeepEqual(providers.Specs(), original) {
		t.Fatal("catalog spec mutation escaped its caller")
	}
}

func TestProfileFileDecoderRejections(t *testing.T) {
	base := sentinelProfileDocument(t)
	spec := providers.Specs()[0]
	filename := spec.Provider + ".json"
	type rejection struct {
		name     string
		document []byte
		filename string
		spec     providers.ProfileSpec
	}
	var cases []rejection
	add := func(name string, document []byte) { cases = append(cases, rejection{name, document, filename, spec}) }
	replace := func(old, value string) []byte { return bytes.Replace(base, []byte(old), []byte(value), 1) }
	add("size-over-4KiB", bytes.Repeat([]byte("x"), maxProfileFileBytes+1))
	add("empty-document", nil)
	add("unknown-field", append([]byte(`{"unexpected":true,`), base[1:]...))
	add("unknown-value-field", replace(`"values":{`, `"values":{"unexpected":"SENTINEL",`))
	for _, field := range []string{"schema_version", "provider", "profile_id", "profile_version", "values"} {
		var object map[string]json.RawMessage
		if json.Unmarshal(base, &object) != nil {
			t.Fatal("sentinel construction failed")
		}
		value := object[field]
		delete(object, field)
		missing, _ := json.Marshal(object)
		add("missing-"+field, missing)
		duplicate := append([]byte(`{"`+field+`":`+string(value)+`,`), base[1:]...)
		add("duplicate-"+field, duplicate)
	}
	for _, field := range []string{"client_id", "client_secret"} {
		var object map[string]any
		if json.Unmarshal(base, &object) != nil {
			t.Fatal("sentinel construction failed")
		}
		delete(object["values"].(map[string]any), field)
		missing, _ := json.Marshal(object)
		add("missing-"+field, missing)
		add("duplicate-"+field, replace(`"values":{`, `"values":{"`+field+`":"SENTINEL_DUPLICATE",`))
	}
	add("duplicate-escaped-key", replace(`"values":{`, `"values":{"client_\u0069d":"SENTINEL_DUPLICATE",`))
	add("trailing-byte", append(bytes.Clone(base), 'x'))
	add("trailing-json", append(bytes.Clone(base), []byte(`{}`)...))
	add("trailing-whitespace", append(bytes.Clone(base), '\n'))
	add("invalid-UTF8", replace(fileSentinelID, string([]byte{0xff})))
	for _, c := range []byte{0, 0x1f, 0x20, 0x7f, 0x80} {
		value, _ := json.Marshal(string([]byte{c}))
		add("non-printable-"+string("0123456789abcdef"[c>>4])+string("0123456789abcdef"[c&15]), replace(`"`+fileSentinelID+`"`, string(value)))
	}
	add("surrogate-escape", replace(fileSentinelID, `\ud800`))
	add("empty-client-id", replace(fileSentinelID, ""))
	add("empty-client-secret", replace(fileSentinelSecret, ""))
	add("wrong-provider", replace(spec.Provider, "sentinel-provider"))
	add("wrong-profile-id", replace(spec.ProfileID, "sentinel-profile"))
	add("wrong-profile-version", replace(spec.ProfileVersion, "sentinel-version"))
	add("invalid-profile-id-grammar", replace(spec.ProfileID, "SENTINEL/profile"))
	add("invalid-version-grammar", replace(spec.ProfileVersion, "SENTINEL/version"))
	add("invalid-provider-grammar", replace(spec.Provider, "SENTINEL/provider"))
	add("schema-version-type", replace(`"schema_version":1`, `"schema_version":"1"`))
	add("schema-version-value", replace(`"schema_version":1`, `"schema_version":2`))
	add("schema-version-fraction", replace(`"schema_version":1`, `"schema_version":1.0`))
	add("values-type", replace(`"values":{`, `"values":[`))
	add("client-value-type", replace(`"`+fileSentinelID+`"`, `false`))
	add("non-object", []byte(`[]`))
	cases = append(cases, rejection{"filename-provider-mismatch", base, "sentinel-provider.json", spec})
	for _, valueSpec := range spec.Values {
		limited := providers.Specs()[0]
		for index := range limited.Values {
			if limited.Values[index].Name == valueSpec.Name {
				limited.Values[index].MaxBytes = 2
			}
		}
		cases = append(cases, rejection{"spec-max-" + valueSpec.Name, base, filename, limited})
		limited = providers.Specs()[0]
		for index := range limited.Values {
			if limited.Values[index].Name == valueSpec.Name {
				limited.Values[index].MinBytes = 100
			}
		}
		cases = append(cases, rejection{"spec-min-" + valueSpec.Name, base, filename, limited})
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			profile, err := decodeProfileFile(test.document, test.filename, test.spec)
			if profile != nil {
				profile.dispose()
				t.Fatal("invalid profile retained values")
			}
			if err == nil || err.Error() != codeSourceInvalid {
				t.Fatal("profile rejection lost safe code")
			}
		})
	}
	// Boundary ASCII values are accepted; strings with quotes and backslashes
	// round-trip through JSON without changing their decoded value.
	boundary := bytes.Replace(base, []byte(fileSentinelID), []byte(`!~\"\\`), 1)
	profile, err := decodeProfileFile(boundary, filename, spec)
	if err != nil {
		t.Fatal("printable boundary values rejected")
	}
	profile.dispose()
}

func profileTestDirectory(t testing.TB) string {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "profiles")
	if os.Mkdir(path, 0o700) != nil {
		t.Fatal("sentinel directory creation failed")
	}
	return path
}

func writeSentinelProfile(t testing.TB, directory string) string {
	t.Helper()
	path := filepath.Join(directory, providers.Specs()[0].Provider+".json")
	if os.WriteFile(path, sentinelProfileDocument(t), 0o600) != nil {
		t.Fatal("sentinel profile write failed")
	}
	return path
}

func TestProfileDirectoryFilesystemRejections(t *testing.T) {
	cases := []struct {
		name   string
		change func(t *testing.T, directory, file string)
		ops    profileFileOps
	}{
		{"non-regular-directory", func(t *testing.T, d, f string) { mustProfileOS(t, os.Remove(f)); mustProfileOS(t, os.Mkdir(f, 0o600)) }, profileFileOps{}},
		{"non-regular-fifo", func(t *testing.T, d, f string) {
			mustProfileOS(t, os.Remove(f))
			mustProfileOS(t, unix.Mkfifo(f, 0o600))
		}, profileFileOps{}},
		{"symlink-file", func(t *testing.T, d, f string) {
			target := filepath.Join(filepath.Dir(d), "target")
			mustProfileOS(t, os.Rename(f, target))
			mustProfileOS(t, os.Symlink(target, f))
		}, profileFileOps{}},
		{"hardlink-file", func(t *testing.T, d, f string) {
			mustProfileOS(t, os.Link(f, filepath.Join(filepath.Dir(d), "linked")))
		}, profileFileOps{}},
		{"file-mode", func(t *testing.T, d, f string) { mustProfileOS(t, os.Chmod(f, 0o640)) }, profileFileOps{}},
		{"file-special-mode", func(t *testing.T, d, f string) { mustProfileOS(t, os.Chmod(f, 0o600|os.ModeSetuid)) }, profileFileOps{}},
		{"directory-mode", func(t *testing.T, d, f string) { mustProfileOS(t, os.Chmod(d, 0o750)) }, profileFileOps{}},
		{"symlink-directory", func(t *testing.T, d, f string) {
			target := d + "-original"
			mustProfileOS(t, os.Rename(d, target))
			mustProfileOS(t, os.Symlink(target, d))
		}, profileFileOps{}},
		{"symlink-ancestor", func(t *testing.T, d, f string) {
			parent := filepath.Dir(d)
			real := parent + "-original"
			mustProfileOS(t, os.Rename(parent, real))
			t.Cleanup(func() { _ = os.Remove(parent); _ = os.Rename(real, parent) })
			mustProfileOS(t, os.Symlink(real, parent))
		}, profileFileOps{}},
		{"file-owner", nil, profileFileOps{afterStat: func(directory bool, stat *unix.Stat_t) {
			if !directory {
				stat.Uid = uint32(os.Geteuid()) + 1
			}
		}}},
		{"directory-owner", nil, profileFileOps{afterStat: func(directory bool, stat *unix.Stat_t) {
			if directory {
				stat.Uid = uint32(os.Geteuid()) + 1
			}
		}}},
		{"missing-required-file", func(t *testing.T, d, f string) { mustProfileOS(t, os.Remove(f)) }, profileFileOps{}},
		{"extra-file", func(t *testing.T, d, f string) {
			mustProfileOS(t, os.WriteFile(filepath.Join(d, "extra"), []byte("SENTINEL_EXTRA"), 0o600))
		}, profileFileOps{}},
		{"filename-provider-mismatch", func(t *testing.T, d, f string) {
			mustProfileOS(t, os.Rename(f, filepath.Join(d, "sentinel-provider.json")))
		}, profileFileOps{}},
		{"oversized-file", func(t *testing.T, d, f string) {
			mustProfileOS(t, os.WriteFile(f, bytes.Repeat([]byte("SENTINEL"), maxProfileFileBytes), 0o600))
		}, profileFileOps{}},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			directory := profileTestDirectory(t)
			file := writeSentinelProfile(t, directory)
			if test.change != nil {
				test.change(t, directory, file)
			}
			profiles, err := readProfilesDirectoryWithOps(directory, providers.Specs(), test.ops)
			if err == nil || profiles != nil {
				disposeProfiles(profiles)
				t.Fatal("unsafe filesystem accepted")
			}
		})
	}
}

func mustProfileOS(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestProfileReadsRemainBoundToAdmittedDescriptors(t *testing.T) {
	for _, directorySwap := range []bool{false, true} {
		name := "file"
		if directorySwap {
			name = "directory"
		}
		t.Run(name, func(t *testing.T) {
			directory := profileTestDirectory(t)
			file := writeSentinelProfile(t, directory)
			swapped := false
			ops := profileFileOps{afterStat: func(isDirectory bool, _ *unix.Stat_t) {
				if swapped || isDirectory != directorySwap {
					return
				}
				swapped = true
				if directorySwap {
					mustProfileOS(t, os.Rename(directory, directory+"-admitted"))
					mustProfileOS(t, os.Mkdir(directory, 0o700))
					mustProfileOS(t, os.WriteFile(filepath.Join(directory, filepath.Base(file)), []byte("SENTINEL_REPLACEMENT_INVALID"), 0o600))
				} else {
					mustProfileOS(t, os.Rename(file, filepath.Join(filepath.Dir(directory), "admitted.json")))
					mustProfileOS(t, os.WriteFile(file, []byte("SENTINEL_REPLACEMENT_INVALID"), 0o600))
				}
			}}
			profiles, err := readProfilesDirectoryWithOps(directory, providers.Specs(), ops)
			if err != nil || !swapped {
				t.Fatal("descriptor read failed")
			}
			defer disposeProfiles(profiles)
			if !bytes.Equal(profiles[providers.Specs()[0].Provider].values["client_id"], []byte(fileSentinelID)) {
				t.Fatal("read followed replaced pathname")
			}
		})
	}
}

func TestProfileFileDecoderDisposesValues(t *testing.T) {
	profile, err := decodeProfileFile(sentinelProfileDocument(t), providers.Specs()[0].Provider+".json", providers.Specs()[0])
	if err != nil {
		t.Fatal("sentinel profile rejected")
	}
	borrowed := profile.values["client_id"]
	profile.dispose()
	if len(profile.values) != 0 || strings.Trim(string(borrowed), "\x00") != "" {
		t.Fatal("disposed profile retained values")
	}
}

func TestProfileValueDecoderEscapesAndOwnedBytes(t *testing.T) {
	spec := providers.Specs()[0]
	document := sentinelProfileDocument(t)
	document = bytes.Replace(document, []byte(fileSentinelID), []byte(`\u0053ENTINEL_\"\\\/VALUE`), 1)
	profile, err := decodeProfileFile(document, spec.Provider+".json", spec)
	if err != nil {
		t.Fatal("valid printable JSON escapes rejected")
	}
	expected := []byte("SENTINEL_\"\\/VALUE")
	value := profile.values["client_id"]
	if !bytes.Equal(value, expected) {
		profile.dispose()
		t.Fatal("escaped sentinel bytes changed")
	}
	profile.dispose()
	if !bytes.Equal(value, make([]byte, len(value))) {
		t.Fatal("owned decoder bytes were not cleared")
	}
}

func TestProfileDirectoryAncestorAdmission(t *testing.T) {
	t.Run("world-writable-intermediate-parent", func(t *testing.T) {
		root, err := filepath.EvalSymlinks(t.TempDir())
		mustProfileOS(t, err)
		parent := filepath.Join(root, "shared")
		mustProfileOS(t, os.Mkdir(parent, 0o700))
		mustProfileOS(t, os.Chmod(parent, 0o777))
		t.Cleanup(func() { _ = os.Chmod(parent, 0o700) })
		directory := filepath.Join(parent, "profiles")
		mustProfileOS(t, os.Mkdir(directory, 0o700))
		writeSentinelProfile(t, directory)

		profiles, readErr := readProfilesDirectory(directory, providers.Specs())
		if readErr == nil || profiles != nil {
			disposeProfiles(profiles)
			t.Fatal("world-writable intermediate ancestor was accepted")
		}
	})

	cases := []struct {
		name    string
		mutate  func(*unix.Stat_t)
		wantErr bool
	}{
		{
			name: "foreign-owner-ancestor",
			mutate: func(stat *unix.Stat_t) {
				stat.Uid = uint32(os.Geteuid()) + 1
				stat.Mode = unix.S_IFDIR | 0o755
			},
			wantErr: true,
		},
		{
			name: "non-sticky-world-writable-root-ancestor",
			mutate: func(stat *unix.Stat_t) {
				stat.Uid = 0
				stat.Mode = unix.S_IFDIR | 0o777
			},
			wantErr: true,
		},
		{
			name: "sticky-world-writable-non-root-ancestor",
			mutate: func(stat *unix.Stat_t) {
				stat.Uid = uint32(os.Geteuid())
				if stat.Uid == 0 {
					stat.Uid = 1
				}
				stat.Mode = unix.S_IFDIR | unix.S_ISVTX | 0o777
			},
			wantErr: true,
		},
		{
			name: "sticky-world-writable-root-ancestor",
			mutate: func(stat *unix.Stat_t) {
				stat.Uid = 0
				stat.Mode = unix.S_IFDIR | unix.S_ISVTX | 0o777
			},
			wantErr: false,
		},
		{
			name: "standard-root-ancestor",
			mutate: func(stat *unix.Stat_t) {
				stat.Uid = 0
				stat.Mode = unix.S_IFDIR | 0o755
			},
			wantErr: false,
		},
		{
			name: "owner-group-readable-ancestor",
			mutate: func(stat *unix.Stat_t) {
				stat.Uid = uint32(os.Geteuid())
				stat.Mode = unix.S_IFDIR | 0o755
			},
			wantErr: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			directory := profileTestDirectory(t)
			writeSentinelProfile(t, directory)
			ops := profileFileOps{afterAncestorStat: tc.mutate}
			profiles, err := readProfilesDirectoryWithOps(directory, providers.Specs(), ops)
			if tc.wantErr {
				if err == nil || profiles != nil {
					disposeProfiles(profiles)
					t.Fatal("unsafe ancestor metadata was accepted")
				}
				return
			}
			if err != nil {
				t.Fatalf("valid ancestor metadata rejected: %v", err)
			}
			disposeProfiles(profiles)
		})
	}
}

func TestWritePrivateFileAndFillAllocatedFileFailClosedBeforeTruncate(t *testing.T) {
	original := []byte("PRESERVED_SENTINEL_CONTENT")
	replacement := []byte("NEW_CONTENT")

	t.Run("writePrivateFile-valid", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "node")
		mustProfileOS(t, os.WriteFile(path, original, 0o600))
		if err := writePrivateFile(path, replacement, 0o600); err != nil {
			t.Fatalf("writePrivateFile() failed: %v", err)
		}
		got, err := os.ReadFile(path)
		mustProfileOS(t, err)
		if !bytes.Equal(got, replacement) {
			t.Fatalf("writePrivateFile() wrote %q, want %q", got, replacement)
		}
	})

	t.Run("writePrivateFile-rejects-without-truncating", func(t *testing.T) {
		for _, kind := range []string{"symlink", "hardlink", "wrong-mode", "special-mode", "fifo"} {
			t.Run(kind, func(t *testing.T) {
				dir := t.TempDir()
				target := filepath.Join(dir, "target")
				backing := filepath.Join(dir, "backing")
				mustProfileOS(t, os.WriteFile(backing, original, 0o600))
				verifyPath := target
				switch kind {
				case "symlink":
					mustProfileOS(t, os.Symlink(backing, target))
					verifyPath = backing
				case "hardlink":
					mustProfileOS(t, os.Link(backing, target))
					verifyPath = backing
				case "wrong-mode":
					mustProfileOS(t, os.WriteFile(target, original, 0o600))
					mustProfileOS(t, os.Chmod(target, 0o640))
				case "special-mode":
					mustProfileOS(t, os.WriteFile(target, original, 0o600))
					mustProfileOS(t, os.Chmod(target, 0o600|os.ModeSticky))
				case "fifo":
					mustProfileOS(t, unix.Mkfifo(target, 0o600))
					verifyPath = ""
				}
				if err := writePrivateFile(target, replacement, 0o600); err == nil {
					t.Fatalf("writePrivateFile() accepted unsafe %s target", kind)
				}
				if verifyPath != "" {
					got, err := os.ReadFile(verifyPath)
					mustProfileOS(t, err)
					if !bytes.Equal(got, original) {
						t.Fatalf("unsafe %s target was mutated or truncated: got %q", kind, got)
					}
				}
			})
		}
	})

	t.Run("fillAllocatedFile-valid", func(t *testing.T) {
		dir := t.TempDir()
		src := filepath.Join(dir, "src")
		dst := filepath.Join(dir, "dst")
		mustProfileOS(t, os.WriteFile(src, replacement, 0o700))
		mustProfileOS(t, os.Chmod(src, 0o700))
		mustProfileOS(t, os.WriteFile(dst, original, 0o600))
		if err := fillAllocatedFile(dst, src); err != nil {
			t.Fatalf("fillAllocatedFile() failed: %v", err)
		}
		got, err := os.ReadFile(dst)
		mustProfileOS(t, err)
		if !bytes.Equal(got, replacement) {
			t.Fatalf("fillAllocatedFile() copied %q, want %q", got, replacement)
		}
	})

	t.Run("fillAllocatedFile-rejects-unsafe-target-or-source-without-truncating", func(t *testing.T) {
		for _, kind := range []string{
			"target-symlink", "target-hardlink", "target-wrong-mode", "target-fifo",
			"source-symlink", "source-hardlink", "source-nonexecutable", "source-fifo",
		} {
			t.Run(kind, func(t *testing.T) {
				dir := t.TempDir()
				src := filepath.Join(dir, "src")
				dst := filepath.Join(dir, "dst")
				backing := filepath.Join(dir, "backing")
				mustProfileOS(t, os.WriteFile(src, replacement, 0o700))
				mustProfileOS(t, os.Chmod(src, 0o700))
				mustProfileOS(t, os.WriteFile(dst, original, 0o600))
				verifyPath := dst

				switch kind {
				case "target-symlink":
					mustProfileOS(t, os.Rename(dst, backing))
					mustProfileOS(t, os.Symlink(backing, dst))
					verifyPath = backing
				case "target-hardlink":
					mustProfileOS(t, os.Link(dst, backing))
					verifyPath = backing
				case "target-wrong-mode":
					mustProfileOS(t, os.Chmod(dst, 0o640))
				case "target-fifo":
					mustProfileOS(t, os.Remove(dst))
					mustProfileOS(t, unix.Mkfifo(dst, 0o600))
					verifyPath = ""
				case "source-symlink":
					mustProfileOS(t, os.Rename(src, backing))
					mustProfileOS(t, os.Symlink(backing, src))
				case "source-hardlink":
					mustProfileOS(t, os.Link(src, backing))
				case "source-nonexecutable":
					mustProfileOS(t, os.Chmod(src, 0o600))
				case "source-fifo":
					mustProfileOS(t, os.Remove(src))
					mustProfileOS(t, unix.Mkfifo(src, 0o700))
				}

				if err := fillAllocatedFile(dst, src); err == nil {
					t.Fatalf("fillAllocatedFile() accepted unsafe %s", kind)
				}
				if verifyPath != "" {
					got, err := os.ReadFile(verifyPath)
					mustProfileOS(t, err)
					if !bytes.Equal(got, original) {
						t.Fatalf("unsafe %s mutated or truncated target: got %q", kind, got)
					}
				}
			})
		}
	})
}

func TestValidatePrivateParentUsesEffectiveUID(t *testing.T) {
	root := t.TempDir()
	privateDir := filepath.Join(root, "private")
	mustProfileOS(t, os.Mkdir(privateDir, 0o700))
	if err := validatePrivateParent(privateDir); err != nil {
		t.Fatalf("validatePrivateParent() rejected valid 0700 directory: %v", err)
	}

	groupReadable := filepath.Join(root, "group-readable")
	mustProfileOS(t, os.Mkdir(groupReadable, 0o750))
	mustProfileOS(t, os.Chmod(groupReadable, 0o750))
	if err := validatePrivateParent(groupReadable); err == nil {
		t.Fatal("validatePrivateParent() accepted 0750 directory")
	}

	link := filepath.Join(root, "link")
	mustProfileOS(t, os.Symlink(privateDir, link))
	if err := validatePrivateParent(link); err == nil {
		t.Fatal("validatePrivateParent() accepted symlink")
	}

	regular := filepath.Join(root, "regular")
	mustProfileOS(t, os.WriteFile(regular, []byte("x"), 0o600))
	if err := validatePrivateParent(regular); err == nil {
		t.Fatal("validatePrivateParent() accepted regular file")
	}
}

func TestCopyToPrivateOutputTempPreservesModeUnderRestrictiveUmask(t *testing.T) {
	dir := t.TempDir()
	mustProfileOS(t, os.Chmod(dir, 0o700))
	source := filepath.Join(dir, "staged.bin")
	payload := []byte("SENTINEL_BOUND_BINARY_BYTES")
	mustProfileOS(t, os.WriteFile(source, payload, 0o600))

	oldUmask := syscall.Umask(0o777)
	defer syscall.Umask(oldUmask)

	tempPath, err := copyToPrivateOutputTemp(source, filepath.Join(dir, "w8ro-bound"))
	if err != nil {
		t.Fatalf("copyToPrivateOutputTemp() failed under umask 0777: %v", err)
	}
	t.Cleanup(func() { _ = os.Remove(tempPath) })

	info, err := os.Lstat(tempPath)
	mustProfileOS(t, err)
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0o700 {
		t.Fatalf("temp output mode = %v (%04o), want regular 0700", info.Mode(), info.Mode().Perm())
	}
	got, err := os.ReadFile(tempPath)
	mustProfileOS(t, err)
	if !bytes.Equal(got, payload) {
		t.Fatalf("temp output content mismatch: got %q, want %q", got, payload)
	}
}
