package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/abenzerps/w8ro/internal/localfs"
	"github.com/abenzerps/w8ro/internal/productchannel"
	"github.com/abenzerps/w8ro/internal/providers/googlegemini/clientpresentationtrust"
	"github.com/abenzerps/w8ro/scripts/internal/releasetrust"
	"golang.org/x/sys/unix"
)

const (
	privateRootName  = ".w8ro-release"
	privateKeyName   = "google-gemini-client-presentation-ed25519.pem"
	privateLockName  = "mutation.lock"
	manifestMaxBytes = 4 * 1024
	privateMaxBytes  = 4 * 1024
	operationTimeout = 5 * time.Second
)

type configuration struct {
	statVolume     func(int, *unix.Stat_t) error
	now            func() time.Time
	privateRoot    string
	repositoryRoot string
	publicKey      [ed25519.PublicKeySize]byte
	productPins    [][32]byte
}

func (c configuration) currentTime() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

var (
	errKeyUnavailable     = errors.New("signing key unavailable")
	errManifestInvalid    = errors.New("manifest invalid")
	errReleaseRootMissing = errors.New("release_root_missing")
	errReleaseRootVolume  = errors.New("release_root_not_separate_volume")
	errReleaseRootStat    = errors.New("release_root_stat_failed")
)

func main() {
	configuration, err := productionConfiguration()
	if err != nil {
		fmt.Fprintln(os.Stderr, "clientpresentation: environment unavailable")
		os.Exit(1)
	}
	if err := run(os.Args[1:], os.Stdout, configuration); err != nil {
		fmt.Fprintln(os.Stderr, "clientpresentation:", publicError(err))
		os.Exit(1)
	}
}

func productionConfiguration() (configuration, error) {
	owner, err := user.Current()
	if err != nil || owner == nil || owner.Uid != strconv.Itoa(os.Geteuid()) ||
		owner.HomeDir == "" || !filepath.IsAbs(owner.HomeDir) || filepath.Clean(owner.HomeDir) != owner.HomeDir {
		return configuration{}, errKeyUnavailable
	}
	repositoryRoot, err := findRepositoryRoot()
	if err != nil {
		return configuration{}, err
	}
	return configuration{
		now:            time.Now,
		privateRoot:    filepath.Join(owner.HomeDir, privateRootName),
		repositoryRoot: repositoryRoot,
		publicKey:      clientpresentationtrust.PublicKey(),
		productPins:    productchannel.PinnedKeys(),
	}, nil
}

func findRepositoryRoot() (string, error) {
	current, err := os.Getwd()
	if err != nil {
		return "", errManifestInvalid
	}
	current, err = filepath.Abs(current)
	if err != nil {
		return "", errManifestInvalid
	}
	for {
		modulePath := filepath.Join(current, "go.mod")
		module, readErr := os.ReadFile(modulePath)
		if readErr == nil && bytes.HasPrefix(module, []byte("module github.com/abenzerps/w8ro\n")) {
			return current, nil
		}
		parent := filepath.Dir(current)
		if parent == current {
			return "", errManifestInvalid
		}
		current = parent
	}
}

func run(arguments []string, output io.Writer, configuration configuration) error {
	if output == nil || !validConfiguration(configuration) {
		return errManifestInvalid
	}
	if len(arguments) == 1 && arguments[0] == "init-key" {
		publicKey, err := initializeKey(configuration)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(output, "public_key_base64=%s\n", base64.StdEncoding.EncodeToString(publicKey[:]))
		return err
	}
	if (len(arguments) == 9 || len(arguments) == 11) && arguments[0] == "sign-v3" && arguments[7] == "--output" {
		previous := ""
		if len(arguments) == 11 {
			if arguments[9] != "--previous" || !filepath.IsAbs(arguments[10]) || filepath.Clean(arguments[10]) != arguments[10] {
				return errManifestInvalid
			}
			previous = arguments[10]
		}
		revision, okRevision := parseRevision(arguments[1])
		issuedAt, okIssued := parseUnixSeconds(arguments[2])
		expiresAt, okExpires := parseUnixSeconds(arguments[3])
		if !okRevision || !okIssued || !okExpires || !validValidityWindow(issuedAt, expiresAt) ||
			time.Unix(issuedAt, 0).After(configuration.currentTime().Add(300*time.Second)) ||
			!validPersonalAPIVersion(arguments[4]) || !validVersion(arguments[5]) || !validChangelist(arguments[6]) ||
			!filepath.IsAbs(arguments[8]) || filepath.Clean(arguments[8]) != arguments[8] ||
			(previous != "" && previous == arguments[8]) {
			return errManifestInvalid
		}
		return signManifestV3(configuration, revision, issuedAt, expiresAt, arguments[4], arguments[5], arguments[6], arguments[8], previous)
	}
	return errManifestInvalid
}

