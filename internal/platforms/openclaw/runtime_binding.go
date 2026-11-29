package openclaw

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"golang.org/x/sys/unix"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/config"
	"github.com/abenzerps/w8ro/internal/localfs"
)

// RuntimeFileName is an adapter-owned, credential-free companion to state.json.
const RuntimeFileName = config.OpenClawRuntimeFileName

const maxRuntimeBytes = 16 << 10

const registeredRuntimeSystemPATH = "/usr/bin:/bin:/usr/sbin:/sbin"

type runtimeBinding struct {
	SchemaVersion int    `json:"schema_version"`
	Executable    string `json:"executable"`
	Interpreter   string `json:"interpreter"`
}

type runtimeStore struct {
	entry *localfs.ScopedEntry
	root  string
	home  string
}

func (port *platformPort) sourceGuard(ctx context.Context, expected sourcePrecondition) func() error {
	return func() error {
		raw, current, err := readSource(ctx, port.configPath)
		clear(raw)
		if err != nil || current != expected {
			return failure("openclaw_apply_stale", nil)
		}
		return nil
	}
}

func newRuntimeStore(home string) (*runtimeStore, error) {
	paths, err := config.PathsForHome(home)
	if err != nil {
		return nil, err
	}
	name, _ := localfs.NewEntryName(RuntimeFileName)
	lock, _ := localfs.NewEntryName(config.MutationLockFileName)
	entry, err := localfs.NewScopedEntry(paths.Root, name, lock)
	if err != nil {
		return nil, err
	}
	return &runtimeStore{entry: entry, root: paths.Root, home: filepath.Clean(home)}, nil
}

func (store *runtimeStore) load(ctx context.Context) (runtimeBinding, error) {
	raw, exists, err := store.entry.Read(ctx, maxRuntimeBytes)
	if err != nil || !exists {
		return runtimeBinding{}, failure("openclaw_cli_unavailable", nil)
	}
	binding, err := decodeRuntime(raw)
	if err != nil || binding.validate(ctx, store.home) != nil {
		return runtimeBinding{}, failure("openclaw_cli_unavailable", nil)
	}
	return binding, nil
}

