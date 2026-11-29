//go:build channeltest

package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/lifecycle"
	"github.com/abenzerps/w8ro/internal/productchannel"
	"github.com/abenzerps/w8ro/internal/update"
)

func TestUpdateChannelCLIInlineEventOrder(t *testing.T) {
	for _, mode := range []string{"apply", "download fails", "check"} {
		t.Run(mode, func(t *testing.T) {
			c := rollbackCLI(t, "nothing")
			now := time.Unix(1793577600, 0)
			c.updater.Now = func() time.Time { return now }
			candidate := rollbackCLIBytes('N')
			artifact := productchannel.Artifact{
				URL: update.TestOrigin + "/v1.5.0/w8ro", SHA256: sha256.Sum256(candidate), Size: int64(len(candidate)),
			}
			seed := sha256.Sum256([]byte("w8ro product channel SENTINEL TEST ONLY v1"))
			channel, err := productchannel.Sign(productchannel.SigningInput{
				Channel: update.Channel(), Sequence: 1, Issued: now.Unix(), Expires: now.Add(time.Hour).Unix(),
				Version: "v1.5.0", MinimumVersion: "v1.5.0", DarwinARM64: artifact, LinuxAMD64: artifact,
				Notices: []string{"Sentinel release notice"}, NotesURL: update.TestOrigin + "/notes",
			}, ed25519.NewKeyFromSeed(seed[:]))
			if err != nil {
				t.Fatal(err)
			}
			var requests []string
			c.updater.Do = func(request *http.Request) (*http.Response, error) {
				requests = append(requests, request.URL.Path)
				if strings.HasPrefix(request.URL.Path, "/channel/") {
					return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(channel)), ContentLength: int64(len(channel)), Header: make(http.Header)}, nil
				}
				if request.URL.String() != artifact.URL || mode == "check" {
					t.Fatal("unexpected artifact request", request.URL)
				}
				if mode == "download fails" {
					return nil, io.ErrUnexpectedEOF
				}
				return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(candidate)), ContentLength: int64(len(candidate)), Header: make(http.Header)}, nil
			}
			installed := filepath.Join(c.updater.Home, ".local", "bin", "w8ro")
			identity := func(path string) lifecycle.Identity {
				raw, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				if bytes.Equal(raw, candidate) {
					return lifecycle.Identity{Version: "v1.5.0", Revision: "N"}
				}
				return lifecycle.Identity{Version: "v1.4.2", Revision: "C"}
			}
			c.updater.Run = func(_ context.Context, path string, _ []string) ([]byte, int, error) {
				id := identity(path)
				return []byte(fmt.Sprintf(`{"schema_version":1,"version":%q,"revision":%q}`, id.Version, id.Revision)), 0, nil
			}
			probe := c.updater.Engine.Probe
			c.updater.Engine.Probe = func(ctx context.Context) lifecycle.Health {
				health := probe(ctx)
				if health.Valid {
					health.Identity = identity(installed)
				}
				return health
			}
			var args []string
			prefix := "w8ro update: "
			if mode == "check" {
				args = []string{"--check"}
				prefix = "w8ro update check: "
			}
			var out, stderr bytes.Buffer
			code := runUpdateCommand(args, &out, &stderr, c)
			wantCode := 0
			if mode == "download fails" {
				wantCode = 1
			}
			if code != wantCode || stderr.Len() != 0 {
				t.Fatalf("%d/%q/%q", code, out.String(), stderr.String())
			}
			want := ""
			if mode == "check" {
				want += prefix + "warning: Update available: v1.4.2 -> v1.5.0\n"
			}
			want += prefix + "warning: v1.4.2 is below the minimum supported version v1.5.0\n" +
				prefix + "warning: Sentinel release notice\n" +
				prefix + "Release notes: " + update.TestOrigin + "/notes\n"
			if mode == "check" {
				want += prefix + "next: run 'w8ro update' to upgrade.\n"
				if len(requests) != 1 || out.String() != want {
					t.Fatalf("check requests=%v out=%q want=%q", requests, out.String(), want)
				}
			} else if mode == "download fails" {
				want += prefix + "Kept v1.4.2 and left the background service running\n" +
					prefix + "error: Download failed. Retry 'w8ro update'. (download_failed)\n"
				if len(requests) != 2 || out.String() != want {
					t.Fatalf("failure requests=%v out=%q want=%q", requests, out.String(), want)
				}
			} else {
				want += prefix + "Downloaded v1.5.0 (" + c.updater.Platform + ") - SHA-256 verified"
				if len(requests) != 2 || !strings.HasPrefix(out.String(), want) || identity(installed).Version != "v1.5.0" {
					t.Fatalf("apply requests=%v out=%q want prefix=%q", requests, out.String(), want)
				}
				if !strings.Contains(out.String(), "Replaced binary at ~/.local/bin/w8ro\n") || !strings.Contains(out.String(), "Health check passed (version v1.5.0, serving)\n") {
					t.Fatal("missing ordered replacement result", out.String())
				}
			}
		})
	}
}