func validConfiguration(configuration configuration) bool {
	return filepath.IsAbs(configuration.privateRoot) && filepath.Clean(configuration.privateRoot) == configuration.privateRoot &&
		filepath.IsAbs(configuration.repositoryRoot) && filepath.Clean(configuration.repositoryRoot) == configuration.repositoryRoot
}

func initializeKey(configuration configuration) ([ed25519.PublicKeySize]byte, error) {
	entry, err := privateKeyEntry(configuration)
	if err != nil {
		return [ed25519.PublicKeySize]byte{}, errKeyUnavailable
	}
	ctx, cancel := context.WithTimeout(context.Background(), operationTimeout)
	defer cancel()
	var projected [ed25519.PublicKeySize]byte
	err = entry.WithExclusive(ctx, privateMaxBytes, func(current []byte, exists bool, replace func([]byte) error) error {
		if exists {
			privateKey, parseErr := parsePrivateKey(current)
			if parseErr != nil {
				return parseErr
			}
			defer clear(privateKey)
			copy(projected[:], privateKey.Public().(ed25519.PublicKey))
			return nil
		}
		publicKey, privateKey, generateErr := ed25519.GenerateKey(rand.Reader)
		if generateErr != nil {
			return errKeyUnavailable
		}
		defer clear(privateKey)
		der, marshalErr := x509.MarshalPKCS8PrivateKey(privateKey)
		if marshalErr != nil {
			return errKeyUnavailable
		}
		defer clear(der)
		document := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
		if len(document) == 0 || len(document) > privateMaxBytes {
			clear(document)
			return errKeyUnavailable
		}
		defer clear(document)
		if replaceErr := replace(document); replaceErr != nil {
			return errKeyUnavailable
		}
		copy(projected[:], publicKey)
		return nil
	})
	if err != nil {
		return [ed25519.PublicKeySize]byte{}, privateOperationError(err)
	}
	return projected, nil
}

func privateKeyEntry(configuration configuration) (*localfs.ScopedEntry, error) {
	return privateEntry(configuration, privateKeyName)
}
func privateEntry(configuration configuration, name string) (*localfs.ScopedEntry, error) {
	target, err := localfs.NewEntryName(name)
	if err != nil {
		return nil, err
	}
	lock, err := localfs.NewEntryName(privateLockName)
	if err != nil {
		return nil, err
	}
	return localfs.NewExistingScopedEntry(configuration.privateRoot, target, lock, func(homeFD, rootFD int) error {
		stat := configuration.statVolume
		if stat == nil {
			stat = unix.Fstat
		}
		var home, root unix.Stat_t
		if stat(homeFD, &home) != nil || stat(rootFD, &root) != nil {
			return errReleaseRootStat
		}
		if home.Dev == root.Dev {
			return errReleaseRootVolume
		}
		return nil
	})
}

func withPrivateKey(configuration configuration, callback func(ed25519.PrivateKey) error) error {
	if callback == nil {
		return errKeyUnavailable
	}
	entry, err := privateKeyEntry(configuration)
	if err != nil {
		return errKeyUnavailable
	}
	if err := checkPinRecord(configuration); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), operationTimeout)
	defer cancel()
	err = entry.WithExclusive(ctx, privateMaxBytes, func(current []byte, exists bool, _ func([]byte) error) error {
		if !exists {
			return errKeyUnavailable
		}
		privateKey, parseErr := parsePrivateKey(current)
		if parseErr != nil {
			return parseErr
		}
		defer clear(privateKey)
		return callback(privateKey)
	})
	if err != nil {
		if errors.Is(err, errManifestInvalid) {
			return errManifestInvalid
		}
		return privateOperationError(err)
	}
	return nil
}

