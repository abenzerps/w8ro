package opencode

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"syscall"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/fsperm"
	"github.com/abenzerps/w8ro/internal/localfs"
)

var configNames = [2]string{"opencode.json", "opencode.jsonc"}
var errUnsafeDirectory = errors.New("opencode_directory_unsafe")

const postCommitVerificationTimeout = 2 * time.Second

type filesystemIdentity struct {
	present bool
	mode    os.FileMode
	uid     uint32
	gid     uint32
	device  uint64
	inode   uint64
	links   uint64
	size    int64
	mtime   int64
}
type directoryIdentity struct {
	path     string
	identity filesystemIdentity
}
type fileSource struct {
	identity filesystemIdentity
	digest   [sha256.Size]byte
}
type sourcePrecondition struct {
	directory       string
	directories     []directoryIdentity
	files           [2]fileSource
	selected        int
	conflict        bool
	unsafeDirectory bool
}

func (s sourcePrecondition) equal(other sourcePrecondition) bool {
	return s.directory == other.directory && s.files == other.files && s.selected == other.selected && s.conflict == other.conflict && s.unsafeDirectory == other.unsafeDirectory && slices.Equal(s.directories, other.directories)
}

type sourceDocument struct {
	raw   [2][]byte
	roots [2]*jsoncNode
}

func (d *sourceDocument) clear() {
	for _, raw := range d.raw {
		clear(raw)
	}
}

func identity(info os.FileInfo, directory bool) (filesystemIdentity, error) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return filesystemIdentity{}, errConfigInvalid
	}
	v := filesystemIdentity{present: true, mode: info.Mode(), uid: stat.Uid, gid: 0, device: uint64(stat.Dev), inode: stat.Ino, links: uint64(stat.Nlink), size: info.Size(), mtime: info.ModTime().UnixNano()}
	if runtime.GOOS == "linux" {
		v.gid = stat.Gid
	}
	if directory {
		v.links, v.size, v.mtime = 0, 0, 0
	}
	return v, nil
}

func directoryChain(ctx context.Context, path string, lstat func(string) (os.FileInfo, error)) ([]directoryIdentity, bool, error) {
	resolved, err := localfs.ResolveConfigParents(ctx, path)
	if err != nil {
		var classified *localfs.Error
		if errors.As(err, &classified) && (classified.Code() == localfs.CodeParentUnsafe || classified.Code() == localfs.CodeRaced) {
			return nil, false, failure("opencode_directory_unsafe", err)
		}
		return nil, false, err
	}
	path = resolved
	if lstat == nil {
		lstat = os.Lstat
	}
	paths := []string{}
	for current := path; ; current = filepath.Dir(current) {
		paths = append(paths, current)
		if filepath.Dir(current) == current {
			break
		}
	}
	slices.Reverse(paths)
	result := make([]directoryIdentity, 0, len(paths))
	for _, current := range paths {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		info, err := lstat(current)
		if errors.Is(err, os.ErrNotExist) {
			result = append(result, directoryIdentity{path: current})
			continue
		}
		if err != nil {
			return nil, false, err
		}
		id, err := identity(info, true)
		if err != nil {
			return nil, false, err
		}
		result = append(result, directoryIdentity{path: current, identity: id})
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			if current != path {
				return nil, false, failure("opencode_directory_unsafe", errUnsafeDirectory)
			}
			return result, true, nil
		}
	}
	return result, false, nil
}

func safeConfigDirectory(id filesystemIdentity, policy fsperm.Policy) bool {
	return !id.present || id.mode.IsDir() && id.mode&os.ModeSymlink == 0 && id.uid == uint32(os.Geteuid()) && fsperm.Admit(uint32(id.mode.Perm()), id.gid, fsperm.ScopeOwned, policy).Allowed
}

