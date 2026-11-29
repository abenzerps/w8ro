package localfs

import (
	"context"
	"errors"
	"path/filepath"
	"strings"

	"github.com/abenzerps/w8ro/internal/fsperm"
	"golang.org/x/sys/unix"
)

// ResolveConfigParents checks existing parents of directory without creating or
// modifying anything. The final directory is deliberately left to the adapter's
// target policy. The returned spelling resolves parent links, including links
// containing '..', without interpreting '..' before its preceding link.
func ResolveConfigParents(ctx context.Context, directory string) (string, error) {
	return resolveConfigParents(ctx, directory, metadataAt)
}

type configParentComponent struct {
	name     string
	required bool // A symlink target must exist, even when the original tail need not.
}

func resolveConfigParents(ctx context.Context, directory string, statAt func(context.Context, int, string) (fileMetadata, bool, error)) (string, error) {
	if ctx == nil || !filepath.IsAbs(directory) || filepath.Clean(directory) != directory || strings.ContainsRune(directory, 0) {
		return "", localError(CodeInvalidArgument, nil)
	}
	if err := checkContext(ctx); err != nil {
		return "", err
	}
	root, err := openAt(ctx, unix.AT_FDCWD, "/", openDirectoryFlags)
	if err != nil {
		return "", localError(CodeIOUnavailable, err)
	}
	descriptors := []int{root}
	defer func() {
		for _, fd := range descriptors {
			closeDescriptor(fd)
		}
	}()
	opened, err := metadataForFD(ctx, root)
	if err != nil {
		return "", err
	}
	if !safeConfigParent(opened) {
		return "", localError(CodeParentUnsafe, nil)
	}
	names := []string{}
	pending := []configParentComponent{}
	for _, name := range strings.Split(strings.TrimPrefix(filepath.Dir(directory), "/"), "/") {
		pending = append(pending, configParentComponent{name: name})
	}
	links := 0
	for len(pending) != 0 {
		if err := checkContext(ctx); err != nil {
			return "", err
		}
		part := pending[0]
		pending = pending[1:]
		switch part.name {
		case "", ".":
			continue
		case "..":
			if len(names) != 0 {
				closeDescriptor(descriptors[len(descriptors)-1])
				descriptors = descriptors[:len(descriptors)-1]
				names = names[:len(names)-1]
			}
			continue
		}
		fd := descriptors[len(descriptors)-1]
		entry, absent, err := statAt(ctx, fd, part.name)
		if err != nil {
			return "", err
		}
		if absent {
			names, err = appendMissingConfigParents(names, part, pending)
			if err != nil {
				return "", err
			}
			break
		}
		if entry.uid != 0 && entry.uid != uint32(unix.Geteuid()) {
			return "", localError(CodeParentUnsafe, nil)
		}
		if typeOf(entry.mode) == EntryTypeSymlink {
			links++
			if links > 32 {
				return "", localError(CodeParentUnsafe, nil)
			}
			target, err := configParentLinkTarget(ctx, fd, part.name, entry, statAt)
			if err != nil {
				return "", err
			}
			if filepath.IsAbs(target) {
				for _, old := range descriptors[1:] {
					closeDescriptor(old)
				}
				descriptors = descriptors[:1]
				names = names[:0]
			}
			targetParts := []configParentComponent{}
			for _, name := range strings.Split(target, "/") {
				targetParts = append(targetParts, configParentComponent{name: name, required: true})
			}
			pending = append(targetParts, pending...)
			continue
		}
		next, err := openConfigParent(ctx, fd, part.name, entry)
		if err != nil {
			return "", err
		}
		descriptors = append(descriptors, next)
		names = append(names, part.name)
	}
	if err := validateConfigParentDescriptors(ctx, descriptors); err != nil {
		return "", err
	}
	return filepath.Join(append([]string{"/"}, append(names, filepath.Base(directory))...)...), nil
}

func appendMissingConfigParents(names []string, part configParentComponent, pending []configParentComponent) ([]string, error) {
	if part.required {
		return nil, localError(CodeParentUnsafe, nil)
	}
	for _, tail := range pending {
		if tail.required {
			return nil, localError(CodeParentUnsafe, nil)
		}
	}
	names = append(names, part.name)
	for _, tail := range pending {
		names = append(names, tail.name)
	}
	return names, nil
}

func configParentLinkTarget(ctx context.Context, fd int, name string, entry fileMetadata, statAt func(context.Context, int, string) (fileMetadata, bool, error)) (string, error) {
	buffer := make([]byte, 4097)
	n, readErr := readConfigParentLink(ctx, fd, name, buffer, unix.Readlinkat)
	after, missing, statErr := statAt(ctx, fd, name)
	if readErr != nil {
		return "", readErr
	}
	if statErr != nil {
		return "", statErr
	}
	if missing || !sameIdentity(entry, after) || entry.uid != after.uid || n == 0 || n == len(buffer) {
		return "", localError(CodeParentUnsafe, nil)
	}
	return string(buffer[:n]), nil
}

func openConfigParent(ctx context.Context, fd int, name string, entry fileMetadata) (int, error) {
	if !safeConfigParent(entry) {
		return -1, localError(CodeParentUnsafe, nil)
	}
	next, err := openAt(ctx, fd, name, openDirectoryFlags)
	if err != nil {
		return -1, classifyVerifiedOpenError(err)
	}
	after, statErr := metadataForFD(ctx, next)
	if statErr != nil {
		closeDescriptor(next)
		return -1, statErr
	}
	if !sameIdentity(entry, after) || !safeConfigParent(after) || entry.uid != after.uid || entry.mode != after.mode || entry.gid != after.gid {
		closeDescriptor(next)
		return -1, localError(CodeParentUnsafe, nil)
	}
	return next, nil
}

func validateConfigParentDescriptors(ctx context.Context, descriptors []int) error {
	for _, fd := range descriptors {
		entry, err := metadataForFD(ctx, fd)
		if err != nil {
			return err
		}
		if !safeConfigParent(entry) {
			return localError(CodeParentUnsafe, nil)
		}
	}
	return nil
}

func safeConfigParent(entry fileMetadata) bool {
	return typeOf(entry.mode) == EntryTypeDirectory && (entry.uid == 0 || entry.uid == uint32(unix.Geteuid())) &&
		fsperm.Admit(entry.mode, entry.gid, fsperm.ScopeAncestor, fsperm.Policy{}).Allowed
}

// readConfigParentLink has the same bounded EINTR and cancellation behavior as
// the other descriptor helpers. A replaced/removed link is drift, not I/O.
func readConfigParentLink(ctx context.Context, fd int, name string, buffer []byte, readlink func(int, string, []byte) (int, error)) (int, error) {
	for attempt := 0; attempt < maximumEINTRRetries; attempt++ {
		if err := checkContext(ctx); err != nil {
			return 0, err
		}
		n, err := readlink(fd, name, buffer)
		if err == nil {
			return n, nil
		}
		if errors.Is(err, unix.EINVAL) || errors.Is(err, unix.ENOENT) {
			return 0, localError(CodeRaced, err)
		}
		if !errors.Is(err, unix.EINTR) {
			return 0, localError(CodeIOUnavailable, err)
		}
	}
	return 0, localError(CodeIOUnavailable, nil)
}
