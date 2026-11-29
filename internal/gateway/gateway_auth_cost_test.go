package gateway

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	"github.com/abenzerps/w8ro/internal/localfs"
	"github.com/abenzerps/w8ro/internal/providers/googlegemini"
	"github.com/abenzerps/w8ro/internal/state"
)

type repositoryCredentialProvider struct {
	repo  app.StateRepository
	slots int
}

func (p *repositoryCredentialProvider) GatewayKeySlots() int {
	return p.slots
}

func (p *repositoryCredentialProvider) CurrentGatewayCredentials(ctx context.Context) (GatewayCredentials, error) {
	snap, err := p.repo.Load(ctx)
	defer snap.Dispose()
	if err != nil {
		return GatewayCredentials{}, err
	}
	if err := snap.Validate(); err != nil {
		return GatewayCredentials{}, err
	}

	platKeys := make([][]byte, p.slots)
	defer func() {
		for i := range platKeys {
			clear(platKeys[i])
		}
	}()
	for i, pc := range snap.PlatformCredentials {
		if i < p.slots && pc.GatewayKey != nil {
			_ = pc.GatewayKey.UseBytes(func(b []byte) error {
				platKeys[i] = bytes.Clone(b)
				return nil
			})
		}
	}

	var verifiers []app.GenericAPIKeyVerifier
	var mgmtBytes []byte
	defer func() {
		clear(mgmtBytes)
	}()

	if snap.SchemaVersion != 2 || snap.ManagementCredential == nil {
		return GatewayCredentials{}, ErrInvalidCredentials
	}
	for _, gk := range snap.GenericAPIKeys {
		verifiers = append(verifiers, gk.Verifier)
	}
	if err := snap.ManagementCredential.UseBytes(func(b []byte) error {
		mgmtBytes = bytes.Clone(b)
		return nil
	}); err != nil {
		return GatewayCredentials{}, err
	}

	return NewGatewayCredentials(platKeys, verifiers, mgmtBytes)
}

type authCostFixture struct {
	name         string
	accountCount int
	platKeyCount int
	genKeyCount  int
	fileBytes    int64

	repo       app.StateRepository
	rawGenKeys []string
	rawPlatKey string
	rawBadKey  string
	gwServer   *Server
	credProv   *repositoryCredentialProvider
}

func findRepoRoot() string {
	dir, err := os.Getwd()
	if err != nil {
		return ""
	}
	realDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return ""
	}
	current := filepath.Clean(realDir)
	for {
		goMod := filepath.Join(current, "go.mod")
		if info, err := os.Stat(goMod); err == nil && !info.IsDir() {
			return current
		}
		parent := filepath.Dir(current)
		if parent == current {
			break
		}
		current = parent
	}
	return ""
}

func resolveRealHome() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	realHome, err := filepath.EvalSymlinks(home)
	if err != nil {
		return ""
	}
	return filepath.Clean(realHome)
}

func pathWithin(root, path string) bool {
	if root == "" || path == "" {
		return false
	}
	relative, err := filepath.Rel(root, path)
	if err != nil {
		return false
	}
	return relative == "." || (relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator)))
}

func taskOwnedAuthCostFixtureRoot(t testing.TB, prefix string) string {
	t.Helper()
	repoRoot := findRepoRoot()
	homeRoot := resolveRealHome()

	dir := t.TempDir()
	if realDir, err := filepath.EvalSymlinks(dir); err == nil {
		dir = realDir
	}
	if authCostFixtureBaseAllowed(dir, repoRoot, homeRoot, true) {
		if err := os.Chmod(dir, 0o700); err != nil {
			t.Fatalf("chmod fixture root: %v", err)
		}
		return dir
	}

	candidates := []string{
		os.Getenv("XDG_RUNTIME_DIR"),
		fmt.Sprintf("/run/user/%d", os.Geteuid()),
		os.TempDir(),
		filepath.Dir(os.TempDir()),
	}
	cacheDir, cacheErr := os.UserCacheDir()
	if cacheErr == nil {
		candidates = append(candidates, cacheDir)
	}
	for _, candidate := range candidates {
		if !authCostFixtureBaseAllowed(candidate, repoRoot, homeRoot, true) {
			continue
		}
		allocated, err := os.MkdirTemp(candidate, prefix)
		if err != nil {
			continue
		}
		t.Cleanup(func() { _ = os.RemoveAll(allocated) })
		if !isParentChainSafe(allocated) {
			t.Fatalf("selected fixture root %q is not safe", allocated)
		}
		if err := os.Chmod(allocated, 0o700); err != nil {
			t.Fatalf("chmod fixture root: %v", err)
		}
		return allocated
	}

	// Headless Linux runners without /run/user/<uid> and with world-writable /tmp
	// only expose safe writable bases under the user's cache directory, never in
	// the HOME directory itself or inside the repository.
	if cacheErr == nil && authCostFixtureBaseAllowed(cacheDir, repoRoot, homeRoot, false) {
		if allocated, err := os.MkdirTemp(cacheDir, prefix); err == nil {
			t.Cleanup(func() { _ = os.RemoveAll(allocated) })
			if !isParentChainSafe(allocated) {
				t.Fatalf("selected fixture root %q is not safe", allocated)
			}
			if err := os.Chmod(allocated, 0o700); err != nil {
				t.Fatalf("chmod fixture root: %v", err)
			}
			return allocated
		}
	}

	t.Fatalf("no safe fixture base outside repository and HOME found")
	return ""
}