func privateOperationError(err error) error {
	for _, code := range []error{errReleaseRootMissing, errReleaseRootVolume, errReleaseRootStat} {
		if errors.Is(err, code) {
			return code
		}
	}
	if errors.Is(err, os.ErrNotExist) {
		return errReleaseRootMissing
	}
	return errKeyUnavailable
}

func parsePrivateKey(document []byte) (ed25519.PrivateKey, error) {
	key, err := releasetrust.ParsePrivateKey(document)
	if err != nil {
		return nil, errKeyUnavailable
	}
	return key, nil
}

func openValidatedV3Directory(target string, requireOwnParent bool) (*os.File, string, error) {
	if !filepath.IsAbs(target) || filepath.Clean(target) != target {
		return nil, "", errManifestInvalid
	}
	base := filepath.Base(target)
	if base == "." || base == "/" {
		return nil, "", errManifestInvalid
	}
	directory := filepath.Dir(target)
	euid := uint32(os.Geteuid()) //nolint:gosec // Native file descriptors, ownership IDs and mode bits preserve their OS representation.
	fd, err := unix.Open("/", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, "", errManifestInvalid
	}
	var stat unix.Stat_t
	if unix.Fstat(fd, &stat) != nil || stat.Mode&unix.S_IFMT != unix.S_IFDIR || stat.Mode&0o022 != 0 ||
		(stat.Uid != 0 && stat.Uid != euid) {
		_ = unix.Close(fd)
		return nil, "", errManifestInvalid
	}
	for _, part := range strings.Split(strings.TrimPrefix(directory, "/"), "/") {
		if part == "" {
			continue
		}
		next, openErr := unix.Openat(fd, part, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		_ = unix.Close(fd)
		if openErr != nil {
			return nil, "", errManifestInvalid
		}
		fd = next
		if unix.Fstat(fd, &stat) != nil || stat.Mode&unix.S_IFMT != unix.S_IFDIR || stat.Mode&0o022 != 0 ||
			(stat.Uid != 0 && stat.Uid != euid) {
			_ = unix.Close(fd)
			return nil, "", errManifestInvalid
		}
	}
	if requireOwnParent && stat.Uid != euid {
		_ = unix.Close(fd)
		return nil, "", errManifestInvalid
	}
	return os.NewFile(uintptr(fd), directory), base, nil
}

func safePublicStat(stat unix.Stat_t) bool {
	euid := uint32(os.Geteuid()) //nolint:gosec // Native file descriptors, ownership IDs and mode bits preserve their OS representation.
	return stat.Mode&unix.S_IFMT == unix.S_IFREG && uint32(stat.Mode)&0o7777 == 0o644 &&
		stat.Uid == euid && stat.Nlink == 1
}

func readPublicManifest(dirFD int, base string) ([]byte, bool, error) {
	fd, err := unix.Openat(dirFD, base, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOENT) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, errManifestInvalid
	}
	file := os.NewFile(uintptr(fd), base)
	defer func() { _ = file.Close() }()
	var before unix.Stat_t
	if unix.Fstat(fd, &before) != nil || !safePublicStat(before) || before.Size <= 0 || before.Size > manifestMaxBytes {
		return nil, false, errManifestInvalid
	}
	document, err := io.ReadAll(io.LimitReader(file, manifestMaxBytes+1))
	if err != nil || int64(len(document)) != before.Size || len(document) == 0 || len(document) > manifestMaxBytes {
		clear(document)
		return nil, false, errManifestInvalid
	}
	var after, current unix.Stat_t
	if unix.Fstat(fd, &after) != nil || !safePublicStat(after) ||
		after.Dev != before.Dev || after.Ino != before.Ino || after.Size != before.Size || after.Mode != before.Mode ||
		unix.Fstatat(dirFD, base, &current, unix.AT_SYMLINK_NOFOLLOW) != nil || !safePublicStat(current) ||
		current.Dev != before.Dev || current.Ino != before.Ino || current.Size != before.Size || current.Mode != before.Mode {
		clear(document)
		return nil, false, errManifestInvalid
	}
	return document, true, nil
}

