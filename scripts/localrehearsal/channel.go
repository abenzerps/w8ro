package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/abenzerps/w8ro/internal/productchannel"
	"github.com/abenzerps/w8ro/internal/semver"
	"golang.org/x/sys/unix"
)

func listenAddress(origin string) (string, error) {
	if !strings.HasPrefix(origin, "https://") {
		return "", errors.New("HTTPS required")
	}
	address := strings.TrimPrefix(origin, "https://")
	host, port, err := net.SplitHostPort(address)
	n, e := strconv.Atoi(port)
	if err != nil || e != nil || (host != "127.0.0.1" && host != "::1") || n < 1 || n > 65535 || n == 8765 || strconv.Itoa(n) != port || net.JoinHostPort(host, port) != address {
		return "", errors.New("loopback address required")
	}
	return address, nil
}

func initialize(o options) (result error) {
	if _, err := listenAddress("https://" + o.listen); err != nil {
		return err
	}
	if !filepath.IsAbs(o.dir) || filepath.Clean(o.dir) != o.dir {
		return errors.New("absolute path required")
	}
	if err := admitDirectory(filepath.Dir(o.dir), true); err != nil {
		return err
	}
	if err := os.Mkdir(o.dir, 0700); err != nil {
		return err
	}
	root, err := os.OpenRoot(o.dir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	created := []string{}
	defer func() {
		if result != nil {
			for _, name := range created {
				_ = root.Remove(name)
			}
			_ = root.Remove("manifest.json.new")
			_ = os.Remove(o.dir)
		}
	}()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	now := time.Now()
	ca := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "w8ro local rehearsal CA"}, NotBefore: now.Add(-time.Minute), NotAfter: now.Add(7 * 24 * time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, ca, ca, &caKey.PublicKey, caKey)
	if err != nil {
		return err
	}
	serverKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	server := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "w8ro local rehearsal"}, NotBefore: ca.NotBefore, NotAfter: ca.NotAfter, IPAddresses: []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("::1")}, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, KeyUsage: x509.KeyUsageDigitalSignature}
	serverDER, err := x509.CreateCertificate(rand.Reader, server, ca, &serverKey.PublicKey, caKey)
	if err != nil {
		return err
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(serverKey)
	if err != nil {
		return err
	}
	defer clear(keyDER)
	files := map[string][]byte{
		"ca.pem":         pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		"ca.der.b64":     []byte(base64.StdEncoding.EncodeToString(der)),
		"server.pem":     pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: serverDER}),
		"server-key.pem": pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}),
	}
	defer clear(files["server-key.pem"])
	m := manifest{Schema: 1, Origin: "https://" + o.listen, Files: map[string]string{}}
	for name, raw := range files {
		// Track an allocated name even if a partial write fails.
		created = append(created, name)
		if err := writeNew(root, name, raw); err != nil {
			return err
		}
		m.Files[name] = digest(raw)
	}
	created = append(created, ".lock")
	if err := writeNew(root, ".lock", nil); err != nil {
		return err
	}
	created = append(created, "manifest.json")
	return save(root, m)
}

func readArtifact(path string) ([]byte, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return nil, errors.New("absolute artifact required")
	}
	if err := admitDirectory(filepath.Dir(path), false); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	if err := safeFile(f, false); err != nil {
		return nil, err
	}
	before, err := f.Stat()
	if err != nil || before.Size() < 1 || before.Size() > artifactLimit {
		return nil, errors.New("artifact size")
	}
	raw, err := io.ReadAll(io.LimitReader(f, artifactLimit+1))
	if err != nil {
		return nil, err
	}
	after, err := f.Stat()
	current, pathErr := os.Lstat(path)
	if err != nil || pathErr != nil || !os.SameFile(before, current) || len(raw) != int(before.Size()) || !after.ModTime().Equal(before.ModTime()) || safeFile(f, false) != nil {
		return nil, errors.New("artifact drift")
	}
	return raw, nil
}