func isParentChainSafe(path string) bool {
	realPath, err := filepath.EvalSymlinks(path)
	if err != nil {
		return false
	}
	clean := filepath.Clean(realPath)
	current := clean
	uid := uint32(os.Getuid())
	for {
		info, err := os.Stat(current)
		if err != nil {
			return false
		}
		if !info.IsDir() {
			return false
		}
		if info.Mode()&0o022 != 0 {
			return false
		}
		if stat, ok := info.Sys().(*syscall.Stat_t); ok {
			if stat.Uid != uid && stat.Uid != 0 {
				return false
			}
		}
		parent := filepath.Dir(current)
		if parent == current {
			break
		}
		current = parent
	}
	return true
}

func authCostFixtureBaseAllowed(path, repoRoot, homeRoot string, excludeHomeTree bool) bool {
	if path == "" || !isParentChainSafe(path) {
		return false
	}
	realPath, err := filepath.EvalSymlinks(path)
	if err != nil {
		return false
	}
	clean := filepath.Clean(realPath)
	if pathWithin(repoRoot, clean) {
		return false
	}
	if homeRoot != "" {
		if excludeHomeTree {
			if pathWithin(homeRoot, clean) {
				return false
			}
		} else if clean == homeRoot {
			return false
		}
	}
	return true
}

