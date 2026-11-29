package main

import (
	"crypto/rand"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestGeneratedProfileTableIsImportFreeSingleDataFunction(t *testing.T) {
	directory := profileTestDirectory(t)
	writeSentinelProfile(t, directory)
	profiles, err := loadBinderValues(binderConfig{profilesDir: directory})
	if err != nil {
		t.Fatal("sentinel input rejected")
	}
	defer disposeProfiles(profiles)
	artifact, err := newEncodedArtifact(profiles, rand.Reader)
	if err != nil {
		t.Fatal("sentinel artifact rejected")
	}
	defer artifact.dispose()
	source, err := generateBoundProfileSource(artifact)
	if err != nil {
		t.Fatal("sentinel source rejected")
	}
	defer clear(source)
	node, err := parser.ParseFile(token.NewFileSet(), "provider_profiles_bound.go", source, 0)
	if err != nil || node.Name.Name != "main" || len(node.Imports) != 0 || len(node.Decls) != 1 {
		t.Fatal("overlay has imports or extra definitions")
	}
	fn, ok := node.Decls[0].(*ast.FuncDecl)
	if !ok || fn.Name.Name != "boundProviderProfiles" || fn.Recv != nil || len(fn.Type.Params.List) != 0 || fn.Type.TypeParams != nil || fn.Type.Results == nil || len(fn.Type.Results.List) != 1 || len(fn.Body.List) != 1 {
		t.Fatal("overlay is not the exact table function")
	}
	result, ok := fn.Type.Results.List[0].Type.(*ast.ArrayType)
	if !ok || result.Len != nil {
		t.Fatal("overlay return type changed")
	}
	id, ok := result.Elt.(*ast.Ident)
	if !ok || id.Name != "boundProviderProfile" {
		t.Fatal("overlay does not use the tracked type")
	}
	returned, ok := fn.Body.List[0].(*ast.ReturnStmt)
	if !ok || len(returned.Results) != 1 {
		t.Fatal("overlay has executable statements")
	}
	if _, ok := returned.Results[0].(*ast.CompositeLit); !ok {
		t.Fatal("overlay does not return literal data")
	}
	ast.Inspect(fn.Body, func(node ast.Node) bool {
		switch node.(type) {
		case *ast.CallExpr, *ast.FuncLit, *ast.SelectorExpr, *ast.AssignStmt, *ast.DeclStmt, *ast.BranchStmt, *ast.IfStmt, *ast.ForStmt, *ast.RangeStmt:
			t.Fatal("overlay contains behavior or an unknown definition")
		}
		return true
	})
	leaks, err := countLiteralLeaks(profileLiterals(profiles), nil, source)
	if err != nil || leaks != 0 {
		t.Fatal("generated source carries a profile literal")
	}
	fallback, err := os.ReadFile(filepath.Join("..", "w8ro", "provider_profiles_unbound.go"))
	if err != nil || !strings.Contains(string(fallback), "func boundProviderProfiles() []boundProviderProfile") {
		t.Fatal("tracked seam signature differs")
	}
}

func TestBinderSourcesNeverImportConcreteProvider(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".go") {
			continue
		}
		node, err := parser.ParseFile(token.NewFileSet(), entry.Name(), nil, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		for _, imp := range node.Imports {
			path, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(path, "/internal/providers/") {
				t.Fatalf("%s imports a concrete provider", entry.Name())
			}
		}
	}
}

func TestPublishTempSeamRemainsTestOnly(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	references := 0
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".go") || strings.HasSuffix(entry.Name(), "_test.go") {
			continue
		}
		node, err := parser.ParseFile(token.NewFileSet(), entry.Name(), nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(node, func(node ast.Node) bool {
			if id, ok := node.(*ast.Ident); ok && id.Name == "afterPublishTemp" {
				references++
				if entry.Name() != "binder.go" {
					t.Errorf("production source %s references the test seam", entry.Name())
				}
			}
			if literal, ok := node.(*ast.CompositeLit); ok {
				if id, ok := literal.Type.(*ast.Ident); ok && id.Name == "binderConfig" {
					for _, element := range literal.Elts {
						if _, keyed := element.(*ast.KeyValueExpr); !keyed {
							t.Error("production binderConfig must use keyed fields so the seam stays omitted")
						}
					}
				}
			}
			return true
		})
	}
	// The only references are the field declaration and this guarded call.
	source, err := os.ReadFile("binder.go")
	if err != nil {
		t.Fatal(err)
	}
	if references != 3 || !strings.Contains(string(source), "if config.afterPublishTemp != nil {\n\t\tconfig.afterPublishTemp(publishTemp)\n\t}") {
		t.Fatal("publish temp seam must only be declared and called under its nil guard")
	}
}
