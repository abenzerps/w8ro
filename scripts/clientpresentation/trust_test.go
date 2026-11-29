package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"github.com/abenzerps/w8ro/scripts/internal/releasetrust"
	"os"
	"path/filepath"
	"testing"
)

func writeTestRecord(t *testing.T, cfg configuration) {
	t.Helper()
	pins, err := releasetrust.Expected(cfg.productPins, cfg.publicKey)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(pins)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfg.privateRoot, releasetrust.RecordName), append(raw, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestPinRecordRejectsBeforeKeyLockOrOutput(t *testing.T) {
	for _, command := range []string{"sign-v3"} {
		for _, condition := range []string{"missing", "invalid", "different", "mode", "symlink", "hardlink", "oversize"} {
			t.Run(command+"/"+condition, func(t *testing.T) {
				cfg := testConfiguration(t)
				writeTestRecord(t, cfg)
				// The private key and lock are absent: a later key read would return another
				// error and a transaction would leave a lock behind.
				record := filepath.Join(cfg.privateRoot, releasetrust.RecordName)
				var err error
				switch condition {
				case "missing":
					err = os.Remove(record)
				case "invalid":
					err = os.WriteFile(record, []byte("SENTINEL NOT JSON"), 0o600)
				case "different":
					cfg.productPins[1][0] ^= 1
				case "mode":
					err = os.Chmod(record, 0o640)
				case "symlink":
					err = os.Rename(record, record+".original")
					if err == nil {
						err = os.Symlink(record+".original", record)
					}
				case "hardlink":
					err = os.Link(record, record+".other")
				case "oversize":
					err = os.Truncate(record, 1025)
				}
				if err != nil {
					t.Fatal(err)
				}
				args := []string{command, "1", "1793577600", "1793664000", "v1internal", "1.1.13", "123", "--output", filepath.Join(cfg.repositoryRoot, "manifest.json")}
				before, err := os.ReadDir(cfg.privateRoot)
				if err != nil {
					t.Fatal(err)
				}
				var output bytes.Buffer
				err = run(args, &output, cfg)
				if !errors.Is(err, releasetrust.ErrRecord) || publicError(err) != "pin_record_invalid" || output.Len() != 0 {
					t.Fatalf("record rejection = %v", err)
				}
				after, err := os.ReadDir(cfg.privateRoot)
				if err != nil || len(before) != len(after) {
					t.Fatal("record rejection created lock/temp")
				}
				for i := range before {
					if before[i].Name() != after[i].Name() {
						t.Fatal("root entries changed")
					}
				}
				if _, err := os.Lstat(filepath.Join(cfg.privateRoot, privateLockName)); !errors.Is(err, os.ErrNotExist) {
					t.Fatal("record rejection touched lock")
				}
				entries, err := os.ReadDir(cfg.repositoryRoot)
				if err != nil || len(entries) != 0 {
					t.Fatal("record rejection wrote output")
				}
			})
		}
	}
}
