// Package taskboundary owns the allocation-time manifest for task-owned
// ephemeral filesystem boundaries and its fail-closed cleanup.
//
// Every node is registered in the manifest before it is created, is created
// exclusively under an exact single relative path component, and has its
// device, inode, uid, type and mode sealed at creation. Cleanup walks the
// manifest in strict reverse allocation order, revalidates the sealed parent
// chain and the sealed node identity with no-follow lstat, removes a single
// node at a time and verifies its absence.
//
// Transparent nodes are the default and perform no descendant discovery
// whatsoever: their path never walks, globs, reads directory contents or
// removes a tree, and untracked residue blocks removal instead of being
// adopted.
//
// The single exception is the opaque allocation unit in opaque.go, whose
// descendants are written by a named external writer and are deliberately not
// individual manifest nodes. They are enumerated only inside that owner, only
// under the sealed unit root, and only through the bounded two-phase
// validation that must complete before any removal begins.
package taskboundary

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// Code is a safe, secret-free failure classification.
type Code string

const (
	CodeInvalidName      Code = "taskboundary_invalid_name"
	CodeInvalidBase      Code = "taskboundary_invalid_base"
	CodeAllocationFailed Code = "taskboundary_allocation_failed"
	CodeParentChain      Code = "taskboundary_parent_chain_mismatch"
	CodeIdentity         Code = "taskboundary_identity_mismatch"
	CodeNodeBound        Code = "taskboundary_node_bound_exceeded"
	CodeNotSerializable  Code = "taskboundary_value_not_serializable"
)

// Error carries only a safe classification code.
type Error struct{ code Code }

func (failure *Error) Error() string { return string(failure.code) }

// Code returns the safe classification of the failure.
func (failure *Error) Code() Code { return failure.code }

func newError(code Code) error { return &Error{code: code} }

const (
	// maxNodes bounds a single manifest. The boundary is a small, fixed
	// harness surface; an unbounded manifest is a defect, not a use case.
	maxNodes = 1024
	// maxNameBytes bounds a single path component.
	maxNameBytes = 96

	dirMode  fs.FileMode = 0o700
	fileMode fs.FileMode = 0o600

	redacted = "[REDACTED]"
)

type nodeKind uint8

const (
	kindDir nodeKind = iota
	kindFile
	// kindOpaque is an allocation unit whose descendants are produced by a
	// named external writer and are deliberately not individual manifest
	// nodes. Its cleanup contract lives in opaque.go.
	kindOpaque
)

// identity is the creation-time seal of a manifest-owned node. mode is the
// whole sealed fs.FileMode, not its permission bits, so the type bit and the
// setuid, setgid and sticky bits are part of the seal rather than invisible to
// it.
type identity struct {
	device uint64
	inode  uint64
	uid    uint32
	mode   fs.FileMode
	kind   nodeKind
}

// record is one manifest entry. It is registered before the node is created;
// sealed stays false when the creation attempt failed.
type record struct {
	path   string
	parent int
	kind   nodeKind
	sealed bool
	seal   identity
}

// Boundary is a task-owned ephemeral filesystem boundary with an
// allocation-time manifest.
type Boundary struct {
	records  []record
	opened   bool
	inFlight bool
}

// Node is a handle to one manifest-owned node.
type Node struct {
	boundary *Boundary
	index    int
}

// Facts is the boundary-scoped safe evidence projection. Its key set is
// exactly the nine accepted boundary_* fields; it carries no path, identity,
// manifest content or raw value, and it never describes anything but this
// boundary.
type Facts struct {
	Allocated        bool `json:"boundary_allocated"`
	ManifestComplete bool `json:"boundary_manifest_complete"`
	NodesAllocated   int  `json:"boundary_nodes_allocated"`
	NodesRemoved     int  `json:"boundary_nodes_removed"`
	NodesAbsentAfter int  `json:"boundary_nodes_absent_after"`
	CleanupVerified  bool `json:"boundary_cleanup_verified"`
	RetentionZero    bool `json:"boundary_retention_zero"`
	HarnessInvalid   bool `json:"boundary_harness_invalid"`
	OpaqueUnits      int  `json:"boundary_opaque_units"`
}

