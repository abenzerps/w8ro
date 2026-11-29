package main

import (
	"context"
	"errors"
	"os"

	"github.com/abenzerps/w8ro/scripts/internal/releasetrust"
)

func checkPinRecord(cfg configuration) error {
	// Preserve the missing-root result before the read-only record path.
	if _, err := os.Lstat(cfg.privateRoot); errors.Is(err, os.ErrNotExist) {
		return errReleaseRootMissing
	}
	entry, err := privateEntry(cfg, releasetrust.RecordName)
	if err != nil {
		return releasetrust.ErrRecord
	}
	expected, expectedErr := releasetrust.Expected(cfg.productPins, cfg.publicKey)
	if err = releasetrust.Match(context.Background(), entry, expected); err != nil {
		for _, code := range []error{errReleaseRootMissing, errReleaseRootVolume, errReleaseRootStat} {
			if errors.Is(err, code) {
				return code
			}
		}
		return releasetrust.ErrRecord
	}
	if expectedErr != nil {
		return releasetrust.ErrRecord
	}
	return nil
}
