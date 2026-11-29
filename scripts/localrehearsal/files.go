package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"golang.org/x/sys/unix"
)

const artifactLimit = 128 << 20

type manifest struct {
	Schema   int               `json:"schema"`
	Origin   string            `json:"origin"`
	Version  string            `json:"version"`
	Sequence uint64            `json:"sequence"`
	Files    map[string]string `json:"files"`
}

// All helper paths are under an admitted private root. An os.Root keeps subsequent
// operations confined there; file opens additionally reject links and metadata drift.
func admitDirectory(path string, private bool) error {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return errors.New("absolute directory required")
	}
	for current := path; ; current = filepath.Dir(current) {
		info, err := os.Lstat(current)
		if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return errors.New("unsafe directory")
		}
		var native unix.Stat_t
		if unix.Lstat(current, &native) != nil {
			return errors.New("unsafe directory")
		}
		owner := native.Uid
		sticky := owner == 0 && info.Mode()&os.ModeSticky != 0 && info.Mode().Perm() == 0777
		if owner != 0 && int64(owner) != int64(os.Geteuid()) {
			return errors.New("foreign directory")
		}
		if info.Mode().Perm()&0022 != 0 && !sticky {
			return errors.New("writable directory")
		}
		if current == path && private && (int64(owner) != int64(os.Geteuid()) || info.Mode().Perm() != 0700) {
			return errors.New("private directory required")
		}
		fd, e := unix.Open(current, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
		if e != nil {
			return e
		}
		aclErr := checkACL(fd, current != path)
		_ = unix.Close(fd)
		if aclErr != nil {
			return aclErr
		}
		if current == "/" {
			break
		}
	}
	return nil
}

func safeFile(file *os.File, private bool) error {
	var st unix.Stat_t
	if unix.Fstat(int(file.Fd()), &st) != nil || st.Mode&unix.S_IFMT != unix.S_IFREG || st.Nlink != 1 || int64(st.Uid) != int64(os.Geteuid()) {
		return errors.New("unsafe file")
	}
	mode := uint32(st.Mode) & 07777
	if mode&0022 != 0 || mode&07000 != 0 || (private && mode != 0600) {
		return errors.New("unsafe mode")
	}
	return checkACL(int(file.Fd()), false)
}

func openFile(root *os.Root, name string) (*os.File, error) {
	info, err := root.Lstat(name)
	if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return nil, errors.New("unsafe file")
	}
	f, err := root.OpenFile(name, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	after, err := f.Stat()
	if err != nil || !os.SameFile(info, after) || safeFile(f, true) != nil {
		_ = f.Close()
		return nil, errors.New("file changed")
	}
	return f, nil
}

func readFile(root *os.Root, name string, limit int64) ([]byte, error) {
	f, err := openFile(root, name)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	raw, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || int64(len(raw)) > limit {
		return nil, errors.New("file limit")
	}
	return raw, nil
}

func writeNew(root *os.Root, name string, raw []byte) error {
	f, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL|unix.O_NOFOLLOW, 0600)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	if err := f.Chmod(0600); err != nil {
		return err
	}
	if err := safeFile(f, true); err != nil {
		return err
	}
	if _, err := f.Write(raw); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	return f.Close()
}

func replace(root *os.Root, name string, raw []byte) error {
	tmp := name + ".new"
	if err := writeNew(root, tmp, raw); err != nil {
		return err
	}
	defer func() { _ = root.Remove(tmp) }()
	if err := root.Rename(tmp, name); err != nil {
		return err
	}
	dir, err := root.Open(".")
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	return dir.Sync()
}

func digest(raw []byte) string { h := sha256.Sum256(raw); return hex.EncodeToString(h[:]) }

func knownName(name string) bool {
	switch name {
	case "ca.pem", "ca.der.b64", "server.pem", "server-key.pem", "rc.json":
		return true
	}
	return regexp.MustCompile(`^artifact-v[0-9]+\.[0-9]+\.[0-9]+-alpha\.(0|[1-9][0-9]*)-(darwin-arm64|linux-amd64)$`).MatchString(name)
}

func load(root *os.Root) (manifest, error) {
	var m manifest
	raw, err := readFile(root, "manifest.json", 16384)
	if err != nil {
		return m, err
	}
	d := json.NewDecoder(strings.NewReader(string(raw)))
	d.DisallowUnknownFields()
	if d.Decode(&m) != nil || m.Schema != 1 || len(m.Files) < 4 || len(m.Files) > 64 {
		return m, errors.New("invalid manifest")
	}
	var extra any
	if d.Decode(&extra) != io.EOF {
		return m, errors.New("invalid manifest")
	}
	if _, err := listenAddress(m.Origin); err != nil {
		return m, err
	}
	for name, hash := range m.Files {
		if !knownName(name) || len(hash) != 64 {
			return m, errors.New("invalid manifest")
		}
		if _, err := hex.DecodeString(hash); err != nil {
			return m, err
		}
	}
	for _, name := range []string{"ca.pem", "ca.der.b64", "server.pem", "server-key.pem"} {
		if _, ok := m.Files[name]; !ok {
			return m, errors.New("incomplete manifest")
		}
	}
	return m, nil
}

func save(root *os.Root, m manifest) error {
	raw, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return replace(root, "manifest.json", append(raw, '\n'))
}

func openWorkspace(path string) (*os.Root, *os.File, error) {
	if err := admitDirectory(path, true); err != nil {
		return nil, nil, err
	}
	root, err := os.OpenRoot(path)
	if err != nil {
		return nil, nil, err
	}
	lock, err := openFile(root, ".lock")
	if err == nil {
		err = unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB)
	}
	if err != nil {
		if lock != nil {
			_ = lock.Close()
		}
		_ = root.Close()
		return nil, nil, err
	}
	return root, lock, nil
}
