package platforms

import (
	"context"
	"errors"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/models"
	"github.com/abenzerps/w8ro/internal/platforms/hermes"
	"github.com/abenzerps/w8ro/internal/platforms/openclaw"
	"github.com/abenzerps/w8ro/internal/platforms/opencode"
)

// MaxSafeTokens is the largest integer token limit exactly represented by JavaScript.
const MaxSafeTokens = uint64(1<<53 - 1)

var (
	ErrTokenLimitInvalid  = errors.New("platform_token_limit_invalid")
	ErrTokenLimitOverflow = errors.New("platform_token_limit_overflow")
)

// TokenLimit carries an optional safe-integer token limit for static model lists.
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
	if !limit.present {
		if limit.value != 0 {
			return ErrTokenLimitInvalid
		}
		return nil
	}
	if limit.value == 0 {
		return ErrTokenLimitInvalid
	}
	if limit.value > MaxSafeTokens {
		return ErrTokenLimitOverflow
	}
	return nil
}

// ModelDescriptor carries the platform-neutral static model presentation.
type ModelDescriptor struct {
	ID               string
	Name             string
	ContextWindow    TokenLimit
	OutputTokenLimit models.TokenLimit
	ImageInput       bool
}

// ModelSnapshot carries the shared static model list and automatic sync guard.
type ModelSnapshot struct {
	// ModelSyncUnavailable forbids automatic writes while retaining manual LKG use.
	ModelSyncUnavailable bool
	Available            bool
	Models               []ModelDescriptor
}

// DeepCopy returns an independent copy of the snapshot.
func (s ModelSnapshot) DeepCopy() ModelSnapshot {
	out := ModelSnapshot{Available: s.Available, ModelSyncUnavailable: s.ModelSyncUnavailable}
	if len(s.Models) > 0 {
		out.Models = append([]ModelDescriptor(nil), s.Models...)
	}
	return out
}

// ModelResolver resolves the shared model snapshot for static-list platforms.
type ModelResolver interface {
	ResolveModelSnapshot(ctx context.Context) (ModelSnapshot, error)
}

type openclawResolverAdapter struct {
	resolver ModelResolver
}

func (a openclawResolverAdapter) ResolveOpenClawSnapshot(ctx context.Context) (openclaw.ModelSnapshot, error) {
	if a.resolver == nil {
		return openclaw.ModelSnapshot{}, nil
	}
	snapshot, err := a.resolver.ResolveModelSnapshot(ctx)
	if err != nil {
		return openclaw.ModelSnapshot{}, openclawContextError(err)
	}
	projected := make([]openclaw.ModelDescriptor, 0, len(snapshot.Models))
	for _, m := range snapshot.Models {
		if err := m.ContextWindow.Validate(); err != nil {
			return openclaw.ModelSnapshot{}, openclawContextError(err)
		}
		contextLimit := openclaw.AbsentContextLimit()
		if value, present := m.ContextWindow.Value(); present {
			var err error
			contextLimit, err = openclaw.NewContextLimit(value)
			if err != nil {
				return openclaw.ModelSnapshot{}, err
			}
		}
		if err := m.OutputTokenLimit.Validate(); err != nil {
			return openclaw.ModelSnapshot{}, errors.Join(openclaw.ErrContextLimitInvalid, err)
		}
		var outputLimit openclaw.TokenLimit
		if value, present := m.OutputTokenLimit.Value(); present {
			outputLimit, err = openclaw.NewTokenLimit(value)
			if err != nil {
				return openclaw.ModelSnapshot{}, err
			}
		}
		projected = append(projected, openclaw.ModelDescriptor{
			ID:               m.ID,
			Name:             m.Name,
			ContextWindow:    contextLimit,
			OutputTokenLimit: outputLimit,
			ImageInput:       m.ImageInput,
		})
	}
	return openclaw.ModelSnapshot{
		ModelSyncUnavailable: snapshot.ModelSyncUnavailable,
		Available:            snapshot.Available,
		Models:               projected,
	}, nil
}

func openclawContextError(err error) error {
	switch {
	case errors.Is(err, ErrTokenLimitInvalid):
		return errors.Join(openclaw.ErrContextLimitInvalid, err)
	case errors.Is(err, ErrTokenLimitOverflow):
		return errors.Join(openclaw.ErrContextLimitOverflow, err)
	default:
		return err
	}
}

