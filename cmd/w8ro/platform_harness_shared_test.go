package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/config"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	"github.com/abenzerps/w8ro/internal/platforms/hermes"
)

const (
	platformHarnessKey         = "SENTINEL_PLATFORM_KEY_123456"
	platformHarnessProviderKey = "SENTINEL_UNRELATED_PROVIDER_KEY"
)

func platformServiceHarnessHome(t *testing.T) string {
	t.Helper()
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	temporary, err := os.MkdirTemp(home, ".platform-service-harness-")
	if err != nil {
		t.Fatal(err)
	}
	absolute, err := filepath.Abs(temporary)
	if err != nil {
		_ = os.RemoveAll(temporary)
		t.Fatal(err)
	}
	if err := os.Chmod(absolute, 0o700); err != nil {
		_ = os.RemoveAll(absolute)
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(absolute); err != nil {
			t.Error(err)
		}
	})
	return absolute
}

func seedPlatformHarnessState(t *testing.T, home string) app.StateRepository {
	t.Helper()
	if err := os.Mkdir(filepath.Join(home, config.StateDirName), 0o700); err != nil {
		t.Fatal(err)
	}
	registry := composeProviderRegistry()
	if registry == nil {
		t.Fatal("provider registry unavailable")
	}
	repository, err := composeStateRepository(home, registry)
	if err != nil {
		t.Fatal(err)
	}
	platformID, _ := app.ParsePlatformID(hermes.PlatformID)
	generation, _ := accounts.NewGeneration(1)
	key, err := app.NewPlatformGatewayKey([]byte(platformHarnessKey))
	if err != nil {
		t.Fatal(err)
	}
	defer key.Dispose()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	result, err := repository.Commit(ctx, app.CommitRequest{
		PlatformCredentials: []app.PlatformCredential{{
			PlatformID: platformID,
			GatewayKey: key,
			Generation: generation,
		}},
		PlatformGenerationPreconditions: []app.PlatformGenerationPrecondition{{
			PlatformID:       platformID,
			ExpectedPresence: false,
		}},
	})
	if err != nil || !result.Changed {
		disposeGatewayStateSnapshot(&result.Snapshot)
		t.Fatalf("seed platform state = changed:%v error:%v", result.Changed, err)
	}
	disposeGatewayStateSnapshot(&result.Snapshot)
	return repository
}

func removePlatformHarnessKey(t *testing.T, repository app.StateRepository) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	snapshot, err := repository.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer disposeGatewayStateSnapshot(&snapshot)
	if len(snapshot.PlatformCredentials) != 1 {
		t.Fatalf("platform credential count = %d", len(snapshot.PlatformCredentials))
	}
	credential := snapshot.PlatformCredentials[0]
	result, err := repository.Commit(ctx, app.CommitRequest{
		ExpectedRevision:    snapshot.Revision,
		Accounts:            append([]app.StateAccount(nil), snapshot.Accounts...),
		PlatformCredentials: []app.PlatformCredential{},
		PlatformGenerationPreconditions: []app.PlatformGenerationPrecondition{{
			PlatformID:         credential.PlatformID,
			ExpectedPresence:   true,
			ExpectedGeneration: &credential.Generation,
		}},
	})
	if err != nil || !result.Changed {
		disposeGatewayStateSnapshot(&result.Snapshot)
		t.Fatalf("remove platform key = changed:%v error:%v", result.Changed, err)
	}
	disposeGatewayStateSnapshot(&result.Snapshot)
}
