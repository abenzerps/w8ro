//go:build heavy

package main

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/providers"
)

var (
	sentinelPersonalID      = []byte("SENTINEL_PERSONAL_CLIENT_ID_4F7D")
	sentinelPersonalSecret  = []byte("SENTINEL_PERSONAL_CLIENT_SECRET_7B2A")
	sentinelBusinessID      = []byte("SENTINEL_BUSINESS_CLIENT_ID_9C5E")
	sentinelBusinessSecret  = []byte("SENTINEL_BUSINESS_CLIENT_SECRET_1D8F")
	realisticSentinelID     = []byte("000000000000-sentinel00000000000000000000000000000000.apps.googleusercontent.com")
	realisticSentinelSecret = []byte("SENTINEL-FAKE_SECRET_7B2A0000000000000000")
)

// binderTestVersion is the release version handed to test builds.
const binderTestVersion = "v1.0.0"

type productReleaseEnvironmentManifest struct {
	ProfilesDir    string `json:"profiles_dir"`
	RepositoryRoot string `json:"repository_root"`
	PrivateRoot    string `json:"private_root"`
	OutputPath     string `json:"output_path"`
	ResultPath     string `json:"result_path"`
}
type productReleaseEnvironmentResult struct {
	Success bool   `json:"success"`
	Code    string `json:"code"`
	Stage   string `json:"stage"`
}

var sentinelSource = map[string][]byte{"client_id": sentinelPersonalID, "client_secret": sentinelPersonalSecret}
var realisticSentinelSource = map[string][]byte{"client_id": realisticSentinelID, "client_secret": realisticSentinelSecret}

type profilesFixture struct {
	root       string
	sourcePath string
	source     []byte
}

func TestBinderGoldenBoundBuild(t *testing.T) {
	if testing.Short() {
		t.Skip("compiles shared profile-bound binary; run without -short")
	}
	parallelBinderTest(t)
	fixture := newProfilesFixture(t, sentinelSource)
	repositoryRoot, _ := repositoryFixture(t)
	instrumentSentinelRoundTrip(t, repositoryRoot)
	repositoryCommit := strings.TrimSpace(runGit(t, repositoryRoot, "rev-parse", "HEAD"))
	base := privateTestBase(t)
	privateRoot := filepath.Join(base, "private")
	outputPath := filepath.Join(base, "w8ro-bound")
	unboundPath := filepath.Join(repositoryRoot, "cmd", "w8ro", "provider_profiles_unbound.go")
	unboundBefore := mustRead(t, unboundPath)
	sourceBefore := mustRead(t, fixture.sourcePath)

	artifactModes := make(map[string]os.FileMode)
	artifactBytes := make(map[string][]byte)
	var privateRootMode os.FileMode
	var decodedMatches, decodedCleared bool
	config := successfulConfig(fixture, repositoryRoot, privateRoot, outputPath)
	config.entropy = bytes.NewReader(bytes.Repeat([]byte{0x31}, maxArtifactBytes))
	runner := &sentinelRoundTripRunner{}
	config.commands = runner
	config.afterArtifact = func(personalPath string) error {
		rootInfo, err := os.Lstat(filepath.Dir(personalPath))
		if err != nil {
			return err
		}
		privateRootMode = rootInfo.Mode().Perm()
		entries, err := os.ReadDir(filepath.Dir(personalPath))
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if strings.HasSuffix(entry.Name(), ".profile") && entry.Name() != "profiles.profile" {
				return errors.New("unexpected non-Personal artifact: " + entry.Name())
			}
		}
		info, err := os.Lstat(personalPath)
		if err != nil {
			return err
		}
		artifactModes["personal"] = info.Mode().Perm()
		value, err := os.ReadFile(personalPath)
		if err != nil {
			return err
		}
		artifactBytes["personal"] = value
		artifact, err := readArtifactFile(personalPath)
		if err != nil {
			return err
		}
		defer artifact.dispose()
		decoded, err := artifact.decode()
		if err != nil {
			return err
		}
		defer disposeProfiles(decoded)
		profile := decoded[providers.Specs()[0].Provider]
		decodedID := bytes.Clone(profile.values["client_id"])
		decodedSecret := bytes.Clone(profile.values["client_secret"])
		decodedMatches = bytes.Equal(decodedID, sentinelPersonalID) &&
			bytes.Equal(decodedSecret, sentinelPersonalSecret)
		clear(decodedID)
		clear(decodedSecret)
		decodedCleared = allZeroBytes(decodedID) && allZeroBytes(decodedSecret) &&
			len(decodedID) > 0 && len(decodedSecret) > 0
		return nil
	}

	result, success := executeBinder(config)
	// The parent owns setup, private lifecycle and every shared byte. Consumers
	// are sequential and cannot extend or shorten the golden fixture lifetime.
	for _, value := range artifactBytes {
		defer clear(value)
	}
	var binary []byte
	var identity os.FileInfo
	if success {
		binary = mustRead(t, outputPath)
		defer clear(binary)
		var err error
		identity, err = os.Lstat(outputPath)
		if err != nil {
			t.Fatal(err)
		}
	}
	consume := func(name string, check func(*testing.T)) {
		t.Run(name, func(t *testing.T) {
			if !success || !result.Compile.OK || result.Compile.Code != codeOK {
				t.Fatalf("golden bound build failed: success=%v compile=%+v cleanup=%+v", success, result.Compile, result.Cleanup)
			}
			t.Cleanup(func() {
				after, err := os.Lstat(outputPath)
				if err != nil || !os.SameFile(identity, after) || after.Mode() != identity.Mode() || !bytes.Equal(binary, mustRead(t, outputPath)) {
					t.Error("golden output content, mode or identity changed")
				}
				assertAbsent(t, privateRoot)
			})
			check(t)
		})
	}
	consume("EvidenceLeakAndCleanup", func(t *testing.T) {
		if result.Profiles != profileIdentities() || len(result.BinderSHA256) != 64 {
			t.Fatal("safe binder evidence facts missing")
		}
		assertChecksEstablished(t, result, 0)
		if artifact, present := artifactBytes["personal"]; !present || len(artifact) == 0 {
			t.Fatal("Personal artifact was not produced")
		}
		if !decodedMatches {
			t.Fatal("decoded Personal artifact values do not match the sentinel fixture")
		}
		if !decodedCleared {
			t.Fatal("temporary decoded artifact bytes were not cleared")
		}
		if !establishedIntIs(result.LeakCount, 0) {
			t.Fatalf("LeakCount = %v", result.LeakCount)
		}
		if !result.Cleanup.RawArtifactsRemoved || !result.Cleanup.PrivateRootRemoved {
			t.Fatalf("Cleanup = %+v", result.Cleanup)
		}
		if privateRootMode != 0o700 {
			t.Fatalf("private root mode = %o", privateRootMode)
		}
		if _, err := os.Lstat(privateRoot); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("private root remains: %v", err)
		}
		outputInfo, err := os.Lstat(outputPath)
		if err != nil || !outputInfo.Mode().IsRegular() ||
			outputInfo.Mode().Perm() != 0o700 {
			t.Fatalf("bound output mode = %v, err=%v", outputInfo, err)
		}
		for name, mode := range artifactModes {
			if mode != 0o600 {
				t.Fatalf("%s artifact mode = %o", name, mode)
			}
		}
		for name, value := range artifactBytes {
			assertNoSentinel(t, name+" artifact", value)
			// Shared artifact bytes remain owned by the golden fixture.
		}
		assertNoSentinel(t, "bound binary", mustRead(t, outputPath))
		assertVersionOutput(t, outputPath, binderTestVersion, repositoryCommit)
		if !bytes.Equal(unboundBefore, mustRead(t, unboundPath)) {
			t.Fatal("tracked unbound seam mutated")
		}
		if !bytes.Equal(sourceBefore, mustRead(t, fixture.sourcePath)) {
			t.Fatal("profile input mutated")
		}
		if _, err := os.Lstat(filepath.Join(fixture.root, "MODULE_EXECUTED")); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("profile input execution trap fired")
		}

		var stdout, stderr bytes.Buffer
		writePublicResult(&stdout, &stderr, result, true)
		if stderr.Len() != 0 {
			t.Fatalf("stderr is not empty: %q", stderr.String())
		}
		assertNoSentinel(t, "evidence", stdout.Bytes())
		assertEvidenceAllowlist(t, stdout.Bytes())
	})
	consume("ProviderSentinelRoundTrip", func(t *testing.T) {
		assertGoldenProviderRoundTrip(t, fixture, repositoryRoot, privateRoot, result, success, runner)
	})
	consume("ReproducibleAcrossDifferentPrivateArtifactEntropy", func(t *testing.T) {
		assertGoldenReproducible(t, fixture, repositoryRoot, repositoryCommit, binary, artifactBytes["personal"])
	})
	consume("EvidenceCarriesNoBoundaryFields", func(t *testing.T) { assertGoldenEvidenceCarriesNoBoundaryFields(t, result) })
	consume("NeverCleansPreexistingPrivateRoot", func(t *testing.T) {
		assertPreexistingPrivateRoot(t, fixture, repositoryRoot)
	})
}

func TestBinderRealisticShapeSentinelOfflineReproduction(t *testing.T) {
	if testing.Short() {
		t.Skip("runs a realistic-shape sentinel-bound build; run without -short for full verification")
	}
	parallelBinderTest(t)
	if len(realisticSentinelID) != 80 || len(realisticSentinelSecret) != 41 {
		t.Fatal("realistic-shape sentinel lengths changed")
	}
	if !bytes.Contains(realisticSentinelID, []byte("sentinel")) ||
		!bytes.Contains(realisticSentinelSecret, []byte("SENTINEL-FAKE")) ||
		!matchesASCIIClass(realisticSentinelID, "abcdefghijklmnopqrstuvwxyz0123456789-.") ||
		!matchesASCIIClass(realisticSentinelSecret, "ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_") {
		t.Fatal("realistic-shape sentinel marker or character class changed")
	}

	fixture := newProfilesFixture(t, realisticSentinelSource)
	repositoryRoot, repositoryCommit := repositoryFixture(t)
	base := privateTestBase(t)
	privateRoot := filepath.Join(base, "private")
	outputPath := filepath.Join(base, "w8ro-bound")
	result, success := executeBinder(
		successfulConfig(fixture, repositoryRoot, privateRoot, outputPath),
	)
	if result.Profiles != profileIdentities() {
		t.Fatal("realistic-shape sentinel Personal profile was not established")
	}
	if !result.Cleanup.RawArtifactsRemoved || !result.Cleanup.PrivateRootRemoved {
		t.Fatalf("realistic-shape sentinel cleanup = %+v", result.Cleanup)
	}
	assertAbsent(t, privateRoot)
	evidence, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	assertNoSentinel(t, "realistic-shape evidence", evidence)

	if !success || !result.Compile.OK || result.Compile.Code != codeOK ||
		!establishedIntIs(result.LeakCount, 0) {
		t.Fatalf(
			"realistic-shape sentinel bound build failed: success=%v compile=%+v leak_count=%v cleanup=%+v",
			success,
			result.Compile,
			result.LeakCount,
			result.Cleanup,
		)
	}
	assertNoSentinel(t, "realistic-shape bound binary", mustRead(t, outputPath))
	assertVersionOutput(t, outputPath, binderTestVersion, repositoryCommit)
}

