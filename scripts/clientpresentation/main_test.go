package main

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/testhome"
	"golang.org/x/sys/unix"
)

func TestInitializeKeyIsSafeAndIdempotent(t *testing.T) {
	configuration := testConfiguration(t)
	var first bytes.Buffer
	if err := run([]string{"init-key"}, &first, configuration); err != nil {
		t.Fatal(err)
	}
	rootInfo, err := os.Lstat(configuration.privateRoot)
	if err != nil || !rootInfo.IsDir() || rootInfo.Mode().Perm() != 0o700 || !ownedByCurrentUser(rootInfo) {
		t.Fatalf("private root = %#v, %v", rootInfo, err)
	}
	keyPath := filepath.Join(configuration.privateRoot, privateKeyName)
	keyInfo, err := os.Lstat(keyPath)
	if err != nil || !keyInfo.Mode().IsRegular() || keyInfo.Mode().Perm() != 0o600 || !ownedByCurrentUser(keyInfo) {
		t.Fatalf("private key = %#v, %v", keyInfo, err)
	}
	keyStat, ok := keyInfo.Sys().(*syscall.Stat_t)
	if !ok || keyStat.Nlink != 1 {
		t.Fatal("private key link count is unsafe")
	}
	before, err := os.ReadFile(keyPath)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(before)
	var second bytes.Buffer
	if err := run([]string{"init-key"}, &second, configuration); err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(keyPath)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(after)
	if !bytes.Equal(before, after) || first.String() != second.String() {
		t.Fatal("idempotent bootstrap changed key or public projection")
	}
	projection := strings.TrimSpace(strings.TrimPrefix(first.String(), "public_key_base64="))
	publicKey, err := base64.StdEncoding.Strict().DecodeString(projection)
	if err != nil || len(publicKey) != ed25519.PublicKeySize || bytes.Contains(before, publicKey) {
		t.Fatal("invalid public projection")
	}
}

func TestSignerRejectsUnsafeKeyAndInputs(t *testing.T) {
	cfg := testConfiguration(t)
	writeTestRecord(t, cfg)
	target := filepath.Join(cfg.privateRoot, privateKeyName)
	if err := os.Symlink(filepath.Join(t.TempDir(), "missing"), target); err != nil {
		t.Fatal(err)
	}
	args := []string{"sign-v3", "1", "1770000000", "1770086400", "v1internal", "1.1.13", "123", "--output", filepath.Join(cfg.repositoryRoot, "manifest.json")}
	if err := run(args, ioDiscard{}, cfg); !errors.Is(err, errKeyUnavailable) {
		t.Fatalf("symlink key=%v", err)
	}
	for index, values := range map[int][]string{
		1: {"0", "01", "-1", "18446744073709551616"},
		2: {"0", "01770000000", "1000", "5000000000"},
		3: {"1770000000", "1769999999", "1772678400", "5000001000"},
		4: {"", "v0internal", "v1000internal", "v1external", "v1internal\nInjected"},
		5: {"01.1.13", "1.1.13.1", "1.1.13\n"},
		6: {"", "01", "+1", "-1", "1x"},
	} {
		for _, value := range values {
			bad := append([]string(nil), args...)
			bad[index] = value
			if err := run(bad, ioDiscard{}, cfg); !errors.Is(err, errManifestInvalid) {
				t.Fatalf("invalid argument %d=%q: %v", index, value, err)
			}
		}
	}
	for _, bad := range [][]string{{"unknown"}, args[:7], {"sign", "1", "1.1.13", "1.1.13"}, {"sign-v2", "1", "1770000000", "1770086400", "v1internal", "1.1.13", "1.1.13"}} {
		if err := run(bad, ioDiscard{}, cfg); !errors.Is(err, errManifestInvalid) {
			t.Fatalf("unsupported command/arguments=%v", err)
		}
	}
}

