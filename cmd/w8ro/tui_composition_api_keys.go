package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	"github.com/abenzerps/w8ro/internal/tui"
)

type tuiStateRepositorySource interface {
	Load(context.Context) (app.StateSnapshot, error)
}

type tuiAPIKeysAdapter struct {
	stateSource tuiStateRepositorySource
}

func (adapter tuiAPIKeysAdapter) ReadAPIKeys(
	ctx context.Context,
) ([]tui.APIKeyRow, error) {
	if adapter.stateSource == nil || ctx == nil || ctx.Err() != nil {
		return nil, errTUIFactUnavailable
	}
	budgetCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	if stateRepo, ok := adapter.stateSource.(app.StateRepository); ok {
		if mgmt, err := app.NewAPIKeyManagement(stateRepo, time.Now, nil); err == nil {
			facts, err := mgmt.List(budgetCtx)
			if err != nil {
				return nil, errTUIFactUnavailable
			}
			rows := make([]tui.APIKeyRow, len(facts))
			for i, f := range facts {
				rows[i] = tui.APIKeyRow{
					KeyID:     f.KeyID.String(),
					Name:      f.Name.String(),
					CreatedAt: f.CreatedAt.String(),
				}
			}
			return rows, nil
		}
	}

	snapshot, err := adapter.stateSource.Load(budgetCtx)
	defer snapshot.Dispose()
	if err != nil {
		return nil, errTUIFactUnavailable
	}
	if err := snapshot.Validate(); err != nil {
		return nil, errTUIFactUnavailable
	}

	rows := make([]tui.APIKeyRow, 0, len(snapshot.GenericAPIKeys))
	for _, key := range snapshot.GenericAPIKeys {
		rows = append(rows, tui.APIKeyRow{
			KeyID:     key.ID.String(),
			Name:      key.Name.String(),
			CreatedAt: key.CreatedAt.String(),
		})
	}
	return rows, nil
}

func (adapter tuiAPIKeysAdapter) ValidateKeyName(name string) error {
	label, err := accounts.ParseDisplayLabel(name)
	if err != nil {
		return err
	}
	return app.ValidateAPIKeyCreateName(label)
}

func (adapter tuiAPIKeysAdapter) CreateAPIKey(
	ctx context.Context,
	name string,
) (tui.APIKeyCreationResult, error) {
	if adapter.stateSource == nil || ctx == nil || ctx.Err() != nil {
		return nil, errTUIFactUnavailable
	}
	budgetCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	label, err := accounts.ParseDisplayLabel(name)
	if err != nil {
		return nil, err
	}
	if err := app.ValidateAPIKeyCreateName(label); err != nil {
		return nil, err
	}
	stateRepo, ok := adapter.stateSource.(app.StateRepository)
	if !ok {
		return nil, errTUIFactUnavailable
	}
	mgmt, err := app.NewAPIKeyManagement(stateRepo, time.Now, nil)
	if err != nil || mgmt == nil {
		return nil, errTUIFactUnavailable
	}

	result, err := mgmt.Create(budgetCtx, label)
	if err != nil {
		var attemptErr *app.CreateAttemptError
		if errors.As(err, &attemptErr) && attemptErr.AttemptKeyID().String() != "" {
			return nil, apiKeyAttemptError{
				err:       err,
				attemptID: attemptErr.AttemptKeyID().String(),
			}
		}
		return nil, errors.New(normalizeAPIKeyError(err))
	}
	return tuiAPIKeyCreationResultWrapper{inner: result}, nil
}

func (adapter tuiAPIKeysAdapter) DeleteAPIKey(
	ctx context.Context,
	keyID string,
) error {
	if adapter.stateSource == nil || ctx == nil || ctx.Err() != nil {
		return errTUIFactUnavailable
	}
	budgetCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	parsedID, err := app.ParseGenericAPIKeyID(keyID)
	if err != nil {
		return err
	}
	stateRepo, ok := adapter.stateSource.(app.StateRepository)
	if !ok {
		return errTUIFactUnavailable
	}
	mgmt, err := app.NewAPIKeyManagement(stateRepo, time.Now, nil)
	if err != nil || mgmt == nil {
		return errTUIFactUnavailable
	}

	_, err = mgmt.Delete(budgetCtx, parsedID)
	if err != nil {
		return errors.New(normalizeAPIKeyError(err))
	}
	return nil
}

type tuiAPIKeyCreationResultWrapper struct {
	inner app.APIKeyCreationResult
}

func (w tuiAPIKeyCreationResultWrapper) KeyID() string {
	return w.inner.KeyID().String()
}

func (w tuiAPIKeyCreationResultWrapper) Name() string {
	return w.inner.Name().String()
}

func (w tuiAPIKeyCreationResultWrapper) CreatedAt() string {
	return w.inner.CreatedAt().String()
}

func (w tuiAPIKeyCreationResultWrapper) UseRawKey(callback func([]byte) error) error {
	return w.inner.UseRawKey(callback)
}

func (w tuiAPIKeyCreationResultWrapper) Dispose() {
	w.inner.Dispose()
}

func (w tuiAPIKeyCreationResultWrapper) String() string {
	return "[REDACTED]"
}

func (w tuiAPIKeyCreationResultWrapper) GoString() string {
	return "[REDACTED]"
}

func (w tuiAPIKeyCreationResultWrapper) Format(state fmt.State, verb rune) {
	_, _ = io.WriteString(state, "[REDACTED]")
}

func (w tuiAPIKeyCreationResultWrapper) MarshalJSON() ([]byte, error) {
	return nil, errors.New("cannot marshal redacted key")
}

type apiKeyAttemptError struct {
	err       error
	attemptID string
}

func (e apiKeyAttemptError) Error() string {
	if e.attemptID != "" {
		return "api_key_create_failed: attempt_key_id=" + e.attemptID
	}
	return "api_key_create_failed"
}

func (e apiKeyAttemptError) AttemptKeyID() string {
	return e.attemptID
}

func (e apiKeyAttemptError) Unwrap() error {
	return e.err
}

func (e apiKeyAttemptError) Format(state fmt.State, verb rune) {
	switch verb {
	case 'v', 's', 'q':
		msg := e.Error()
		if verb == 'q' {
			fmt.Fprintf(state, "%q", msg)
		} else {
			_, _ = io.WriteString(state, msg)
		}
	default:
		_, _ = io.WriteString(state, e.Error())
	}
}

type unavailableTUIAPIKeys struct{}

func (unavailableTUIAPIKeys) ReadAPIKeys(
	context.Context,
) ([]tui.APIKeyRow, error) {
	return nil, errTUIFactUnavailable
}

func (unavailableTUIAPIKeys) ValidateKeyName(name string) error {
	label, err := accounts.ParseDisplayLabel(name)
	if err != nil {
		return err
	}
	return app.ValidateAPIKeyCreateName(label)
}

func (unavailableTUIAPIKeys) CreateAPIKey(
	context.Context,
	string,
) (tui.APIKeyCreationResult, error) {
	return nil, errTUIFactUnavailable
}

func (unavailableTUIAPIKeys) DeleteAPIKey(
	context.Context,
	string,
) error {
	return errTUIFactUnavailable
}
