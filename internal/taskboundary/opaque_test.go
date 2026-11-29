package taskboundary

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// newOpaqueBoundary allocates a boundary with one opaque unit populated the way
// an external writer would: nested directories and regular files that were
// never individually registered.
func newOpaqueBoundary(t *testing.T) (*Boundary, *Node) {
	t.Helper()
	boundary, err := OpenExact(filepath.Join(t.TempDir(), "opaque"))
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	unit, err := boundary.OpaqueUnit(boundary.Root(), "gocache")
	if err != nil {
		t.Fatalf("OpaqueUnit failed: %v", err)
	}
	nested := filepath.Join(unit.Path(), "aa", "bb")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatalf("failed to populate the unit: %v", err)
	}
	for _, path := range []string{
		filepath.Join(unit.Path(), "top.bin"),
		filepath.Join(unit.Path(), "aa", "mid.bin"),
		filepath.Join(nested, "leaf.bin"),
	} {
		if err := os.WriteFile(path, []byte("cache"), 0o644); err != nil {
			t.Fatalf("failed to write %s: %v", path, err)
		}
	}
	return boundary, unit
}

func TestOpaqueUnitClearsFullyAndCountsOnlyItsRoot(t *testing.T) {
	boundary, unit := newOpaqueBoundary(t)
	root := boundary.Root().Path()

	facts, removed := boundary.Cleanup()

	if !facts.CleanupVerified || !facts.RetentionZero || facts.HarnessInvalid {
		t.Errorf("a valid unit must clear and verify: %+v", facts)
	}
	if facts.OpaqueUnits != 1 {
		t.Errorf("expected exactly one opaque unit, got %d", facts.OpaqueUnits)
	}
	if facts.NodesAllocated != 2 || facts.NodesRemoved != 2 || facts.NodesAbsentAfter != 2 {
		t.Errorf("unit descendants must not enter node counts: %+v", facts)
	}
	if removed.Dirs != 2 || removed.Files != 0 {
		t.Errorf("only the two manifest directories are counted: %+v", removed)
	}
	if _, err := os.Lstat(unit.Path()); !os.IsNotExist(err) {
		t.Errorf("unit root must be absent: %v", err)
	}
	if _, err := os.Lstat(root); !os.IsNotExist(err) {
		t.Errorf("boundary root must be absent: %v", err)
	}
}

func TestOpaqueUnitValidationFailuresRemoveNothing(t *testing.T) {
	outsideDir := t.TempDir()
	outsideTarget := filepath.Join(outsideDir, "outside.txt")
	if err := os.WriteFile(outsideTarget, []byte("outside"), 0o600); err != nil {
		t.Fatalf("failed to write outside target: %v", err)
	}

	cases := map[string]func(t *testing.T, unit string){
		"symlink": func(t *testing.T, unit string) {
			if err := os.Symlink(outsideTarget, filepath.Join(unit, "aa", "link")); err != nil {
				t.Fatalf("symlink failed: %v", err)
			}
		},
		"special_file": func(t *testing.T, unit string) {
			if err := syscall.Mkfifo(filepath.Join(unit, "aa", "pipe"), 0o600); err != nil {
				t.Fatalf("mkfifo failed: %v", err)
			}
		},
		"sticky_bit": func(t *testing.T, unit string) {
			if err := os.Chmod(filepath.Join(unit, "aa"), 0o755|os.ModeSticky); err != nil {
				t.Fatalf("chmod failed: %v", err)
			}
		},
		"hard_link": func(t *testing.T, unit string) {
			target := filepath.Join(unit, "top.bin")
			if err := os.Link(target, filepath.Join(outsideDir, "hardlink")); err != nil {
				t.Fatalf("link failed: %v", err)
			}
		},
	}

	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			boundary, unit := newOpaqueBoundary(t)
			mutate(t, unit.Path())

			before := countUnitEntries(t, unit.Path())
			facts, removed := boundary.Cleanup()
			after := countUnitEntries(t, unit.Path())

			if !facts.HarnessInvalid || facts.CleanupVerified {
				t.Errorf("%s must fail closed: %+v", name, facts)
			}
			if before != after {
				t.Errorf("%s must remove nothing inside the unit: %d before, %d after", name, before, after)
			}
			if removed.Dirs != 0 || removed.Files != 0 || facts.NodesRemoved != 0 {
				t.Errorf("%s must not unlink a manifest node either: %+v %+v", name, facts, removed)
			}
			if _, err := os.Lstat(unit.Path()); err != nil {
				t.Errorf("%s: unit root must remain: %v", name, err)
			}
			if content, err := os.ReadFile(outsideTarget); err != nil || string(content) != "outside" {
				t.Errorf("%s: outside target must stay untouched: %q %v", name, content, err)
			}
		})
	}
}

