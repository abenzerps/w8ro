// Package opencode owns the global OpenCode JSONC connection, without invoking
// OpenCode or interpreting project, credential-store, or variable overrides.
package opencode

import (
	"context"
	"errors"
	"unicode/utf8"
)

const (
	PlatformID         = "opencode"
	DisplayName        = "OpenCode"
	CustomEndpointName = "w8ro.com"
	Protocol           = "openai-compatible"
	schemaURL          = "https://opencode.ai/config.json"
	maxSafeTokens      = uint64(1<<53 - 1)
)

var (
	ErrTokenLimitInvalid  = errors.New("opencode_token_limit_invalid")
	ErrTokenLimitOverflow = errors.New("opencode_token_limit_overflow")
)

// TokenLimit is an optional exact JavaScript safe integer.
type TokenLimit struct {
	value   uint64
	present bool
}

func NewTokenLimit(value uint64) (TokenLimit, error) {
	limit := TokenLimit{value: value, present: true}
	if err := limit.Validate(); err != nil {
		return TokenLimit{}, err
	}
	return limit, nil
}
func (limit TokenLimit) Value() (uint64, bool) { return limit.value, limit.present }
func (limit TokenLimit) Validate() error {
	if !limit.present && limit.value == 0 {
		return nil
	}
	if !limit.present || limit.value == 0 {
		return ErrTokenLimitInvalid
	}
	if limit.value > maxSafeTokens {
		return ErrTokenLimitOverflow
	}
	return nil
}

// ModelDescriptor carries exactly the fields consumed by this adapter.
type ModelDescriptor struct {
	ID               string
	Name             string
	ContextWindow    TokenLimit
	OutputTokenLimit TokenLimit
	ImageInput       bool
}

type ModelSnapshot struct {
	ModelSyncUnavailable bool
	Available            bool
	Models               []ModelDescriptor
}

// ModelResolver is the adapter's consumer-owned catalog boundary.
type ModelResolver interface {
	ResolveOpenCodeSnapshot(context.Context) (ModelSnapshot, error)
}

func validModels(models []ModelDescriptor) bool {
	if len(models) == 0 {
		return false
	}
	seen := make(map[string]bool, len(models))
	for _, model := range models {
		if model.ID == "" || !utf8.ValidString(model.ID) || !utf8.ValidString(model.Name) || seen[model.ID] || model.ContextWindow.Validate() != nil || model.OutputTokenLimit.Validate() != nil {
			return false
		}
		seen[model.ID] = true
	}
	return true
}