func TestBinderProductReleaseEnvironmentOfflineReproduction(t *testing.T) {
	if testing.Short() {
		t.Skip("runs a sentinel-bound build under the exact productrelease binder environment")
	}
	parallelBinderTest(t)
	fixture := newStructuredProfilesFixture(t, realisticSentinelSource)
	relativeSource, err := filepath.Rel(fixture.root, fixture.sourcePath)
	if err != nil || filepath.ToSlash(relativeSource) != providers.Specs()[0].Provider+".json" ||
		!strings.HasSuffix(
			filepath.ToSlash(fixture.root),
			"/sentinel-owner/Downloads/Backups/project/profiles",
		) {
		t.Fatal("structured sentinel profile shape changed")
	}
	repositoryRoot, repositoryCommit := repositoryFixture(t)
	base := privateTestBase(t)
	home := filepath.Join(base, "empty-home")
	gopath := filepath.Join(base, "empty-gopath")
	tmpdir := filepath.Join(base, "empty-tmpdir")
	for _, directory := range []string{home, gopath, tmpdir} {
		if err := os.Mkdir(directory, 0o700); err != nil {
			t.Fatal(err)
		}
		assertDirectoryHasNoEntries(t, directory)
	}
	moduleCache := realGoModuleCache(t)
	manifest := productReleaseEnvironmentManifest{
		ProfilesDir:    fixture.root,
		RepositoryRoot: repositoryRoot,
		PrivateRoot:    filepath.Join(base, "private"),
		OutputPath:     filepath.Join(base, "w8ro-bound"),
		ResultPath:     filepath.Join(base, "helper-result.json"),
	}
	manifestPath := filepath.Join(base, "helper-manifest.json")
	manifestJSON, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(manifestPath, manifestJSON, 0o600); err != nil {
		t.Fatal(err)
	}

	goExecutable, err := exec.LookPath("go")
	if err != nil {
		t.Fatalf("cannot locate go executable: %v", err)
	}
	goExecutable, err = filepath.Abs(goExecutable)
	if err != nil {
		t.Fatalf("cannot resolve go executable path: %v", err)
	}
	pinnedPath := filepath.Dir(goExecutable) + ":/usr/bin:/bin"

	testExecutable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	command := exec.Command(
		testExecutable,
		"-test.run=^TestBinderProductReleaseEnvironmentHelper$",
		"--",
		manifestPath,
	)
	command.Dir = repositoryRoot
	command.Env = []string{
		"HOME=" + home,
		"PATH=" + pinnedPath,
		"GOMODCACHE=" + moduleCache,
		"GOPATH=" + gopath,
		"TMPDIR=" + tmpdir,
	}
	output, err := command.CombinedOutput()
	assertNoSentinel(t, "productrelease environment helper output", output)
	if err != nil {
		t.Fatalf("productrelease environment helper failed: %v: %s", err, output)
	}

	var result productReleaseEnvironmentResult
	if err := json.Unmarshal(mustRead(t, manifest.ResultPath), &result); err != nil {
		t.Fatal(err)
	}
	wantStage, known := binderFailureStage(result.Code)
	if !known || result.Stage != wantStage {
		t.Fatalf("productrelease environment result = %+v", result)
	}
	assertAbsent(t, manifest.PrivateRoot)
	if !result.Success || result.Code != codeOK || result.Stage != "complete" {
		t.Fatalf("productrelease environment bound build failed: %+v", result)
	}
	assertNoSentinel(t, "productrelease environment bound binary", mustRead(t, manifest.OutputPath))
	assertVersionOutput(t, manifest.OutputPath, binderTestVersion, repositoryCommit)
}