func TestOpaqueUnitBoundsAreExactAndFailClosed(t *testing.T) {
	if defaultOpaqueLimits.depth != 16 ||
		defaultOpaqueLimits.entriesPerDirectory != 4096 ||
		defaultOpaqueLimits.entriesPerUnit != 65536 ||
		defaultOpaqueLimits.aggregateBytes != 2<<30 {
		t.Fatalf("accepted opaque limits must stay exact: %+v", defaultOpaqueLimits)
	}
	if opaqueBounds != defaultOpaqueLimits {
		t.Fatalf("production must run the accepted limits")
	}

	cases := map[string]opaqueLimits{
		"depth":                 {depth: 1, entriesPerDirectory: 4096, entriesPerUnit: 65536, aggregateBytes: 2 << 30},
		"entries_per_directory": {depth: 16, entriesPerDirectory: 1, entriesPerUnit: 65536, aggregateBytes: 2 << 30},
		"entries_per_unit":      {depth: 16, entriesPerDirectory: 4096, entriesPerUnit: 2, aggregateBytes: 2 << 30},
		"aggregate_bytes":       {depth: 16, entriesPerDirectory: 4096, entriesPerUnit: 65536, aggregateBytes: 4},
	}
	for name, bounds := range cases {
		t.Run(name, func(t *testing.T) {
			boundary, unit := newOpaqueBoundary(t)
			original := opaqueBounds
			opaqueBounds = bounds
			t.Cleanup(func() { opaqueBounds = original })

			before := countUnitEntries(t, unit.Path())
			facts, removed := boundary.Cleanup()
			after := countUnitEntries(t, unit.Path())

			if !facts.HarnessInvalid || facts.CleanupVerified {
				t.Errorf("%s exhaustion must fail closed: %+v", name, facts)
			}
			if before != after {
				t.Errorf("%s exhaustion must remove nothing: %d before, %d after", name, before, after)
			}
			if facts.NodesRemoved != 0 || removed.Dirs != 0 {
				t.Errorf("%s exhaustion must not unlink a manifest node: %+v", name, facts)
			}
		})
	}
}