type opencodeResolverAdapter struct{ resolver ModelResolver }

func (a opencodeResolverAdapter) ResolveOpenCodeSnapshot(ctx context.Context) (opencode.ModelSnapshot, error) {
	if a.resolver == nil {
		return opencode.ModelSnapshot{}, nil
	}
	snapshot, err := a.resolver.ResolveModelSnapshot(ctx)
	if err != nil {
		return opencode.ModelSnapshot{}, opencodeTokenError(err)
	}
	models := make([]opencode.ModelDescriptor, 0, len(snapshot.Models))
	for _, model := range snapshot.Models {
		if err := model.ContextWindow.Validate(); err != nil {
			return opencode.ModelSnapshot{}, opencodeTokenError(err)
		}
		if err := model.OutputTokenLimit.Validate(); err != nil {
			return opencode.ModelSnapshot{}, errors.Join(opencode.ErrTokenLimitInvalid, err)
		}
		projected := opencode.ModelDescriptor{ID: model.ID, Name: model.Name, ImageInput: model.ImageInput}
		if value, present := model.ContextWindow.Value(); present {
			projected.ContextWindow, err = opencode.NewTokenLimit(value)
			if err != nil {
				return opencode.ModelSnapshot{}, err
			}
		}
		if value, present := model.OutputTokenLimit.Value(); present {
			if value > MaxSafeTokens {
				return opencode.ModelSnapshot{}, opencodeTokenError(ErrTokenLimitOverflow)
			}
			projected.OutputTokenLimit, err = opencode.NewTokenLimit(value)
			if err != nil {
				return opencode.ModelSnapshot{}, err
			}
		}
		models = append(models, projected)
	}
	return opencode.ModelSnapshot{Available: snapshot.Available, ModelSyncUnavailable: snapshot.ModelSyncUnavailable, Models: models}, nil
}

func opencodeTokenError(err error) error {
	switch {
	case errors.Is(err, ErrTokenLimitInvalid):
		return errors.Join(opencode.ErrTokenLimitInvalid, err)
	case errors.Is(err, ErrTokenLimitOverflow):
		return errors.Join(opencode.ErrTokenLimitOverflow, err)
	default:
		return err
	}
}

func hermesModelSnapshot(ctx context.Context, resolver ModelResolver) (hermes.ModelSnapshot, error) {
	if resolver == nil {
		return hermes.ModelSnapshot{}, nil
	}
	snapshot, err := resolver.ResolveModelSnapshot(ctx)
	if err != nil {
		return hermes.ModelSnapshot{}, err
	}
	models := make([]hermes.ModelDescriptor, 0, len(snapshot.Models))
	for _, model := range snapshot.Models {
		models = append(models, hermes.ModelDescriptor{ID: model.ID, ImageInput: model.ImageInput})
	}
	return hermes.ModelSnapshot{
		Available: snapshot.Available, ModelSyncUnavailable: snapshot.ModelSyncUnavailable, Models: models,
	}, nil
}

// RegistrationsWithModelResolver returns the platform catalog configured with
// an optional shared static model resolver.
func RegistrationsWithModelResolver(home string, resolver ModelResolver) []app.PlatformRegistration {
	var openclawRegistration app.PlatformRegistration
	if resolver != nil {
		openclawRegistration = openclaw.PlatformRegistrationWithResolver(home, openclawResolverAdapter{resolver: resolver})
	} else {
		openclawRegistration = openclaw.PlatformRegistration(home)
	}
	return []app.PlatformRegistration{
		hermes.PlatformRegistrationWithResolver(home, func(ctx context.Context) (hermes.ModelSnapshot, error) {
			return hermesModelSnapshot(ctx, resolver)
		}),
		openclawRegistration,
		opencode.PlatformRegistrationWithResolver(home, opencodeResolverAdapter{resolver: resolver}),
	}
}

func NewRegistry(home string) (*app.PlatformRegistry, error) {
	return NewRegistryWithModelResolver(home, nil)
}

func NewRegistryWithModelResolver(home string, resolver ModelResolver) (*app.PlatformRegistry, error) {
	return app.NewPlatformRegistry(RegistrationsWithModelResolver(home, resolver))
}
