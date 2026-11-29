package update

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/abenzerps/w8ro/internal/config"
	"github.com/abenzerps/w8ro/internal/localfs"
)

const backgroundSettingsLimit = 256

type backgroundSettings struct {
	SchemaVersion    int64 `json:"schema_version"`
	BackgroundChecks bool  `json:"background_checks"`
}

func encodeBackgroundSettings(enabled bool) []byte {
	// This closed scalar schema cannot fail JSON encoding.
	raw, _ := json.MarshalIndent(backgroundSettings{SchemaVersion: 1, BackgroundChecks: enabled}, "", "  ")
	return append(raw, '\n')
}

// ReadBackgroundChecks is a lock-free, read-only observation. Only an absent
// file defaults to enabled; an unreadable, unsafe or invalid file fails closed.
func ReadBackgroundChecks(ctx context.Context, home string) (bool, error) {
	entry, err := stateEntry(home, config.UpdateSettingsFileName)
	if err != nil {
		return false, backgroundSettingsFailure(err, false)
	}
	raw, exists, err := entry.Read(ctx, backgroundSettingsLimit)
	if err != nil {
		return false, backgroundSettingsFailure(err, false)
	}
	if !exists {
		return true, nil
	}
	return decodeBackgroundSettings(raw)
}

func decodeBackgroundSettings(raw []byte) (bool, error) {
	if len(raw) > backgroundSettingsLimit {
		return false, failure("update_settings_invalid")
	}
	var settings backgroundSettings
	if err := json.Unmarshal(raw, &settings); err != nil {
		return false, &Error{Code: "update_settings_invalid", cause: err}
	}
	if settings.SchemaVersion != 1 || !bytes.Equal(raw, encodeBackgroundSettings(settings.BackgroundChecks)) {
		return false, failure("update_settings_invalid")
	}
	return settings.BackgroundChecks, nil
}

// SetBackgroundChecks atomically records an explicit user preference. It may
// reset invalid content, including an oversized file, but never an unsafe path.
func SetBackgroundChecks(ctx context.Context, home string, enabled bool) error {
	entry, err := stateEntry(home, config.UpdateSettingsFileName)
	if err != nil {
		return backgroundSettingsFailure(err, true)
	}
	if ctx == nil {
		return failure("update_settings_write_failed")
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	raw := encodeBackgroundSettings(enabled)
	err = entry.WithExclusiveRecovery(ctx, backgroundSettingsLimit, func(current []byte, exists, oversize bool, replace func([]byte) error) error {
		if exists && !oversize && bytes.Equal(current, raw) {
			return nil
		}
		return replace(raw)
	})
	if err != nil {
		return backgroundSettingsFailure(err, true)
	}
	return nil
}

func backgroundSettingsFailure(err error, writing bool) error {
	code := "update_settings_unavailable"
	if writing {
		code = "update_settings_write_failed"
	}
	if errors.Is(err, config.ErrInvalidHome) {
		code = "permission_denied"
	}
	var fsErr *localfs.Error
	if errors.As(err, &fsErr) {
		switch fsErr.Code() {
		case localfs.CodeDurability:
			// A published value may already be durable. Never mask this with a
			// cancellation found deeper in the error chain.
			return &Error{Code: code, cause: err}
		case localfs.CodeInvalidArgument, localfs.CodeParentUnsafe, localfs.CodeRootUnsafe, localfs.CodeTargetUnsafe,
			localfs.CodeLockUnsafe, localfs.CodeTemporaryUnsafe:
			code = "permission_denied"
		case localfs.CodeTooLarge:
			code = "update_settings_invalid"
		}
	}
	if errors.Is(err, context.Canceled) {
		code = "interrupted"
	}
	return &Error{Code: code, cause: err}
}
