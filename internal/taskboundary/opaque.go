package taskboundary

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"syscall"
)

// Opaque allocation units are the single, narrow exception to the
// allocation-time manifest: their descendants are written by a named external
// writer (the Go toolchain build cache and temporary tree) and are therefore
// not individual manifest nodes. Everything else about opaque units stays closed.
//
// Cleanup is two-phase. The whole unit is validated first — no-follow, same
// device as the sealed unit root, current UID, directories and regular files
// only, no setuid/setgid/sticky bit, regular-file link count exactly 1 — under
// exact bounds. Only after the full validation succeeds does any removal begin.
// A symlink, special type, device escape, owner/mode/link-count violation or
// any bound exhaustion produces exact zero removal inside that unit.
const (
	opaqueMaxDepth               = 16
	opaqueMaxEntriesPerDirectory = 4096
	opaqueMaxEntriesPerUnit      = 65536
	opaqueMaxAggregateBytes      = 2 << 30
)

type opaqueLimits struct {
	depth               int
	entriesPerDirectory int
	entriesPerUnit      int
	aggregateBytes      int64
}

var defaultOpaqueLimits = opaqueLimits{
	depth:               opaqueMaxDepth,
	entriesPerDirectory: opaqueMaxEntriesPerDirectory,
	entriesPerUnit:      opaqueMaxEntriesPerUnit,
	aggregateBytes:      opaqueMaxAggregateBytes,
}

// opaqueBounds is a package variable purely so a test can pin a bound at a
// deterministic seam instead of materialising a two-gibibyte tree. Production
// always runs the exact accepted limits; the bounds are not configurable from
// outside this package.
var opaqueBounds = defaultOpaqueLimits

// opaqueNode is one validated descendant, recorded in pre-order so the removal
// phase can walk it in reverse and always reach a node before its parent.
type opaqueNode struct {
	path  string
	isDir bool
}

// opaqueEntryMetadata is the pure view the per-entry classifier needs. It
// carries no path, so every classification is deterministically reachable in a
// test, including the device and owner classes an unprivileged process cannot
// produce on a real filesystem.
type opaqueEntryMetadata struct {
	metadataAvailable bool
	isSymlink         bool
	isDir             bool
	isRegular         bool
	mode              os.FileMode
	device            uint64
	uid               int
	links             uint64
	size              int64
}

// acceptOpaqueEntry is the single decision point for one descendant of an
// opaque unit: no-follow type, no setuid/setgid/sticky bit, the unit root's
// device, the current UID, and link count exactly 1 for regular files.
func acceptOpaqueEntry(meta opaqueEntryMetadata, seal identity, euid int) bool {
	if meta.isSymlink {
		return false
	}
	if !meta.isDir && !meta.isRegular {
		return false
	}
	if meta.mode&(os.ModeSetuid|os.ModeSetgid|os.ModeSticky) != 0 {
		return false
	}
	if !meta.metadataAvailable {
		return false
	}
	if meta.device != seal.device || meta.uid != euid {
		return false
	}
	if meta.isRegular && (meta.links != 1 || meta.size < 0) {
		return false
	}
	return true
}

// opaqueFrame is one pending directory in the bounded validation walk.
type opaqueFrame struct {
	path  string
	depth int
}

// clearOpaqueUnit validates the entire unit and, only then, removes every
// descendant. It reports whether the unit is empty and safe for its sealed root
// to be unlinked by the caller. A false result means nothing inside the unit
// was removed, unless the failure happened during the removal phase itself,
// which is a genuine filesystem error rather than a validation refusal.
func clearOpaqueUnit(root string, seal identity, bounds opaqueLimits) bool {
	nodes, ok := validateOpaqueUnit(root, seal, bounds)
	if !ok {
		return false
	}
	// Reverse pre-order always reaches a node before its parent.
	for index := len(nodes) - 1; index >= 0; index-- {
		if err := os.Remove(nodes[index].path); err != nil {
			return false
		}
	}
	return emptyDirectory(root)
}

// validateOpaqueUnit performs the whole validation phase. It returns the
// pre-order descendant list only when every node in the unit satisfies the
// contract; otherwise it returns no nodes and the caller removes nothing.
func validateOpaqueUnit(root string, seal identity, bounds opaqueLimits) ([]opaqueNode, bool) {
	nodes := make([]opaqueNode, 0, 64)
	pending := []opaqueFrame{{path: root, depth: 0}}
	aggregate := int64(0)
	for len(pending) > 0 {
		current := pending[len(pending)-1]
		pending = pending[:len(pending)-1]

		entries, ok := directoryEntries(current.path, bounds.entriesPerDirectory)
		if !ok {
			return nil, false
		}
		childDepth := current.depth + 1
		if len(entries) > 0 && childDepth > bounds.depth {
			return nil, false
		}
		for _, entry := range entries {
			path := filepath.Join(current.path, entry.Name())
			info, err := os.Lstat(path)
			if err != nil {
				return nil, false
			}
			mode := info.Mode()
			meta := opaqueEntryMetadata{
				isSymlink: mode&os.ModeSymlink != 0,
				isDir:     mode.IsDir(),
				isRegular: mode.IsRegular(),
				mode:      mode,
				size:      info.Size(),
			}
			if stat, ok := info.Sys().(*syscall.Stat_t); ok {
				meta.metadataAvailable = true
				meta.device = uint64(stat.Dev)
				meta.uid = int(stat.Uid)
				meta.links = uint64(stat.Nlink)
			}
			if !acceptOpaqueEntry(meta, seal, os.Geteuid()) {
				return nil, false
			}
			if meta.isRegular {
				if aggregate > bounds.aggregateBytes-meta.size {
					return nil, false
				}
				aggregate += meta.size
			}
			nodes = append(nodes, opaqueNode{path: path, isDir: meta.isDir})
			if len(nodes) > bounds.entriesPerUnit {
				return nil, false
			}
			if mode.IsDir() {
				pending = append(pending, opaqueFrame{path: path, depth: childDepth})
			}
		}
	}
	return nodes, true
}

// emptyDirectory answers presence with a single bounded read instead of
// materialising the directory.
func emptyDirectory(path string) bool {
	directory, err := openDirectoryNoFollow(path)
	if err != nil {
		return false
	}
	defer func() { _ = directory.Close() }()
	entries, err := directory.ReadDir(1)
	if errors.Is(err, io.EOF) {
		return true
	}
	return err == nil && len(entries) == 0
}

// directoryEntries is a package variable so a test can observe that the
// implementation never asks for more than the accepted per-directory bound plus
// one. Production always runs the bounded reader below.
var directoryEntries = readBoundedDirectory

// readBoundedDirectory reads at most limit+1 entries. Reading one past the
// bound is what makes exhaustion detectable without materialising the whole
// directory: any directory larger than the bound fails closed immediately.
func readBoundedDirectory(path string, limit int) ([]os.DirEntry, bool) {
	if limit < 0 {
		return nil, false
	}
	directory, err := openDirectoryNoFollow(path)
	if err != nil {
		return nil, false
	}
	defer func() { _ = directory.Close() }()
	entries, err := directory.ReadDir(limit + 1)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, false
	}
	if len(entries) > limit {
		return nil, false
	}
	return entries, true
}

// openDirectoryNoFollow opens a directory without following a final symlink,
// so the bounded walk can never be redirected out of the sealed unit.
func openDirectoryNoFollow(path string) (*os.File, error) {
	descriptor, err := syscall.Open(
		path,
		syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_DIRECTORY|syscall.O_CLOEXEC,
		0,
	)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(descriptor), "opaque_unit_directory"), nil
}
