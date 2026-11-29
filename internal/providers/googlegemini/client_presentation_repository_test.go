package googlegemini

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/localfs"
	"github.com/abenzerps/w8ro/internal/providers/googlegemini/clientpresentationtrust"
)

func TestClientPresentationRepositoryMissingCommitLoadAndPermissions(t *testing.T) {
	repository, verifier, privateKey, _, target := clientPresentationRepositoryV3Fixture(t)
	missing := repository.load(context.Background())
	if missing.state != clientPresentationBaselineMissing || missing.snapshot.revision != 0 {
		t.Fatalf("missing load = %#v", missing)
	}
	if _, err := os.Stat(target); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing load mutated target: %v", err)
	}

	candidate := verifiedManifestForRepositoryTest(t, verifier, privateKey, 1, "1.2.3", "456")
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	result, err := repository.commitV3(ctx, 0, candidate)
	if err != nil || !result.changed || result.recovered || result.revision != 1 {
		t.Fatalf("first commit = %#v/%v", result, err)
	}
	rootInfo, err := os.Stat(filepath.Dir(target))
	if err != nil || rootInfo.Mode().Perm() != 0o700 {
		t.Fatalf("root mode = %v/%v", rootInfo, err)
	}
	targetInfo, err := os.Stat(target)
	if err != nil || targetInfo.Mode().Perm() != 0o600 {
		t.Fatalf("target mode = %v/%v", targetInfo, err)
	}
	document, err := os.ReadFile(target)
	if err != nil || string(document) != candidate.canonical {
		t.Fatal("persisted canonical manifest mismatch")
	}
	if bytes.Contains(document, []byte("SENTINEL_ACCESS_TOKEN")) ||
		bytes.Contains(document, []byte("client_secret")) ||
		bytes.Contains(document, []byte("provider_body")) {
		t.Fatal("credential/provider material entered client presentation LKG")
	}
	loaded := repository.load(context.Background())
	if loaded.state != clientPresentationSignedLKG || loaded.snapshot.revision != 1 ||
		loaded.snapshot.personalDiscovery.value != "1.2.3" ||
		loaded.snapshot.personalExecution.value != "1.2.3" {
		t.Fatalf("signed LKG load = %#v", loaded)
	}
}

func TestClientPresentationRepositoryStrictCASAndCandidateValidation(t *testing.T) {
	repository, verifier, privateKey, _, target := clientPresentationRepositoryV3Fixture(t)
	first := verifiedManifestForRepositoryTest(t, verifier, privateKey, 2, "1.2.3", "456")
	commitClientPresentationForTest(t, repository, 0, first)
	before, _ := os.ReadFile(target)

	forged := first
	forged.canonical = stringsReplaceOneForTest(t, forged.canonical, "\"revision\": 2", "\"revision\": 3")
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if result, err := repository.commitV3(ctx, 2, forged); !errors.Is(err, errClientPresentationInvalid) || result.changed {
		t.Fatalf("forged candidate commit = %#v/%v", result, err)
	}

	for _, test := range []struct {
		name     string
		expected uint64
		revision uint64
	}{
		{name: "equal", expected: 2, revision: 2},
		{name: "lower", expected: 2, revision: 1},
		{name: "stale expected", expected: 0, revision: 3},
	} {
		t.Run(test.name, func(t *testing.T) {
			candidate := verifiedManifestForRepositoryTest(t, verifier, privateKey, test.revision, "2.0.0", "210")
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			result, err := repository.commitV3(ctx, test.expected, candidate)
			if !errors.Is(err, errClientPresentationStale) || result.changed {
				t.Fatalf("stale commit = %#v/%v", result, err)
			}
			after, _ := os.ReadFile(target)
			if !bytes.Equal(after, before) {
				t.Fatal("rejected commit mutated target")
			}
		})
	}
}