func readConfig(ctx context.Context, path string) ([]byte, fileSource, error) {
	if err := ctx.Err(); err != nil {
		return nil, fileSource{}, err
	}
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, fileSource{}, nil
	}
	if err != nil {
		return nil, fileSource{}, err
	}
	id, err := identity(info, false)
	if err != nil || !id.mode.IsRegular() || id.uid != uint32(os.Geteuid()) || id.links != 1 {
		return nil, fileSource{}, errConfigInvalid
	}
	if id.size > maxConfigBytes {
		return nil, fileSource{}, errConfigTooLarge
	}
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, fileSource{}, err
	}
	f := os.NewFile(uintptr(fd), path)
	defer func() { _ = f.Close() }()
	openedInfo, err := f.Stat()
	if err != nil {
		return nil, fileSource{}, err
	}
	opened, err := identity(openedInfo, false)
	if err != nil || id != opened {
		return nil, fileSource{}, errConfigInvalid
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxConfigBytes+1))
	if err != nil || ctx.Err() != nil {
		clear(raw)
		return nil, fileSource{}, errors.Join(err, ctx.Err())
	}
	if len(raw) > maxConfigBytes {
		clear(raw)
		return nil, fileSource{}, errConfigTooLarge
	}
	afterInfo, err := f.Stat()
	if err != nil {
		clear(raw)
		return nil, fileSource{}, err
	}
	after, err := identity(afterInfo, false)
	linkedInfo, linkErr := os.Lstat(path)
	if err != nil || linkErr != nil {
		clear(raw)
		return nil, fileSource{}, errConfigInvalid
	}
	linked, err := identity(linkedInfo, false)
	if err != nil || id != after || id != linked {
		clear(raw)
		return nil, fileSource{}, errConfigInvalid
	}
	return raw, fileSource{identity: id, digest: sha256.Sum256(raw)}, nil
}

func (port *platformPort) readSource(ctx context.Context) (doc sourceDocument, source sourcePrecondition, err error) {
	ctx, policy := fsperm.ForOperation(ctx, uint32(os.Geteuid()))
	source.directory, source.selected = port.directory, 1
	source.directories, source.unsafeDirectory, err = directoryChain(ctx, port.directory, port.directoryLstat)
	if err != nil {
		return doc, source, err
	}
	// Never follow an unsafe directory component just to determine presence.
	if source.unsafeDirectory {
		return doc, source, nil
	}
	last := source.directories[len(source.directories)-1].identity
	admitted, admissionErr := port.admitConfigDirectory(ctx, source.directories[len(source.directories)-1].path, last, policy)
	if admissionErr != nil {
		var classified *app.PlatformError
		if !errors.As(admissionErr, &classified) || classified.Code() != "opencode_apply_unavailable" {
			return doc, source, admissionErr
		}
	}
	source.unsafeDirectory = !admitted
	ownedFiles := []int{}
	for i, name := range configNames {
		doc.raw[i], source.files[i], err = readConfig(ctx, filepath.Join(port.directory, name))
		if err != nil {
			doc.clear()
			return sourceDocument{}, source, err
		}
		if !source.files[i].identity.present {
			continue
		}
		doc.roots[i], err = parseJSONC(doc.raw[i])
		if err != nil {
			doc.clear()
			return sourceDocument{}, source, err
		}
		for _, field := range []string{"provider", "providers"} {
			member, found, e := findUniqueMember(doc.roots[i], field)
			if e != nil {
				source.conflict = true
				continue
			}
			if !found {
				continue
			}
			owned, present, e := findUniqueMember(member.value, CustomEndpointName)
			_ = owned
			if e != nil {
				source.conflict = true
				continue
			}
			if present {
				if field == "provider" {
					source.conflict = true
				} else {
					ownedFiles = append(ownedFiles, i)
				}
			}
		}
	}
	if len(ownedFiles) > 1 {
		source.conflict = true
	}
	if len(ownedFiles) > 0 {
		source.selected = ownedFiles[0]
	} else if !source.files[1].identity.present && source.files[0].identity.present {
		source.selected = 0
	}
	after, unsafe, e := directoryChain(ctx, port.directory, port.directoryLstat)
	if e != nil {
		doc.clear()
		return sourceDocument{}, source, e
	}
	if unsafe || !slices.Equal(source.directories, after) {
		doc.clear()
		return sourceDocument{}, source, errConfigInvalid
	}
	return doc, source, nil
}

