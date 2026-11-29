//go:build channeltest

package update

import (
	"bytes"
	"context"
	"fmt"
	"github.com/abenzerps/w8ro/internal/lifecycle"
	"github.com/abenzerps/w8ro/internal/localfs"
	"github.com/abenzerps/w8ro/internal/productchannel"
	"io"
	"net/http"
	"os"
	"testing"
	"testing/synctest"
	"time"
)

func TestDownloadIntegrity(t *testing.T) {
	for _, name := range []string{"declared long", "declared short", "short", "long", "hash", "status", "encoding", "chunked"} {
		t.Run(name, func(t *testing.T) {
			f := newUpdateFixture(t)
			f.respond = func(w http.ResponseWriter, r *http.Request) bool {
				if r.URL.Path[1:8] == "channel" {
					return false
				}
				raw := f.artifact
				switch name {
				case "declared long":
					w.Header().Set("Content-Length", fmt.Sprint(len(raw)+1))
				case "declared short":
					w.Header().Set("Content-Length", fmt.Sprint(len(raw)-1))
				case "short":
					w.(http.Flusher).Flush()
					raw = raw[:2]
				case "long":
					w.(http.Flusher).Flush()
					raw = append(bytes.Clone(raw), 'x')
				case "hash":
					raw = bytes.Repeat([]byte{'x'}, len(raw))
				case "status":
					w.WriteHeader(503)
					return true
				case "encoding":
					w.Header().Set("Content-Encoding", "gzip")
				case "chunked":
					w.(http.Flusher).Flush()
				}
				w.Write(raw)
				return true
			}
			err := f.u.Update(context.Background(), false)
			want := "download_failed"
			if name == "hash" {
				want = "checksum_mismatch"
			}
			if name == "chunked" {
				want = ""
			}
			if ErrorCode(err) != want {
				t.Fatal(err)
			}
			if want != "" {
				got, _ := os.ReadFile(f.path("w8ro"))
				if !bytes.Equal(got, f.installed) {
					t.Fatal("failed download mutated binary")
				}
			}
			f.assertNoStage(t)
		})
	}
}

type slowBody struct {
	ctx   context.Context
	delay time.Duration
}

func (b slowBody) Read(p []byte) (int, error) {
	select {
	case <-b.ctx.Done():
		return 0, b.ctx.Err()
	case <-time.After(b.delay):
		p[0] = 'x'
		return 1, nil
	}
}
func (slowBody) Close() error { return nil }
func TestDownloadBudgets(t *testing.T) {
	for _, test := range []struct {
		name        string
		delay, want time.Duration
	}{{"stall", time.Minute, 30 * time.Second}, {"total", 25 * time.Second, 10 * time.Minute}} {
		t.Run(test.name, func(t *testing.T) {
			home := homeForTest(t)
			lease, err := lifecycle.Acquire(context.Background(), home)
			if err != nil {
				t.Fatal(err)
			}
			defer lease.Close()
			synctest.Test(t, func(t *testing.T) {
				u := Updater{Do: func(r *http.Request) (*http.Response, error) {
					return &http.Response{StatusCode: 200, Header: make(http.Header), Body: slowBody{r.Context(), test.delay}, ContentLength: -1}, nil
				}}
				start := time.Now()
				_, err := u.download(context.Background(), lease, productchannel.Artifact{URL: "https://localhost/v1.0.0/w8ro", Size: 100})
				if ErrorCode(err) != "download_failed" || time.Since(start) != test.want {
					t.Fatal("budget", err, time.Since(start))
				}
			})
			names, _ := os.ReadDir(home + "/.local/bin")
			for _, name := range names {
				if localfs.LifecycleStageName(name.Name()) {
					t.Fatal("timeout stage leaked")
				}
			}
		})
	}
}

var _ io.ReadCloser = slowBody{}
