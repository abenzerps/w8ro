package fsperm

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestWithTestPolicyIsOnlyUsedByTests(t *testing.T) {
	root := filepath.Join("..", "..")
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			if entry.Name() == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		relative, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") || strings.HasPrefix(filepath.ToSlash(relative), "internal/fsperm/") {
			return nil
		}
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return err
		}
		for _, pos := range testPolicyReferences(file) {
			t.Errorf("production reference to WithTestPolicy: %s", fset.Position(pos))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func testPolicyReferences(file *ast.File) []token.Pos {
	aliases := map[string]bool{}
	for _, imp := range file.Imports {
		path, err := strconv.Unquote(imp.Path.Value)
		if err != nil || path != "github.com/abenzerps/w8ro/internal/fsperm" {
			continue
		}
		name := "fsperm"
		if imp.Name != nil {
			name = imp.Name.Name
		}
		aliases[name] = true
	}
	var positions []token.Pos
	ast.Inspect(file, func(node ast.Node) bool {
		switch value := node.(type) {
		case *ast.SelectorExpr:
			id, ok := value.X.(*ast.Ident)
			if ok && aliases[id.Name] && value.Sel.Name == "WithTestPolicy" {
				positions = append(positions, value.Pos())
			}
		case *ast.Ident:
			if aliases["."] && value.Name == "WithTestPolicy" {
				positions = append(positions, value.Pos())
			}
		}
		return true
	})
	return positions
}

func TestPolicyGuardRecognizesImportAliases(t *testing.T) {
	for _, tt := range []struct {
		name, source string
		want         int
	}{
		{"default", `package sample; import "github.com/abenzerps/w8ro/internal/fsperm"; func f(){fsperm.WithTestPolicy(nil,fsperm.Policy{})}`, 1},
		{"alias", `package sample; import permission "github.com/abenzerps/w8ro/internal/fsperm"; var hook=permission.WithTestPolicy`, 1},
		{"dot", `package sample; import . "github.com/abenzerps/w8ro/internal/fsperm"; func f(){WithTestPolicy(nil,Policy{})}`, 1},
		{"unrelated", `package sample; import other "example.invalid/other"; func f(){other.WithTestPolicy()}`, 0},
		{"comment", `package sample; // fsperm.WithTestPolicy(nil,Policy{})`, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			file, err := parser.ParseFile(token.NewFileSet(), "fixture.go", tt.source, 0)
			if err != nil {
				t.Fatal(err)
			}
			if got := len(testPolicyReferences(file)); got != tt.want {
				t.Fatalf("references=%d want %d", got, tt.want)
			}
		})
	}
}