func setupAuthCostFixture(t testing.TB, name string, accountCount, platKeyCount, genKeyCount int) *authCostFixture {
	t.Helper()
	tempDir := taskOwnedAuthCostFixtureRoot(t, ".w8ro-auth-cost-")
	stateRoot := filepath.Join(tempDir, "state-root")
	if err := os.MkdirAll(stateRoot, 0o700); err != nil {
		t.Fatal(err)
	}

	target, _ := localfs.NewEntryName("state.json")
	lock, _ := localfs.NewEntryName("state.lock")
	scoped, err := localfs.NewScopedEntry(stateRoot, target, lock)
	if err != nil {
		t.Fatal(err)
	}

	reg, err := googlegemini.NewRegistration()
	if err != nil {
		t.Fatal(err)
	}
	providerRegistry, err := app.NewProviderRegistry([]app.ProviderRegistration{reg})
	if err != nil {
		t.Fatal(err)
	}
	stateRepo, err := state.NewRepository(scoped, providerRegistry)
	if err != nil {
		t.Fatal(err)
	}

	providerID, _ := accounts.ParseProviderID("google-gemini")
	kind, _ := accounts.ParseAccountKind("personal")
	scope, _ := accounts.ParseScopeKey("personal")
	gen, _ := accounts.NewGeneration(1)
	now, _ := accounts.ParseTimestamp("2026-10-10T10:00:00Z")

	var stateAccounts []app.StateAccount
	for i := 0; i < accountCount; i++ {
		idStr := fmt.Sprintf("cost-acc-%03d", i)
		ident, _ := accounts.ParseProviderIdentityKey(idStr)
		accID, _ := accounts.DeriveAccountID(providerID, kind, ident, scope)
		lbl, _ := accounts.ParseDisplayLabel(fmt.Sprintf("Account %d", i))
		acc := accounts.Account{
			ID:                   accID,
			ProviderID:           providerID,
			Kind:                 kind,
			ScopeKey:             scope,
			DisplayLabel:         lbl,
			AuthenticationState:  accounts.AuthenticationReady,
			SetupState:           accounts.SetupReady,
			CredentialGeneration: gen,
			CreatedAt:            now,
			UpdatedAt:            now,
		}
		refreshBytes := bytes.Repeat([]byte("R"), 64)
		cred, credErr := googlegemini.NewCredential(kind, ident, refreshBytes)
		clear(refreshBytes)
		if credErr != nil {
			t.Fatal(credErr)
		}
		t.Cleanup(cred.Dispose)
		stateAccounts = append(stateAccounts, app.StateAccount{
			Account:    acc,
			Credential: cred,
		})
	}

	var platCredentials []app.PlatformCredential
	var firstRawPlatKey string
	platIDs := []string{"hermes", "openclaw"}
	for i := 0; i < platKeyCount; i++ {
		pIDStr := platIDs[i%len(platIDs)]
		pID, _ := app.ParsePlatformID(pIDStr)
		rawKeyBytes := make([]byte, 16)
		_, _ = rand.Read(rawKeyBytes)
		rawKeyStr := fmt.Sprintf("plat-key-%02d-%x", i, rawKeyBytes)
		clear(rawKeyBytes)
		if i == 0 {
			firstRawPlatKey = rawKeyStr
		}
		platKey, _ := app.NewPlatformGatewayKey([]byte(rawKeyStr))
		t.Cleanup(platKey.Dispose)
		platCredentials = append(platCredentials, app.PlatformCredential{
			PlatformID: pID,
			GatewayKey: platKey,
			Generation: gen,
		})
	}

	var genericKeys []app.GenericAPIKey
	var allRawGenKeys []string
	for i := 0; i < genKeyCount; i++ {
		kID, _ := app.ParseGenericAPIKeyID(fmt.Sprintf("key-cost-%03d", i))
		kName, _ := accounts.ParseDisplayLabel(fmt.Sprintf("Generic Key %d", i))
		rawGenericBytes := make([]byte, 32)
		_, _ = rand.Read(rawGenericBytes)
		rawGenericStr := fmt.Sprintf("w8k_cost_%03d_%x", i, rawGenericBytes)
		clear(rawGenericBytes)
		allRawGenKeys = append(allRawGenKeys, rawGenericStr)

		verifier, err := app.NewGenericAPIKeyVerifierFromRaw([]byte(rawGenericStr))
		if err != nil {
			t.Fatal(err)
		}
		genericKeys = append(genericKeys, app.GenericAPIKey{
			ID:        kID,
			Name:      kName,
			CreatedAt: now,
			Verifier:  verifier,
		})
	}

	mgmtBytes := make([]byte, 32)
	_, _ = rand.Read(mgmtBytes)
	mgmt, _ := app.NewManagementCredential(mgmtBytes)
	clear(mgmtBytes)
	t.Cleanup(mgmt.Dispose)

	initialSnap := app.StateSnapshot{
		SchemaVersion:        2,
		Revision:             1,
		ManagementCredential: mgmt,
		Accounts:             stateAccounts,
		PlatformCredentials:  platCredentials,
		GenericAPIKeys:       genericKeys,
	}
	defer initialSnap.Dispose()

	if err := initialSnap.Validate(); err != nil {
		t.Fatalf("initialSnap invalid: %v", err)
	}

	stateCodec, err := state.NewCodec(providerRegistry)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := stateCodec.Encode(initialSnap)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(encoded)
	decoded, err := stateCodec.Decode(encoded)
	defer decoded.Dispose()
	if err != nil {
		t.Fatalf("stateCodec.Decode failed: %v", err)
	}

	stateFilePath := filepath.Join(stateRoot, "state.json")
	if err := os.WriteFile(stateFilePath, encoded, 0600); err != nil {
		t.Fatal(err)
	}

	fileInfo, err := os.Stat(stateFilePath)
	if err != nil {
		t.Fatal(err)
	}

	credProv := &repositoryCredentialProvider{
		repo:  stateRepo,
		slots: platKeyCount,
	}
	counting := &countingSuite{}
	gwServer, err := NewServer(
		credProv,
		&counting.acc,
		&counting.act,
		&counting.hostModel,
		&counting.modelList,
		&counting.chat,
		net.Listen,
	)
	if err != nil {
		t.Fatal(err)
	}

	return &authCostFixture{
		name:         name,
		accountCount: accountCount,
		platKeyCount: platKeyCount,
		genKeyCount:  genKeyCount,
		fileBytes:    fileInfo.Size(),
		repo:         stateRepo,
		rawGenKeys:   allRawGenKeys,
		rawPlatKey:   firstRawPlatKey,
		rawBadKey:    "w8k_invalid_unauthorized_token_xyz_1234567890",
		gwServer:     gwServer,
		credProv:     credProv,
	}
}

