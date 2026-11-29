package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

type catalogProductionSource struct {
	relative string
	file     *ast.File
}

func TestCatalogServingLegacyPathsAreStaticallyAbsent(t *testing.T) {
	root := repositoryRootForAbsence(t)
	sources := parseCatalogProductionSources(t, root)

	retired := map[string]struct{}{
		"ProjectSemanticallyEligible" + "ModelCatalog": {},
		"AvailabilityProvider" + "Resolver":            {},
		"availability" + "Account":                     {},
		"accountCatalogHas" + "ValidLKG":               {},
		"evidenceCatalogHas" + "AccountModels":         {},
	}
	for _, source := range sources {
		ast.Inspect(source.file, func(node ast.Node) bool {
			identifier, ok := node.(*ast.Ident)
			if !ok {
				return true
			}
			if _, forbidden := retired[identifier.Name]; forbidden {
				t.Errorf("%s retains retired catalog symbol %s", source.relative, identifier.Name)
			}
			return true
		})
	}

	assertCatalogCallOwnership(t, sources, "Merge"+"Snapshots", "internal/app/")
	assertCatalogCallOwnership(t, sources, "assessCatalogSemantic"+"Eligibility", "internal/app/")
	assertCatalogCallOwnership(t, sources, "NewAvailability"+"Projection", "cmd/w8ro/")

	availability := catalogSourceByPath(t, sources, "internal/app/availability.go")
	forbiddenAvailabilityIdentifiers := map[string]struct{}{
		"CatalogRepository":                     {},
		"StateRepository":                       {},
		"CatalogSnapshot":                       {},
		"Merge" + "Snapshots":                   {},
		"assessCatalogSemantic" + "Eligibility": {},
	}
	ast.Inspect(availability.file, func(node ast.Node) bool {
		identifier, ok := node.(*ast.Ident)
		if ok {
			if _, forbidden := forbiddenAvailabilityIdentifiers[identifier.Name]; forbidden {
				t.Errorf("availability owns raw catalog identifier %s", identifier.Name)
			}
		}
		return true
	})
	assertCatalogFunctionPipeline(
		t,
		availability,
		"AvailabilityProjection.AvailableAccountCount",
		"Execute",
		[]string{"Snapshots", "Binding", "MergeSnapshots", "catalog"},
	)
	assertCatalogFunctionPipeline(
		t,
		catalogSourceByPath(t, sources, "cmd/w8ro/account_composition.go"),
		"catalogAccountRefreshTrigger.AfterAccountSuccess",
		"Execute",
		[]string{"Snapshots", "Binding", "MergeSnapshots", "catalog"},
	)

	assertProviderRegistrationCatalogFacts(t, catalogSourceByPath(
		t,
		sources,
		"internal/app/provider.go",
	).file)
	assertCanonicalCatalogArtifactNames(t, catalogSourceByPath(
		t,
		sources,
		"internal/config/config.go",
	).file)
	assertCatalogScopedMechanismsAbsent(t, sources)
}