func TestClientPresentationRepositoryAuthoritativeRecovery(t *testing.T) {
	for _, test := range []struct {
		name    string
		content []byte
	}{
		{name: "corrupt", content: []byte("{corrupt")},
		{name: "oversize", content: bytes.Repeat([]byte{'x'}, maxClientPresentationManifestBytes+1)},
	} {
		t.Run(test.name, func(t *testing.T) {
			repository, verifier, privateKey, _, target := clientPresentationRepositoryV3Fixture(t)
			if err := os.WriteFile(target, test.content, 0o600); err != nil {
				t.Fatal(err)
			}
			before, _ := os.ReadFile(target)
			loaded := repository.load(context.Background())
			if loaded.snapshot.revision != 0 || loaded.state != clientPresentationBaselineInvalid {
				t.Fatalf("invalid LKG load = %#v", loaded)
			}
			afterLoad, _ := os.ReadFile(target)
			if !bytes.Equal(afterLoad, before) {
				t.Fatal("invalid LKG load rewrote target")
			}

			candidate := verifiedManifestForRepositoryTest(t, verifier, privateKey, 7, "2.0.0", "210")
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			result, err := repository.commitV3(ctx, 0, candidate)
			if err != nil || !result.changed || !result.recovered || result.revision != 7 {
				t.Fatalf("authoritative recovery = %#v/%v", result, err)
			}
			if got := repository.load(context.Background()); got.state != clientPresentationSignedLKG || got.snapshot.revision != 7 {
				t.Fatalf("recovered load = %#v", got)
			}
		})
	}
}

func TestClientPresentationRepositoryFilesystemUnsafeRemainsFailClosed(t *testing.T) {
	repository, verifier, privateKey, _, target := clientPresentationRepositoryV3Fixture(t)
	unsafe := []byte("unsafe-target-must-not-be-replaced")
	if err := os.WriteFile(target, unsafe, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(target, 0o644); err != nil {
		t.Fatal(err)
	}
	loaded := repository.load(context.Background())
	if loaded.state != clientPresentationBaselineUnavailable || loaded.snapshot.revision != 0 {
		t.Fatalf("unsafe load = %#v", loaded)
	}
	candidate := verifiedManifestForRepositoryTest(t, verifier, privateKey, 8, "2.0.0", "210")
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	result, err := repository.commitV3(ctx, 0, candidate)
	if !errors.Is(err, errClientPresentationUnavailable) || result.changed {
		t.Fatalf("unsafe recovery = %#v/%v", result, err)
	}
	content, readErr := os.ReadFile(target)
	if readErr != nil || !bytes.Equal(content, unsafe) {
		t.Fatal("filesystem-unsafe target was replaced")
	}
}

func TestClientPresentationRepositoryRecoveryDoesNotTrustInvalidPriorRevision(t *testing.T) {
	repository, verifier, privateKey, _, target := clientPresentationRepositoryV3Fixture(t)
	invalidCurrent := signedClientPresentationManifestForTest(t, privateKey, 20, "9.0.0", "910")
	signatureMarker := []byte(`"signature": "`)
	index := bytes.Index(invalidCurrent, signatureMarker)
	if index < 0 {
		t.Fatal("signature marker missing")
	}
	signatureIndex := index + len(signatureMarker)
	if invalidCurrent[signatureIndex] == 'A' {
		invalidCurrent[signatureIndex] = 'B'
	} else {
		invalidCurrent[signatureIndex] = 'A'
	}
	if err := os.WriteFile(target, invalidCurrent, 0o600); err != nil {
		t.Fatal(err)
	}
	if loaded := repository.load(context.Background()); loaded.state != clientPresentationBaselineInvalid || loaded.snapshot.revision != 0 {
		t.Fatalf("invalid signed current load = %#v", loaded)
	}

	// Once current signature validation fails, its claimed revision is untrusted.
	// Recovery therefore admits only a freshly verified authoritative candidate
	// against the typed baseline revision, even when its signed revision is lower
	// than bytes claimed by the invalid document.
	candidate := verifiedManifestForRepositoryTest(t, verifier, privateKey, 7, "2.0.0", "210")
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	result, err := repository.commitV3(ctx, 0, candidate)
	if err != nil || !result.changed || !result.recovered || result.revision != 7 {
		t.Fatalf("invalid-prior-revision recovery = %#v/%v", result, err)
	}
}

func TestClientPresentationRepositoryConcurrentCASExactlyOneWriter(t *testing.T) {
	repository, verifier, privateKey, _, _ := clientPresentationRepositoryV3Fixture(t)
	commitClientPresentationForTest(
		t,
		repository,
		0,
		verifiedManifestForRepositoryTest(t, verifier, privateKey, 1, "1.2.3", "456"),
	)
	candidates := []verifiedPersonalPresentationV3{
		verifiedManifestForRepositoryTest(t, verifier, privateKey, 2, "2.0.0", "210"),
		verifiedManifestForRepositoryTest(t, verifier, privateKey, 3, "3.0.0", "310"),
	}
	type outcome struct {
		result clientPresentationCommitResult
		err    error
	}
	outcomes := make(chan outcome, len(candidates))
	var wait sync.WaitGroup
	for _, candidate := range candidates {
		candidate := candidate
		wait.Add(1)
		go func() {
			defer wait.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			result, err := repository.commitV3(ctx, 1, candidate)
			outcomes <- outcome{result: result, err: err}
		}()
	}
	wait.Wait()
	close(outcomes)
	successes := 0
	stale := 0
	var winningRevision uint64
	for outcome := range outcomes {
		if outcome.err == nil && outcome.result.changed {
			successes++
			winningRevision = outcome.result.revision
		} else if errors.Is(outcome.err, errClientPresentationStale) {
			stale++
		} else {
			t.Fatalf("unexpected concurrent outcome = %#v/%v", outcome.result, outcome.err)
		}
	}
	if successes != 1 || stale != 1 {
		t.Fatalf("concurrent outcomes success/stale = %d/%d", successes, stale)
	}
	loaded := repository.load(context.Background())
	if loaded.state != clientPresentationSignedLKG || loaded.snapshot.revision != winningRevision {
		t.Fatalf("concurrent winning load = %#v, want revision %d", loaded, winningRevision)
	}
}

func verifiedManifestForRepositoryTest(
	t *testing.T,
	verifier *clientPresentationVerifier,
	privateKey ed25519.PrivateKey,
	revision uint64,
	version string,
	changelist string,
) verifiedPersonalPresentationV3 {
	t.Helper()
	document := signedClientPresentationManifestForTest(t, privateKey, revision, version, changelist)
	verified, ok := verifier.verifyV3(document)
	if !ok {
		t.Fatal("test manifest verification failed")
	}
	return verified
}

func commitClientPresentationForTest(
	t *testing.T,
	repository *clientPresentationRepository,
	expectedRevision uint64,
	candidate verifiedPersonalPresentationV3,
) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if _, err := repository.commitV3(ctx, expectedRevision, candidate); err != nil {
		t.Fatal(err)
	}
}