func setupCachedAuthCostServer(tb testing.TB, fix *authCostFixture) *Server {
	tb.Helper()
	creds, err := fix.credProv.CurrentGatewayCredentials(context.Background())
	if err != nil {
		tb.Fatal(err)
	}
	var platKeysMem [][]byte
	for i := 0; i < fix.platKeyCount; i++ {
		_ = creds.UsePlatformKey(i, func(k []byte) error {
			platKeysMem = append(platKeysMem, bytes.Clone(k))
			return nil
		})
	}
	var mgmtMem []byte
	_ = creds.UseManagementKey(func(k []byte) error {
		mgmtMem = bytes.Clone(k)
		return nil
	})
	verifiersMem := creds.GenericVerifiers()
	creds.Dispose()

	cachedProv := &cachedCredentialProvider{
		platformKeys: platKeysMem,
		verifiers:    verifiersMem,
		mgmtKey:      mgmtMem,
		slots:        fix.platKeyCount,
	}
	tb.Cleanup(func() {
		for _, k := range platKeysMem {
			clear(k)
		}
		clear(mgmtMem)
	})
	countingMem := &countingSuite{}
	cachedServer, err := NewServer(
		cachedProv,
		&countingMem.acc,
		&countingMem.act,
		&countingMem.hostModel,
		&countingMem.modelList,
		&countingMem.chat,
		net.Listen,
	)
	if err != nil {
		tb.Fatal(err)
	}
	return cachedServer
}