// Removed reports how many manifest-owned nodes of each kind this cleanup
// unlinked. It is harness bookkeeping and is not part of Facts.
type Removed struct {
	Files int
	Dirs  int
}

// String, GoString and MarshalJSON refuse to project boundary paths or
// identities onto any formatting or serialization surface. They take value
// receivers so a dereferenced copy is protected exactly like the pointer.
func (boundary Boundary) String() string   { return redacted }
func (boundary Boundary) GoString() string { return redacted }

// MarshalJSON always fails: a boundary is never serializable.
func (boundary Boundary) MarshalJSON() ([]byte, error) {
	return nil, newError(CodeNotSerializable)
}

func (node Node) String() string   { return redacted }
func (node Node) GoString() string { return redacted }

// MarshalJSON always fails: a node is never serializable.
func (node Node) MarshalJSON() ([]byte, error) { return nil, newError(CodeNotSerializable) }

// Path returns the absolute path of the node so the owning consumer can use
// it. Callers must not project it onto evidence, log or output surfaces.
func (node *Node) Path() string {
	if node == nil || node.boundary == nil {
		return ""
	}
	return node.boundary.records[node.index].path
}

// OpenExact registers and exclusively creates the boundary root at an exact
// caller-chosen path. The final element must be one relative path component and
// must not already exist; an existing name is refused rather than adopted.
func OpenExact(path string) (*Boundary, error) {
	if !filepath.IsAbs(path) {
		return nil, newError(CodeInvalidBase)
	}
	name := filepath.Base(path)
	if err := validName(name); err != nil {
		return nil, err
	}
	boundary := &Boundary{}
	index, err := boundary.register(filepath.Clean(path), -1, kindDir)
	if err != nil {
		return nil, err
	}
	if err := os.Mkdir(boundary.records[index].path, dirMode); err != nil {
		boundary.inFlight = false
		if errors.Is(err, os.ErrExist) {
			boundary.discard(index)
		}
		return nil, newError(CodeAllocationFailed)
	}
	if err := boundary.seal(index); err != nil {
		return nil, err
	}
	boundary.opened = true
	return boundary, nil
}

// Root returns the boundary root node.
func (boundary *Boundary) Root() *Node {
	if boundary == nil || !boundary.opened || len(boundary.records) == 0 {
		return nil
	}
	if !boundary.records[0].sealed || boundary.records[0].parent != -1 {
		return nil
	}
	return &Node{boundary: boundary, index: 0}
}

// OpaqueUnit registers and exclusively creates a fresh, sealed allocation unit
// whose descendants are written by a named external writer and are therefore
// not individually allocation-tracked. Its cleanup validates the whole unit
// before removing anything; see opaque.go.
func (boundary *Boundary) OpaqueUnit(parent *Node, name string) (*Node, error) {
	return boundary.allocate(parent, name, kindOpaque, nil)
}

// File registers and exclusively creates a regular file child of parent with
// the given content.
func (boundary *Boundary) File(parent *Node, name string, content []byte) (*Node, error) {
	return boundary.allocate(parent, name, kindFile, content)
}