func TestPerDirectoryCapStopsBeforeMaterialisingTheDirectory(t *testing.T) {
	boundary, err := OpenExact(filepath.Join(t.TempDir(), "bounded"))
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	unit, err := boundary.OpaqueUnit(boundary.Root(), "gocache")
	if err != nil {
		t.Fatalf("OpaqueUnit failed: %v", err)
	}
	const populated = 8
	for index := 0; index < populated; index++ {
		path := filepath.Join(unit.Path(), "entry"+string(rune('a'+index)))
		if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
			t.Fatalf("failed to populate the unit: %v", err)
		}
	}

	const cap = 2
	originalBounds := opaqueBounds
	opaqueBounds = opaqueLimits{
		depth:               16,
		entriesPerDirectory: cap,
		entriesPerUnit:      65536,
		aggregateBytes:      2 << 30,
	}
	originalReader := directoryEntries
	requested := 0
	returned := 0
	directoryEntries = func(path string, limit int) ([]os.DirEntry, bool) {
		if limit+1 > requested {
			requested = limit + 1
		}
		entries, ok := originalReader(path, limit)
		if len(entries) > returned {
			returned = len(entries)
		}
		return entries, ok
	}
	t.Cleanup(func() {
		opaqueBounds = originalBounds
		directoryEntries = originalReader
	})

	before := countUnitEntries(t, unit.Path())
	facts, removed := boundary.Cleanup()
	after := countUnitEntries(t, unit.Path())

	if before != populated {
		t.Fatalf("fixture must hold %d entries, got %d", populated, before)
	}
	if !facts.HarnessInvalid || facts.CleanupVerified {
		t.Errorf("per-directory cap exhaustion must fail closed: %+v", facts)
	}
	if before != after || facts.NodesRemoved != 0 || removed.Dirs != 0 {
		t.Errorf("cap exhaustion must remove nothing: %d before, %d after, %+v", before, after, facts)
	}
	if requested != cap+1 {
		t.Errorf("validation must ask for exactly the bound plus one, asked for %d", requested)
	}
	if returned > cap+1 {
		t.Errorf("validation must never materialise more than the bound plus one, got %d", returned)
	}
	if returned >= populated {
		t.Errorf("validation materialised the whole directory: %d of %d", returned, populated)
	}
}

func TestOpaqueEntryClassificationCoversEveryOutcome(t *testing.T) {
	const euid = 501
	seal := identity{device: 42}
	accepted := opaqueEntryMetadata{
		metadataAvailable: true, isRegular: true, mode: 0o644,
		device: 42, uid: euid, links: 1, size: 10,
	}
	cases := map[string]struct {
		meta opaqueEntryMetadata
		want bool
	}{
		"accepted_regular":     {accepted, true},
		"accepted_directory":   {opaqueEntryMetadata{metadataAvailable: true, isDir: true, mode: os.ModeDir | 0o755, device: 42, uid: euid, links: 3}, true},
		"symlink":              {opaqueEntryMetadata{metadataAvailable: true, isSymlink: true, mode: os.ModeSymlink, device: 42, uid: euid}, false},
		"special_type":         {opaqueEntryMetadata{metadataAvailable: true, mode: os.ModeNamedPipe, device: 42, uid: euid}, false},
		"setuid":               {withMode(accepted, 0o644|os.ModeSetuid), false},
		"setgid":               {withMode(accepted, 0o644|os.ModeSetgid), false},
		"sticky":               {withMode(accepted, 0o644|os.ModeSticky), false},
		"metadata_unavailable": {opaqueEntryMetadata{isRegular: true, mode: 0o644, device: 42, uid: euid, links: 1}, false},
		"device_escape":        {withDevice(accepted, 43), false},
		"owner_invalid":        {withUID(accepted, euid+1), false},
		"link_count":           {withLinks(accepted, 2), false},
		"negative_size":        {withSize(accepted, -1), false},
	}
	for name, tc := range cases {
		if got := acceptOpaqueEntry(tc.meta, seal, euid); got != tc.want {
			t.Errorf("%s: expected accept=%v, got %v", name, tc.want, got)
		}
	}
}

func withMode(meta opaqueEntryMetadata, mode os.FileMode) opaqueEntryMetadata {
	meta.mode = mode
	return meta
}

func withDevice(meta opaqueEntryMetadata, device uint64) opaqueEntryMetadata {
	meta.device = device
	return meta
}

func withUID(meta opaqueEntryMetadata, uid int) opaqueEntryMetadata {
	meta.uid = uid
	return meta
}

func withLinks(meta opaqueEntryMetadata, links uint64) opaqueEntryMetadata {
	meta.links = links
	return meta
}

func withSize(meta opaqueEntryMetadata, size int64) opaqueEntryMetadata {
	meta.size = size
	return meta
}