func assertAuthCostComparison(tb testing.TB, server *Server, token string, wantAuthorized bool, label string) {
	tb.Helper()
	req := httptest.NewRequest(http.MethodGet, "http://"+Address+modelsPath, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	res := server.authorize(req)
	if res.authorized != wantAuthorized || res.comparisons != 128 {
		tb.Fatalf("%s auth mismatch: authorized=%v want=%v comp=%d", label, res.authorized, wantAuthorized, res.comparisons)
	}
}

func TestGatewayAuthCostFixtureSmoke(t *testing.T) {
	boundaries := []struct {
		name        string
		genKeyCount int
	}{
		{name: "Boundary-0-Keys", genKeyCount: 0},
		{name: "Boundary-1-Key", genKeyCount: 1},
		{name: "Boundary-32-Keys", genKeyCount: 32},
		{name: "Boundary-64-Keys", genKeyCount: 64},
	}

	for _, boundary := range boundaries {
		t.Run(boundary.name, func(t *testing.T) {
			fix := setupAuthCostFixture(t, boundary.name, 5, 2, boundary.genKeyCount)
			cachedServer := setupCachedAuthCostServer(t, fix)

			if len(fix.rawGenKeys) > 0 {
				assertAuthCostComparison(t, fix.gwServer, fix.rawGenKeys[0], true, "disk first generic")
				assertAuthCostComparison(t, cachedServer, fix.rawGenKeys[0], true, "cached first generic")
			}
			if len(fix.rawGenKeys) > 1 {
				lastKey := fix.rawGenKeys[len(fix.rawGenKeys)-1]
				assertAuthCostComparison(t, fix.gwServer, lastKey, true, "disk last generic")
				assertAuthCostComparison(t, cachedServer, lastKey, true, "cached last generic")
			}
			assertAuthCostComparison(t, fix.gwServer, fix.rawBadKey, false, "disk non-match")
			assertAuthCostComparison(t, cachedServer, fix.rawBadKey, false, "cached non-match")
			if fix.rawPlatKey == "" {
				t.Fatal("fixture missing platform key")
			}
			assertAuthCostComparison(t, fix.gwServer, fix.rawPlatKey, true, "disk platform")
			assertAuthCostComparison(t, cachedServer, fix.rawPlatKey, true, "cached platform")
		})
	}
}

func benchmarkAuthCostCase(b *testing.B, server *Server, token string, wantAuthorized bool) {
	b.Helper()
	b.ReportAllocs()
	req := httptest.NewRequest(http.MethodGet, "http://"+Address+modelsPath, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		res := server.authorize(req)
		if res.authorized != wantAuthorized || res.comparisons != 128 {
			b.Fatalf("auth mismatch: authorized=%v want=%v comp=%d", res.authorized, wantAuthorized, res.comparisons)
		}
	}
}

func BenchmarkGatewayAuthCost(b *testing.B) {
	boundaries := []struct {
		name        string
		genKeyCount int
	}{
		{name: "Boundary-0-Keys", genKeyCount: 0},
		{name: "Boundary-1-Key", genKeyCount: 1},
		{name: "Boundary-32-Keys", genKeyCount: 32},
		{name: "Boundary-64-Keys", genKeyCount: 64},
	}

	for _, boundary := range boundaries {
		b.Run(boundary.name, func(b *testing.B) {
			fix := setupAuthCostFixture(b, boundary.name, 5, 2, boundary.genKeyCount)
			cachedServer := setupCachedAuthCostServer(b, fix)

			if len(fix.rawGenKeys) > 0 {
				b.Run("DiskFirstGeneric", func(b *testing.B) {
					benchmarkAuthCostCase(b, fix.gwServer, fix.rawGenKeys[0], true)
				})
			}
			if len(fix.rawGenKeys) > 1 {
				lastKey := fix.rawGenKeys[len(fix.rawGenKeys)-1]
				b.Run("DiskLastGeneric", func(b *testing.B) {
					benchmarkAuthCostCase(b, fix.gwServer, lastKey, true)
				})
			}
			b.Run("DiskNonMatch", func(b *testing.B) {
				benchmarkAuthCostCase(b, fix.gwServer, fix.rawBadKey, false)
			})
			b.Run("DiskPlatform", func(b *testing.B) {
				benchmarkAuthCostCase(b, fix.gwServer, fix.rawPlatKey, true)
			})
			if len(fix.rawGenKeys) > 0 {
				b.Run("CachedFirstGeneric", func(b *testing.B) {
					benchmarkAuthCostCase(b, cachedServer, fix.rawGenKeys[0], true)
				})
			}
			if len(fix.rawGenKeys) > 1 {
				lastKey := fix.rawGenKeys[len(fix.rawGenKeys)-1]
				b.Run("CachedLastGeneric", func(b *testing.B) {
					benchmarkAuthCostCase(b, cachedServer, lastKey, true)
				})
			}
			b.Run("CachedNonMatch", func(b *testing.B) {
				benchmarkAuthCostCase(b, cachedServer, fix.rawBadKey, false)
			})
			b.Run("CachedPlatform", func(b *testing.B) {
				benchmarkAuthCostCase(b, cachedServer, fix.rawPlatKey, true)
			})
		})
	}
}

type cachedCredentialProvider struct {
	platformKeys [][]byte
	verifiers    []app.GenericAPIKeyVerifier
	mgmtKey      []byte
	slots        int
}

func (p *cachedCredentialProvider) GatewayKeySlots() int {
	return p.slots
}

func (p *cachedCredentialProvider) CurrentGatewayCredentials(context.Context) (GatewayCredentials, error) {
	return NewGatewayCredentials(p.platformKeys, p.verifiers, p.mgmtKey)
}

type failingPartialRepository struct {
	snapshot app.StateSnapshot
}

func (r *failingPartialRepository) Load(context.Context) (app.StateSnapshot, error) {
	return r.snapshot, errors.New("SENTINEL_PARTIAL_SNAPSHOT_LOAD_ERROR")
}

func (*failingPartialRepository) Commit(context.Context, app.CommitRequest) (app.CommitResult, error) {
	return app.CommitResult{}, errors.New("unused")
}

func TestCostProviderDisposesPartialSnapshotOnError(t *testing.T) {
	mgmt, err := app.NewManagementCredential(bytes.Repeat([]byte("S"), 32))
	if err != nil {
		t.Fatal("setup")
	}
	defer mgmt.Dispose()
	provider := &repositoryCredentialProvider{
		repo:  &failingPartialRepository{snapshot: app.StateSnapshot{SchemaVersion: 2, Revision: 1, ManagementCredential: mgmt}},
		slots: 1,
	}
	creds, err := provider.CurrentGatewayCredentials(context.Background())
	defer creds.Dispose()
	if err == nil {
		t.Fatal("load error hidden")
	}
	if err := mgmt.UseBytes(func([]byte) error { return nil }); err == nil {
		t.Fatal("cost provider returns on Load error without disposing the owned partial snapshot credential")
	}
}

func TestAuthCostFixtureOutsideRepositoryAndAmbientHome(t *testing.T) {
	base := taskOwnedAuthCostFixtureRoot(t, ".w8ro-auth-cost-base-")

	cases := []struct {
		name      string
		setupRepo func(t *testing.T, dir, ambientHome string) string
		setupTemp func(t *testing.T, dir, ambientHome string) string
	}{
		{
			name: "repo under ambient home with unsafe temp",
			setupRepo: func(t *testing.T, _, ambientHome string) string {
				return filepath.Join(ambientHome, "repo-checkout")
			},
			setupTemp: func(t *testing.T, dir, _ string) string {
				unsafeTemp := filepath.Join(dir, "temp")
				if err := os.Mkdir(unsafeTemp, 0o777); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(unsafeTemp, 0o777); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(unsafeTemp, 0o700) })
				return unsafeTemp
			},
		},
		{
			name: "repo under world-writable parent with unsafe temp",
			setupRepo: func(t *testing.T, dir, _ string) string {
				unsafeParent := filepath.Join(dir, "world-writable-parent")
				if err := os.Mkdir(unsafeParent, 0o777); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(unsafeParent, 0o777); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(unsafeParent, 0o700) })
				return filepath.Join(unsafeParent, "repo-checkout")
			},
			setupTemp: func(t *testing.T, dir, _ string) string {
				unsafeTemp := filepath.Join(dir, "temp")
				if err := os.Mkdir(unsafeTemp, 0o777); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(unsafeTemp, 0o777); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(unsafeTemp, 0o700) })
				return unsafeTemp
			},
		},
		{
			name: "temp pointing at ambient home",
			setupRepo: func(t *testing.T, _, ambientHome string) string {
				return filepath.Join(ambientHome, "repo-checkout")
			},
			setupTemp: func(t *testing.T, _, ambientHome string) string {
				return ambientHome
			},
		},
		{
			name: "temp pointing at repository",
			setupRepo: func(t *testing.T, dir, _ string) string {
				return filepath.Join(dir, "repo-checkout")
			},
			setupTemp: func(t *testing.T, dir, _ string) string {
				return filepath.Join(dir, "repo-checkout")
			},
		},
	}

	for index, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			caseDir := filepath.Join(base, fmt.Sprintf("case-%d", index))
			ambientHome := filepath.Join(caseDir, "home")
			if err := os.MkdirAll(ambientHome, 0o700); err != nil {
				t.Fatal(err)
			}
			repo := tc.setupRepo(t, caseDir, ambientHome)
			if err := os.MkdirAll(repo, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(repo, "go.mod"), []byte("module fixture\n\ngo 1.27\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			tempDir := tc.setupTemp(t, caseDir, ambientHome)

			t.Setenv("HOME", ambientHome)
			t.Setenv("TMPDIR", tempDir)
			t.Chdir(repo)

			// The nested subtest allocates its own t.TempDir under the overridden TMPDIR.
			t.Run("fixture", func(t *testing.T) {
				root := taskOwnedAuthCostFixtureRoot(t, ".w8ro-auth-cost-")
				realHome, err := filepath.EvalSymlinks(ambientHome)
				if err != nil {
					t.Fatal(err)
				}
				realRepo, err := filepath.EvalSymlinks(repo)
				if err != nil {
					t.Fatal(err)
				}
				realRoot, err := filepath.EvalSymlinks(root)
				if err != nil {
					t.Fatal(err)
				}
				if pathWithin(filepath.Clean(realHome), filepath.Clean(realRoot)) {
					t.Fatalf("auth-cost fixture wrote under ambient HOME %q: %s", realHome, realRoot)
				}
				if pathWithin(filepath.Clean(realRepo), filepath.Clean(realRoot)) {
					t.Fatalf("auth-cost fixture wrote under repository %q: %s", realRepo, realRoot)
				}
				if !isParentChainSafe(realRoot) {
					t.Fatalf("auth-cost fixture root %q is not chain-safe", realRoot)
				}
			})
		})
	}
}
