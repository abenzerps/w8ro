//go:build channeltest

package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"fmt"
	"github.com/abenzerps/w8ro/internal/lifecycle"
	"github.com/abenzerps/w8ro/internal/productchannel"
	w8runtime "github.com/abenzerps/w8ro/internal/runtime"
	"github.com/abenzerps/w8ro/internal/update"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestUpdateChannelCLI(t *testing.T) {
	for _, name := range []string{"available", "up_to_date", "minimum", "invalid", "expired", "clock", "unavailable", "apply", "interrupted"} {
		t.Run(name, func(t *testing.T) {
			base := installCommandFixture(t)
			if base.installer.Platform == "linux/amd64" {
				base.installer.Service.(*installCommandFakeService).report.Enablement = w8runtime.EnablementDisabled
			}
			home, err := filepath.EvalSymlinks(base.installer.Home)
			if err != nil {
				t.Fatal(err)
			}
			base.installer.Home = home
			raw, err := os.ReadFile(base.installer.Source)
			if err != nil {
				t.Fatal(err)
			}
			dir := filepath.Join(home, ".local/bin")
			os.MkdirAll(dir, 0700)
			target := filepath.Join(dir, "w8ro")
			os.WriteFile(target, []byte("SENTINEL OLD"), 0700)
			if name == "up_to_date" {
				os.WriteFile(target, raw, 0700)
			}
			var channel []byte
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if name == "unavailable" {
					w.WriteHeader(503)
					return
				}
				if strings.HasPrefix(r.URL.Path, "/channel/") {
					w.Write(channel)
				} else {
					w.Write(raw)
				}
			}))
			defer server.Close()
			previous := update.TestOrigin
			update.TestOrigin = server.URL
			defer func() { update.TestOrigin = previous }()
			seed := sha256.Sum256([]byte("w8ro product channel SENTINEL TEST ONLY v1"))
			a := productchannel.Artifact{URL: server.URL + "/v1.5.0/w8ro", SHA256: sha256.Sum256(raw), Size: int64(len(raw))}
			now := time.Unix(1793577600, 0)
			input := productchannel.SigningInput{Channel: update.Channel(), Sequence: 1, Issued: now.Unix(), Expires: now.Add(time.Hour).Unix(), Version: "v1.5.0", MinimumVersion: "v1.0.0", DarwinARM64: a, LinuxAMD64: a, Notices: []string{}, NotesURL: server.URL + "/notes"}
			if name == "minimum" {
				input.MinimumVersion = "v1.5.0"
			}
			if name == "expired" {
				input.Issued = 1
				input.Expires = 2
			}
			if name == "clock" {
				input.Issued = now.Add(301 * time.Second).Unix()
				input.Expires = input.Issued + 3600
			}
			channel, err = productchannel.Sign(input, ed25519.NewKeyFromSeed(seed[:]))
			if err != nil {
				t.Fatal(err)
			}
			if name == "invalid" {
				channel = []byte("{}")
			}
			c := updateCommandFixture(t)
			c.updater = update.Updater{Home: home, Version: "v1.4.2", UID: os.Geteuid(), Platform: base.installer.Platform, PlatformAdmission: func(context.Context) error { return nil }, Admission: func(context.Context) error { return nil }, Do: server.Client().Do, Now: func() time.Time { return now }, Engine: lifecycle.Replacement{Service: base.installer.Service, Probe: base.installer.Probe, Wait: base.installer.Wait}}
			c.updater.Run = func(_ context.Context, path string, _ []string) ([]byte, int, error) {
				version, revision := "v1.4.2", "old"
				if strings.Contains(filepath.Base(path), ".w8ro.stage.") {
					version, revision = "v1.5.0", "new"
				}
				return []byte(fmt.Sprintf(`{"schema_version":1,"version":%q,"revision":%q}`, version, revision)), 0, nil
			}
			args := []string{"--check"}
			if name == "apply" || name == "interrupted" {
				args = nil
			}
			if name == "interrupted" {
				ctx, guard := lifecycle.NewSignalContext(context.Background())
				c.context = func() (context.Context, func()) { return ctx, guard.Cancel }
				if os.Getenv("W8RO_UPDATE_SIGNAL_SELF") == "1" {
					c.context = installSignalContext
				}
				original := c.updater.Do
				c.updater.Do = func(r *http.Request) (*http.Response, error) {
					response, err := original(r)
					if !strings.HasPrefix(r.URL.Path, "/channel/") {
						if os.Getenv("W8RO_UPDATE_SIGNAL_SELF") == "1" {
							self, _ := os.FindProcess(os.Getpid())
							if err := self.Signal(os.Interrupt); err != nil {
								t.Error(err)
							}
							<-r.Context().Done()
						} else {
							guard.Receive()
						}
					}
					return response, err
				}
			}
			var out, errout bytes.Buffer
			code := runUpdateCommand(args, &out, &errout, c)
			expected := 0
			message := "Update available"
			switch name {
			case "up_to_date":
				message = "Up to date"
			case "minimum":
				message = "below the minimum"
			case "invalid":
				expected = 1
				message = "(channel_invalid)"
			case "expired":
				expected = 1
				message = "(channel_expired)"
			case "clock":
				expected = 1
				message = "(clock_skew)"
			case "unavailable":
				expected = 1
				message = "(channel_unavailable)"
			case "apply":
				message = "Replaced binary"
			case "interrupted":
				expected = 130
				message = "Interrupted; run 'w8ro update' again to finish."
			}
			if code != expected || !strings.Contains(out.String(), message) {
				t.Fatal(code, out.String(), errout.String())
			}
		})
	}
}