func publish(o options) error {
	if !semver.IsRelease(o.version) || !regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+-alpha\.(0|[1-9][0-9]*)$`).MatchString(o.version) || o.sequence == 0 {
		return errors.New("alpha version and sequence required")
	}
	root, lock, err := openWorkspace(o.dir)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close(); _ = root.Close() }()
	m, err := load(root)
	if err != nil {
		return err
	}
	if o.sequence <= m.Sequence {
		return errors.New("sequence must advance")
	}
	if m.Version != "" {
		current, e := semver.Parse(m.Version)
		candidate, ce := semver.Parse(o.version)
		if e != nil || ce != nil || semver.Compare(candidate, current) < 0 {
			return errors.New("version must not decrease")
		}
	}
	if len(m.Files) > 60 {
		return errors.New("channel is full")
	}
	var artifacts [2]productchannel.Artifact
	names := []string{}
	success := false
	defer func() {
		if !success {
			for _, name := range names {
				_ = root.Remove(name)
			}
		}
	}()
	for i, item := range []struct{ platform, path string }{{"darwin-arm64", o.darwin}, {"linux-amd64", o.linux}} {
		raw, err := readArtifact(item.path)
		if err != nil {
			return err
		}
		name := "artifact-" + o.version + "-" + item.platform
		if _, exists := m.Files[name]; exists {
			old, err := readFile(root, name, artifactLimit)
			if err != nil || digest(old) != digest(raw) {
				return errors.New("immutable artifact changed")
			}
		} else {
			// O_EXCL prevents adopting unlisted or partial foreign files.
			if err := writeNew(root, name, raw); err != nil {
				return err
			}
			names = append(names, name)
			m.Files[name] = digest(raw)
		}
		artifacts[i] = productchannel.Artifact{URL: m.Origin + "/" + o.version + "/" + item.platform, SHA256: sha256.Sum256(raw), Size: int64(len(raw))}
	}
	seed := sha256.Sum256([]byte("w8ro product channel SENTINEL TEST ONLY v1"))
	key := ed25519.NewKeyFromSeed(seed[:])
	defer clear(key)
	now := time.Now()
	raw, err := productchannel.Sign(productchannel.SigningInput{Channel: "rc", Sequence: o.sequence, Issued: now.Unix(), Expires: now.Add(24 * time.Hour).Unix(), Version: o.version, MinimumVersion: "v0.0.0", DarwinARM64: artifacts[0], LinuxAMD64: artifacts[1], Notices: []string{}, NotesURL: m.Origin + "/notes"}, key)
	if err != nil {
		return err
	}
	if _, err := os.Stat(filepath.Join(o.dir, "rc.json")); err == nil {
		old, err := readFile(root, "rc.json", 16384)
		if err != nil || digest(old) != m.Files["rc.json"] {
			return errors.New("channel changed")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := replace(root, "rc.json", raw); err != nil {
		return err
	}
	m.Version, m.Sequence = o.version, o.sequence
	m.Files["rc.json"] = digest(raw)
	if err := save(root, m); err != nil {
		return err
	}
	success = true
	return nil
}

func serve(ctx context.Context, o options, output io.Writer) error {
	return serveListener(ctx, o, output, nil)
}

func serveListener(ctx context.Context, o options, output io.Writer, listener net.Listener) error {
	root, lock, err := openWorkspace(o.dir)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close(); _ = root.Close() }()
	m, err := load(root)
	if err != nil {
		return err
	}
	read := func(name string, limit int64) ([]byte, error) {
		raw, e := readFile(root, name, limit)
		if e != nil || digest(raw) != m.Files[name] {
			return nil, errors.New("workspace file changed")
		}
		return raw, nil
	}
	cert, err := read("server.pem", 16384)
	if err != nil {
		return err
	}
	key, err := read("server-key.pem", 16384)
	if err != nil {
		return err
	}
	defer clear(key)
	pair, err := tls.X509KeyPair(cert, key)
	if err != nil {
		return err
	}
	address, err := listenAddress(m.Origin)
	if err != nil {
		return err
	}
	if listener == nil {
		listener, err = net.Listen("tcp", address)
		if err != nil {
			return err
		}
	} else if listener.Addr().Network() != "tcp" || listener.Addr().String() != address {
		return errors.New("listener does not match workspace origin")
	}
	defer func() { _ = listener.Close() }()
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(r.URL.Path, "/")
		if r.URL.Path == "/channel/rc.json" {
			name = "rc.json"
		} else {
			parts := strings.Split(name, "/")
			if len(parts) != 2 {
				http.NotFound(w, r)
				return
			}
			name = "artifact-" + parts[0] + "-" + parts[1]
		}
		if r.Method != http.MethodGet || r.URL.RawQuery != "" || r.URL.RawPath != "" || (name != "rc.json" && !strings.HasPrefix(name, "artifact-")) {
			http.NotFound(w, r)
			return
		}
		if _, ok := m.Files[name]; !ok {
			http.NotFound(w, r)
			return
		}
		raw, e := read(name, artifactLimit)
		if e != nil {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Length", strconv.Itoa(len(raw)))
		_, _ = w.Write(raw)
	})
	var connections sync.WaitGroup
	server := &http.Server{Handler: handler, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 30 * time.Second, WriteTimeout: 10 * time.Minute, IdleTimeout: 30 * time.Second, TLSConfig: &tls.Config{Certificates: []tls.Certificate{pair}, MinVersion: tls.VersionTLS12}}
	// StateNew is emitted synchronously by Serve before its connection goroutine
	// starts. Once Serve returns, no further Add can race the final Wait.
	server.ConnState = func(_ net.Conn, state http.ConnState) {
		switch state {
		case http.StateNew:
			connections.Add(1)
		case http.StateClosed, http.StateHijacked:
			connections.Done()
		}
	}
	// Shutdown/Close stop network I/O; Wait also joins handlers on forced close
	// before their workspace root and lifetime lock can be released.
	joined := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if server.Shutdown(cleanup) != nil {
			_ = server.Close()
		}
		close(joined)
	})
	defer func() {
		if !stop() {
			<-joined
		}
		_ = server.Close()
		connections.Wait()
	}()
	if _, err := fmt.Fprintln(output, m.Origin); err != nil {
		return err
	}
	err = server.ServeTLS(listener, "", "")
	if errors.Is(err, http.ErrServerClosed) && ctx.Err() != nil {
		return nil
	}
	return err
}

func clean(path string) error {
	root, lock, err := openWorkspace(path)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close(); _ = root.Close() }()
	m, err := load(root)
	if err != nil {
		return err
	}
	dir, err := root.Open(".")
	if err != nil {
		return err
	}
	names, err := dir.Readdirnames(-1)
	_ = dir.Close()
	if err != nil {
		return err
	}
	allowed := map[string]bool{"manifest.json": true, ".lock": true}
	for name, hash := range m.Files {
		raw, e := readFile(root, name, artifactLimit)
		if e != nil || digest(raw) != hash {
			return errors.New("workspace changed")
		}
		allowed[name] = true
	}
	for _, name := range names {
		if !allowed[name] {
			return errors.New("foreign workspace entry")
		}
	}
	if len(names) != len(allowed) {
		return errors.New("incomplete workspace")
	}
	for name := range m.Files {
		if err := root.Remove(name); err != nil {
			return err
		}
	}
	if err := root.Remove("manifest.json"); err != nil {
		return err
	}
	if err := root.Remove(".lock"); err != nil {
		return err
	}
	return os.Remove(path)
}