func writePublicManifest(dirFD int, base string, document []byte, noReplace bool) error {
	var existing unix.Stat_t
	if err := unix.Fstatat(dirFD, base, &existing, unix.AT_SYMLINK_NOFOLLOW); err == nil {
		if noReplace || !safePublicStat(existing) {
			return errManifestInvalid
		}
	} else if !errors.Is(err, unix.ENOENT) {
		return errManifestInvalid
	}
	var tempFile *os.File
	var tempFD int
	var tempName string
	for range 32 {
		var suffix [16]byte
		if _, err := rand.Read(suffix[:]); err != nil {
			return errManifestInvalid
		}
		candidate := ".client-presentation-" + hex.EncodeToString(suffix[:])
		fd, err := unix.Openat(dirFD, candidate, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o644)
		if errors.Is(err, unix.EEXIST) {
			continue
		}
		if err != nil {
			return errManifestInvalid
		}
		tempFD = fd
		tempName = candidate
		tempFile = os.NewFile(uintptr(fd), candidate)
		break
	}
	if tempFile == nil {
		return errManifestInvalid
	}
	defer func() {
		_ = tempFile.Close()
		if tempName != "" {
			_ = unix.Unlinkat(dirFD, tempName, 0)
		}
	}()
	if err := unix.Fchmod(tempFD, 0o644); err != nil {
		return errManifestInvalid
	}
	if n, err := tempFile.Write(document); err != nil || n != len(document) {
		return errManifestInvalid
	}
	if err := unix.Fsync(tempFD); err != nil {
		return errManifestInvalid
	}
	var tempStat unix.Stat_t
	if unix.Fstat(tempFD, &tempStat) != nil || !safePublicStat(tempStat) || tempStat.Size != int64(len(document)) {
		return errManifestInvalid
	}
	if err := tempFile.Close(); err != nil {
		return errManifestInvalid
	}
	if noReplace {
		if err := unix.Linkat(dirFD, tempName, dirFD, base, 0); err != nil {
			return errManifestInvalid
		}
		if err := unix.Unlinkat(dirFD, tempName, 0); err != nil {
			return errManifestInvalid
		}
		tempName = ""
		var finalStat unix.Stat_t
		if unix.Fstatat(dirFD, base, &finalStat, unix.AT_SYMLINK_NOFOLLOW) != nil || !safePublicStat(finalStat) ||
			finalStat.Dev != tempStat.Dev || finalStat.Ino != tempStat.Ino {
			return errManifestInvalid
		}
	} else {
		if err := unix.Renameat(dirFD, tempName, dirFD, base); err != nil {
			return errManifestInvalid
		}
		tempName = ""
	}
	if err := unix.Fsync(dirFD); err != nil {
		return errManifestInvalid
	}
	return nil
}

func canonicalJSON(value any) ([]byte, bool) { return releasetrust.CanonicalJSON(value) }

func parseRevision(value string) (uint64, bool) {
	if value == "" || value[0] == '0' {
		return 0, false
	}
	revision, err := strconv.ParseUint(value, 10, 64)
	return revision, err == nil && revision > 0 && strconv.FormatUint(revision, 10) == value
}

func validVersion(value string) bool { return releasetrust.ValidVersion(value) }

func publicError(err error) string {
	switch {
	case errors.Is(err, errReleaseRootMissing), errors.Is(err, errReleaseRootVolume), errors.Is(err, errReleaseRootStat):
		return privateOperationError(err).Error()
	case errors.Is(err, releasetrust.ErrRecord):
		return releasetrust.ErrRecord.Error()
	case errors.Is(err, errKeyUnavailable):
		return "signing key unavailable"
	default:
		return "request rejected"
	}
}

func parseUnixSeconds(value string) (int64, bool) {
	if value == "" || (len(value) > 1 && value[0] == '0') {
		return 0, false
	}
	seconds, err := strconv.ParseInt(value, 10, 64)
	if err != nil || seconds <= 0 || strconv.FormatInt(seconds, 10) != value {
		return 0, false
	}
	return seconds, true
}

func validValidityWindow(issuedAt, expiresAt int64) bool {
	return releasetrust.ValidValidityWindow(issuedAt, expiresAt)
}

func validPersonalAPIVersion(value string) bool { return releasetrust.ValidPersonalAPIVersion(value) }

type manifestV3DTO = releasetrust.ManifestV3DTO

type unsignedManifestV3DTO = releasetrust.UnsignedManifestV3DTO

