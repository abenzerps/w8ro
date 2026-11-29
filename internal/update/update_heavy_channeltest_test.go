//go:build heavy && channeltest

package update

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/json"
	"github.com/abenzerps/w8ro/internal/lifecycle"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestHeavyUpdateCandidateIdentity(t *testing.T) {
	f := newUpdateFixture(t)
	binary := filepath.Join(t.TempDir(), "candidate")
	command := exec.Command("go", "build", "-ldflags=-X github.com/abenzerps/w8ro/internal/version.buildVersion=v1.5.0 -X github.com/abenzerps/w8ro/internal/version.buildRevision=new", "-o", binary, "../../cmd/w8ro")
	if out, err := command.CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	var err error
	f.artifact, err = os.ReadFile(binary)
	if err != nil {
		t.Fatal(err)
	}
	seed := sha256.Sum256([]byte("w8ro product channel SENTINEL TEST ONLY v1"))
	pin := ed25519.NewKeyFromSeed(seed[:]).Public().(ed25519.PublicKey)
	if bytes.Contains(f.artifact, []byte("w8ro-channel-test.invalid")) || bytes.Contains(f.artifact, seed[:]) || bytes.Contains(f.artifact, pin) {
		t.Fatal("production binary contains test trust surface")
	}
	f.raw = signedChannel(t, f.server.URL, f.artifact, nil)
	original := f.u.Run
	f.u.Run = func(ctx context.Context, path string, args []string) ([]byte, int, error) {
		if path == f.path("w8ro") {
			return original(ctx, path, args)
		}
		// Delegate to the production candidate runner rather than the shorter
		// foreign-installed-binary runner, then retain the same strict protocol.
		identity, err := lifecycle.InspectCandidate(ctx, path, nil)
		if err != nil {
			return nil, 1, err
		}
		raw, err := json.Marshal(struct {
			Schema   int    `json:"schema_version"`
			Version  string `json:"version"`
			Revision string `json:"revision"`
		}{1, identity.Version, identity.Revision})
		return raw, 0, err
	}
	if err := f.u.Update(context.Background(), false); err != nil {
		t.Fatal(err)
	}
}
