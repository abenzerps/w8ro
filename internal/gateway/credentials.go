package gateway

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"sync"

	"github.com/abenzerps/w8ro/internal/app"
)

var (
	ErrCredentialsDisposed      = errors.New("gateway_credentials_disposed")
	ErrCredentialsCapacity      = errors.New("gateway_credentials_capacity_exceeded")
	ErrCredentialsNil           = errors.New("gateway_credentials_nil_state")
	ErrInvalidCredentials       = errors.New("gateway_credentials_invalid")
	ErrCredentialCallbackFailed = errors.New("credential_callback_failed")
	ErrCredentialsUninitialized = errors.New("gateway_credentials_uninitialized")
)

type GatewayPurpose uint8

const (
	GatewayPurposeClient GatewayPurpose = iota
	GatewayPurposeInternalControl
)

type GatewayCredentialProvider interface {
	GatewayKeySlots() int
	CurrentGatewayCredentials(context.Context) (GatewayCredentials, error)
}

type gatewayCredentialsState struct {
	mu               sync.Mutex
	platformKeys     [][]byte
	genericVerifiers []app.GenericAPIKeyVerifier
	managementKey    []byte
	disposed         bool
}

type GatewayCredentials struct {
	state *gatewayCredentialsState
}

func NewGatewayCredentials(
	platformKeys [][]byte,
	genericVerifiers []app.GenericAPIKeyVerifier,
	managementKey []byte,
) (GatewayCredentials, error) {
	if len(platformKeys) > maxGatewayKeySlots || len(genericVerifiers) > 64 || len(managementKey) > 64 {
		return GatewayCredentials{}, ErrCredentialsCapacity
	}
	for _, k := range platformKeys {
		if k != nil && (len(k) < 16 || len(k) > 64) {
			return GatewayCredentials{}, ErrInvalidCredentials
		}
	}
	if len(managementKey) < 32 {
		return GatewayCredentials{}, ErrInvalidCredentials
	}
	for _, v := range genericVerifiers {
		if err := v.Validate(); err != nil {
			return GatewayCredentials{}, ErrInvalidCredentials
		}
	}

	clonedPlatforms := make([][]byte, len(platformKeys))
	for i, k := range platformKeys {
		if k != nil {
			clonedPlatforms[i] = bytes.Clone(k)
		}
	}

	var clonedVerifiers []app.GenericAPIKeyVerifier
	if len(genericVerifiers) > 0 {
		clonedVerifiers = append([]app.GenericAPIKeyVerifier(nil), genericVerifiers...)
	}

	clonedMgmt := bytes.Clone(managementKey)

	return GatewayCredentials{
		state: &gatewayCredentialsState{
			platformKeys:     clonedPlatforms,
			genericVerifiers: clonedVerifiers,
			managementKey:    clonedMgmt,
		},
	}, nil
}

func (c GatewayCredentials) Validate() error {
	if c.state == nil {
		return ErrCredentialsNil
	}
	c.state.mu.Lock()
	defer c.state.mu.Unlock()
	if c.state.disposed {
		return ErrCredentialsDisposed
	}
	if len(c.state.platformKeys) > maxGatewayKeySlots || len(c.state.genericVerifiers) > 64 || len(c.state.managementKey) > 64 {
		return ErrCredentialsCapacity
	}
	for _, k := range c.state.platformKeys {
		if k != nil && (len(k) < 16 || len(k) > 64) {
			return ErrInvalidCredentials
		}
	}
	if len(c.state.managementKey) < 32 {
		return ErrInvalidCredentials
	}
	for _, v := range c.state.genericVerifiers {
		if err := v.Validate(); err != nil {
			return ErrInvalidCredentials
		}
	}
	return nil
}

func (c GatewayCredentials) PlatformKeyCount() int {
	if c.state == nil {
		return 0
	}
	c.state.mu.Lock()
	defer c.state.mu.Unlock()
	return len(c.state.platformKeys)
}

func (c GatewayCredentials) GenericVerifiers() []app.GenericAPIKeyVerifier {
	if c.state == nil {
		return nil
	}
	c.state.mu.Lock()
	defer c.state.mu.Unlock()
	if c.state.disposed || len(c.state.genericVerifiers) == 0 {
		return nil
	}
	return append([]app.GenericAPIKeyVerifier(nil), c.state.genericVerifiers...)
}

func (c GatewayCredentials) UsePlatformKey(slot int, fn func([]byte) error) error {
	if c.state == nil {
		return ErrCredentialsNil
	}
	if fn == nil {
		return errors.New("platform_key_callback_nil")
	}
	c.state.mu.Lock()
	if c.state.disposed {
		c.state.mu.Unlock()
		return ErrCredentialsDisposed
	}
	if slot < 0 || slot >= len(c.state.platformKeys) || c.state.platformKeys[slot] == nil {
		c.state.mu.Unlock()
		if err := fn(nil); err != nil {
			return ErrCredentialCallbackFailed
		}
		return nil
	}
	temporary := bytes.Clone(c.state.platformKeys[slot])
	c.state.mu.Unlock()

	defer clear(temporary)
	if err := fn(temporary); err != nil {
		return ErrCredentialCallbackFailed
	}
	return nil
}

func (c GatewayCredentials) UseManagementKey(fn func([]byte) error) error {
	if c.state == nil {
		return ErrCredentialsNil
	}
	if fn == nil {
		return errors.New("management_key_callback_nil")
	}
	c.state.mu.Lock()
	if c.state.disposed {
		c.state.mu.Unlock()
		return ErrCredentialsDisposed
	}
	if len(c.state.managementKey) == 0 {
		c.state.mu.Unlock()
		if err := fn(nil); err != nil {
			return ErrCredentialCallbackFailed
		}
		return nil
	}
	temporary := bytes.Clone(c.state.managementKey)
	c.state.mu.Unlock()

	defer clear(temporary)
	if err := fn(temporary); err != nil {
		return ErrCredentialCallbackFailed
	}
	return nil
}

func (c GatewayCredentials) Dispose() {
	if c.state == nil {
		return
	}
	c.state.mu.Lock()
	defer c.state.mu.Unlock()
	if c.state.disposed {
		return
	}
	for i := range c.state.platformKeys {
		if c.state.platformKeys[i] != nil {
			clear(c.state.platformKeys[i])
			c.state.platformKeys[i] = nil
		}
	}
	c.state.platformKeys = nil
	if len(c.state.managementKey) > 0 {
		clear(c.state.managementKey)
		c.state.managementKey = nil
	}
	for i := range c.state.genericVerifiers {
		c.state.genericVerifiers[i] = app.GenericAPIKeyVerifier{}
	}
	c.state.genericVerifiers = nil
	c.state.disposed = true
}

func (GatewayCredentials) String() string   { return "[REDACTED]" }
func (GatewayCredentials) GoString() string { return "[REDACTED]" }

func (GatewayCredentials) Format(state fmt.State, verb rune) {
	val := "[REDACTED]"
	if verb == 'q' {
		val = `"[REDACTED]"`
	}
	_, _ = io.WriteString(state, val)
}

func (GatewayCredentials) MarshalJSON() ([]byte, error) {
	return nil, errors.New("sensitive_value_not_serializable")
}
