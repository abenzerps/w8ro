package hermes

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/abenzerps/w8ro/internal/app"
)

func TestUnsafeConfigParentsRejectBeforeCredentials(t *testing.T) {
	for _, present := range []bool{false, true} {
		for _, desired := range []DesiredState{DesiredConnected, DesiredDisconnected} {
			name := string(desired) + "_absent"
			if present {
				name = string(desired) + "_present"
			}
			t.Run(name, func(t *testing.T) {
				parent := t.TempDir()
				home := filepath.Join(parent, "home")
				if err := os.Mkdir(home, 0700); err != nil {
					t.Fatal(err)
				}
				if present {
					writeHermesConfig(t, home, "config.yaml", "providers: {}\n")
				}
				adapter, coord, entropy, renames := applyPrevalidationFixture(t, home)
				defer coord.key.Dispose()
				planned := mustPlanFromCurrent(t, adapter, desired)
				if err := os.Chmod(parent, 0777); err != nil {
					t.Fatal(err)
				}
				if _, err := adapter.Inspect(context.Background()); !isCode(err, CodeDirectoryUnsafe) {
					t.Fatalf("inspect=%v", err)
				}
				_, err := adapter.Apply(context.Background(), planned, coord)
				assertCode(t, err, CodeDirectoryUnsafe)
				assertNoPrevalidationDownstreamCalls(t, coord, entropy, renames)
				if coord.key == nil {
					t.Fatal("key removed")
				}
				entries, err := os.ReadDir(home)
				if err != nil {
					t.Fatal(err)
				}
				want := 0
				if present {
					want = 1
				}
				if len(entries) != want {
					t.Fatal("unexpected directory/temp mutation")
				}
				if present {
					raw, err := os.ReadFile(filepath.Join(home, ".hermes", "config.yaml"))
					if err != nil || string(raw) != "providers: {}\n" {
						t.Fatal("config changed")
					}
				}
			})
		}
	}
}

