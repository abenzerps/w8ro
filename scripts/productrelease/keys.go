package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/abenzerps/w8ro/scripts/internal/releasetrust"
	"golang.org/x/sys/unix"
)

func keygen(cfg configuration, output io.Writer) error {
	root, err := keyRoot(cfg)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	if err := absent(root, privateKeyName); err != nil {
		return err
	}
	tty, err := cfg.openTerminal()
	if err != nil {
		return failure("a terminal is required", err)
	}
	defer func() { _ = tty.close() }()
	primarySeed, backupSeed := make([]byte, ed25519.SeedSize), make([]byte, ed25519.SeedSize)
	defer clear(primarySeed)
	defer clear(backupSeed)
	if _, err := io.ReadFull(cfg.random, primarySeed); err != nil {
		return failure("key generation failed", err)
	}
	if _, err := io.ReadFull(cfg.random, backupSeed); err != nil {
		return failure("key generation failed", err)
	}
	primary, backup := ed25519.NewKeyFromSeed(primarySeed), ed25519.NewKeyFromSeed(backupSeed)
	defer clear(primary)
	defer clear(backup)
	if bytes.Equal(primary[32:], backup[32:]) {
		return failure("distinct keys are required", nil)
	}
	text := make([]byte, 45)
	defer clear(text)
	base64.StdEncoding.Encode(text[:44], backupSeed)
	text[44] = '\n'
	if err := tty.write(text); err != nil {
		return failure("backup display failed", err)
	}
	if err := tty.write([]byte("Clear the terminal history after storing the backup securely.\n")); err != nil {
		return failure("backup display failed", err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(primary)
	if err != nil {
		return failure("key encoding failed", err)
	}
	defer clear(der)
	encoded := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
	defer clear(encoded)
	prepared, err := prepareFile(root, encoded, 0o600, cfg.files)
	if err != nil {
		return err
	}
	defer prepared.cleanup()
	committed, err := prepared.commit(privateKeyName)
	if err != nil {
		if committed {
			prepared.removeCommitted(privateKeyName)
		}
		return err
	}
	var primaryPin, backupPin [32]byte
	copy(primaryPin[:], primary[32:])
	copy(backupPin[:], backup[32:])
	if _, err := fmt.Fprintf(output, "primary: %#v\nbackup: %#v\n", primaryPin, backupPin); err != nil {
		return failure("public pin output failed", err)
	}
	return nil
}

func readBackup(cfg configuration) (ed25519.PrivateKey, error) {
	tty, err := cfg.openTerminal()
	if err != nil {
		return nil, failure("a terminal is required", err)
	}
	defer func() { _ = tty.close() }()
	if err := tty.write([]byte("Backup (hidden): ")); err != nil {
		return nil, failure("backup input failed", err)
	}
	text, err := tty.read()
	defer clear(text)
	if err != nil {
		return nil, failure("backup input failed", err)
	}
	if err := tty.write([]byte("\n")); err != nil {
		return nil, failure("backup input failed", err)
	}
	if len(text) != 44 {
		return nil, failure("invalid backup", nil)
	}
	seed := make([]byte, base64.StdEncoding.DecodedLen(len(text)))
	defer clear(seed)
	n, err := base64.StdEncoding.Strict().Decode(seed, text)
	if err != nil || n != ed25519.SeedSize {
		return nil, failure("invalid backup", err)
	}
	return ed25519.NewKeyFromSeed(seed[:n]), nil
}

func verifyBackup(cfg configuration, output io.Writer) error {
	if len(cfg.pins) != 2 || cfg.pins[0] == cfg.pins[1] {
		return failure("two distinct pins are required", nil)
	}
	root, err := keyRoot(cfg)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	primary, err := readPrimary(cfg)
	if err != nil {
		return err
	}
	defer clear(primary)
	if !bytes.Equal(primary[32:], cfg.pins[0][:]) {
		return failure("primary_pin_mismatch", nil)
	}
	key, err := readBackup(cfg)
	if err != nil {
		return err
	}
	defer clear(key)
	if !bytes.Equal(key[32:], cfg.pins[1][:]) {
		return failure("backup does not match backup pin", nil)
	}
	if _, err := compatibilityPublic(cfg, root); err != nil {
		return err
	}
	if err := storePinRecord(cfg, root); err != nil {
		return err
	}
	if _, err := fmt.Fprintln(output, "Backup verified."); err != nil {
		return failure("status output failed", err)
	}
	return nil
}

func readPrimary(cfg configuration) (ed25519.PrivateKey, error) {
	root, err := keyRoot(cfg)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	fd, err := unix.Openat(int(root.Fd()), privateKeyName, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, failure("key unavailable", err)
	}
	file := os.NewFile(uintptr(fd), privateKeyName)
	defer func() { _ = file.Close() }()
	var before unix.Stat_t
	if err := unix.Fstat(fd, &before); err != nil || !safeRegular(before, 0o600) || before.Size <= 0 || before.Size > 4096 {
		return nil, failure("unsafe key file", err)
	}
	// Allocate once: growing buffers could leave earlier secret copies to GC.
	raw := make([]byte, 4097)
	defer clear(raw)
	n, err := io.ReadFull(file, raw)
	if (err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF)) || n > 4096 || int64(n) != before.Size {
		return nil, failure("key read failed", err)
	}
	var after, current unix.Stat_t
	if unix.Fstat(fd, &after) != nil || unix.Fstatat(int(root.Fd()), privateKeyName, &current, unix.AT_SYMLINK_NOFOLLOW) != nil ||
		!safeRegular(after, 0o600) || !safeRegular(current, 0o600) || before.Dev != current.Dev || before.Ino != current.Ino ||
		before.Size != after.Size || before.Mtim != after.Mtim || before.Ctim != after.Ctim {
		return nil, failure("key changed during read", nil)
	}
	key, err := releasetrust.ParsePrivateKey(raw[:n])
	if err != nil {
		if errors.Is(err, releasetrust.ErrInvalidKeyType) {
			return nil, failure("invalid key type", err)
		}
		return nil, failure("invalid key encoding", err)
	}
	return key, nil
}

func signingKey(cfg configuration, backup bool) (ed25519.PrivateKey, error) {
	var key ed25519.PrivateKey
	var err error
	if backup {
		key, err = readBackup(cfg)
	} else {
		key, err = readPrimary(cfg)
	}
	if err != nil {
		return nil, err
	}
	for _, pin := range cfg.pins {
		if bytes.Equal(key[32:], pin[:]) {
			return key, nil
		}
	}
	clear(key)
	return nil, failure("signing key is not pinned", nil)
}