func (boundary *Boundary) allocate(
	parent *Node,
	name string,
	kind nodeKind,
	content []byte,
) (*Node, error) {
	if boundary == nil || !boundary.opened {
		return nil, newError(CodeAllocationFailed)
	}
	if parent == nil || parent.boundary != boundary ||
		parent.index < 0 || parent.index >= len(boundary.records) ||
		boundary.records[parent.index].kind != kindDir ||
		!boundary.records[parent.index].sealed {
		return nil, newError(CodeAllocationFailed)
	}
	if err := validName(name); err != nil {
		return nil, err
	}
	if err := boundary.validateChain(parent.index); err != nil {
		return nil, err
	}
	index, err := boundary.register(
		filepath.Join(boundary.records[parent.index].path, name),
		parent.index,
		kind,
	)
	if err != nil {
		return nil, err
	}
	path := boundary.records[index].path
	switch kind {
	case kindOpaque:
		if err := os.Mkdir(path, dirMode); err != nil {
			boundary.inFlight = false
			if errors.Is(err, os.ErrExist) {
				boundary.discard(index)
			}
			return nil, newError(CodeAllocationFailed)
		}
	case kindFile:
		file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, fileMode)
		if err != nil {
			boundary.inFlight = false
			if errors.Is(err, os.ErrExist) {
				boundary.discard(index)
			}
			return nil, newError(CodeAllocationFailed)
		}
		_, writeErr := file.Write(content)
		closeErr := file.Close()
		if writeErr != nil || closeErr != nil {
			boundary.inFlight = false
			return nil, newError(CodeAllocationFailed)
		}
	default:
		boundary.inFlight = false
		return nil, newError(CodeAllocationFailed)
	}
	if err := boundary.seal(index); err != nil {
		return nil, err
	}
	return &Node{boundary: boundary, index: index}, nil
}

// register appends the manifest entry before the node is created. inFlight
// stays true until the entry is sealed or the attempt is classified, so a
// creation interrupted by panic leaves the manifest incomplete.
func (boundary *Boundary) register(path string, parent int, kind nodeKind) (int, error) {
	if len(boundary.records) >= maxNodes {
		return 0, newError(CodeNodeBound)
	}
	boundary.records = append(boundary.records, record{path: path, parent: parent, kind: kind})
	boundary.inFlight = true
	return len(boundary.records) - 1, nil
}

// discard drops the last manifest entry. It is only ever called when the
// exclusive create reported an existing name, which proves this process
// created nothing at that path.
func (boundary *Boundary) discard(index int) {
	if index != len(boundary.records)-1 {
		return
	}
	boundary.records = boundary.records[:index]
}

func (boundary *Boundary) seal(index int) error {
	seal, err := inspect(boundary.records[index].path, boundary.records[index].kind)
	if err != nil {
		boundary.inFlight = false
		return err
	}
	boundary.records[index].seal = seal
	boundary.records[index].sealed = true
	boundary.inFlight = false
	return nil
}

// validateChain revalidates the sealed manifest-owned parent chain, from the
// boundary root through index, with no-follow lstat.
func (boundary *Boundary) validateChain(index int) error {
	chain := make([]int, 0, len(boundary.records))
	for cursor := index; cursor >= 0; cursor = boundary.records[cursor].parent {
		chain = append(chain, cursor)
	}
	for position := len(chain) - 1; position >= 0; position-- {
		entry := boundary.records[chain[position]]
		if !entry.sealed {
			return newError(CodeParentChain)
		}
		current, err := inspect(entry.path, entry.kind)
		if err != nil || current != entry.seal {
			return newError(CodeParentChain)
		}
	}
	return nil
}

// inspect performs the no-follow lstat and the type, owner, mode and
// link-count checks for one node. Every accepted regular file has link count
// exactly 1; a directory link count varies with its children and is not fixed.
func inspect(path string, kind nodeKind) (identity, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return identity{}, newError(CodeIdentity)
	}
	return classify(info, kind)
}

// acceptMode is the single mode decision used by path classification.
//
// A mode is accepted only when it equals the exact mode the node was allocated
// with: the type bit of its kind plus the owner-only permission bits used at
// creation, and nothing else. Comparing the whole fs.FileMode rather than
// mode.Perm() is what makes the decision closed — one equality refuses a
// symlink, a special type, a wrong permission bit and, because they live
// outside the permission bits, a setuid, setgid or sticky bit as well.
func acceptMode(mode fs.FileMode, kind nodeKind) bool {
	switch kind {
	case kindDir, kindOpaque:
		return mode == fs.ModeDir|dirMode
	case kindFile:
		return mode == fileMode
	default:
		return false
	}
}