func parseCatalogProductionSources(
	t *testing.T,
	root string,
) []catalogProductionSource {
	t.Helper()
	fileSet := token.NewFileSet()
	sources := make([]catalogProductionSource, 0)
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			if entry.Name() == ".git" || entry.Name() == "vendor" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		relative, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		parsed, err := parser.ParseFile(fileSet, path, nil, 0)
		if err != nil {
			return err
		}
		sources = append(sources, catalogProductionSource{
			relative: filepath.ToSlash(relative),
			file:     parsed,
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return sources
}

func assertCatalogCallOwnership(
	t *testing.T,
	sources []catalogProductionSource,
	callName string,
	wantPrefix string,
) {
	t.Helper()
	got := make([]string, 0)
	for _, source := range sources {
		ast.Inspect(source.file, func(node ast.Node) bool {
			call, ok := node.(*ast.CallExpr)
			if !ok || catalogCalledName(call.Fun) != callName {
				return true
			}
			got = append(got, source.relative)
			return true
		})
	}
	if len(got) == 0 {
		t.Fatalf("%s has no production call sites; want at least one under %s", callName, wantPrefix)
	}
	for _, relative := range got {
		if !strings.HasPrefix(relative, wantPrefix) {
			t.Fatalf("%s production call site %s is outside %s (all sites: %v)", callName, relative, wantPrefix, got)
		}
	}
}

func assertCatalogFunctionPipeline(
	t *testing.T,
	source catalogProductionSource,
	functionName string,
	requiredCall string,
	forbiddenSelectors []string,
) {
	t.Helper()
	forbidden := make(map[string]struct{}, len(forbiddenSelectors))
	for _, name := range forbiddenSelectors {
		forbidden[name] = struct{}{}
	}
	var body *ast.BlockStmt
	for _, declaration := range source.file.Decls {
		function, ok := declaration.(*ast.FuncDecl)
		if !ok || function.Body == nil {
			continue
		}
		name := function.Name.Name
		if function.Recv != nil && len(function.Recv.List) == 1 {
			name = catalogReceiverName(function.Recv.List[0].Type) + "." + name
		}
		if name == functionName {
			body = function.Body
			break
		}
	}
	if body == nil {
		t.Fatalf("%s missing from %s", functionName, source.relative)
	}
	requiredCalls := 0
	ast.Inspect(body, func(node ast.Node) bool {
		selector, ok := node.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		if selector.Sel.Name == requiredCall {
			requiredCalls++
		}
		if _, prohibited := forbidden[selector.Sel.Name]; prohibited {
			t.Errorf("%s in %s retains raw selector %s", functionName, source.relative, selector.Sel.Name)
		}
		return true
	})
	if requiredCalls != 1 {
		t.Errorf("%s in %s calls %s %d times, want 1", functionName, source.relative, requiredCall, requiredCalls)
	}
}

func assertProviderRegistrationCatalogFacts(t *testing.T, file *ast.File) {
	t.Helper()
	for _, declaration := range file.Decls {
		generic, ok := declaration.(*ast.GenDecl)
		if !ok || generic.Tok != token.TYPE {
			continue
		}
		for _, specification := range generic.Specs {
			typeSpec, ok := specification.(*ast.TypeSpec)
			if !ok || typeSpec.Name.Name != "ProviderRegistration" {
				continue
			}
			structure, ok := typeSpec.Type.(*ast.StructType)
			if !ok {
				t.Fatal("ProviderRegistration is not a struct")
			}
			catalogFields := make([]string, 0)
			for _, field := range structure.Fields.List {
				for _, name := range field.Names {
					if strings.Contains(strings.ToLower(name.Name), "catalog") {
						catalogFields = append(catalogFields, name.Name)
					}
				}
			}
			if len(catalogFields) != 1 || catalogFields[0] != "ModelCatalogSemanticRevision" {
				t.Fatalf("ProviderRegistration catalog fields = %v", catalogFields)
			}
			return
		}
	}
	t.Fatal("ProviderRegistration declaration not found")
}

func assertCanonicalCatalogArtifactNames(t *testing.T, file *ast.File) {
	t.Helper()
	want := map[string]string{
		"CatalogFileName":           "catalog.json",
		"CatalogProvenanceFileName": "catalog-provenance.json",
	}
	got := make(map[string]string)
	for _, declaration := range file.Decls {
		generic, ok := declaration.(*ast.GenDecl)
		if !ok || generic.Tok != token.CONST {
			continue
		}
		for _, specification := range generic.Specs {
			valueSpec, ok := specification.(*ast.ValueSpec)
			if !ok {
				continue
			}
			for index, name := range valueSpec.Names {
				if _, tracked := want[name.Name]; !tracked || index >= len(valueSpec.Values) {
					continue
				}
				literal, ok := valueSpec.Values[index].(*ast.BasicLit)
				if !ok || literal.Kind != token.STRING {
					t.Fatalf("%s is not a string literal", name.Name)
				}
				value, err := strconv.Unquote(literal.Value)
				if err != nil {
					t.Fatal(err)
				}
				got[name.Name] = value
			}
		}
	}
	for name, expected := range want {
		if got[name] != expected {
			t.Errorf("%s = %q, want %q", name, got[name], expected)
		}
	}
}

func assertCatalogScopedMechanismsAbsent(
	t *testing.T,
	sources []catalogProductionSource,
) {
	t.Helper()
	mechanisms := []string{
		"shadow", "backup", "bak", "legacy", "fallback", "compatib",
		"winner", "allowlist", "blacklist", "override", "exception",
	}
	identities := []string{"catalog", "provider", "model"}
	for _, source := range sources {
		if !catalogStaticScope(source.relative) {
			continue
		}
		normalizedPath := strings.ToLower(source.relative)
		if containsCatalogStaticTerm(normalizedPath, identities) &&
			containsCatalogStaticTerm(normalizedPath, mechanisms) {
			t.Errorf("production path retains catalog-scoped mechanism: %s", source.relative)
		}
		ast.Inspect(source.file, func(node ast.Node) bool {
			value := ""
			switch typed := node.(type) {
			case *ast.Ident:
				// These closed failure signals do not provide catalog admission or fallback.
				if typed.Name == "ProviderLifecycleCompatibilityUpdateRequired" || typed.Name == "ModelRefreshOutcomeCompatibilityUpdateRequired" {
					return true
				}
				value = typed.Name
			case *ast.BasicLit:
				if typed.Kind != token.STRING {
					return true
				}
				unquoted, err := strconv.Unquote(typed.Value)
				if err != nil {
					return true
				}
				value = unquoted
			default:
				return true
			}
			normalized := strings.ToLower(value)
			if containsCatalogStaticTerm(normalized, identities) &&
				containsCatalogStaticTerm(normalized, mechanisms) {
				t.Errorf("%s retains catalog-scoped mechanism %q", source.relative, value)
			}
			return true
		})
	}
}

func catalogStaticScope(relative string) bool {
	for _, prefix := range []string{
		"internal/catalog/",
		"internal/app/",
		"internal/gateway/",
		"internal/tui/",
		"cmd/w8ro/",
		"internal/config/",
	} {
		if strings.HasPrefix(relative, prefix) {
			return true
		}
	}
	return false
}

func containsCatalogStaticTerm(value string, terms []string) bool {
	for _, term := range terms {
		if strings.Contains(value, term) {
			return true
		}
	}
	return false
}

func catalogSourceByPath(
	t *testing.T,
	sources []catalogProductionSource,
	relative string,
) catalogProductionSource {
	t.Helper()
	for _, source := range sources {
		if source.relative == relative {
			return source
		}
	}
	t.Fatalf("production source not found: %s", relative)
	return catalogProductionSource{}
}

func catalogCalledName(expression ast.Expr) string {
	switch typed := expression.(type) {
	case *ast.Ident:
		return typed.Name
	case *ast.SelectorExpr:
		return typed.Sel.Name
	default:
		return ""
	}
}

func catalogReceiverName(expression ast.Expr) string {
	switch typed := expression.(type) {
	case *ast.Ident:
		return typed.Name
	case *ast.StarExpr:
		return catalogReceiverName(typed.X)
	case *ast.IndexExpr:
		return catalogReceiverName(typed.X)
	case *ast.IndexListExpr:
		return catalogReceiverName(typed.X)
	default:
		return ""
	}
}

func repositoryRootForAbsence(t *testing.T) string {
	t.Helper()
	working, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Dir(filepath.Dir(working))
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Fatal("repository root was not located from the package directory")
	}
	return root
}