func (port *platformPort) checkSource(ctx context.Context, expected sourcePrecondition) error {
	if err := ctx.Err(); err != nil {
		return failure("opencode_apply_unavailable", err)
	}
	doc, current, err := port.readSource(ctx)
	doc.clear()
	if cause := ctx.Err(); cause != nil {
		return failure("opencode_apply_unavailable", cause)
	}
	if err != nil || !expected.equal(current) {
		return failure("opencode_apply_stale", err)
	}
	return nil
}

func syncDirectory(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(f.Sync(), f.Close())
}

func (port *platformPort) commitCandidate(ctx context.Context, expected sourcePrecondition, candidate []byte) (result error) {
	return port.commitCandidateAfterRename(ctx, expected, candidate, nil)
}

func (port *platformPort) commitCandidateAfterRename(ctx context.Context, expected sourcePrecondition, candidate []byte, afterRename func()) (result error) {
	if len(candidate) == 0 || len(candidate) > maxConfigBytes {
		return failure("opencode_apply_invalid", nil)
	}
	if port.beforeCommit != nil {
		port.beforeCommit()
	}
	if err := port.checkSource(ctx, expected); err != nil {
		return err
	}
	if expected.conflict {
		return failure("opencode_apply_invalid", nil)
	}

	if expected.unsafeDirectory {
		return failure("opencode_apply_unavailable", errUnsafeDirectory)
	}

	expected.directories = slices.Clone(expected.directories)
	created := []directoryIdentity{}
	defer func() {
		if result == nil {
			return
		}
		cleanupCommitDirectories(created)
	}()
	for i, entry := range expected.directories {
		if entry.identity.present {
			continue
		}
		if err := os.Mkdir(entry.path, 0o700); err != nil {
			return failure("opencode_apply_stale", err)
		}
		info, err := os.Lstat(entry.path)
		if err != nil {
			return failure("opencode_apply_unavailable", err)
		}
		id, err := identity(info, true)
		if err != nil || id.mode.Perm() != 0o700 || id.uid != uint32(os.Geteuid()) {
			return failure("opencode_apply_unavailable", err)
		}
		expected.directories[i].identity = id
		created = append(created, expected.directories[i])
		if err := syncDirectory(filepath.Dir(entry.path)); err != nil {
			return failure("opencode_apply_uncertain", err)
		}
	}
	// Pin the destination directory while creating and publishing the candidate.
	root, err := os.OpenRoot(port.directory)
	if err != nil {
		return failure("opencode_apply_unavailable", err)
	}
	defer func() { _ = root.Close() }()
	pinnedInfo, err := root.Stat(".")
	if err != nil {
		return failure("opencode_apply_unavailable", err)
	}
	pinned, err := identity(pinnedInfo, true)
	if err != nil || pinned != expected.directories[len(expected.directories)-1].identity {
		return failure("opencode_apply_stale", err)
	}
	// OpenRoot resolves links, so the path identity guard remains mandatory.
	if err := port.checkSource(ctx, expected); err != nil {
		return err
	}
	return port.publishCommitCandidate(ctx, root, pinned, expected, candidate, afterRename)
}

// Only empty directories created by this invocation, still with the same
// identity, can be removed after a pre-commit failure.
func cleanupCommitDirectories(created []directoryIdentity) {
	for i := len(created) - 1; i >= 0; i-- {
		info, err := os.Lstat(created[i].path)
		if err == nil {
			if id, e := identity(info, true); e == nil && id == created[i].identity {
				_ = os.Remove(created[i].path)
			}
		}
	}
}