func TestHermesConfigParentsAllowGroupWriteAndSymlinks(t *testing.T) {
	parent := t.TempDir()
	home := filepath.Join(parent, "home")
	if err := os.Mkdir(home, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(parent, 0775); err != nil {
		t.Fatal(err)
	}
	writeHermesConfig(t, home, "config.yaml", "providers: {}\n")
	link := filepath.Join(parent, "home-link")
	if err := os.Symlink("home", link); err != nil {
		t.Fatal(err)
	}
	adapter := mustAdapter(t, link)
	if _, err := adapter.Inspect(context.Background()); err != nil {
		t.Fatal(err)
	}
	// A safe parent does not relax Hermes' target directory requirement.
	if err := os.Chmod(filepath.Join(home, ".hermes"), 0755); err != nil {
		t.Fatal(err)
	}
	if _, err := validateApplyDirectory(context.Background(), filepath.Join(link, ".hermes"), nil); err == nil {
		t.Fatal("unsafe target accepted")
	}
}

func TestHermesAbsentRemoveThroughServiceRejectsUnsafeParents(t *testing.T) {
	home := t.TempDir()
	adapter := mustAdapter(t, home)
	port, err := newPlatformPort(adapter)
	if err != nil {
		t.Fatal(err)
	}
	registry, err := app.NewPlatformRegistry([]app.PlatformRegistration{{Descriptor: port.Descriptor(), Factory: func() (app.PlatformPort, error) { return port, nil }}})
	if err != nil {
		t.Fatal(err)
	}
	coord := &portCountingCoordinator{}
	service, err := app.NewPlatformService(registry, coord)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(home, 0777); err != nil {
		t.Fatal(err)
	}
	_, err = service.Reconcile(context.Background(), PlatformID, app.PlatformDesiredDisconnected)
	assertTranslatedPlatformCode(t, err, CodeDirectoryUnsafe)
	if coord.calls != 0 {
		t.Fatal("credential coordinator called")
	}
}

type portCountingCoordinator struct{ calls int }

func (c *portCountingCoordinator) WithGatewayKey(context.Context, string, func(*app.PlatformGatewayKey) error, func() (*app.PlatformGatewayKey, error), func(*app.PlatformGatewayKey, app.PlatformCredentialAction) error) (app.PlatformCredentialAction, error) {
	c.calls++
	return app.PlatformCredentialUnchanged, nil
}
func (c *portCountingCoordinator) RemoveGatewayKeyAfter(context.Context, string, func() error) (app.PlatformCredentialAction, error) {
	c.calls++
	return app.PlatformCredentialUnchanged, nil
}

func TestHermesRechecksConfigParentsBeforeRename(t *testing.T) {
	home := t.TempDir()
	writeHermesConfig(t, home, "config.yaml", "providers: {}\n")
	adapter, coord, _, renames := applyPrevalidationFixture(t, home)
	defer coord.key.Dispose()
	planned := mustPlanFromCurrent(t, adapter, DesiredConnected)
	adapter.beforeRename = func() {
		if err := os.Chmod(home, 0777); err != nil {
			t.Fatal(err)
		}
	}
	_, err := adapter.Apply(context.Background(), planned, coord)
	assertCode(t, err, CodeApplyUnavailable)
	if *renames != 0 {
		t.Fatal("renamed through unsafe parent")
	}
	raw, err := os.ReadFile(filepath.Join(home, ".hermes", "config.yaml"))
	if err != nil || string(raw) != "providers: {}\n" {
		t.Fatal("target changed")
	}
}

func TestHermesParentDriftAfterConfigRenameIsUncertain(t *testing.T) {
	home := t.TempDir()
	path := writeHermesConfig(t, home, "config.yaml", "providers: {}\n")
	adapter, coord, _, renames := applyPrevalidationFixture(t, home)
	defer coord.key.Dispose()
	planned := mustPlanFromCurrent(t, adapter, DesiredConnected)
	adapter.rename = func(old, target string) error {
		*renames++
		if err := os.Rename(old, target); err != nil {
			return err
		}
		return os.Chmod(home, 0777)
	}
	_, err := adapter.Apply(context.Background(), planned, coord)
	assertCode(t, err, CodeApplyUncertain)
	if *renames != 1 || string(mustReadFile(t, path)) == "providers: {}\n" {
		t.Fatal("test did not reach config publication")
	}
}

type configParentDriftEntropy struct {
	io.Reader
	afterRead func()
}

func (r configParentDriftEntropy) Read(b []byte) (int, error) {
	n, err := r.Reader.Read(b)
	if n > 0 {
		r.afterRead()
	}
	return n, err
}

func TestHermesGeneratedKeyNoOpParentDriftIsUncertain(t *testing.T) {
	home := t.TempDir()
	path := writeHermesConfig(t, home, "config.yaml", "providers: {}\n")
	adapter := mustAdapter(t, home)
	entropy := bytes.Repeat([]byte{0x5a}, generatedKeyEntropyBytes)
	adapter.entropy = bytes.NewReader(entropy)
	key, err := adapter.generateGatewayKey()
	if err != nil {
		t.Fatal(err)
	}
	coord := &fakePlatformKeyCoordinator{key: key}
	if _, err := adapter.Apply(context.Background(), mustPlanFromCurrent(t, adapter, DesiredConnected), coord); err != nil {
		t.Fatal(err)
	}
	before := mustReadFile(t, path)
	planned := mustPlanFromCurrent(t, adapter, DesiredConnected)
	coord.key.Dispose()
	coord.key = nil
	coord.generateCalls = 0
	defer func() {
		if coord.key != nil {
			coord.key.Dispose()
		}
	}()
	adapter.entropy = configParentDriftEntropy{Reader: bytes.NewReader(entropy), afterRead: func() {
		if err := os.Chmod(home, 0777); err != nil {
			t.Fatal(err)
		}
	}}
	renames := 0
	adapter.rename = func(string, string) error { renames++; return errors.New("unexpected rename") }
	_, err = adapter.Apply(context.Background(), planned, coord)
	assertCode(t, err, CodeApplyUncertain)
	if coord.generateCalls != 1 || coord.key == nil || renames != 0 || !bytes.Equal(before, mustReadFile(t, path)) {
		t.Fatal("generated-key no-op boundary not preserved")
	}
}

func TestHermesGeneratedKeyParentDriftBeforeRenameIsPartial(t *testing.T) {
	home := t.TempDir()
	path := writeHermesConfig(t, home, "config.yaml", "providers: {}\n")
	adapter, coord, _, renames := applyPrevalidationFixture(t, home)
	coord.key.Dispose()
	coord.key = nil
	defer func() {
		if coord.key != nil {
			coord.key.Dispose()
		}
	}()
	planned := mustPlanFromCurrent(t, adapter, DesiredConnected)
	adapter.beforeRename = func() {
		if err := os.Chmod(home, 0777); err != nil {
			t.Fatal(err)
		}
	}
	_, err := adapter.Apply(context.Background(), planned, coord)
	assertCode(t, err, CodeApplyPartialMutation)
	if coord.generateCalls != 1 || *renames != 0 || string(mustReadFile(t, path)) != "providers: {}\n" {
		t.Fatal("partial key change overwrote config")
	}
}

func TestHermesDirectoryChecksUseCallerContext(t *testing.T) {
	home := t.TempDir()
	adapter := mustAdapter(t, home)
	planned := mustPlanFromCurrent(t, adapter, DesiredConnected)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := adapter.prevalidateApplySource(ctx, planned); !errors.Is(err, context.Canceled) {
		t.Fatal("prevalidation lost cancellation", err)
	}
	calls := 0
	_, err := validateApplyDirectory(ctx, filepath.Join(home, ".hermes"), func(string) (os.FileInfo, error) { calls++; return nil, os.ErrNotExist })
	if !errors.Is(err, context.Canceled) {
		t.Fatal("directory validation lost cancellation", err)
	}
	if calls != 0 {
		t.Fatal("canceled validation reached target stat")
	}
}

func TestHermesNoOpParentDriftWithoutMutationIsUnavailable(t *testing.T) {
	for _, kind := range []string{"reused_key", "disconnected", "disconnected_keyless"} {
		t.Run(kind, func(t *testing.T) {
			home := t.TempDir()
			path := writeHermesConfig(t, home, "config.yaml", "providers: {}\n")
			adapter, coord, _, renames := applyPrevalidationFixture(t, home)
			defer func() {
				if coord.key != nil {
					coord.key.Dispose()
				}
			}()
			desired := DesiredDisconnected
			if kind == "reused_key" {
				desired = DesiredConnected
				if _, err := adapter.Apply(context.Background(), mustPlanFromCurrent(t, adapter, desired), coord); err != nil {
					t.Fatal(err)
				}
			}
			if kind == "disconnected_keyless" {
				coord.key.Dispose()
				coord.key = nil
			}
			before := mustReadFile(t, path)
			key := coord.key
			planned := mustPlanFromCurrent(t, adapter, desired)
			drift := func() {
				if err := os.Chmod(home, 0777); err != nil {
					t.Fatal(err)
				}
			}
			if desired == DesiredConnected {
				coord.beforeApply = drift
			} else {
				coord.beforeRemove = drift
			}
			*renames = 0
			_, err := adapter.Apply(context.Background(), planned, coord)
			assertCode(t, err, CodeApplyUnavailable)
			if coord.key != key || *renames != 0 || !bytes.Equal(before, mustReadFile(t, path)) {
				t.Fatal("no-op parent drift mutated config/key")
			}
		})
	}
}

func TestHermesGeneratedKeyNoOpVerificationIgnoresCancellation(t *testing.T) {
	home := t.TempDir()
	path := writeHermesConfig(t, home, "config.yaml", "providers: {}\n")
	adapter := mustAdapter(t, home)
	entropy := bytes.Repeat([]byte{0x5a}, generatedKeyEntropyBytes)
	adapter.entropy = bytes.NewReader(entropy)
	key, err := adapter.generateGatewayKey()
	if err != nil {
		t.Fatal(err)
	}
	coord := &fakePlatformKeyCoordinator{key: key}
	if _, err := adapter.Apply(context.Background(), mustPlanFromCurrent(t, adapter, DesiredConnected), coord); err != nil {
		t.Fatal(err)
	}
	before := mustReadFile(t, path)
	planned := mustPlanFromCurrent(t, adapter, DesiredConnected)
	coord.key.Dispose()
	coord.key = nil
	coord.generateCalls = 0
	defer func() {
		if coord.key != nil {
			coord.key.Dispose()
		}
	}()
	adapter.entropy = bytes.NewReader(entropy)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	verifying := false
	canceledInVerification := false
	coord.beforeApply = func() { verifying = true }
	adapter.lstatFn = func(current string) (os.FileInfo, error) {
		if verifying && current == path {
			canceledInVerification = true
			cancel()
		}
		return os.Lstat(current)
	}
	renames := 0
	adapter.rename = func(string, string) error { renames++; return errors.New("unexpected rename") }
	result, err := adapter.Apply(ctx, planned, coord)
	// Config no-op verification ignores caller cancellation after durable key generation.
	if err != nil || result != (ApplyResult{Status: ApplyChanged, EndpointVisibility: EndpointVisible, PlatformKeyAction: PlatformKeyGenerated}) || !result.valid() {
		t.Fatalf("durable generated-key no-op result = %+v, err = %v", result, err)
	}
	if !canceledInVerification || coord.generateCalls != 1 || coord.key == nil || renames != 0 || !bytes.Equal(before, mustReadFile(t, path)) {
		t.Fatal("durable generated-key no-op did not verify cancellation isolation or mutated config")
	}
}