func verifyManifestV3(document []byte, publicKey [ed25519.PublicKeySize]byte) (manifestV3DTO, bool) {
	return releasetrust.VerifyManifestV3(document, publicKey)
}

func validChangelist(value string) bool { return releasetrust.ValidChangelist(value) }

func checkV3TargetState(dirFD int, base string, requireAbsent bool) error {
	var stat unix.Stat_t
	if err := unix.Fstatat(dirFD, base, &stat, unix.AT_SYMLINK_NOFOLLOW); err == nil {
		if requireAbsent || !safePublicStat(stat) {
			return errManifestInvalid
		}
	} else if !errors.Is(err, unix.ENOENT) {
		return errManifestInvalid
	}
	return nil
}

func signManifestV3(configuration configuration, revision uint64, issuedAt, expiresAt int64, apiVersion, version, changelist, target, previous string) error {
	// Validate and hold open the public destination/source directories before opening the private key.
	outDir, outBase, err := openValidatedV3Directory(target, true)
	if err != nil {
		return err
	}
	defer func() { _ = outDir.Close() }()
	outFD := int(outDir.Fd())
	if err := checkV3TargetState(outFD, outBase, previous != ""); err != nil {
		return err
	}
	var prevDir *os.File
	var prevBase string
	if previous != "" {
		if previous == target {
			return errManifestInvalid
		}
		prevDir, prevBase, err = openValidatedV3Directory(previous, false)
		if err != nil {
			return err
		}
		defer func() { _ = prevDir.Close() }()
		var prevStat unix.Stat_t
		if unix.Fstatat(int(prevDir.Fd()), prevBase, &prevStat, unix.AT_SYMLINK_NOFOLLOW) != nil || !safePublicStat(prevStat) {
			return errManifestInvalid
		}
	}
	return withPrivateKey(configuration, func(privateKey ed25519.PrivateKey) error {
		if !bytes.Equal(privateKey.Public().(ed25519.PublicKey), configuration.publicKey[:]) {
			return errKeyUnavailable
		}
		if previous != "" {
			if err := checkV3TargetState(outFD, outBase, true); err != nil {
				return err
			}
			prevDocument, prevExists, err := readPublicManifest(int(prevDir.Fd()), prevBase)
			if err != nil || !prevExists {
				return errManifestInvalid
			}
			defer clear(prevDocument)
			prevManifest, ok := verifyManifestV3(prevDocument, configuration.publicKey)
			if !ok || revision <= prevManifest.Revision {
				return errManifestInvalid
			}
		} else {
			current, exists, err := readPublicManifest(outFD, outBase)
			if err != nil {
				return err
			}
			defer clear(current)
			if exists {
				existing, ok := verifyManifestV3(current, configuration.publicKey)
				if !ok || revision <= existing.Revision {
					return errManifestInvalid
				}
			} else if revision != 1 {
				return errManifestInvalid
			}
		}
		dto := manifestV3DTO{SchemaVersion: 3, CompatibilityGeneration: 3, Revision: revision,
			IssuedAtUnix: issuedAt, ExpiresAtUnix: expiresAt, PersonalAPIVersion: apiVersion,
			PersonalClientVersion: version, PersonalClientChangelist: changelist}
		unsigned, ok := canonicalJSON(unsignedManifestV3DTO{SchemaVersion: dto.SchemaVersion,
			CompatibilityGeneration: dto.CompatibilityGeneration, Revision: dto.Revision, IssuedAtUnix: dto.IssuedAtUnix,
			ExpiresAtUnix: dto.ExpiresAtUnix, PersonalAPIVersion: dto.PersonalAPIVersion,
			PersonalClientVersion: dto.PersonalClientVersion, PersonalClientChangelist: dto.PersonalClientChangelist})
		if !ok {
			return errManifestInvalid
		}
		message := append([]byte(clientpresentationtrust.SigningDomainV3), unsigned...)
		signature := ed25519.Sign(privateKey, message)
		clear(message)
		dto.Signature = base64.StdEncoding.EncodeToString(signature)
		clear(signature)
		document, ok := canonicalJSON(dto)
		if !ok {
			return errManifestInvalid
		}
		defer clear(document)
		if _, ok := verifyManifestV3(document, configuration.publicKey); !ok {
			return errManifestInvalid
		}
		return writePublicManifest(outFD, outBase, document, previous != "")
	})
}