func decodeRuntime(raw []byte) (runtimeBinding, error) {
	invalid := errors.New("openclaw_cli_unavailable")
	var value runtimeBinding
	if len(raw) == 0 || len(raw) > maxRuntimeBytes || !utf8.Valid(raw) {
		return value, invalid
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	token, err := decoder.Token()
	if err != nil || token != json.Delim('{') {
		return value, invalid
	}
	seen := map[string]bool{}
	for decoder.More() {
		token, err = decoder.Token()
		name, ok := token.(string)
		if err != nil || !ok || seen[name] {
			return runtimeBinding{}, invalid
		}
		seen[name] = true
		var rawValue json.RawMessage
		if err = decoder.Decode(&rawValue); err != nil || bytes.Equal(bytes.TrimSpace(rawValue), []byte("null")) {
			return runtimeBinding{}, invalid
		}
		switch name {
		case "schema_version":
			err = json.Unmarshal(rawValue, &value.SchemaVersion)
		case "executable":
			err = json.Unmarshal(rawValue, &value.Executable)
		case "interpreter":
			err = json.Unmarshal(rawValue, &value.Interpreter)
		default:
			return runtimeBinding{}, invalid
		}
		if err != nil {
			return runtimeBinding{}, invalid
		}
	}
	if token, err = decoder.Token(); err != nil || token != json.Delim('}') || len(seen) != 3 ||
		value.SchemaVersion != 1 || !validRuntimePath(value.Executable) || value.Interpreter != "" && !validRuntimePath(value.Interpreter) {
		return runtimeBinding{}, invalid
	}
	if _, err = decoder.Token(); err != io.EOF { //nolint:errorlint // The JSON decoder must return exact EOF after the one admitted document.
		return runtimeBinding{}, invalid
	}
	return value, nil
}

// mutate uses the existing cross-process state lock only after the credential
// coordinator has released it. guard binds publication/removal to the config
// preimage; no child process is run while this lease is held.
func (store *runtimeStore) mutate(ctx context.Context, guard func() error, binding *runtimeBinding) (result error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	lease, err := store.entry.AcquireExclusive(ctx)
	if err != nil {
		return runtimeMutationFailure(err)
	}
	mutated := false
	defer func() {
		closeErr := lease.Close()
		if closeErr != nil && mutated {
			result = failure("openclaw_apply_uncertain", nil)
		} else if closeErr != nil && result == nil {
			result = closeErr
		}
		result = runtimeMutationFailure(result)
	}()
	if err := lease.Cleanup(ctx); err != nil {
		return err
	}

	if err = guard(); err != nil {
		return err
	}
	if binding == nil {
		err = lease.Remove(ctx)
	} else {
		raw, encodeErr := json.MarshalIndent(binding, "", "  ")
		if encodeErr != nil || len(raw)+1 > maxRuntimeBytes {
			return failure("openclaw_cli_unavailable", nil)
		}
		err = lease.Replace(ctx, append(raw, '\n'))
	}
	mutated = err == nil
	return err
}

func runtimeMutationFailure(err error) error {
	if err == nil {
		return nil
	}
	var typed *app.PlatformError
	if errors.As(err, &typed) {
		return err
	}
	var fs *localfs.Error
	if errors.As(err, &fs) {
		switch fs.Code() {
		case localfs.CodeRaced:
			return failure("openclaw_apply_stale", nil)
		case localfs.CodeDurability:
			return failure("openclaw_apply_uncertain", nil)
		case localfs.CodeRootUnsafe, localfs.CodeLockUnsafe, localfs.CodeTargetUnsafe, localfs.CodeTemporaryUnsafe:
			return failure("openclaw_cli_unavailable", nil)
		}
	}
	return failure("openclaw_apply_unavailable", nil)
}

func runtimePublicationFailure(err error) error {
	err = runtimeMutationFailure(err)
	var typed *app.PlatformError
	if errors.As(err, &typed) && (typed.Code() == "openclaw_apply_stale" || typed.Code() == "openclaw_apply_uncertain") {
		return err
	}
	return failure("openclaw_apply_partial_mutation", nil)
}

func validRuntimePath(path string) bool {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || len(path) > 4096 || !utf8.ValidString(path) {
		return false
	}
	for _, c := range path {
		if c < 0x20 || c == 0x7f {
			return false
		}
	}
	return true
}

// verifiedRuntimeFile pins the admitted target while the validator runs. The
// original spelling is retained in the record, but execution uses the resolved
// target and rechecks the original walk against this descriptor at launch.
type verifiedRuntimeFile struct {
	file     *os.File
	path     string
	spelling string
	home     string
	info     os.FileInfo
	header   []byte
}

func admitExecutable(ctx context.Context, path, home string) ([]byte, error) {
	admitted, err := openRuntimeExecutable(ctx, path, home)
	if err != nil {
		return nil, err
	}
	defer func() { _ = admitted.file.Close() }()
	return admitted.header, nil
}

func openRuntimeExecutable(ctx context.Context, path, home string) (*verifiedRuntimeFile, error) {
	invalid := failure("openclaw_cli_unavailable", nil)
	if ctx == nil || !validRuntimePath(path) {
		return nil, invalid
	}
	pending := strings.Split(strings.TrimPrefix(path, "/"), "/")
	resolved := "/"
	links := 0
	// Each step is inspected before processing the next component. In
	// particular, link/.. cannot be collapsed before the link has been walked.
	for {
		if ctx.Err() != nil {
			return nil, invalid
		}
		info, err := os.Lstat(resolved)
		if err != nil {
			return nil, invalid
		}
		st, ok := info.Sys().(*syscall.Stat_t)
		if !ok || !runtimeOwnerAllowed(st.Uid, currentEUID()) {
			return nil, invalid
		}
		if info.Mode()&os.ModeSymlink != 0 {
			if runtimePathACL(resolved, info, home) != nil {
				return nil, invalid
			}
			links++
			if links > 32 {
				return nil, invalid
			}
			link, err := os.Readlink(resolved)
			after, afterErr := os.Lstat(resolved)
			if err != nil || afterErr != nil || !runtimeMetadataEqual(info, after) || !utf8.ValidString(link) || strings.ContainsAny(link, "\x00\n\r") {
				return nil, invalid
			}
			parent := filepath.Dir(resolved)
			if filepath.IsAbs(link) {
				parent = "/"
			}
			pending = append(strings.Split(link, "/"), pending...)
			resolved = parent
			continue
		}
		if info.Mode().Perm()&0o002 != 0 || info.Mode()&(os.ModeSetuid|os.ModeSetgid) != 0 {
			return nil, invalid
		}
		if len(pending) > 0 {
			if !info.IsDir() || runtimePathACL(resolved, info, home) != nil {
				return nil, invalid
			}
			part := pending[0]
			pending = pending[1:]
			switch part {
			case "", ".":
			case "..":
				resolved = filepath.Dir(resolved)
			default:
				resolved = filepath.Join(resolved, part)
			}
			continue
		}
		if !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 || runtimePathACL(resolved, info, home) != nil {
			return nil, invalid
		}
		fd, err := unix.Open(resolved, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
		if err != nil {
			return nil, invalid
		}
		file := os.NewFile(uintptr(fd), "")
		opened, statErr := file.Stat()
		if statErr != nil || !runtimeMetadataEqual(info, opened) {
			_ = file.Close()
			return nil, invalid
		}
		header, readErr := io.ReadAll(io.LimitReader(file, 4096))
		after, afterErr := os.Lstat(resolved)
		if readErr != nil || afterErr != nil || !runtimeMetadataEqual(info, after) {
			_ = file.Close()
			return nil, invalid
		}
		return &verifiedRuntimeFile{file: file, path: resolved, spelling: path, home: home, info: opened, header: header}, nil
	}
}

func (file *verifiedRuntimeFile) revalidate(ctx context.Context) error {
	current, err := openRuntimeExecutable(ctx, file.spelling, file.home)
	if err != nil {
		return err
	}
	defer func() { _ = current.file.Close() }()
	pinned, err := file.file.Stat()
	if err != nil || file.path != current.path || !runtimeMetadataEqual(file.info, pinned) || !runtimeMetadataEqual(pinned, current.info) || !bytes.Equal(file.header, current.header) {
		return failure("openclaw_cli_unavailable", nil)
	}
	return nil
}

func runtimeOwnerAllowed(uid, current uint32) bool { return uid == 0 || uid == current }

func runtimeMetadataEqual(before, after os.FileInfo) bool {
	if before == nil || after == nil || !os.SameFile(before, after) || before.Mode() != after.Mode() {
		return false
	}
	if !before.IsDir() && (before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime())) {
		return false
	}
	a, okA := before.Sys().(*syscall.Stat_t)
	b, okB := after.Sys().(*syscall.Stat_t)
	return okA && okB && a.Uid == b.Uid
}

func interpreterFor(header []byte) (name string, fromEnv bool, err error) {
	invalid := failure("openclaw_cli_unavailable", nil)
	if bytes.HasPrefix(header, []byte("#!")) {
		end := bytes.IndexByte(header, '\n')
		if end < 0 {
			return "", false, invalid
		}
		fields := strings.Fields(string(header[2:end]))
		if len(fields) == 2 && fields[0] == "/usr/bin/env" && !strings.ContainsAny(fields[1], "/=\\") && !strings.HasPrefix(fields[1], "-") {
			return fields[1], true, nil
		}
		if len(fields) == 1 && validRuntimePath(fields[0]) && fields[0] != "/usr/bin/env" {
			return fields[0], false, nil
		}
		return "", false, invalid
	}
	if nativeBinaryMagicForGOOS(runtime.GOOS, header) {
		return "", false, nil
	}
	return "", false, invalid
}

func nativeBinaryMagicForGOOS(goos string, header []byte) bool {
	if len(header) < 4 {
		return false
	}
	switch goos {
	case "linux":
		return header[0] == 0x7f && header[1] == 'E' && header[2] == 'L' && header[3] == 'F'
	case "darwin":
		magic := binary.BigEndian.Uint32(header[:4])
		switch magic {
		case 0xcffaedfe, 0xcefaedfe, 0xfeedfacf, 0xfeedface:
			return true
		case 0xcafebabe, 0xcafebabf:
			if len(header) < 8 {
				return false
			}
			nfatArch := binary.BigEndian.Uint32(header[4:8])
			return nfatArch >= 1 && nfatArch <= 32
		default:
			return false
		}
	default:
		return false
	}
}

// Only explicit, admitted native interpreters from the interactive PATH are
// candidates. Background synchronization never calls this discovery path.
func runtimeBindingCandidates(ctx context.Context, home string) ([]runtimeBinding, error) {
	path, err := exec.LookPath("openclaw")
	if err != nil {
		return nil, failure("openclaw_cli_unavailable", nil)
	}
	path, err = filepath.Abs(path)
	if err != nil {
		return nil, failure("openclaw_cli_unavailable", nil)
	}
	header, err := admitExecutable(ctx, path, home)
	if err != nil {
		return nil, err
	}
	interpreter, fromEnv, err := interpreterFor(header)
	if err != nil {
		return nil, err
	}
	if !fromEnv {
		binding := runtimeBinding{1, path, interpreter}
		if err := binding.validate(ctx, home); err != nil {
			return nil, err
		}
		return []runtimeBinding{binding}, nil
	}
	var bindings []runtimeBinding
	seen := make(map[string]bool)
	for _, directory := range filepath.SplitList(os.Getenv("PATH")) {
		if ctx.Err() != nil {
			return nil, failure("openclaw_cli_unavailable", ctx.Err())
		}
		if trimmed := strings.TrimRight(directory, "/"); trimmed != "" {
			directory = trimmed
		} else if directory != "" {
			directory = "/"
		}
		if !validRuntimePath(directory) {
			continue
		}
		candidate := filepath.Join(directory, interpreter)
		if seen[candidate] {
			continue
		}
		seen[candidate] = true
		binding := runtimeBinding{1, path, candidate}
		if binding.validate(ctx, home) == nil {
			bindings = append(bindings, binding)
		}
	}
	if len(bindings) == 0 {
		return nil, failure("openclaw_cli_unavailable", nil)
	}
	return bindings, nil
}

func validateServiceRuntime(ctx context.Context, bindings []runtimeBinding, candidate []byte, root, home string) (runtimeBinding, error) {
	lastErr := failure("openclaw_cli_unavailable", nil)
	for _, binding := range bindings {
		if ctx.Err() != nil {
			return runtimeBinding{}, failure("openclaw_validation_unavailable", ctx.Err())
		}
		lastErr = (registeredValidator{binding: binding, tempBase: root, home: home}).Validate(ctx, candidate)
		if lastErr == nil {
			return binding, nil
		}
	}
	return runtimeBinding{}, lastErr
}

func (binding runtimeBinding) validate(ctx context.Context, home string) error {
	if binding.SchemaVersion != 1 {
		return failure("openclaw_cli_unavailable", nil)
	}
	header, err := admitExecutable(ctx, binding.Executable, home)
	if err != nil {
		return err
	}
	interpreter, fromEnv, err := interpreterFor(header)
	if err != nil {
		return err
	}
	if fromEnv {
		if filepath.Base(binding.Interpreter) != interpreter {
			return failure("openclaw_cli_unavailable", nil)
		}
	} else if interpreter != binding.Interpreter {
		return failure("openclaw_cli_unavailable", nil)
	}
	if binding.Interpreter != "" {
		header, err := admitExecutable(ctx, binding.Interpreter, home)
		if err != nil {
			return err
		}
		nested, env, err := interpreterFor(header)
		if err != nil || nested != "" || env {
			return failure("openclaw_cli_unavailable", nil)
		}
	}
	return nil
}

type registeredValidator struct {
	binding  runtimeBinding
	tempBase string
	home     string
	baseEnv  []string
}

func (validator registeredValidator) Validate(ctx context.Context, candidate []byte) error {
	if err := validator.binding.validate(ctx, validator.home); err != nil {
		return err
	}
	script, err := openRuntimeExecutable(ctx, validator.binding.Executable, validator.home)
	if err != nil {
		return err
	}
	defer func() { _ = script.file.Close() }()
	executable := script.path
	var prefix []string
	files := []*verifiedRuntimeFile{script}
	if validator.binding.Interpreter != "" {
		native, err := openRuntimeExecutable(ctx, validator.binding.Interpreter, validator.home)
		if err != nil {
			return err
		}
		defer func() { _ = native.file.Close() }()
		nested, env, err := interpreterFor(native.header)
		if err != nil || nested != "" || env {
			return failure("openclaw_cli_unavailable", nil)
		}
		files = append(files, native)
		executable = native.path
		prefix = []string{script.path}
	}

	base := validator.baseEnv
	if base == nil {
		base = os.Environ()
	}
	var env []string
	path := filepath.Dir(validator.binding.Executable)
	if validator.binding.Interpreter != "" {
		path = filepath.Dir(validator.binding.Interpreter) + string(os.PathListSeparator) + path
	}
	for _, entry := range base {
		if strings.HasPrefix(entry, "PATH=") {
			continue
		}
		env = append(env, entry)
	}
	env = append(env, "PATH="+path+string(os.PathListSeparator)+registeredRuntimeSystemPATH)
	cli := newCLIValidator(executable, prefix, validator.tempBase, env)
	cli.beforeStart = func() error {
		for _, file := range files {
			if err := file.revalidate(ctx); err != nil {
				return err
			}
		}
		return nil
	}
	return cli.Validate(ctx, candidate)
}