func stringsReplaceOneForTest(t *testing.T, value, old, replacement string) string {
	t.Helper()
	index := bytes.Index([]byte(value), []byte(old))
	if index < 0 {
		t.Fatalf("test string %q not found", old)
	}
	return value[:index] + replacement + value[index+len(old):]
}

func clientPresentationRepositoryV3Fixture(
	t *testing.T,
) (*clientPresentationRepository, *clientPresentationVerifier, ed25519.PrivateKey, string, string) {
	t.Helper()
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	parent, err := os.MkdirTemp(home, ".w8ro-client-presentation-test-")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.Chmod(parent, 0o700)
		_ = os.RemoveAll(parent)
	})
	root := filepath.Join(parent, "state")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	targetName, err := localfs.NewEntryName(clientpresentationtrust.LKGFileNameV3)
	if err != nil {
		t.Fatal(err)
	}
	lockName, err := localfs.NewEntryName("mutation.lock")
	if err != nil {
		t.Fatal(err)
	}
	entry, err := localfs.NewScopedEntry(root, targetName, lockName)
	if err != nil {
		t.Fatal(err)
	}
	verifier, privateKey := clientPresentationSigningFixture(t)
	repository, ok := newClientPresentationRepositoryV3(entry, verifier)
	if !ok {
		t.Fatal("newClientPresentationRepositoryV3 failed")
	}
	return repository, verifier, privateKey, root, filepath.Join(root, clientpresentationtrust.LKGFileNameV3)
}

func signedClientPresentationManifestForTest(t *testing.T, key ed25519.PrivateKey, revision uint64, version, changelist string) []byte {
	t.Helper()
	now := currentMonotonicWallClockUnix()
	return signedClientPresentationManifestV3ForTest(t, key, revision, now-60, now+86400, "v1internal", version, changelist)
}
