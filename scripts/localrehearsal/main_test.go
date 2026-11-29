package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/productchannel"
	"github.com/abenzerps/w8ro/internal/testhome"
)

func TestMain(m *testing.M)                { testhome.Main(m.Run) }
func TestRealHomeAccessGuard(t *testing.T) { testhome.Verify(t) }
func rehearsalOptions(t *testing.T) options {
	t.Helper()
	home, e := filepath.EvalSymlinks(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	if err := os.Chmod(home, 0700); err != nil {
		t.Fatal(err)
	}
	return options{dir: filepath.Join(home, "channel"), listen: "127.0.0.1:18443", version: "v1.0.0-alpha.2", sequence: 1}
}
func TestRehearsalChannel(t *testing.T) {
	o := rehearsalOptions(t)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	o.listen = listener.Addr().String()
	if err := initialize(o); err != nil {
		t.Fatal(err)
	}
	o.darwin = filepath.Join(filepath.Dir(o.dir), "darwin")
	o.linux = filepath.Join(filepath.Dir(o.dir), "linux")
	for _, p := range []string{o.darwin, o.linux} {
		os.WriteFile(p, []byte("SENTINEL BINARY"), 0700)
	}
	if err := publish(o); err != nil {
		t.Fatal(err)
	}
	raw, e := os.ReadFile(filepath.Join(o.dir, "rc.json"))
	if e != nil {
		t.Fatal(e)
	}
	seed := sha256.Sum256([]byte("w8ro product channel SENTINEL TEST ONLY v1"))
	key := ed25519.NewKeyFromSeed(seed[:])
	var pin [32]byte
	copy(pin[:], key[32:])
	clear(key)
	if _, reason := productchannel.Verify(raw, "rc", productchannel.Floor{}, time.Now(), [][32]byte{pin}); reason != "" {
		t.Fatal(reason)
	}
	if err := publish(o); err == nil {
		t.Fatal("sequence reuse")
	}
	ca, _ := os.ReadFile(filepath.Join(o.dir, "ca.der.b64"))
	der, _ := base64.StdEncoding.DecodeString(string(ca))
	cert, e := x509.ParseCertificate(der)
	if e != nil {
		t.Fatal(e)
	}
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}}, Timeout: 5 * time.Second}
	defer client.CloseIdleConnections()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	var serveErr error
	ready := make(chan string, 1)
	go func() {
		defer close(done)
		serveErr = serveListener(ctx, o, &readyWriter{ready: ready}, listener)
	}()
	defer func() {
		cancel()
		<-done
	}()
	select {
	case <-ready:
	case <-done:
		t.Fatalf("server exited before readiness: %v", serveErr)
	case <-time.After(10 * time.Second):
		t.Fatal("server readiness guard")
	}
	for _, path := range []string{"/channel/rc.json", "/server-key.pem", "/../server-key.pem", "/artifact-unknown"} {
		response, err := client.Get("https://" + o.listen + path)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(response.Body)
		response.Body.Close()
		if path == "/channel/rc.json" {
			if response.StatusCode != 200 || !bytes.Equal(raw, body) {
				t.Fatal("channel response")
			}
		} else if response.StatusCode != 404 {
			t.Fatal("unexpected route", path)
		}
	}
	if err := clean(o.dir); err == nil {
		t.Fatal("clean while serving")
	}
	cancel()
	<-done
	if serveErr != nil {
		t.Fatal(serveErr)
	}
	os.WriteFile(filepath.Join(o.dir, "foreign"), []byte("KEEP"), 0600)
	if err := clean(o.dir); err == nil {
		t.Fatal("foreign cleanup")
	}
	os.Remove(filepath.Join(o.dir, "foreign"))
	if err := clean(o.dir); err != nil {
		t.Fatal(err)
	}
	if _, e := os.Lstat(o.dir); !os.IsNotExist(e) {
		t.Fatal("cleanup residue")
	}
}

type readyWriter struct{ ready chan string }

func (w *readyWriter) Write(p []byte) (int, error) { w.ready <- string(p); return len(p), nil }
func TestRehearsalAdmission(t *testing.T) {
	for _, address := range []string{"0.0.0.0:18443", "localhost:18443", "127.0.0.1:8765", "[::1]:0", "127.0.0.1:018443", "127.0.0.1:443/path"} {
		o := rehearsalOptions(t)
		o.listen = address
		if err := initialize(o); err == nil {
			t.Fatal("unsafe listener", address)
		}
		if _, err := os.Lstat(o.dir); !os.IsNotExist(err) {
			t.Fatal("admission wrote files")
		}
	}
	for _, kind := range []string{"mode", "symlink", "hardlink"} {
		t.Run(kind, func(t *testing.T) {
			o := rehearsalOptions(t)
			if err := initialize(o); err != nil {
				t.Fatal(err)
			}
			p := filepath.Join(o.dir, "ca.pem")
			switch kind {
			case "mode":
				os.Chmod(p, 0644)
			case "symlink":
				os.Remove(p)
				os.Symlink("server.pem", p)
			case "hardlink":
				os.Link(p, filepath.Join(o.dir, "extra"))
			}
			if err := clean(o.dir); err == nil {
				t.Fatal("unsafe workspace admitted")
			}
		})
	}
}
