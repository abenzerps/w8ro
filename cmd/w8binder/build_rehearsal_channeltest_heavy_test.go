//go:build heavy && channeltest

package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestRehearsalBoundBuild(t *testing.T) {
	fixture := newProfilesFixture(t, sentinelSource)
	root, _ := repositoryFixture(t)
	source, err := filepath.Abs("../../scripts/localrehearsal")
	if err != nil {
		t.Fatal(err)
	}
	copyRepositoryTree(t, source, filepath.Join(root, "scripts/localrehearsal"))
	runGit(t, root, "add", ".")
	runGit(t, root, "-c", "user.name=Rehearsal Fixture", "-c", "user.email=rehearsal@example.invalid", "commit", "-qm", "sentinel rehearsal helper")
	base := privateTestBase(t)
	private, output := filepath.Join(base, "private"), filepath.Join(base, "binary")
	server := httptest.NewTLSServer(http.NotFoundHandler())
	defer server.Close()
	oldOrigin, oldCA := rehearsalOrigin, rehearsalCA
	t.Cleanup(func() { rehearsalOrigin, rehearsalCA = oldOrigin, oldCA })
	rehearsalOrigin, rehearsalCA = server.URL, base64.StdEncoding.EncodeToString(server.Certificate().Raw)
	config := successfulConfig(fixture, root, private, output)
	config.productVersion = "v1.0.0-alpha.1"
	result, success := executeBinder(config)
	if !success {
		raw, _ := json.Marshal(result)
		t.Fatalf("sentinel bound rehearsal: %s", raw)
	}
	assertChecksEstablished(t, result, 0)
	assertAbsent(t, private)
	raw, err := os.ReadFile(output)
	if err != nil {
		t.Fatal(err)
	}
	for _, marker := range []string{rehearsalOrigin, rehearsalCA, "internal/update.TestOrigin", "internal/update.TestCA"} {
		if !bytes.Contains(raw, []byte(marker)) {
			t.Fatal("test configuration missing")
		}
	}
	for _, value := range sentinelSource {
		if bytes.Contains(raw, value) {
			t.Fatal("raw sentinel leaked")
		}
	}
	c := exec.Command(output, "version", "--json")
	out, err := c.CombinedOutput()
	if err != nil || !bytes.Contains(out, []byte(config.productVersion)) {
		t.Fatal("bound version", err, string(out))
	}
}