func (port *platformPort) publishCommitCandidate(ctx context.Context, root *os.Root, pinned filesystemIdentity, expected sourcePrecondition, candidate []byte, afterRename func()) error {
	random := make([]byte, 16)
	if _, err := io.ReadFull(port.entropy, random); err != nil {
		return failure("opencode_apply_unavailable", err)
	}
	name := fmtTempName(random)
	f, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return failure("opencode_apply_unavailable", err)
	}
	tempInfo, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return failure("opencode_apply_unavailable", err)
	}
	tempIdentity, err := identity(tempInfo, false)
	if err != nil || !tempIdentity.mode.IsRegular() || tempIdentity.uid != uint32(os.Geteuid()) || tempIdentity.links != 1 || tempIdentity.device != pinned.device {
		_ = f.Close()
		return failure("opencode_apply_unavailable", err)
	}
	defer func() {
		info, err := root.Lstat(name)
		if err != nil {
			return
		}
		current, err := identity(info, false)
		if err == nil && current.device == tempIdentity.device && current.inode == tempIdentity.inode {
			_ = root.Remove(name)
		}
	}()
	n, writeErr := f.Write(candidate)
	if writeErr == nil && n != len(candidate) {
		writeErr = io.ErrShortWrite
	}
	syncErr, closeErr := f.Sync(), f.Close()
	if err := errors.Join(writeErr, syncErr, closeErr); err != nil {
		return failure("opencode_apply_unavailable", err)
	}
	if port.beforeRename != nil {
		port.beforeRename()
	}
	linkedTemp, err := root.Lstat(name)
	if err != nil {
		return failure("opencode_apply_stale", err)
	}
	linkedIdentity, err := identity(linkedTemp, false)
	if err != nil || linkedIdentity.device != tempIdentity.device || linkedIdentity.inode != tempIdentity.inode || linkedIdentity.mode.Perm() != 0o600 || !linkedIdentity.mode.IsRegular() || linkedIdentity.uid != uint32(os.Geteuid()) || linkedIdentity.links != 1 {
		return failure("opencode_apply_stale", err)
	}
	if err := port.checkSource(ctx, expected); err != nil {
		return err
	}
	if ctx.Err() != nil {
		return failure("opencode_apply_unavailable", ctx.Err())
	}
	if err := root.Rename(name, configNames[expected.selected]); err != nil {
		return failure("opencode_apply_unavailable", err)
	}
	if afterRename != nil {
		afterRename()
	}
	return port.verifyCommittedCandidate(ctx, expected, candidate)
}

func (port *platformPort) verifyCommittedCandidate(ctx context.Context, expected sourcePrecondition, candidate []byte) error {
	if err := syncDirectory(port.directory); err != nil {
		return failure("opencode_apply_uncertain", err)
	}
	verificationCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), postCommitVerificationTimeout)
	defer cancel()
	after, got, err := port.readSource(verificationCtx)
	defer after.clear()
	if err != nil {
		return failure("opencode_apply_uncertain", err)
	}
	id := got.files[expected.selected].identity
	if got.files[1-expected.selected] != expected.files[1-expected.selected] {
		return failure("opencode_apply_verification_failed", nil)
	}
	if got.conflict || got.unsafeDirectory || !bytes.Equal(after.raw[expected.selected], candidate) || id.mode.Perm() != 0o600 || !id.mode.IsRegular() || id.uid != uint32(os.Geteuid()) {
		return failure("opencode_apply_verification_failed", nil)
	}
	return nil
}

func (port *platformPort) admitConfigDirectory(ctx context.Context, path string, id filesystemIdentity, policy fsperm.Policy) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if !safeConfigDirectory(id, policy) {
		cause := fsperm.Rejection(path, fsperm.Admit(uint32(id.mode.Perm()), id.gid, fsperm.ScopeOwned, policy))
		return false, failure("opencode_apply_unavailable", cause)
	}
	if err := port.directoryACL.check(ctx, path, id); err != nil {
		if errors.Is(err, errUnsafeDirectory) {
			return false, failure("opencode_apply_unavailable", err)
		}
		return false, err
	}
	return true, nil
}