func TestBinderProductReleaseEnvironmentHelper(t *testing.T) {
	manifestPath, ok := productReleaseEnvironmentHelperManifest(os.Args)
	if !ok {
		t.Skip("helper subprocess only")
	}
	wantEnvironment := []string{"GOMODCACHE", "GOPATH", "HOME", "PATH", "TMPDIR"}
	var gotEnvironment []string
	for _, entry := range os.Environ() {
		name, _, found := strings.Cut(entry, "=")
		if !found {
			t.Fatal("environment entry has no separator")
		}
		gotEnvironment = append(gotEnvironment, name)
	}
	sort.Strings(gotEnvironment)
	if !reflect.DeepEqual(gotEnvironment, wantEnvironment) {
		t.Fatalf("productrelease binder environment keys = %v", gotEnvironment)
	}
	pathParts := strings.Split(os.Getenv("PATH"), string(os.PathListSeparator))
	if len(pathParts) != 3 || !filepath.IsAbs(pathParts[0]) || pathParts[1] != "/usr/bin" || pathParts[2] != "/bin" {
		t.Fatalf("productrelease binder PATH = %q, want <go-dir>:/usr/bin:/bin", os.Getenv("PATH"))
	}
	for _, key := range []string{"HOME", "GOPATH"} {
		assertDirectoryHasNoEntries(t, os.Getenv(key))
	}

	var manifest productReleaseEnvironmentManifest
	if err := json.Unmarshal(mustRead(t, manifestPath), &manifest); err != nil {
		t.Fatal(err)
	}
	config := successfulConfig(
		profilesFixture{root: manifest.ProfilesDir},
		manifest.RepositoryRoot,
		manifest.PrivateRoot,
		manifest.OutputPath,
	)
	result, success := executeBinder(config)
	stage, known := binderFailureStage(result.Compile.Code)
	if !known {
		t.Fatalf("unknown binder code %q", result.Compile.Code)
	}
	helperResult, err := json.Marshal(productReleaseEnvironmentResult{
		Success: success,
		Code:    result.Compile.Code,
		Stage:   stage,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(manifest.ResultPath, helperResult, 0o600); err != nil {
		t.Fatal(err)
	}
}

func assertGoldenReproducible(t *testing.T, fixture profilesFixture, repositoryRoot, repositoryCommit string, goldenBinary, goldenArtifact []byte) {
	t.Helper()
	base := privateTestBase(t)
	type buildResult struct {
		binary          []byte
		privateArtifact []byte
	}
	run := func(name string, entropyByte byte) buildResult {
		t.Helper()
		privateRoot := filepath.Join(base, name+"-private")
		outputPath := filepath.Join(base, name+"-w8ro-bound")
		var privateArtifact []byte
		config := successfulConfig(fixture, repositoryRoot, privateRoot, outputPath)
		config.entropy = bytes.NewReader(bytes.Repeat([]byte{entropyByte}, maxArtifactBytes))
		config.afterArtifact = func(personalPath string) error {
			value, err := os.ReadFile(personalPath)
			if err != nil {
				return err
			}
			privateArtifact = value
			return nil
		}
		result, success := executeBinder(config)
		if !success || !result.Compile.OK || result.Compile.Code != codeOK {
			t.Fatalf("%s bound build failed: success=%v compile=%+v", name, success, result.Compile)
		}
		if !result.Cleanup.RawArtifactsRemoved || !result.Cleanup.PrivateRootRemoved {
			t.Fatalf("%s cleanup = %+v", name, result.Cleanup)
		}
		assertAbsent(t, privateRoot)
		assertVersionOutput(t, outputPath, binderTestVersion, repositoryCommit)
		return buildResult{
			binary:          mustRead(t, outputPath),
			privateArtifact: privateArtifact,
		}
	}

	first := buildResult{binary: bytes.Clone(goldenBinary), privateArtifact: bytes.Clone(goldenArtifact)}
	defer clear(first.binary)
	defer clear(first.privateArtifact)
	second := run("second", 0x72)
	defer clear(second.binary)
	defer clear(second.privateArtifact)
	if bytes.Equal(first.privateArtifact, second.privateArtifact) {
		t.Fatal("different injected entropy produced byte-identical private artifacts")
	}
	if len(first.binary) == 0 || len(first.binary) != len(second.binary) {
		t.Fatalf("bound artifact sizes differ: first=%d second=%d", len(first.binary), len(second.binary))
	}
	if !bytes.Equal(first.binary, second.binary) {
		t.Fatal("bound artifacts are not byte-identical across different private artifact entropy")
	}
	t.Logf(
		"bound_artifact_size=%d byte_identical=true private_artifacts_byte_identical=false",
		len(first.binary),
	)
}

func TestBinderDarwinAMD64BoundBuildIsReproducibleAcrossDifferentPrivateArtifactEntropy(t *testing.T) {
	if testing.Short() {
		t.Skip("cross-builds two sentinel-bound darwin/amd64 binaries; run without -short for release verification")
	}
	parallelBinderTest(t)
	fixture := newProfilesFixture(t, sentinelSource)
	repositoryRoot, repositoryCommit := repositoryFixture(t)
	base := privateTestBase(t)
	if runtime.GOOS != "darwin" {
		privateRoot, outputPath := filepath.Join(base, "private"), filepath.Join(base, "output")
		config := successfulConfig(fixture, repositoryRoot, privateRoot, outputPath)
		config.targetGOOS, config.targetGOARCH, config.targetGOARM64 = "darwin", "amd64", ""
		result, success := executeBinder(config)
		if success || result.Compile.Code != codeToolchainCompileFailed || !result.Cleanup.RawArtifactsRemoved || !result.Cleanup.PrivateRootRemoved {
			t.Fatalf("non-darwin bound build did not fail closed: %+v", result)
		}
		assertAbsent(t, privateRoot)
		assertAbsent(t, outputPath)
		return
	}

	type buildResult struct {
		binary          []byte
		privateArtifact []byte
	}
	run := func(name string, entropyByte byte) buildResult {
		t.Helper()
		privateRoot := filepath.Join(base, name+"-private")
		outputPath := filepath.Join(base, name+"-w8ro-bound-amd64")
		var privateArtifact []byte
		var privateRootMode, privateArtifactMode os.FileMode
		config := successfulConfig(fixture, repositoryRoot, privateRoot, outputPath)
		config.targetGOOS = "darwin"
		config.targetGOARCH = "amd64"
		config.targetGOARM64 = ""
		config.entropy = bytes.NewReader(bytes.Repeat([]byte{entropyByte}, maxArtifactBytes))
		config.afterArtifact = func(personalPath string) error {
			rootInfo, err := os.Lstat(filepath.Dir(personalPath))
			if err != nil {
				return err
			}
			privateRootMode = rootInfo.Mode().Perm()
			artifactInfo, err := os.Lstat(personalPath)
			if err != nil {
				return err
			}
			privateArtifactMode = artifactInfo.Mode().Perm()
			privateArtifact, err = os.ReadFile(personalPath)
			return err
		}
		result, success := executeBinder(config)
		if !success || !result.Compile.OK || result.Compile.Code != codeOK {
			t.Fatalf("%s darwin/amd64 bound build failed: success=%v compile=%+v", name, success, result.Compile)
		}
		if result.Profiles != profileIdentities() ||
			!establishedIntIs(result.LeakCount, 0) {
			t.Fatalf(
				"%s safe evidence mismatch: profiles=%v leak_count=%v",
				name,
				result.Profiles,
				result.LeakCount,
			)
		}
		if !result.Cleanup.RawArtifactsRemoved || !result.Cleanup.PrivateRootRemoved {
			t.Fatalf("%s cleanup = %+v", name, result.Cleanup)
		}
		if privateRootMode != 0o700 || privateArtifactMode != 0o600 {
			t.Fatalf(
				"%s private modes: root=%04o artifact=%04o",
				name,
				privateRootMode,
				privateArtifactMode,
			)
		}
		assertAbsent(t, privateRoot)
		outputInfo, err := os.Lstat(outputPath)
		if err != nil || !outputInfo.Mode().IsRegular() || outputInfo.Mode().Perm() != 0o700 {
			t.Fatalf("%s darwin/amd64 bound output mode = %v, err=%v", name, outputInfo, err)
		}
		binary := mustRead(t, outputPath)
		if !bytes.Contains(binary, []byte(repositoryCommit)) {
			t.Fatalf("%s darwin/amd64 bound output does not contain the repository commit", name)
		}
		assertNoSentinel(t, name+" darwin/amd64 private artifact", privateArtifact)
		assertNoSentinel(t, name+" darwin/amd64 bound binary", binary)
		return buildResult{binary: binary, privateArtifact: privateArtifact}
	}

	first := run("first-amd64", 0x19)
	defer clear(first.binary)
	defer clear(first.privateArtifact)
	second := run("second-amd64", 0xa7)
	defer clear(second.binary)
	defer clear(second.privateArtifact)
	if bytes.Equal(first.privateArtifact, second.privateArtifact) {
		t.Fatal("different injected entropy produced byte-identical darwin/amd64 private artifacts")
	}
	if len(first.binary) == 0 || len(first.binary) != len(second.binary) {
		t.Fatal("darwin/amd64 bound artifact sizes differ")
	}
	if !bytes.Equal(first.binary, second.binary) {
		t.Fatal("darwin/amd64 bound artifacts are not byte-identical across different private artifact entropy")
	}
}

func assertPreexistingPrivateRoot(t *testing.T, fixture profilesFixture, repositoryRoot string) {
	t.Helper()
	base := privateTestBase(t)
	privateRoot := filepath.Join(base, "private")
	if err := os.Mkdir(privateRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	ownedSentinel := filepath.Join(privateRoot, "owner-file")
	if err := os.WriteFile(ownedSentinel, []byte("OWNER_CONTENT"), 0o600); err != nil {
		t.Fatal(err)
	}
	config := successfulConfig(
		fixture,
		repositoryRoot,
		privateRoot,
		filepath.Join(base, "w8ro-bound"),
	)
	result, success := executeBinder(config)
	if success || result.Compile.Code != codeInvalidArguments {
		t.Fatalf("executeBinder() success=%v code=%q", success, result.Compile.Code)
	}
	if value := mustRead(t, ownedSentinel); !bytes.Equal(value, []byte("OWNER_CONTENT")) {
		t.Fatal("preexisting private root content changed")
	}
}

func TestBinderArtifactFailuresAreClassifiedAndFailClosed(t *testing.T) {
	parallelBinderTest(t)
	fixture := newProfilesFixture(t, sentinelSource)
	repositoryRoot, _ := repositoryFixture(t)
	tests := []struct {
		name      string
		mutate    func(personalPath string) error
		configure func(*binderConfig)
		wantCode  string
		wantBuild bool
	}{
		{
			name:      "missing",
			wantCode:  codeArtifactReadFailed,
			wantBuild: true,
			mutate: func(personalPath string) error {
				return os.Remove(personalPath)
			},
		},
		{
			name: "generated source",
			configure: func(config *binderConfig) {
				config.generateSource = func(*profileArtifact) ([]byte, error) {
					return nil, errors.New("sentinel generated-source failure")
				}
			},
			wantCode:  codeGeneratedSourceFailed,
			wantBuild: true,
		},
		{
			name:      "wrong version",
			wantCode:  codeArtifactReadFailed,
			wantBuild: true,
			mutate: func(personalPath string) error {
				return mutateArtifactMetadata(personalPath, func(artifact *profileArtifact) {
					artifact.Profiles[0].ProfileVersion = "wrong-version"
				})
			},
		},
		{
			// A Business-kind artifact can no longer even be marshalled, so the
			// binder fails closed before the bound compile step.
			name:      "business kind",
			wantCode:  codeArtifactReadFailed,
			wantBuild: true,
			mutate: func(personalPath string) error {
				return mutateArtifactMetadata(personalPath, func(artifact *profileArtifact) {
					artifact.Profiles[0].Provider = "business"
				})
			},
		},
		{
			name:      "business profile id",
			wantCode:  codeArtifactReadFailed,
			wantBuild: true,
			mutate: func(personalPath string) error {
				return mutateArtifactMetadata(personalPath, func(artifact *profileArtifact) {
					artifact.Profiles[0].ProfileID = "antigravity-business"
				})
			},
		},
	}
	for _, compilerSuccess := range []bool{false, true} {
		for _, test := range tests {
			t.Run(fmt.Sprintf("%s/compiler-success=%v", test.name, compilerSuccess), func(t *testing.T) {
				base := privateTestBase(t)
				privateRoot := filepath.Join(base, "private")
				outputPath := filepath.Join(base, "w8ro-bound")
				config := successfulConfig(fixture, repositoryRoot, privateRoot, outputPath)
				runner := &headSpyCommandRunner{blockBuild: !compilerSuccess, simulateBuild: compilerSuccess}
				config.commands = runner
				config.afterArtifact = test.mutate
				if test.configure != nil {
					test.configure(&config)
				}
				result, success := executeBinder(config)
				if success || result.Compile.OK || result.Compile.Code != test.wantCode {
					t.Fatalf("executeBinder() success=%v compile=%+v", success, result.Compile)
				}
				if result.Profiles != profileIdentities() {
					t.Fatal("failure evidence lost established Personal profile presence")
				}
				assertChecksNotEstablished(t, result)
				buildAttempted := false
				for _, call := range runner.calls {
					buildAttempted = buildAttempted || isBuildDefinitionCall(call)
				}
				if buildAttempted != test.wantBuild {
					t.Fatalf("build attempted = %v, want %v: %v", buildAttempted, test.wantBuild, runner.calls)
				}
				if !result.Cleanup.RawArtifactsRemoved || !result.Cleanup.PrivateRootRemoved {
					t.Fatalf("cleanup = %+v", result.Cleanup)
				}
				assertAbsent(t, privateRoot)
				assertAbsent(t, outputPath)
			})
		}
	}
}

func TestUnboundBuildStaysDev(t *testing.T) {
	if testing.Short() {
		t.Skip("compiles cmd/w8ro; run without -short for full verification")
	}
	parallelBinderTest(t)
	repositoryRoot, _ := repositoryFixture(t)
	base := t.TempDir()
	cachePath := filepath.Join(base, "gocache")
	tempPath := filepath.Join(base, "gotmp")
	for _, dir := range []string{cachePath, tempPath} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	output := filepath.Join(base, "w8ro-unbound")
	command := exec.Command("go", "build", "-o", output, "./cmd/w8ro")
	command.Dir = repositoryRoot
	command.Env = append(os.Environ(), "GOCACHE="+cachePath, "GOTMPDIR="+tempPath)
	if out, err := command.CombinedOutput(); err != nil {
		t.Fatalf("unbound go build failed: %v: %s", err, out)
	}
	assertVersionOutput(t, output, "v0.0.0-dev", "dev")
}

func TestBinderSourceBindingFailsClosedOnRealDirtyRepository(t *testing.T) {
	parallelBinderTest(t)
	fixture := newProfilesFixture(t, sentinelSource)
	repositoryRoot, _ := repositoryFixture(t)
	if err := os.WriteFile(filepath.Join(repositoryRoot, "dirty.txt"), []byte("dirty\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	infoExclude := filepath.Join(repositoryRoot, ".git", "info", "exclude")
	if err := os.WriteFile(infoExclude, []byte("dirty.txt\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	base := privateTestBase(t)
	privateRoot := filepath.Join(base, "private")
	outputPath := filepath.Join(base, "w8ro-bound")
	config := successfulConfig(fixture, repositoryRoot, privateRoot, outputPath)
	result, success := executeBinder(config)
	if success || result.Compile.OK || result.Compile.Code != codeWorktreeDirty {
		t.Fatalf("executeBinder() success=%v compile=%+v", success, result.Compile)
	}
	if !result.Cleanup.RawArtifactsRemoved || !result.Cleanup.PrivateRootRemoved {
		t.Fatalf("cleanup = %+v", result.Cleanup)
	}
	assertAbsent(t, privateRoot)
	assertAbsent(t, outputPath)
}

func TestBinderSourceBindingRepositoryConsistencyOrder(t *testing.T) {
	if testing.Short() {
		t.Skip("reaches the sentinel-bound build command; run without -short for full verification")
	}
	parallelBinderTest(t)
	fixture := newProfilesFixture(t, sentinelSource)
	repositoryRoot, _ := repositoryFixture(t)
	base := privateTestBase(t)
	privateRoot := filepath.Join(base, "private")
	outputPath := filepath.Join(base, "w8ro-bound")
	spy := &headSpyCommandRunner{blockBuild: true}
	config := successfulConfig(fixture, repositoryRoot, privateRoot, outputPath)
	config.commands = spy
	result, success := executeBinder(config)
	if success || result.Compile.OK || result.Compile.Code != codeToolchainCompileFailed {
		t.Fatalf("executeBinder() success=%v compile=%+v", success, result.Compile)
	}
	assertChecksNotEstablished(t, result)
	headIndexes := indexesOf(spy.calls, "git rev-parse --verify HEAD^{commit}")
	statusIndexes := indexesOf(spy.calls, "git status --porcelain=v1 --untracked-files=no")
	untrackedIndexes := indexesOf(spy.calls, "git ls-files --others --exclude-from=.gitignore --")
	if len(headIndexes) != 2 || len(statusIndexes) != 1 || len(untrackedIndexes) != 1 {
		t.Fatalf("unexpected repository consistency calls: %v", spy.calls)
	}
	if !(headIndexes[0] < statusIndexes[0] && statusIndexes[0] < untrackedIndexes[0] && untrackedIndexes[0] < headIndexes[1]) {
		t.Fatalf("repository consistency order violated: %v", spy.calls)
	}
	assertAbsent(t, privateRoot)
	assertAbsent(t, outputPath)
}

func TestBinderSourceBindingFailsClosedOnHeadMismatch(t *testing.T) {
	parallelBinderTest(t)
	fixture := newProfilesFixture(t, sentinelSource)
	repositoryRoot, repositoryCommit := repositoryFixture(t)
	base := privateTestBase(t)
	privateRoot := filepath.Join(base, "private")
	outputPath := filepath.Join(base, "w8ro-bound")
	spy := &headSpyCommandRunner{
		headResults: []string{repositoryCommit, strings.Repeat("a", 40)},
		blockBuild:  true,
	}
	config := successfulConfig(fixture, repositoryRoot, privateRoot, outputPath)
	config.commands = spy
	result, success := executeBinder(config)
	if success || result.Compile.OK || result.Compile.Code != codeCompileFailed {
		t.Fatalf("executeBinder() success=%v compile=%+v", success, result.Compile)
	}
	assertAbsent(t, privateRoot)
	assertAbsent(t, outputPath)
	for _, call := range spy.calls {
		if isBuildDefinitionCall(call) {
			t.Fatal("build attempted after repository consistency mismatch")
		}
	}
}

func TestBinderSourceBindingFailsClosedOnInjectedDirtyTrackedStatus(t *testing.T) {
	parallelBinderTest(t)
	fixture := newProfilesFixture(t, sentinelSource)
	repositoryRoot, _ := repositoryFixture(t)
	base := privateTestBase(t)
	privateRoot := filepath.Join(base, "private")
	outputPath := filepath.Join(base, "w8ro-bound")
	spy := &headSpyCommandRunner{
		statusBytes: []byte(" M tracked.txt\n"),
		statusIsSet: true,
		blockBuild:  true,
	}
	config := successfulConfig(fixture, repositoryRoot, privateRoot, outputPath)
	config.commands = spy
	result, success := executeBinder(config)
	if success || result.Compile.OK || result.Compile.Code != codeWorktreeDirty {
		t.Fatalf("executeBinder() success=%v compile=%+v", success, result.Compile)
	}
	assertAbsent(t, privateRoot)
	assertAbsent(t, outputPath)
	for _, call := range spy.calls {
		if isBuildDefinitionCall(call) {
			t.Fatal("build attempted after dirty status")
		}
	}
}

func TestBinderSourceBindingFailsClosedOnInjectedDirtyUntrackedInventory(t *testing.T) {
	parallelBinderTest(t)
	fixture := newProfilesFixture(t, sentinelSource)
	repositoryRoot, _ := repositoryFixture(t)
	base := privateTestBase(t)
	privateRoot := filepath.Join(base, "private")
	outputPath := filepath.Join(base, "w8ro-bound")
	spy := &headSpyCommandRunner{
		untrackedBytes: []byte("dirty.txt\n"),
		untrackedIsSet: true,
		blockBuild:     true,
	}
	config := successfulConfig(fixture, repositoryRoot, privateRoot, outputPath)
	config.commands = spy
	result, success := executeBinder(config)
	if success || result.Compile.OK || result.Compile.Code != codeWorktreeDirty {
		t.Fatalf("executeBinder() success=%v compile=%+v", success, result.Compile)
	}
	assertAbsent(t, privateRoot)
	assertAbsent(t, outputPath)
	for _, call := range spy.calls {
		if isBuildDefinitionCall(call) {
			t.Fatal("build attempted after dirty untracked inventory")
		}
	}
}

func TestBinderCleanlinessVerdictIsAmbientIndependent(t *testing.T) {
	// Setenv keeps this test sequential. Ambient HOME, global excludesFile,
	// and .git/info/exclude are scoped strictly to this temporary fixture repo.
	repositoryRoot := filepath.Join(t.TempDir(), "repository")
	if err := os.Mkdir(repositoryRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repositoryRoot, ".gitignore"), []byte("/dist/\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repositoryRoot, "tracked.txt"), []byte("clean\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit(t, repositoryRoot, "init", "-q")
	runGit(t, repositoryRoot, "config", "gc.auto", "0")
	runGit(t, repositoryRoot, "config", "gc.autoDetach", "false")
	runGit(t, repositoryRoot, "config", "maintenance.auto", "false")
	runGit(t, repositoryRoot, "config", "maintenance.autoDetach", "false")
	runGit(t, repositoryRoot, "add", "-A")
	runGit(t, repositoryRoot,
		"-c", "user.name=Cleanliness Fixture",
		"-c", "user.email=cleanliness-fixture@example.invalid",
		"commit", "-q", "-m", "clean fixture",
	)
	expectedCommit := strings.TrimSpace(runGit(t, repositoryRoot, "rev-parse", "HEAD"))

	// An untracked file covered by the tracked .gitignore does not dirty the worktree.
	if err := os.Mkdir(filepath.Join(repositoryRoot, "dist"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repositoryRoot, "dist", "artifact.bin"), []byte("ignored\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	plainHome := t.TempDir()
	globalIgnoreHome := t.TempDir()
	globalIgnore := filepath.Join(globalIgnoreHome, "global-ignore")
	if err := os.WriteFile(globalIgnore, []byte("*\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitConfig := "[core]\n\texcludesFile = " + globalIgnore + "\n"
	if err := os.WriteFile(filepath.Join(globalIgnoreHome, ".gitconfig"), []byte(gitConfig), 0o600); err != nil {
		t.Fatal(err)
	}

	checkVerdict := func(home string) (string, string) {
		t.Helper()
		t.Setenv("HOME", home)
		commit, err := verifiedRepositoryCommit(binderConfig{
			repositoryRoot: repositoryRoot,
			commands:       osCommandRunner{},
		})
		if err != nil {
			return commit, err.Error()
		}
		return commit, ""
	}

	for _, tc := range []struct {
		name string
		home string
	}{
		{name: "clean_plain_home", home: plainHome},
		{name: "clean_global_excludes", home: globalIgnoreHome},
	} {
		commit, code := checkVerdict(tc.home)
		if code != "" || commit != expectedCommit {
			t.Fatalf("%s: verifiedRepositoryCommit() = (%q, %q), want (%q, \"\")", tc.name, commit, code, expectedCommit)
		}
	}

	// Add an untracked file outside .gitignore and hide it via both
	// .git/info/exclude and the ambient global excludesFile.
	if err := os.WriteFile(filepath.Join(repositoryRoot, "local-notes.txt"), []byte("dirty\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	infoExclude := filepath.Join(repositoryRoot, ".git", "info", "exclude")
	if err := os.WriteFile(infoExclude, []byte("local-notes.txt\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Positive control: ambient git status (without global-config isolation)
	// treats the hidden untracked file as ignored.
	t.Setenv("HOME", globalIgnoreHome)
	var unisolated []string
	for _, entry := range safeGitEnvironment() {
		if !strings.HasPrefix(entry, "GIT_CONFIG_GLOBAL=") {
			unisolated = append(unisolated, entry)
		}
	}
	unisolated = append(unisolated, "HOME="+globalIgnoreHome)
	ambientStatus, err := (osCommandRunner{}).Run(
		repositoryRoot,
		unisolated,
		"git",
		[]string{"status", "--porcelain=v1", "--untracked-files=all"},
		maxCommandBytes,
	)
	if err != nil || len(bytes.TrimSpace(ambientStatus)) != 0 {
		t.Fatalf("positive control failed to hide untracked file: err=%v status=%q", err, ambientStatus)
	}
	clear(ambientStatus)

	for _, tc := range []struct {
		name string
		home string
	}{
		{name: "dirty_info_exclude_only", home: plainHome},
		{name: "dirty_global_and_info_exclude", home: globalIgnoreHome},
	} {
		commit, code := checkVerdict(tc.home)
		if code != codeWorktreeDirty || commit != "" {
			t.Fatalf("%s: verifiedRepositoryCommit() = (%q, %q), want (\"\", %q)", tc.name, commit, code, codeWorktreeDirty)
		}
	}
}

func TestBinderGlobalGitConfigCannotChangeSourceVerdict(t *testing.T) {
	// Setenv keeps this test sequential. All global configuration belongs to
	// this test; neither the fixture nor the control reads the user's config.
	home := t.TempDir()
	t.Setenv("HOME", home)
	repository, _ := repositoryFixture(t)
	nested := filepath.Join(repository, "nested")
	if err := os.Mkdir(nested, 0o700); err != nil {
		t.Fatal(err)
	}
	runGit(t, nested, "init", "-q")
	tracked := filepath.Join(nested, "tracked")
	if err := os.WriteFile(tracked, []byte("sentinel original\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit(t, nested, "add", "tracked")
	runGit(t, nested, "-c", "user.name=Sentinel Fixture", "-c", "user.email=sentinel@example.invalid", "commit", "-q", "-m", "nested fixture")
	runGit(t, repository, "add", "nested")
	runGit(t, repository, "-c", "user.name=Sentinel Fixture", "-c", "user.email=sentinel@example.invalid", "commit", "-q", "-m", "track nested fixture")
	expectedCommit := strings.TrimSpace(runGit(t, repository, "rev-parse", "HEAD"))
	configPath := filepath.Join(home, ".gitconfig")
	if err := os.WriteFile(configPath, []byte("[diff]\n\tignoreSubmodules = all\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	config := binderConfig{repositoryRoot: repository, commands: osCommandRunner{}}
	if commit, err := verifiedRepositoryCommit(config); err != nil || commit != expectedCommit {
		t.Fatal("clean source did not resolve to the expected HEAD")
	}
	if err := os.WriteFile(tracked, []byte("sentinel changed\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Positive control: the global config hides the dirty gitlink when only
	// global-config isolation is removed from the otherwise safe environment.
	var unisolated []string
	for _, entry := range safeGitEnvironment() {
		if !strings.HasPrefix(entry, "GIT_CONFIG_GLOBAL=") {
			unisolated = append(unisolated, entry)
		}
	}
	status, err := (osCommandRunner{}).Run(repository, unisolated, "git", []string{"status", "--porcelain=v1", "--untracked-files=no"}, maxCommandBytes)
	defer clear(status)
	if err != nil || len(bytes.TrimSpace(status)) != 0 {
		t.Fatal("test-owned global config did not hide the dirty gitlink in the control")
	}
	commit, err := verifiedRepositoryCommit(config)
	if err == nil || err.Error() != codeWorktreeDirty || commit != "" {
		t.Fatalf("global config changed the dirty source verdict: error=%v returned HEAD=%v", err, commit != "")
	}
}

func TestBinderSourceBindingFailsClosedOnHeadCommandError(t *testing.T) {
	parallelBinderTest(t)
	fixture := newProfilesFixture(t, sentinelSource)
	repositoryRoot, _ := repositoryFixture(t)
	tests := []struct {
		name string
		call int
	}{
		{name: "first head call", call: 1},
		{name: "second head call", call: 2},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			base := privateTestBase(t)
			privateRoot := filepath.Join(base, "private")
			outputPath := filepath.Join(base, "w8ro-bound")
			spy := &headSpyCommandRunner{failHeadCall: test.call, blockBuild: true}
			config := successfulConfig(fixture, repositoryRoot, privateRoot, outputPath)
			config.commands = spy
			result, success := executeBinder(config)
			if success || result.Compile.OK || result.Compile.Code != codeCompileFailed {
				t.Fatalf("executeBinder() success=%v compile=%+v", success, result.Compile)
			}
			if !result.Cleanup.RawArtifactsRemoved || !result.Cleanup.PrivateRootRemoved {
				t.Fatalf("cleanup = %+v", result.Cleanup)
			}
			assertAbsent(t, privateRoot)
			assertAbsent(t, outputPath)
			for _, call := range spy.calls {
				if isBuildDefinitionCall(call) {
					t.Fatal("build attempted after HEAD command error")
				}
			}
		})
	}
}

func TestBinderSourceBindingFailsClosedOnMalformedHeadOutput(t *testing.T) {
	parallelBinderTest(t)
	fixture := newProfilesFixture(t, sentinelSource)
	repositoryRoot, repositoryCommit := repositoryFixture(t)
	tests := []struct {
		name  string
		value string
	}{
		{name: "wrong length", value: strings.Repeat("a", 39)},
		{name: "uppercase", value: strings.ToUpper(repositoryCommit)},
		{name: "non-hex character", value: strings.Repeat("g", 40)},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			base := privateTestBase(t)
			privateRoot := filepath.Join(base, "private")
			outputPath := filepath.Join(base, "w8ro-bound")
			spy := &headSpyCommandRunner{
				headResults: []string{test.value, test.value},
				blockBuild:  true,
			}
			config := successfulConfig(fixture, repositoryRoot, privateRoot, outputPath)
			config.commands = spy
			result, success := executeBinder(config)
			if success || result.Compile.OK || result.Compile.Code != codeCompileFailed {
				t.Fatalf("executeBinder() success=%v compile=%+v", success, result.Compile)
			}
			assertAbsent(t, privateRoot)
			assertAbsent(t, outputPath)
			for _, call := range spy.calls {
				if isBuildDefinitionCall(call) {
					t.Fatal("build attempted with malformed HEAD output")
				}
			}
		})
	}
}

func TestValidCommitSHARejectsMalformedAndAcceptsValidLowercase(t *testing.T) {
	t.Parallel()
	const validSHA = "0123456789abcdef0123456789abcdef01234567"
	tests := []struct {
		name  string
		value string
		want  bool
	}{
		{name: "valid lowercase", value: validSHA, want: true},
		{name: "too short", value: validSHA[:39], want: false},
		{name: "too long", value: validSHA + "0", want: false},
		{name: "uppercase", value: strings.ToUpper(validSHA), want: false},
		{name: "non-hex character", value: "g" + validSHA[1:], want: false},
		{name: "empty", value: "", want: false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := validCommitSHA(test.value); got != test.want {
				t.Fatalf("validCommitSHA(%q) = %v, want %v", test.value, got, test.want)
			}
		})
	}
}

func TestCLIArgumentsAndEvidenceFailureAreSafe(t *testing.T) {
	t.Parallel()
	if _, ok := parseCLI(nil); ok {
		t.Fatal("empty args accepted")
	}
	options, ok := parseCLI([]string{
		"--profiles-dir", "/profiles",
		"--repository-root", "/repository",
		"--private-root", "/private",
		"--output", "/output",
		"--version", binderTestVersion,
		"--goos", "darwin",
		"--goarch", "arm64",
		"--goarm64", "v8.0",
	})
	if !ok || options.profilesDir != "/profiles" || options.outputPath != "/output" ||
		options.productVersion != binderTestVersion ||
		options.targetGOOS != "darwin" || options.targetGOARCH != "arm64" ||
		options.targetGOARM64 != "v8.0" {
		t.Fatalf("parseCLI() = %+v, %v", options, ok)
	}
	if _, ok := parseCLI([]string{
		"--profiles-dir", "/profiles",
		"--repository-root", "/repository",
		"--private-root", "/private",
		"--output", "/output",
		"--version", binderTestVersion,
		"--goos", "darwin",
		"--goarch", "arm64",
		"--goarm64", "v8.0",
		"extra",
	}); ok {
		t.Fatal("extra arg accepted")
	}
	baseArgs := []string{"-profiles-dir", "/profiles", "-repository-root", "/repository", "-private-root", "/private", "-output", "/output", "-version", binderTestVersion, "-goos", "darwin", "-goarch", "arm64", "-goarm64", "v8.0"}
	for _, test := range []struct {
		name string
		args []string
		ok   bool
	}{
		{"default", nil, true},
		{"removed evidence", []string{"-evidence"}, false},
		{"removed long evidence", []string{"--evidence"}, false},
		{"removed explicit evidence", []string{"-evidence=true"}, false},
		{"removed tags", []string{"-tags", "evidence"}, false},
		{"missing version flag", []string{"-version", ""}, false},
		{"invalid version", []string{"-version", "1.0.0"}, false},
		{"development version", []string{"-version", "v0.0.0-dev"}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			if _, ok := parseCLI(append(append([]string(nil), baseArgs...), test.args...)); ok != test.ok {
				t.Fatalf("option acceptance=%v, want %v", ok, test.ok)
			}
		})
	}
	var stdout, stderr bytes.Buffer
	failure := emptyEvidence(codeSourceInvalid)
	writePublicResult(&stdout, &stderr, failure, false)
	assertNoSentinel(t, "failure stdout", stdout.Bytes())
	assertNoSentinel(t, "failure stderr", stderr.Bytes())
	if stderr.String() != "w8binder: "+codeSourceInvalid+"\n" {
		t.Fatalf("stderr = %q", stderr.String())
	}
	assertEvidenceAllowlist(t, stdout.Bytes())
	assertChecksNotEstablished(t, failure)
}

func TestReleaseVersionGrammar(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		version string
		valid   bool
	}{
		{name: "release", version: "v1.0.0", valid: true},
		{name: "alpha prerelease", version: "v1.0.0-alpha.1", valid: true},
		{name: "rc prerelease", version: "v1.0.0-rc.2", valid: true},
		{name: "missing", version: "", valid: false},
		{name: "unprefixed", version: "1.0.0", valid: false},
		{name: "leading zero", version: "v01.0.0", valid: false},
		{name: "build metadata", version: "v1.0.0+meta", valid: false},
		{name: "partial", version: "v1.0", valid: false},
		{name: "extra component", version: "v1.0.0.0", valid: false},
		{name: "development version", version: "v0.0.0-dev", valid: false},
		{name: "empty prerelease", version: "v1.0.0-", valid: false},
		{name: "empty prerelease identifier", version: "v1.0.0-alpha..1", valid: false},
		{name: "numeric prerelease leading zero", version: "v1.0.0-01", valid: false},
		{name: "surrounding whitespace", version: " v1.0.0", valid: false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := validReleaseVersion(test.version); got != test.valid {
				t.Fatalf("validReleaseVersion(%q) = %v, want %v", test.version, got, test.valid)
			}
		})
	}
}

func TestInvalidReleaseVersionStopsBeforeBuild(t *testing.T) {
	parallelBinderTest(t)
	fixture := newProfilesFixture(t, sentinelSource)
	repository, _ := repositoryFixture(t)
	base := privateTestBase(t)
	private := filepath.Join(base, "private")
	output := filepath.Join(base, "bound")
	for _, version := range []string{"", "1.0.0", "v1.0.0+meta", "v0.0.0-dev"} {
		t.Run("version="+version, func(t *testing.T) {
			config := successfulConfig(fixture, repository, private, output)
			config.productVersion = version
			runner := &headSpyCommandRunner{blockBuild: true}
			config.commands = runner
			result, success := executeBinder(config)
			if success || result.Compile.OK || result.Compile.Code != codeInvalidArguments {
				t.Fatalf("executeBinder() success=%v compile=%+v", success, result.Compile)
			}
			if len(runner.calls) != 0 {
				t.Fatalf("invalid version reached work: %v", runner.calls)
			}
			assertAbsent(t, private)
			assertAbsent(t, output)
		})
	}
}

func TestBinderBuildPreservesPrivateBoundaryAndProjection(t *testing.T) {
	parallelBinderTest(t)
	fixture := newProfilesFixture(t, sentinelSource)
	repository, _ := repositoryFixture(t)
	base := privateTestBase(t)
	private := filepath.Join(base, "private")
	output := filepath.Join(base, "bound")
	config := successfulConfig(fixture, repository, private, output)
	config.afterArtifact = func(path string) error {
		rootInfo, err := os.Lstat(private)
		if err != nil || rootInfo.Mode().Perm() != 0o700 {
			t.Fatal("private root permissions changed")
		}
		info, err := os.Lstat(path)
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Fatal("private artifact permissions changed")
		}
		return nil
	}
	runner := &headSpyCommandRunner{simulateBuild: true}
	config.commands = runner
	result, success := executeBinder(config)
	if !success || !result.Compile.OK {
		t.Fatalf("simulated build failed: %s", result.Compile.Code)
	}
	assertChecksEstablished(t, result, 0)
	assertAbsent(t, private)
	info, err := os.Lstat(output)
	if err != nil || info.Mode().Perm() != 0o700 {
		t.Fatal("bound output permissions changed")
	}
	var calls []string
	for _, call := range runner.calls {
		if isBuildDefinitionCall(call) {
			calls = append(calls, call)
		}
	}
	if len(calls) != 1 || strings.Contains(calls[0], "--tags") {
		t.Fatal("build definition received an unexpected tag")
	}
	if !strings.Contains(calls[0], "--version "+binderTestVersion+" ") {
		t.Fatalf("build definition did not receive the release version: %s", calls[0])
	}
	var stdout, stderr bytes.Buffer
	if !writePublicResult(&stdout, &stderr, result, success) || stderr.Len() != 0 {
		t.Fatal("public projection failed")
	}
	assertEvidenceAllowlist(t, stdout.Bytes())
	assertNoSentinel(t, "public projection", stdout.Bytes())
	if bytes.Contains(stdout.Bytes(), []byte(fixture.root)) {
		t.Fatal("profile directory entered evidence")
	}
}

func TestClassifiedFailureCodesArePublicAndSecretFree(t *testing.T) {
	t.Parallel()
	for _, code := range []string{
		codeArtifactReadFailed,
		codeGeneratedSourceFailed,
		codeToolchainCompileFailed,
		codeWorktreeDirty,
	} {
		t.Run(code, func(t *testing.T) {
			result := emptyEvidence(code)
			var stdout, stderr bytes.Buffer
			if writePublicResult(&stdout, &stderr, result, false) {
				t.Fatal("failure result reported success")
			}
			if stderr.String() != "w8binder: "+code+"\n" {
				t.Fatalf("stderr = %q", stderr.String())
			}
			assertNoSentinel(t, "classified failure stdout", stdout.Bytes())
			assertNoSentinel(t, "classified failure stderr", stderr.Bytes())
			assertEvidenceAllowlist(t, stdout.Bytes())
			assertChecksNotEstablished(t, result)
		})
	}
}

func TestBinderWorkspaceNeverAdoptsAForeignSymlink(t *testing.T) {
	parallelBinderTest(t)
	fixture := newProfilesFixture(t, sentinelSource)
	repositoryRoot, _ := repositoryFixture(t)
	base := privateTestBase(t)
	privateRoot := filepath.Join(base, "private")
	outputPath := filepath.Join(base, "w8ro-bound")

	outsideDir := t.TempDir()
	outsideTarget := filepath.Join(outsideDir, "outside.txt")
	if err := os.WriteFile(outsideTarget, []byte("OUTSIDE"), 0o600); err != nil {
		t.Fatal(err)
	}

	var plantedLink string
	config := successfulConfig(fixture, repositoryRoot, privateRoot, outputPath)
	config.afterArtifact = func(personalPath string) error {
		plantedLink = filepath.Join(filepath.Dir(personalPath), "foreign-link")
		if err := os.Symlink(outsideTarget, plantedLink); err != nil {
			return err
		}
		// Stop before the bound compile: this test is about cleanup ownership.
		return errors.New("planted")
	}

	result, success := executeBinder(config)
	if success {
		t.Fatal("executeBinder() unexpectedly succeeded")
	}
	if result.Compile.Code != codeCleanupFailed {
		t.Fatalf("expected cleanup to fail closed, code = %q", result.Compile.Code)
	}
	if result.Cleanup.RawArtifactsRemoved || result.Cleanup.PrivateRootRemoved {
		t.Fatalf("cleanup must not claim removal: %+v", result.Cleanup)
	}
	if _, err := os.Lstat(plantedLink); err != nil {
		t.Fatalf("a foreign symlink must never be adopted or removed: %v", err)
	}
	if value := mustRead(t, outsideTarget); !bytes.Equal(value, []byte("OUTSIDE")) {
		t.Fatal("symlink target outside the workspace changed")
	}
	if _, err := os.Lstat(privateRoot); err != nil {
		t.Fatalf("the private root must remain when cleanup fails closed: %v", err)
	}

	if err := os.Remove(plantedLink); err != nil {
		t.Fatalf("teardown failed to remove the planted symlink: %v", err)
	}
}

func assertGoldenEvidenceCarriesNoBoundaryFields(t *testing.T, result binderEvidence) {
	t.Helper()
	raw, err := json.Marshal(result)
	if err != nil {
		t.Fatalf("evidence marshal failed: %v", err)
	}
	if bytes.Contains(raw, []byte("boundary_")) {
		t.Fatalf("binder evidence must carry no boundary_* field: %s", raw)
	}
	assertEvidenceAllowlist(t, raw)
}

func TestBinderSourceHasNoTraversalCleanup(t *testing.T) {
	parallelBinderTest(t)
	raw, err := os.ReadFile("binder.go")
	if err != nil {
		t.Fatalf("failed to read binder source: %v", err)
	}
	source := string(raw)
	for _, forbidden := range []string{
		"removeOwnedTreeContents", "privateWorkspace", "createPrivateWorkspace",
		"filepath.Walk", "filepath.Glob", "os.ReadDir", "RemoveAll",
	} {
		if strings.Contains(source, forbidden) {
			t.Errorf("binder.go must not contain %q", forbidden)
		}
	}
	for _, required := range []string{
		`workspace.File(workspace.Root(), "profiles.profile"`,
		`workspace.File(workspace.Root(), "provider_profiles_bound.go"`,
		`workspace.File(workspace.Root(), "overlay.json"`,
		`workspace.File(workspace.Root(), "w8ro.bound"`,
		`workspace.OpaqueUnit(workspace.Root(), "gocache")`,
		`workspace.OpaqueUnit(workspace.Root(), "gotmp")`,
	} {
		if !strings.Contains(source, required) {
			t.Errorf("binder.go must allocate %q before use", required)
		}
	}
}

// hostBuildTarget returns a sentinel-bound build target the running host can
// execute, so version assertions exercise a natively runnable artifact. Tests
// that pin a real cross-target keep their explicit values.
func hostBuildTarget() (string, string, string) {
	switch runtime.GOOS + "/" + runtime.GOARCH {
	case "darwin/arm64":
		return "darwin", "arm64", "v8.0"
	case "linux/arm64":
		return "linux", "arm64", "v8.0"
	default:
		return runtime.GOOS, runtime.GOARCH, ""
	}
}

func successfulConfig(
	fixture profilesFixture,
	repositoryRoot string,
	privateRoot string,
	outputPath string,
) binderConfig {
	targetGOOS, targetGOARCH, targetGOARM64 := hostBuildTarget()
	return binderConfig{
		profilesDir:    fixture.root,
		repositoryRoot: repositoryRoot,
		privateRoot:    privateRoot,
		outputPath:     outputPath,
		productVersion: binderTestVersion,
		targetGOOS:     targetGOOS,
		targetGOARCH:   targetGOARCH,
		targetGOARM64:  targetGOARM64,
		entropy:        rand.Reader,
		commands:       osCommandRunner{},
		executablePath: executablePath,
	}
}

func newProfilesFixture(t *testing.T, values map[string][]byte) profilesFixture {
	t.Helper()
	return newProfilesFixtureAt(t, filepath.Join(t.TempDir(), "profiles"), values)
}
func newStructuredProfilesFixture(t *testing.T, values map[string][]byte) profilesFixture {
	t.Helper()
	return newProfilesFixtureAt(t, filepath.Join(t.TempDir(), "sentinel-owner", "Downloads", "Backups", "project", "profiles"), values)
}
func newProfilesFixtureAt(t *testing.T, root string, values map[string][]byte) profilesFixture {
	t.Helper()
	canonical, err := filepath.EvalSymlinks(filepath.Dir(root))
	if err != nil {
		mustProfileOS(t, os.MkdirAll(filepath.Dir(root), 0o700))
		canonical, err = filepath.EvalSymlinks(filepath.Dir(root))
	}
	mustProfileOS(t, err)
	root = filepath.Join(canonical, filepath.Base(root))
	mustProfileOS(t, os.Mkdir(root, 0o700))
	spec := providers.Specs()[0]
	document, err := json.Marshal(map[string]any{"schema_version": 1, "provider": spec.Provider, "profile_id": spec.ProfileID, "profile_version": spec.ProfileVersion, "values": map[string]string{"client_id": string(values["client_id"]), "client_secret": string(values["client_secret"])}})
	mustProfileOS(t, err)
	path := filepath.Join(root, spec.Provider+".json")
	mustProfileOS(t, os.WriteFile(path, document, 0o600))
	return profilesFixture{root: root, sourcePath: path, source: document}
}

func productReleaseEnvironmentHelperManifest(args []string) (string, bool) {
	for index, argument := range args {
		if argument == "--" && index+2 == len(args) {
			return args[index+1], true
		}
	}
	return "", false
}

func assertDirectoryHasNoEntries(t *testing.T, path string) {
	t.Helper()
	entries, err := os.ReadDir(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("directory %s is not empty", path)
	}
}

func realGoModuleCache(t *testing.T) string {
	t.Helper()
	command := exec.Command("go", "env", "GOMODCACHE")
	output, err := command.Output()
	if err != nil {
		t.Fatal("cannot resolve real Go module cache")
	}
	path := strings.TrimSpace(string(output))
	info, err := os.Lstat(path)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		t.Fatal("real Go module cache is not a regular directory")
	}
	return path
}

func binderFailureStage(code string) (string, bool) {
	switch code {
	case codeOK:
		return "complete", true
	case codeInvalidArguments:
		return "configuration", true
	case codeSourceInvalid:
		return "profile_validation", true
	case codeArtifactInvalid, codeArtifactReadFailed, codeGeneratedSourceFailed:
		return "artifact_source_generation", true
	case codeToolchainCompileFailed:
		return "toolchain_compile", true
	case codeWorktreeDirty:
		return "repository_cleanliness", true
	case codeCompileFailed:
		return "workspace_build_envelope", true
	case codeLeakDetected:
		return "leak_scan", true
	case codeCleanupFailed:
		return "cleanup", true
	case codeOutputFailed:
		return "output_publish", true
	case codeEvidenceFailed:
		return "evidence_projection", true
	case codeInternalFailed:
		return "internal", true
	default:
		return "", false
	}
}

func runGit(t *testing.T, directory string, args ...string) string {
	t.Helper()
	command := exec.Command("git", args...)
	command.Dir = directory
	command.Env = safeGitEnvironment()
	output, err := command.Output()
	if err != nil {
		t.Fatalf("git command failed")
	}
	return string(output)
}

// repositoryFixture builds a fresh, isolated git repository from a copy of
// the ambient module's build inputs (go.mod, go.sum, cmd/w8ro, internal) and
// commits it. Tests use this instead of the live ambient checkout so they
// never depend on whatever dirty state the real working tree happens to be
// in.
func repositoryFixture(t *testing.T) (string, string) {
	t.Helper()
	ambientRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(t.TempDir(), "repository")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, relative := range []string{".gitignore", "go.mod", "go.sum", "cmd/w8ro", "cmd/w8binder", "internal", "scripts/build-artifact"} {
		copyRepositoryTree(t, filepath.Join(ambientRoot, relative), filepath.Join(root, relative))
	}
	runGit(t, root, "init", "-q")
	runGit(t, root, "config", "gc.auto", "0")
	runGit(t, root, "config", "gc.autoDetach", "false")
	runGit(t, root, "config", "maintenance.auto", "false")
	runGit(t, root, "config", "maintenance.autoDetach", "false")
	runGit(t, root, "add", "-A")
	runGit(t, root,
		"-c", "user.name=Repository Fixture",
		"-c", "user.email=repository-fixture@example.invalid",
		"commit", "-q", "-m", "isolated repository fixture",
	)
	commit := strings.TrimSpace(runGit(t, root, "rev-parse", "HEAD"))
	return root, commit
}

func copyRepositoryTree(t *testing.T, source, destination string) {
	t.Helper()
	info, err := os.Lstat(source)
	if err != nil {
		t.Fatal(err)
	}
	if info.IsDir() {
		if err := os.MkdirAll(destination, 0o700); err != nil {
			t.Fatal(err)
		}
		entries, err := os.ReadDir(source)
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range entries {
			copyRepositoryTree(t, filepath.Join(source, entry.Name()), filepath.Join(destination, entry.Name()))
		}
		return
	}
	if !info.Mode().IsRegular() {
		t.Fatalf("refusing to copy non-regular file %s", source)
	}
	if err := os.MkdirAll(filepath.Dir(destination), 0o700); err != nil {
		t.Fatal(err)
	}
	content, err := os.ReadFile(source)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(destination, content, 0o600); err != nil {
		t.Fatal(err)
	}
}

func assertVersionOutput(t *testing.T, binary, productVersion, revision string) {
	t.Helper()
	want := "w8ro " + productVersion + "\nrevision " + revision + "\n"
	for _, args := range [][]string{{"version"}, {"--version"}} {
		command := exec.Command(binary, args...)
		output, err := command.CombinedOutput()
		if err != nil {
			t.Fatalf("%s %v failed: %v: %s", binary, args, err, output)
		}
		if got := string(output); got != want {
			t.Fatalf("%s %v output = %q, want %q", binary, args, got, want)
		}
	}
}

// headSpyCommandRunner records every command invocation and can inject
// synthetic HEAD/status/untracked results or a command-level HEAD failure, letting
// tests pin the exact repository consistency call order and prove a
// mismatched, malformed, dirty, or errored result never reaches the canonical build definition.
type headSpyCommandRunner struct {
	calls          []string
	headResults    []string
	headCalls      int
	failHeadCall   int
	statusBytes    []byte
	statusIsSet    bool
	untrackedBytes []byte
	untrackedIsSet bool
	blockBuild     bool
	simulateBuild  bool
	afterFakeBuild func(string) error
}

func (runner *headSpyCommandRunner) Run(
	dir string,
	env []string,
	name string,
	args []string,
	maximum int,
) ([]byte, error) {
	runner.calls = append(runner.calls, strings.Join(append([]string{name}, args...), " "))
	if name == "git" && len(args) == 3 &&
		args[0] == "rev-parse" && args[1] == "--verify" && args[2] == "HEAD^{commit}" {
		runner.headCalls++
		if runner.failHeadCall != 0 && runner.headCalls == runner.failHeadCall {
			return nil, errors.New("blocked")
		}
		if runner.headCalls-1 < len(runner.headResults) {
			return []byte(runner.headResults[runner.headCalls-1] + "\n"), nil
		}
	}
	if name == "git" && len(args) > 0 && args[0] == "status" && runner.statusIsSet {
		return append([]byte(nil), runner.statusBytes...), nil
	}
	if name == "git" && len(args) > 0 && args[0] == "ls-files" && runner.untrackedIsSet {
		return append([]byte(nil), runner.untrackedBytes...), nil
	}
	if name == "/bin/sh" && len(args) > 0 && strings.HasSuffix(args[0], "/scripts/build-artifact") && runner.simulateBuild {
		for i := 1; i+1 < len(args); i += 2 {
			if args[i] == "--output" {
				if err := os.WriteFile(args[i+1], []byte("SENTINEL_FAKE_COMPILER_OUTPUT"), 0o700); err != nil {
					return nil, err
				}
				if runner.afterFakeBuild != nil {
					return nil, runner.afterFakeBuild(args[i+1])
				}
				return nil, nil
			}
		}
		return nil, errors.New("missing output argument")
	}
	if name == "/bin/sh" && len(args) > 0 && strings.HasSuffix(args[0], "/scripts/build-artifact") && runner.blockBuild {
		return nil, errors.New("blocked")
	}
	return (osCommandRunner{}).Run(dir, env, name, args, maximum)
}

func isBuildDefinitionCall(call string) bool {
	return strings.HasPrefix(call, "/bin/sh ") && strings.Contains(call, "/scripts/build-artifact ")
}

func indexesOf(values []string, target string) []int {
	var found []int
	for index, value := range values {
		if value == target {
			found = append(found, index)
		}
	}
	return found
}

func privateTestBase(t *testing.T) string {
	t.Helper()
	base := t.TempDir()
	if err := os.Chmod(base, 0o700); err != nil {
		t.Fatal(err)
	}
	return base
}

func mutateArtifactMetadata(
	path string,
	mutate func(*profileArtifact),
) error {
	artifact, err := readArtifactFile(path)
	if err != nil {
		return err
	}
	defer artifact.dispose()
	mutate(artifact)
	value, err := json.Marshal(artifact)
	if err != nil {
		return err
	}
	defer clear(value)
	// The artifact is a sealed manifest node, so the mutation rewrites its
	// content in place instead of replacing the node identity.
	return writePrivateFile(path, value, 0o600)
}

func matchesASCIIClass(value []byte, allowed string) bool {
	if len(value) == 0 {
		return false
	}
	for _, character := range value {
		if !strings.ContainsRune(allowed, rune(character)) {
			return false
		}
	}
	return true
}

func establishedIntIs(value *int, want int) bool {
	return value != nil && *value == want
}

func assertChecksNotEstablished(t *testing.T, result binderEvidence) {
	t.Helper()
	if result.LeakCount != nil {
		t.Fatalf(
			"unestablished checks have values: leak_count=%v",
			result.LeakCount,
		)
	}
	raw, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]json.RawMessage
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if string(decoded["leak_count"]) != "null" {
		t.Fatalf("unestablished JSON is not null: %s", raw)
	}
}

func assertChecksEstablished(
	t *testing.T,
	result binderEvidence,
	wantLeakCount int,
) {
	t.Helper()
	if !establishedIntIs(result.LeakCount, wantLeakCount) {
		t.Fatalf(
			"established checks mismatch: leak_count=%v",
			result.LeakCount,
		)
	}
	raw, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]json.RawMessage
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if string(decoded["leak_count"]) != "0" {
		t.Fatalf("established JSON changed scalar shape: %s", raw)
	}
}

func assertNoSentinel(t *testing.T, label string, value []byte) {
	t.Helper()
	for _, sentinel := range [][]byte{
		sentinelPersonalID,
		sentinelPersonalSecret,
		sentinelBusinessID,
		sentinelBusinessSecret,
		realisticSentinelID,
		realisticSentinelSecret,
	} {
		if bytes.Contains(value, sentinel) {
			t.Fatalf("%s contains a sentinel profile literal", label)
		}
	}
}

func assertEvidenceAllowlist(t *testing.T, value []byte) {
	t.Helper()
	var decoded map[string]json.RawMessage
	if json.Unmarshal(value, &decoded) != nil {
		t.Fatal("evidence is not valid JSON")
	}
	actual := make([]string, 0, len(decoded))
	for key := range decoded {
		actual = append(actual, key)
	}
	sort.Strings(actual)
	expected := []string{
		"binder_sha256",
		"cleanup",
		"compile",
		"leak_count",
		"profiles",
	}
	if !reflect.DeepEqual(actual, expected) {
		t.Fatalf("evidence keys = %v", actual)
	}
	var compile map[string]json.RawMessage
	if json.Unmarshal(decoded["compile"], &compile) != nil ||
		len(compile) != 2 || compile["ok"] == nil || compile["code"] == nil {
		t.Fatal("compile evidence is not allowlisted")
	}
	var cleanup map[string]json.RawMessage
	if json.Unmarshal(decoded["cleanup"], &cleanup) != nil ||
		len(cleanup) != 2 ||
		cleanup["raw_artifacts_removed"] == nil ||
		cleanup["private_root_removed"] == nil {
		t.Fatal("cleanup evidence is not allowlisted")
	}
}

func assertAbsent(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("%s exists or is unreadable: %v", path, err)
	}
}

func mustRead(t *testing.T, path string) []byte {
	t.Helper()
	value, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return value
}

func allZeroBytes(value []byte) bool {
	for _, item := range value {
		if item != 0 {
			return false
		}
	}
	return true
}

// The instrumentation exists only in the isolated sentinel checkout. The normal
// bound binary and a bound cmd test use the same generated overlay and tracked
// decoder; the innermost check borrows the actual provider's validated values.
func assertGoldenProviderRoundTrip(t *testing.T, fixture profilesFixture, repository, privateRoot string, result binderEvidence, success bool, runner *sentinelRoundTripRunner) {
	t.Helper()
	assertAbsent(t, privateRoot)
	if !success || !runner.verified || !establishedIntIs(result.LeakCount, 0) || !result.Cleanup.RawArtifactsRemoved || !result.Cleanup.PrivateRootRemoved {
		t.Fatal("bound provider round-trip, literal scan or cleanup failed: " + result.Compile.Code)
	}
	var stdout, stderr bytes.Buffer
	if !writePublicResult(&stdout, &stderr, result, success) || stderr.Len() != 0 {
		t.Fatal("profile build public result failed")
	}
	assertEvidenceAllowlist(t, stdout.Bytes())
	assertNoSentinel(t, "profile stdout/stderr", append(bytes.Clone(stdout.Bytes()), stderr.Bytes()...))
	if bytes.Contains(stdout.Bytes(), []byte(fixture.root)) {
		t.Fatal("profile directory entered evidence")
	}
	if after := mustRead(t, fixture.sourcePath); !bytes.Equal(after, fixture.source) {
		t.Fatal("profile build changed its input")
	}
	expectedEntries := map[string]bool{".git": true}
	for _, name := range strings.Fields(runGit(t, repository, "ls-tree", "--name-only", "HEAD")) {
		expectedEntries[name] = true
	}
	entries, err := os.ReadDir(repository)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if !expectedEntries[entry.Name()] {
			t.Fatal("unexpected source checkout entry")
		}
	}
}

type sentinelRoundTripRunner struct{ verified bool }

func (runner *sentinelRoundTripRunner) Run(dir string, env []string, name string, args []string, maximum int) ([]byte, error) {
	output, err := (osCommandRunner{}).Run(dir, env, name, args, maximum)
	if err != nil || name != "/bin/sh" || len(args) == 0 || filepath.Base(args[0]) != "build-artifact" {
		return output, err
	}
	var overlay, cache, temporary string
	for i := 1; i+1 < len(args); i += 2 {
		switch args[i] {
		case "--overlay":
			overlay = args[i+1]
		case "--gocache":
			cache = args[i+1]
		case "--gotmpdir":
			temporary = args[i+1]
		}
	}
	testEnv := append(append([]string(nil), env...), "GOCACHE="+cache, "GOTMPDIR="+temporary, "GOTOOLCHAIN=local", "GOPROXY=off", "GOSUMDB=off")
	result, testErr := (osCommandRunner{}).Run(dir, testEnv, "go", []string{"test", "-count=1", "-overlay", overlay, "-run", "^TestSentinelBoundProfileRoundTrip$", "./cmd/w8ro"}, maximum)
	clear(result)
	if testErr != nil {
		clear(output)
		return nil, testErr
	}
	runner.verified = true
	return output, nil
}

func TestCleanCheckoutProfilesOnlyBinderCLI(t *testing.T) {
	if testing.Short() {
		t.Skip("builds binder and a bound product in a clean local clone")
	}
	parallelBinderTest(t)
	snapshot, _ := repositoryFixture(t)
	checkout := filepath.Join(t.TempDir(), "checkout")
	clone := exec.Command("git", "clone", "--quiet", "--no-local", snapshot, checkout)
	clone.Env = safeGitEnvironment()
	if output, err := clone.CombinedOutput(); err != nil {
		clear(output)
		t.Fatal("isolated clean clone failed")
	}
	base := privateTestBase(t)
	binder := filepath.Join(base, "binder")
	build := exec.Command(filepath.Join(runtime.GOROOT(), "bin", "go"), "build", "-o", binder, "./cmd/w8binder") //nolint:staticcheck // The harness executes the pinned build toolchain in place, before any binary relocation.
	build.Dir = checkout
	if output, err := build.CombinedOutput(); err != nil {
		clear(output)
		t.Fatal("clean checkout binder build failed")
	}
	fixture := newProfilesFixture(t, sentinelSource)
	goos, goarch, goarm64 := hostBuildTarget()
	private := filepath.Join(base, "private")
	bound := filepath.Join(base, "bound")
	command := exec.Command(binder, "-profiles-dir", fixture.root, "-repository-root", checkout, "-private-root", private, "-output", bound, "-version", binderTestVersion, "-goos", goos, "-goarch", goarch, "-goarm64", goarm64)
	started := time.Now()
	var stdout, stderr bytes.Buffer
	command.Stdout = &stdout
	command.Stderr = &stderr
	if err := command.Run(); err != nil {
		t.Fatal("clean checkout profiles-only bound build failed")
	}
	t.Logf("sentinel bound build duration=%s", time.Since(started))
	assertNoSentinel(t, "clean checkout binder stdout", stdout.Bytes())
	assertNoSentinel(t, "clean checkout binder stderr", stderr.Bytes())
	assertEvidenceAllowlist(t, stdout.Bytes())
	var evidence binderEvidence
	if json.Unmarshal(stdout.Bytes(), &evidence) != nil || !evidence.Compile.OK || evidence.Profiles != profileIdentities() || !establishedIntIs(evidence.LeakCount, 0) || !evidence.Cleanup.RawArtifactsRemoved || !evidence.Cleanup.PrivateRootRemoved || stderr.Len() != 0 {
		t.Fatal("clean checkout v2 evidence is not established")
	}
	if strings.TrimSpace(runGit(t, checkout, "status", "--porcelain=v1")) != "" {
		t.Fatal("bound build mutated its clean checkout")
	}
	assertAbsent(t, private)
	assertVersionOutput(t, bound, binderTestVersion, strings.TrimSpace(runGit(t, checkout, "rev-parse", "HEAD")))
	info, err := os.Lstat(bound)
	if err != nil || info.Mode().Perm() != 0o700 {
		t.Fatal("bound output permissions changed")
	}
	probe := exec.Command(bound, "evidence", "private-probe")
	probe.Env = []string{"HOME=" + base, "PATH=/usr/bin:/bin"}
	stdout.Reset()
	stderr.Reset()
	probe.Stdout, probe.Stderr = &stdout, &stderr
	err = probe.Run()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 2 || stdout.Len() != 0 || stderr.String() != "w8ro: unknown_command\nRun 'w8ro help' for usage.\n" {
		t.Fatalf("removed probe dispatch: exit=%v stdout=%q stderr=%q", err, stdout.String(), stderr.String())
	}
	assertAbsent(t, filepath.Join(base, ".w8ro"))
}

func instrumentSentinelRoundTrip(t *testing.T, repository string) {
	t.Helper()
	instrumentation := map[string]string{
		"internal/providers/googlegemini/sentinel_roundtrip.go": `package googlegemini
import "bytes"
func SentinelBoundValues(profile *BoundProfiles) bool {
 if profile.Validate()!=nil { return false }
 matches:=false
 err:=profile.binding.personal.UseClientValues(func(id,secret []byte)error {
 matches=bytes.Equal(id,[]byte("SENTINEL_PERSONAL_CLIENT_ID_4F7D")) && bytes.Equal(secret,[]byte("SENTINEL_PERSONAL_CLIENT_SECRET_7B2A"))
 return nil
 })
 return matches && err==nil
}
`,
		"internal/providers/sentinel_roundtrip.go": `package providers
import "github.com/abenzerps/w8ro/internal/providers/googlegemini"
func SentinelBoundValues(profile *BoundProfiles) bool { return profile.Validate()==nil && googlegemini.SentinelBoundValues(profile.google) }
`,
		"cmd/w8ro/sentinel_roundtrip_test.go": `package main
import (
 "testing"
 "github.com/abenzerps/w8ro/internal/providers"
)
func TestSentinelBoundProfileRoundTrip(t *testing.T) {
 profiles,present:=resolveBoundProfiles()
 if !present || profiles==nil { t.Fatal("sentinel bound profiles unavailable") }
 defer profiles.Dispose()
 if !providers.SentinelBoundValues(profiles) { t.Fatal("provider received different sentinel bytes") }
}
`,
	}
	for path, source := range instrumentation {
		mustProfileOS(t, os.WriteFile(filepath.Join(repository, path), []byte(source), 0o600))
	}
	runGit(t, repository, "add", "-A")
	runGit(t, repository, "-c", "user.name=Sentinel Fixture", "-c", "user.email=sentinel@example.invalid", "commit", "-q", "-m", "sentinel round-trip instrumentation")
}

// These checks exercise the post-compile security gates without paying for a
// compiler whose output bytes do not affect the decision under test.
func TestBinderPostCompileGuardsPreventPublication(t *testing.T) {
	parallelBinderTest(t)
	fixture := newProfilesFixture(t, sentinelSource)
	repository, _ := repositoryFixture(t)
	for _, name := range []string{"raw artifact leak", "generated source leak", "overlay leak", "binary leak", "cleanup failure"} {
		t.Run(name, func(t *testing.T) {
			base := privateTestBase(t)
			private := filepath.Join(base, "private")
			output := filepath.Join(base, "bound")
			config := successfulConfig(fixture, repository, private, output)
			runner := &headSpyCommandRunner{simulateBuild: true}
			runner.afterFakeBuild = func(binary string) error {
				target := ""
				switch name {
				case "raw artifact leak":
					target = filepath.Join(private, "profiles.profile")
				case "generated source leak":
					target = filepath.Join(private, "provider_profiles_bound.go")
				case "overlay leak":
					target = filepath.Join(private, "overlay.json")
				case "binary leak":
					target = binary
				case "cleanup failure":
					return os.Symlink(fixture.sourcePath, filepath.Join(private, "foreign-link"))
				}
				file, err := os.OpenFile(target, os.O_WRONLY|os.O_APPEND, 0)
				if err != nil {
					return err
				}
				_, writeErr := file.Write(sentinelPersonalSecret)
				closeErr := file.Close()
				return errors.Join(writeErr, closeErr)
			}
			config.commands = runner
			result, success := executeBinder(config)
			want := codeLeakDetected
			if name == "cleanup failure" {
				want = codeCleanupFailed
			}
			if success || result.Compile.OK || result.Compile.Code != want {
				t.Fatalf("post-compile guard: success=%v compile=%+v", success, result.Compile)
			}
			assertAbsent(t, output)
			entries, err := os.ReadDir(base)
			if err != nil {
				t.Fatal(err)
			}
			for _, entry := range entries {
				if entry.Name() != "private" {
					t.Error("unpublished output temporary survived")
				}
			}
			if name == "cleanup failure" {
				if result.Cleanup.RawArtifactsRemoved || result.Cleanup.PrivateRootRemoved {
					t.Fatalf("unverified cleanup claimed success: %+v", result.Cleanup)
				}
				if _, err := os.Lstat(filepath.Join(private, "foreign-link")); err != nil {
					t.Fatal("foreign node was adopted")
				}
				if !bytes.Equal(mustRead(t, fixture.sourcePath), fixture.source) {
					t.Fatal("foreign symlink target changed")
				}
			} else {
				if !establishedPositiveInt(result.LeakCount) {
					t.Fatal("literal leak was not measured")
				}
				if !result.Cleanup.RawArtifactsRemoved || !result.Cleanup.PrivateRootRemoved {
					t.Fatalf("leak failure cleanup: %+v", result.Cleanup)
				}
				assertAbsent(t, private)
			}
		})
	}
}

func establishedPositiveInt(value *int) bool { return value != nil && *value > 0 }

func TestBinderPublishTempLiteralScanPreventsPublication(t *testing.T) {
	parallelBinderTest(t)
	fixture := newProfilesFixture(t, sentinelSource)
	repository, _ := repositoryFixture(t)
	for _, copyFails := range []bool{false, true} {
		name := "publish copy only leak"
		if copyFails {
			name = "copy failure skips seam"
		}
		t.Run(name, func(t *testing.T) {
			base := privateTestBase(t)
			private := filepath.Join(base, "private")
			outputDir := filepath.Join(base, "output")
			if err := os.Mkdir(outputDir, 0o700); err != nil {
				t.Fatal(err)
			}
			output := filepath.Join(outputDir, "bound")
			config := successfulConfig(fixture, repository, private, output)
			runner := &headSpyCommandRunner{simulateBuild: true}
			if copyFails {
				runner.afterFakeBuild = func(string) error { return os.Remove(outputDir) }
			}
			config.commands = runner
			publishTemp := ""
			config.afterPublishTemp = func(path string) {
				if publishTemp != "" {
					t.Fatal("publish seam called more than once")
				}
				publishTemp = path
				// The first scan's inputs remain clean, and the copy initially
				// matches the staged binary. Only the publication copy is changed.
				paths := []string{
					filepath.Join(private, "profiles.profile"),
					filepath.Join(private, "provider_profiles_bound.go"),
					filepath.Join(private, "overlay.json"),
					filepath.Join(private, "w8ro.bound"),
				}
				if count, err := countLiteralLeaks([][]byte{sentinelPersonalID, sentinelPersonalSecret}, paths, nil); err != nil || count != 0 {
					t.Fatal("first scan inputs are not clean")
				}
				if !bytes.Equal(mustRead(t, path), mustRead(t, paths[3])) {
					t.Fatal("publish temp is not a copy of the staged binary")
				}
				file, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
				if err != nil {
					t.Fatal("cannot open publication copy")
				}
				_, writeErr := file.Write(sentinelPersonalSecret)
				if err := errors.Join(writeErr, file.Close()); err != nil {
					t.Fatal("cannot inject publication-only literal")
				}
			}
			result, success := executeBinder(config)
			wantCode := codeLeakDetected
			if copyFails {
				wantCode = codeOutputFailed
				if publishTemp != "" || result.LeakCount != nil {
					t.Fatal("copy failure reached the seam or established the publication scan")
				}
				assertAbsent(t, outputDir)
			} else {
				if publishTemp == "" || !establishedIntIs(result.LeakCount, 1) {
					t.Fatal("publication-only leak was not measured exactly once")
				}
				assertAbsent(t, publishTemp)
				assertDirectoryHasNoEntries(t, outputDir)
			}
			if success || result.Compile.OK || result.Compile.Code != wantCode {
				t.Fatalf("publication guard: success=%v compile=%+v", success, result.Compile)
			}
			if !result.Cleanup.RawArtifactsRemoved || !result.Cleanup.PrivateRootRemoved {
				t.Fatalf("publication failure cleanup: %+v", result.Cleanup)
			}
			assertAbsent(t, output)
			assertAbsent(t, private)
		})
	}
}