func countUnitEntries(t *testing.T, root string) int {
	t.Helper()
	total := 0
	pending := []string{root}
	for len(pending) > 0 {
		current := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		entries, err := os.ReadDir(current)
		if err != nil {
			return total
		}
		for _, entry := range entries {
			total++
			if entry.IsDir() {
				pending = append(pending, filepath.Join(current, entry.Name()))
			}
		}
	}
	return total
}

// TestExportedMethodSurfaceIsExact pins the whole exported method surface of the
// package across both source files. Nothing may join it without this test
// being updated deliberately.
func TestExportedMethodSurfaceIsExact(t *testing.T) {
	want := map[string]bool{
		"Boundary.String": true, "Boundary.GoString": true, "Boundary.MarshalJSON": true,
		"Boundary.Root":       true,
		"Boundary.OpaqueUnit": true, "Boundary.File": true,
		"Boundary.Cleanup": true,
		"Node.String":      true, "Node.GoString": true, "Node.MarshalJSON": true, "Node.Path": true,
		"Error.Error": true, "Error.Code": true,
	}

	got := map[string]bool{}
	for _, name := range []string{sourceFile, "opaque.go"} {
		fileSet := token.NewFileSet()
		parsed, err := parser.ParseFile(fileSet, name, nil, 0)
		if err != nil {
			t.Fatalf("parse %s failed: %v", name, err)
		}
		for _, decl := range parsed.Decls {
			function, ok := decl.(*ast.FuncDecl)
			if !ok || function.Recv == nil || !function.Name.IsExported() {
				continue
			}
			receiver := function.Recv.List[0].Type
			if star, isStar := receiver.(*ast.StarExpr); isStar {
				receiver = star.X
			}
			ident, isIdent := receiver.(*ast.Ident)
			if !isIdent {
				continue
			}
			got[ident.Name+"."+function.Name.Name] = true
		}
	}

	for name := range got {
		if !want[name] {
			t.Errorf("unexpected exported method %q: no new surface may escape", name)
		}
	}
	for name := range want {
		if !got[name] {
			t.Errorf("expected exported method %q is missing", name)
		}
	}
}

func TestOpaqueSourceCarriesNoUnboundedRemoval(t *testing.T) {
	raw, err := os.ReadFile("opaque.go")
	if err != nil {
		t.Fatalf("failed to read opaque source: %v", err)
	}
	source := string(raw)
	for _, forbidden := range []string{
		"RemoveAll", "filepath.Walk", "filepath.Glob", "go func", "\tgo ", "os.Chmod",
		// The unbounded package-level primitive must never come back: every
		// directory read here is bounded by the accepted per-directory limit.
		"os.ReadDir",
	} {
		if contains(source, forbidden) {
			t.Errorf("opaque.go must not contain %q", forbidden)
		}
	}
	for _, required := range []string{
		"directory.ReadDir(limit + 1)",
		"directory.ReadDir(1)",
		"openDirectoryNoFollow",
	} {
		if !contains(source, required) {
			t.Errorf("opaque.go must keep the bounded reader %q", required)
		}
	}

	transparent, err := os.ReadFile(sourceFile)
	if err != nil {
		t.Fatalf("failed to read the transparent core: %v", err)
	}
	for _, forbidden := range []string{"ReadDir", "Walk", "Glob", "RemoveAll"} {
		if contains(string(transparent), forbidden) {
			t.Errorf("descendant enumeration must not leak into %s: %q", sourceFile, forbidden)
		}
	}
	if !contains(source, "for index := len(nodes) - 1; index >= 0; index--") {
		t.Errorf("opaque removal must run in reverse pre-order")
	}
}

func contains(haystack, needle string) bool {
	return len(needle) > 0 && len(haystack) >= len(needle) &&
		func() bool {
			for index := 0; index+len(needle) <= len(haystack); index++ {
				if haystack[index:index+len(needle)] == needle {
					return true
				}
			}
			return false
		}()
}