func classify(info fs.FileInfo, kind nodeKind) (identity, error) {
	mode := info.Mode()
	if !acceptMode(mode, kind) {
		return identity{}, newError(CodeIdentity)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return identity{}, newError(CodeIdentity)
	}
	if int(stat.Uid) != os.Geteuid() {
		return identity{}, newError(CodeIdentity)
	}
	if kind == kindFile && stat.Nlink != 1 {
		return identity{}, newError(CodeIdentity)
	}
	return identity{
		device: uint64(stat.Dev),
		inode:  stat.Ino,
		uid:    stat.Uid,
		mode:   mode,
		kind:   kind,
	}, nil
}

// Cleanup removes manifest-owned nodes in strict reverse allocation order and
// reports boundary-scoped facts. It is idempotent: an already-absent node
// counts as verified absent.
//
// A tracked directory that still holds untracked residue fails to unlink. The
// residue is never removed or modified, the directory stays in place,
// harness invalidity is recorded and cleanup is not reported verified; nodes
// already removed earlier in this pass stay honestly counted.
func (boundary *Boundary) Cleanup() (Facts, Removed) {
	facts, removed := boundary.cleanupFacts()
	if boundary == nil {
		facts.HarnessInvalid = true
		return boundary.finishCleanupFacts(facts), removed
	}
	if !boundary.opened {
		facts.HarnessInvalid = true
	}
	for index := len(boundary.records) - 1; index >= 0; index-- {
		entry := boundary.records[index]
		if absent(entry.path) {
			facts.NodesAbsentAfter++
			continue
		}
		if !entry.sealed {
			facts.HarnessInvalid = true
			continue
		}
		if entry.parent >= 0 {
			if err := boundary.validateChain(entry.parent); err != nil {
				facts.HarnessInvalid = true
				continue
			}
		}
		current, err := inspect(entry.path, entry.kind)
		if err != nil || current != entry.seal {
			facts.HarnessInvalid = true
			continue
		}
		if entry.kind == kindOpaque {
			if !clearOpaqueUnit(entry.path, entry.seal, opaqueBounds) {
				facts.HarnessInvalid = true
				continue
			}
		}
		if err := os.Remove(entry.path); err != nil {
			if absent(entry.path) {
				facts.NodesAbsentAfter++
				continue
			}
			facts.HarnessInvalid = true
			continue
		}
		facts.NodesRemoved++
		if entry.kind == kindDir || entry.kind == kindOpaque {
			removed.Dirs++
		} else {
			removed.Files++
		}
		if !absent(entry.path) {
			facts.HarnessInvalid = true
			continue
		}
		facts.NodesAbsentAfter++
	}
	return boundary.finishCleanupFacts(facts), removed
}

func (boundary *Boundary) cleanupFacts() (Facts, Removed) {
	facts := Facts{}
	removed := Removed{}
	if boundary == nil {
		return facts, removed
	}
	facts.Allocated = boundary.opened
	facts.ManifestComplete = boundary.opened && !boundary.inFlight
	facts.NodesAllocated = len(boundary.records)
	for _, entry := range boundary.records {
		if entry.kind == kindOpaque {
			facts.OpaqueUnits++
		}
	}
	return facts, removed
}

func (boundary *Boundary) finishCleanupFacts(facts Facts) Facts {
	facts.RetentionZero = facts.NodesAllocated > 0 &&
		facts.NodesAbsentAfter == facts.NodesAllocated
	// An in-flight or otherwise incomplete manifest can never report verified
	// cleanup, whatever the removal counts say.
	facts.CleanupVerified = facts.ManifestComplete &&
		facts.RetentionZero &&
		!facts.HarnessInvalid
	return facts
}

func absent(path string) bool {
	_, err := os.Lstat(path)
	return errors.Is(err, os.ErrNotExist)
}

// validName accepts exactly one relative path component.
func validName(name string) error {
	if name == "" || len(name) > maxNameBytes {
		return newError(CodeInvalidName)
	}
	if name == "." || name == ".." {
		return newError(CodeInvalidName)
	}
	if filepath.IsAbs(name) {
		return newError(CodeInvalidName)
	}
	if strings.ContainsRune(name, os.PathSeparator) ||
		strings.ContainsRune(name, '/') ||
		strings.ContainsRune(name, 0) {
		return newError(CodeInvalidName)
	}
	return nil
}