// testConfiguration uses an isolated HOME with a synthetic volume boundary.
func testConfiguration(t *testing.T) configuration {
	t.Helper()
	root := safeScratch(t)
	t.Setenv("HOME", root)
	private := filepath.Join(root, privateRootName)
	if err := os.Mkdir(private, 0o700); err != nil {
		t.Fatal(err)
	}
	var rootStat unix.Stat_t
	if err := unix.Stat(private, &rootStat); err != nil {
		t.Fatal(err)
	}
	repositoryRoot := filepath.Join(root, "repository")
	if err := os.Mkdir(repositoryRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	return configuration{
		now:         func() time.Time { return time.Unix(1793577600, 0).UTC() },
		privateRoot: private,
		productPins: [][32]byte{{1}, {2}},
		statVolume: func(fd int, stat *unix.Stat_t) error {
			if err := unix.Fstat(fd, stat); err != nil {
				return err
			}
			if stat.Dev == rootStat.Dev && stat.Ino == rootStat.Ino {
				stat.Dev++
			}
			return nil
		},
		repositoryRoot: repositoryRoot,
		publicKey:      [ed25519.PublicKeySize]byte{1},
	}
}

type ioDiscard struct{}

func (ioDiscard) Write(value []byte) (int, error) { return len(value), nil }

func TestSignManifestV3RoundTripMonotonicAndUnsafeTargets(t *testing.T) {
	configuration := testConfiguration(t)
	publicKey, err := initializeKey(configuration)
	if err != nil {
		t.Fatal(err)
	}
	configuration.publicKey = publicKey
	writeTestRecord(t, configuration)
	target := filepath.Join(configuration.repositoryRoot, "google-gemini-client-presentation-v3.json")
	args := []string{"sign-v3", "1", "1770000000", "1770086400", "v1internal", "1.4.0", "1000494485", "--output", target}
	if err := run(args, ioDiscard{}, configuration); err != nil {
		t.Fatal(err)
	}
	document, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	dto, ok := verifyManifestV3(document, publicKey)
	if !ok || dto.SchemaVersion != 3 || dto.CompatibilityGeneration != 3 || dto.PersonalClientVersion != "1.4.0" || dto.PersonalClientChangelist != "1000494485" {
		t.Fatalf("v3 round trip=%#v/%t", dto, ok)
	}
	unsigned, ok := canonicalJSON(unsignedManifestV3DTO{SchemaVersion: dto.SchemaVersion, CompatibilityGeneration: dto.CompatibilityGeneration, Revision: dto.Revision, IssuedAtUnix: dto.IssuedAtUnix, ExpiresAtUnix: dto.ExpiresAtUnix, PersonalAPIVersion: dto.PersonalAPIVersion, PersonalClientVersion: dto.PersonalClientVersion, PersonalClientChangelist: dto.PersonalClientChangelist})
	if !ok {
		t.Fatal("unsigned canonical fixture failed")
	}
	signature, err := base64.StdEncoding.Strict().DecodeString(dto.Signature)
	if err != nil {
		t.Fatal(err)
	}
	if !ed25519.Verify(publicKey[:], append([]byte("w8ro.google-gemini.client-presentation.v3\x00"), unsigned...), signature) {
		t.Fatal("signer did not use the product signing domain")
	}
	oldDomain := "w" + "8router.google-gemini.client-presentation.v3\x00"
	if ed25519.Verify(publicKey[:], append([]byte(oldDomain), unsigned...), signature) {
		t.Fatal("signature accepted under old domain")
	}

	if err := run(args, ioDiscard{}, configuration); !errors.Is(err, errManifestInvalid) {
		t.Fatal("same revision accepted")
	}
	args[1] = "2"
	if err := run(args, ioDiscard{}, configuration); err != nil {
		t.Fatal(err)
	}
	args[1] = "1"
	if err := run(args, ioDiscard{}, configuration); !errors.Is(err, errManifestInvalid) {
		t.Fatal("lower revision accepted")
	}
	for _, cl := range []string{"", "+1", "-1", "01", "12345678901234567890", "1x"} {
		bad := append([]string(nil), args...)
		bad[1] = "3"
		bad[6] = cl
		if err := run(bad, ioDiscard{}, configuration); !errors.Is(err, errManifestInvalid) {
			t.Fatalf("invalid changelist %q accepted", cl)
		}
	}
	bad := append([]string(nil), args...)
	bad[1] = "3"
	bad[3] = "1772592001" // exactly 30 days + 1 second
	if err := run(bad, ioDiscard{}, configuration); !errors.Is(err, errManifestInvalid) {
		t.Fatal("over-30-day validity accepted")
	}
	for _, name := range []string{"relative", "missing-parent", "symlink", "hardlink", "wrong-mode", "directory", "symlink-parent", "writable-parent"} {
		t.Run(name, func(t *testing.T) {
			bad := append([]string(nil), args...)
			bad[1] = "1"
			bad[8] = filepath.Join(configuration.repositoryRoot, "unsafe-"+name)
			switch name {
			case "relative":
				bad[8] = "relative.json"
			case "missing-parent":
				bad[8] = filepath.Join(configuration.repositoryRoot, "absent", "manifest.json")
			case "symlink":
				if err := os.Symlink(target, bad[8]); err != nil {
					t.Fatal(err)
				}
			case "hardlink":
				if err := os.Link(target, bad[8]); err != nil {
					t.Fatal(err)
				}
				defer os.Remove(bad[8])
			case "wrong-mode":
				if err := os.WriteFile(bad[8], []byte("SENTINEL"), 0600); err != nil {
					t.Fatal(err)
				}
			case "directory":
				if err := os.Mkdir(bad[8], 0755); err != nil {
					t.Fatal(err)
				}
			case "symlink-parent":
				parent := bad[8]
				if err := os.Symlink(configuration.repositoryRoot, parent); err != nil {
					t.Fatal(err)
				}
				bad[8] = filepath.Join(parent, "manifest.json")
			case "writable-parent":
				parent := bad[8]
				if err := os.Mkdir(parent, 0777); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(parent, 0777); err != nil {
					t.Fatal(err)
				}
				bad[8] = filepath.Join(parent, "manifest.json")
			}
			before, _ := os.ReadFile(target)
			if err := run(bad, ioDiscard{}, configuration); err == nil {
				t.Fatal("unsafe target accepted")
			}
			after, _ := os.ReadFile(target)
			if !bytes.Equal(before, after) {
				t.Fatal("unsafe attempt mutated valid manifest")
			}
		})
	}
	wrong := configuration
	wrong.publicKey[0] ^= 0xff
	writeTestRecord(t, wrong)
	args[1] = "3"
	if err := run(args, ioDiscard{}, wrong); !errors.Is(err, errKeyUnavailable) {
		t.Fatal("wrong key pin accepted")
	}
}

func TestPrivateWorkspaceName(t *testing.T) {
	if privateRootName != ".w8ro-release" {
		t.Fatal("private workspace name differs")
	}
}

func TestSignManifestV3PreviousAndFutureIssued(t *testing.T) {
	cfg := testConfiguration(t)
	publicKey, err := initializeKey(cfg)
	if err != nil {
		t.Fatal(err)
	}
	cfg.publicKey = publicKey
	writeTestRecord(t, cfg)

	prevDir := filepath.Join(cfg.repositoryRoot, "rev1")
	nextDir := filepath.Join(cfg.repositoryRoot, "rev2")
	for _, dir := range []string{prevDir, nextDir} {
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	prevPath := filepath.Join(prevDir, "google-gemini-client-presentation-v3.json")
	nextPath := filepath.Join(nextDir, "google-gemini-client-presentation-v3.json")

	// Sign an already-expired rev 1 manifest to confirm renewal from an expired previous manifest works.
	rev1Issued := cfg.now().Add(-48 * time.Hour).Unix()
	rev1Expires := cfg.now().Add(-24 * time.Hour).Unix()
	if err := run([]string{"sign-v3", "1", strconv.FormatInt(rev1Issued, 10), strconv.FormatInt(rev1Expires, 10), "v1internal", "1.4.0", "1000494485", "--output", prevPath}, ioDiscard{}, cfg); err != nil {
		t.Fatal(err)
	}

	// Future issued_at_unix boundary: exact +300s accepted, +301s rejected.
	overFuture := cfg.now().Add(301 * time.Second).Unix()
	overExpires := overFuture + 86400
	if err := run([]string{"sign-v3", "2", strconv.FormatInt(overFuture, 10), strconv.FormatInt(overExpires, 10), "v1internal", "1.5.0", "1000494486", "--output", nextPath, "--previous", prevPath}, ioDiscard{}, cfg); !errors.Is(err, errManifestInvalid) {
		t.Fatalf("future issued_at_unix +301s accepted: %v", err)
	}
	if _, err := os.Lstat(nextPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("rejected future manifest wrote output")
	}

	exactFuture := cfg.now().Add(300 * time.Second).Unix()
	exactExpires := exactFuture + 86400
	if err := run([]string{"sign-v3", "2", strconv.FormatInt(exactFuture, 10), strconv.FormatInt(exactExpires, 10), "v1internal", "1.5.0", "1000494486", "--output", nextPath, "--previous", prevPath}, ioDiscard{}, cfg); err != nil {
		t.Fatalf("sign-v3 with --previous and +300s failed: %v", err)
	}
	doc, err := os.ReadFile(nextPath)
	if err != nil {
		t.Fatal(err)
	}
	dto, ok := verifyManifestV3(doc, publicKey)
	if !ok || dto.Revision != 2 || dto.IssuedAtUnix != exactFuture {
		t.Fatalf("unexpected rev 2 manifest: %#v/%t", dto, ok)
	}
	info, err := os.Lstat(nextPath)
	if err != nil || !safePublicFile(info) {
		t.Fatalf("rev 2 output metadata unsafe: %#v %v", info, err)
	}

	// Existing target must not be overwritten when --previous is provided.
	if err := run([]string{"sign-v3", "3", strconv.FormatInt(cfg.now().Unix(), 10), strconv.FormatInt(cfg.now().Unix()+86400, 10), "v1internal", "1.5.1", "1000494487", "--output", nextPath, "--previous", prevPath}, ioDiscard{}, cfg); !errors.Is(err, errManifestInvalid) {
		t.Fatalf("existing target accepted with --previous: %v", err)
	}
	afterDoc, err := os.ReadFile(nextPath)
	if err != nil || !bytes.Equal(doc, afterDoc) {
		t.Fatal("existing target mutated on rejected --previous write")
	}

	// Same path for --output and --previous rejected.
	if err := run([]string{"sign-v3", "3", strconv.FormatInt(cfg.now().Unix(), 10), strconv.FormatInt(cfg.now().Unix()+86400, 10), "v1internal", "1.5.1", "1000494487", "--output", prevPath, "--previous", prevPath}, ioDiscard{}, cfg); !errors.Is(err, errManifestInvalid) {
		t.Fatalf("identical output/previous accepted: %v", err)
	}

	// Non-monotonic revision (equal or lower than previous) rejected on fresh output.
	freshPath := filepath.Join(nextDir, "fresh.json")
	for _, rev := range []string{"1", "2"} {
		if err := run([]string{"sign-v3", rev, strconv.FormatInt(cfg.now().Unix(), 10), strconv.FormatInt(cfg.now().Unix()+86400, 10), "v1internal", "1.5.1", "1000494487", "--output", freshPath, "--previous", nextPath}, ioDiscard{}, cfg); !errors.Is(err, errManifestInvalid) {
			t.Fatalf("non-monotonic rev %s accepted: %v", rev, err)
		}
	}

	// Argument shape / duplicate flags / bad previous inputs rejected.
	symlinkPrev := filepath.Join(prevDir, "symlink.json")
	if err := os.Symlink(prevPath, symlinkPrev); err != nil {
		t.Fatal(err)
	}
	corruptPrev := filepath.Join(prevDir, "corrupt.json")
	if err := os.WriteFile(corruptPrev, []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	fifoPrev := filepath.Join(prevDir, "fifo.json")
	if err := unix.Mkfifo(fifoPrev, 0o644); err != nil {
		t.Fatal(err)
	}
	fifoOut := filepath.Join(nextDir, "fifo-out.json")
	if err := unix.Mkfifo(fifoOut, 0o644); err != nil {
		t.Fatal(err)
	}
	nowStr := strconv.FormatInt(cfg.now().Unix(), 10)
	expStr := strconv.FormatInt(cfg.now().Unix()+86400, 10)
	for _, bad := range [][]string{
		{"sign-v3", "3", nowStr, expStr, "v1internal", "1.5.1", "1000494487", "--previous", prevPath, "--output", freshPath},
		{"sign-v3", "3", nowStr, expStr, "v1internal", "1.5.1", "1000494487", "--output", freshPath, "--output", freshPath},
		{"sign-v3", "3", nowStr, expStr, "v1internal", "1.5.1", "1000494487", "--output", freshPath, "--previous", "relative.json"},
		{"sign-v3", "3", nowStr, expStr, "v1internal", "1.5.1", "1000494487", "--output", freshPath, "--previous", filepath.Join(prevDir, "missing.json")},
		{"sign-v3", "3", nowStr, expStr, "v1internal", "1.5.1", "1000494487", "--output", freshPath, "--previous", symlinkPrev},
		{"sign-v3", "3", nowStr, expStr, "v1internal", "1.5.1", "1000494487", "--output", freshPath, "--previous", corruptPrev},
		{"sign-v3", "3", nowStr, expStr, "v1internal", "1.5.1", "1000494487", "--output", freshPath, "--previous", fifoPrev},
		{"sign-v3", "1", nowStr, expStr, "v1internal", "1.5.1", "1000494487", "--output", fifoOut},
		{"sign-v3", "3", nowStr, expStr, "v1internal", "1.5.1", "1000494487", "--output", freshPath, "--previous", prevPath, "--previous", prevPath},
	} {
		if err := run(bad, ioDiscard{}, cfg); !errors.Is(err, errManifestInvalid) {
			t.Fatalf("bad args %v accepted: %v", bad, err)
		}
	}
	if _, err := os.Lstat(freshPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("rejected calls wrote fresh target")
	}

	// Verify descriptor-relative non-blocking FIFO rejection and Linkat EEXIST no-replace directly.
	prevDirHandle, prevBase, err := openValidatedV3Directory(fifoPrev, false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = prevDirHandle.Close() }()
	if _, _, err := readPublicManifest(int(prevDirHandle.Fd()), prevBase); !errors.Is(err, errManifestInvalid) {
		t.Fatalf("readPublicManifest accepted FIFO: %v", err)
	}
	nextDirHandle, nextBase, err := openValidatedV3Directory(nextPath, true)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = nextDirHandle.Close() }()
	if err := writePublicManifest(int(nextDirHandle.Fd()), nextBase, []byte("OVERWRITE SENTINEL\n"), true); !errors.Is(err, errManifestInvalid) {
		t.Fatalf("writePublicManifest noReplace overwrote existing target: %v", err)
	}
	if afterRace, err := os.ReadFile(nextPath); err != nil || !bytes.Equal(doc, afterRace) {
		t.Fatal("noReplace mutated existing target")
	}
	entries, err := os.ReadDir(nextDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".client-presentation-") {
			t.Fatalf("temp file retained after failed noReplace: %s", entry.Name())
		}
	}
}

func safeScratch(t *testing.T) string {
	t.Helper()
	return testhome.PrivateDir(t, ".w8ro-clientpresentation-test-")
}

func safePublicFile(info os.FileInfo) bool {
	if info == nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 ||
		info.Mode().Perm() != 0o644 || !ownedByCurrentUser(info) {
		return false
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && stat.Nlink == 1
}

func ownedByCurrentUser(info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && stat.Uid == uint32(os.Geteuid())
}
