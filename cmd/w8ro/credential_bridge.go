package main

import (
	"context"
	"reflect"
	"sync"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
)

type credentialBridgeState uint8

const (
	credentialBridgeUnbound credentialBridgeState = iota
	credentialBridgeBound
	credentialBridgePoisoned
)

type credentialUseBridge struct {
	mu     sync.RWMutex
	state  credentialBridgeState
	target app.CredentialUsePort
}

func (bridge *credentialUseBridge) Bind(target app.CredentialUsePort) error {
	if bridge == nil {
		return commandError(codeAccountUnavailable)
	}
	bridge.mu.Lock()
	defer bridge.mu.Unlock()
	if bridge.state != credentialBridgeUnbound {
		return commandError(codeAccountUnavailable)
	}
	if nilCredentialUsePort(target) {
		bridge.state = credentialBridgePoisoned
		return commandError(codeAccountUnavailable)
	}
	bridge.target = target
	bridge.state = credentialBridgeBound
	return nil
}

func (bridge *credentialUseBridge) UseCredential(
	ctx context.Context,
	accountID accounts.AccountID,
	consumer app.CredentialUseConsumer,
) error {
	if bridge == nil {
		return commandError(codeAccountUnavailable)
	}
	bridge.mu.RLock()
	if bridge.state != credentialBridgeBound || nilCredentialUsePort(bridge.target) {
		bridge.mu.RUnlock()
		return commandError(codeAccountUnavailable)
	}
	target := bridge.target
	bridge.mu.RUnlock()
	return target.UseCredential(ctx, accountID, consumer)
}

func nilCredentialUsePort(value app.CredentialUsePort) bool {
	if value == nil {
		return true
	}
	reflected := reflect.ValueOf(value)
	switch reflected.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return reflected.IsNil()
	default:
		return false
	}
}
