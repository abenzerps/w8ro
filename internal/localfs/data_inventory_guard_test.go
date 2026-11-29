package localfs

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/abenzerps/w8ro/internal/config"
)

const (
	inventoryModulePath = "github.com/abenzerps/w8ro"
	localfsImportPath   = inventoryModulePath + "/internal/localfs"
	configImportPath    = inventoryModulePath + "/internal/config"
	filepathImportPath  = "path/filepath"
	osImportPath        = "os"
	clientPresProdFile  = "internal/providers/googlegemini/client_presentation_production.go"
	localfsWrapperFile  = "internal/localfs/localfs.go"
	openclawApplyFile   = "internal/platforms/openclaw/apply.go"
)

type parsedProductionFile struct {
	relPath    string
	importPath string
	file       *ast.File
	imports    map[string]string
}

type funcScope struct {
	name             string
	isMethod         bool
	exported         bool
	paramCount       int
	paramIndex       map[string]int
	hasVariadic      bool
	params           map[string]bool
	funcLitParams    map[string]bool
	bindings         map[string][]ast.Expr
	pathsFromConfig  map[string]bool
	pathsInvalidated map[string]bool
	homeFromOS       map[string]bool
	homeInvalidated  map[string]bool
}

type inventoryResolver struct {
	pkgConsts  map[string]map[string]ast.Expr
	pkgImports map[string]map[string]string
	pkgFiles   map[string][]parsedProductionFile
}

func newInventoryResolver(
	files []parsedProductionFile,
	pkgConsts map[string]map[string]ast.Expr,
	pkgImports map[string]map[string]string,
) *inventoryResolver {
	pkgFiles := make(map[string][]parsedProductionFile)
	for _, pf := range files {
		pkgFiles[pf.importPath] = append(pkgFiles[pf.importPath], pf)
	}
	return &inventoryResolver{
		pkgConsts:  pkgConsts,
		pkgImports: pkgImports,
		pkgFiles:   pkgFiles,
	}
}

func TestProductionScopedEntriesMatchCanonicalDataInventory(t *testing.T) {
	t.Parallel()

	repoRoot := filepath.Clean(filepath.Join("..", ".."))
	fset := token.NewFileSet()
	files, pkgConsts, pkgImports := parseProductionPackages(t, fset, repoRoot, []string{"cmd", "internal"})
	resolver := newInventoryResolver(files, pkgConsts, pkgImports)

	allowedTargets := make(map[string]struct{}, len(config.DataFileNames()))
	for _, name := range config.DataFileNames() {
		allowedTargets[name] = struct{}{}
	}

	observedTargets := make(map[string]struct{}, len(allowedTargets))
	localfsWrapperExclusions := 0
	openclawValidationExclusions := 0
	canonicalCallCount := 0

	for _, pf := range files {
		if hasLocalfsDotImport(pf.file) {
			pos := fset.Position(pf.file.Package)
			t.Errorf("%s:%d: dot-import of %s is forbidden", pf.relPath, pos.Line, localfsImportPath)
		}
		allRefs := collectScopedEntryReferences(pf)
		inspectedCallFuns := make(map[token.Pos]bool)

		for _, decl := range pf.file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			scope := collectFuncScope(fn, pf.imports)
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				callee, refPos := resolveLocalfsCall(call.Fun, pf.importPath, pf.imports)
				if callee == "" {
					return true
				}
				pos := fset.Position(call.Pos())
				if callee == "NewExistingScopedEntry" {
					inspectedCallFuns[refPos] = true
					t.Errorf("%s:%d: unexpected production NewExistingScopedEntry call outside scripts/", pf.relPath, pos.Line)
					return true
				}
				if callee != "NewScopedEntry" {
					return true
				}
				inspectedCallFuns[refPos] = true
				if len(call.Args) != 3 {
					t.Errorf("%s:%d: NewScopedEntry expects 3 arguments, got %d", pf.relPath, pos.Line, len(call.Args))
					return true
				}
				if pf.relPath == localfsWrapperFile && scope.name == "NewExistingScopedEntry" {
					localfsWrapperExclusions++
					return true
				}
				if pf.relPath == openclawApplyFile && scope.name == "Validate" && isSelector(call.Args[0], "validator", "tempBase") {
					openclawValidationExclusions++
					return true
				}

				if !resolver.isCanonicalDataRoot(call.Args[0], pf, scope) {
					t.Errorf("%s:%d: NewScopedEntry root is not a recognized canonical data root", pf.relPath, pos.Line)
					return true
				}

				targets, ok := resolver.resolveStringExpr(call.Args[1], pf.importPath, pf.imports, scope, nil)
				if !ok || len(targets) == 0 {
					t.Errorf("%s:%d: could not statically resolve NewScopedEntry target argument", pf.relPath, pos.Line)
					return true
				}
				locks, ok := resolver.resolveStringExpr(call.Args[2], pf.importPath, pf.imports, scope, nil)
				if !ok || len(locks) == 0 {
					t.Errorf("%s:%d: could not statically resolve NewScopedEntry lock argument", pf.relPath, pos.Line)
					return true
				}

				canonicalCallCount++
				for _, target := range targets {
					if _, allowed := allowedTargets[target]; !allowed {
						t.Errorf("%s:%d: NewScopedEntry target %q is not in config.DataFileNames()", pf.relPath, pos.Line, target)
						continue
					}
					observedTargets[target] = struct{}{}
				}
				for _, lock := range locks {
					if lock != config.MutationLockFileName {
						t.Errorf("%s:%d: NewScopedEntry lock %q != config.MutationLockFileName (%q)", pf.relPath, pos.Line, lock, config.MutationLockFileName)
					}
				}
				return true
			})
		}

		for _, refPos := range allRefs {
			if !inspectedCallFuns[refPos] {
				pos := fset.Position(refPos)
				t.Errorf("%s:%d: unverified reference to NewScopedEntry/NewExistingScopedEntry outside direct function call", pf.relPath, pos.Line)
			}
		}
	}

	if localfsWrapperExclusions != 1 {
		t.Errorf("localfs wrapper exclusion count = %d, want 1", localfsWrapperExclusions)
	}
	if openclawValidationExclusions != 1 {
		t.Errorf("openclaw validation workspace exclusion count = %d, want 1", openclawValidationExclusions)
	}
	if canonicalCallCount == 0 {
		t.Fatal("no canonical NewScopedEntry calls discovered")
	}

	wantTargets := slices.Clone(config.DataFileNames())
	slices.Sort(wantTargets)
	gotTargets := make([]string, 0, len(observedTargets))
	for target := range observedTargets {
		gotTargets = append(gotTargets, target)
	}
	slices.Sort(gotTargets)
	if !slices.Equal(gotTargets, wantTargets) {
		t.Fatalf("canonical NewScopedEntry targets mismatch:\ngot:  %v\nwant: %v", gotTargets, wantTargets)
	}
}

func collectScopedEntryReferences(pf parsedProductionFile) []token.Pos {
	var refs []token.Pos
	declNames := make(map[*ast.Ident]bool)
	for _, decl := range pf.file.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok && fn.Recv == nil && fn.Name != nil {
			declNames[fn.Name] = true
		}
	}
	ast.Inspect(pf.file, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.SelectorExpr:
			if node.Sel == nil || !isScopedEntryName(node.Sel.Name) {
				return true
			}
			if pkgIdent, ok := unwrapParens(node.X).(*ast.Ident); ok && pf.imports[pkgIdent.Name] == localfsImportPath {
				refs = append(refs, node.Pos())
			}
			return false
		case *ast.Ident:
			if pf.importPath != localfsImportPath || !isScopedEntryName(node.Name) {
				return true
			}
			if declNames[node] {
				return true
			}
			refs = append(refs, node.Pos())
		}
		return true
	})
	return refs
}

func isScopedEntryName(name string) bool {
	return name == "NewScopedEntry" || name == "NewExistingScopedEntry"
}

func unwrapParens(expr ast.Expr) ast.Expr {
	for {
		paren, ok := expr.(*ast.ParenExpr)
		if !ok {
			return expr
		}
		expr = paren.X
	}
}

func parseProductionPackages(
	t *testing.T,
	fset *token.FileSet,
	repoRoot string,
	roots []string,
) ([]parsedProductionFile, map[string]map[string]ast.Expr, map[string]map[string]string) {
	t.Helper()

	var files []parsedProductionFile
	pkgConsts := make(map[string]map[string]ast.Expr)
	pkgImports := make(map[string]map[string]string)

	for _, root := range roots {
		absRoot := filepath.Join(repoRoot, root)
		err := filepath.WalkDir(absRoot, func(path string, entry fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if entry.IsDir() {
				if entry.Name() == "testdata" {
					return filepath.SkipDir
				}
				return nil
			}
			name := entry.Name()
			if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
				return nil
			}
			file, err := parser.ParseFile(fset, path, nil, 0)
			if err != nil {
				return err
			}
			rel, err := filepath.Rel(repoRoot, path)
			if err != nil {
				return err
			}
			relSlash := filepath.ToSlash(rel)
			relDir := filepath.ToSlash(filepath.Dir(rel))
			importPath := inventoryModulePath + "/" + relDir

			imports := extractImports(file)
			files = append(files, parsedProductionFile{
				relPath:    relSlash,
				importPath: importPath,
				file:       file,
				imports:    imports,
			})
			if pkgImports[importPath] == nil {
				pkgImports[importPath] = make(map[string]string)
			}
			for alias, imp := range imports {
				pkgImports[importPath][alias] = imp
			}
			for _, decl := range file.Decls {
				gen, ok := decl.(*ast.GenDecl)
				if !ok || gen.Tok != token.CONST {
					continue
				}
				if pkgConsts[importPath] == nil {
					pkgConsts[importPath] = make(map[string]ast.Expr)
				}
				for _, spec := range gen.Specs {
					vs, ok := spec.(*ast.ValueSpec)
					if !ok {
						continue
					}
					for i, ident := range vs.Names {
						if i < len(vs.Values) {
							pkgConsts[importPath][ident.Name] = vs.Values[i]
						}
					}
				}
			}
			return nil
		})
		if err != nil {
			t.Fatalf("walk %s: %v", root, err)
		}
	}

	return files, pkgConsts, pkgImports
}

func extractImports(file *ast.File) map[string]string {
	result := make(map[string]string, len(file.Imports))
	for _, spec := range file.Imports {
		importPath, err := strconv.Unquote(spec.Path.Value)
		if err != nil {
			continue
		}
		alias := ""
		if spec.Name != nil {
			alias = spec.Name.Name
		} else {
			parts := strings.Split(importPath, "/")
			alias = parts[len(parts)-1]
		}
		if alias != "" && alias != "_" && alias != "." {
			result[alias] = importPath
		}
	}
	return result
}

func hasLocalfsDotImport(file *ast.File) bool {
	for _, spec := range file.Imports {
		if spec.Name == nil || spec.Name.Name != "." {
			continue
		}
		importPath, err := strconv.Unquote(spec.Path.Value)
		if err == nil && importPath == localfsImportPath {
			return true
		}
	}
	return false
}

func collectFieldListIdents(fields *ast.FieldList, dest map[string]bool) {
	if fields == nil {
		return
	}
	for _, field := range fields.List {
		for _, ident := range field.Names {
			if ident.Name != "_" {
				dest[ident.Name] = true
			}
		}
	}
}

func collectFuncScope(fn *ast.FuncDecl, imports map[string]string) funcScope {
	scope := funcScope{
		name:             fn.Name.Name,
		isMethod:         fn.Recv != nil,
		exported:         ast.IsExported(fn.Name.Name),
		paramIndex:       make(map[string]int),
		params:           make(map[string]bool),
		funcLitParams:    make(map[string]bool),
		bindings:         make(map[string][]ast.Expr),
		pathsFromConfig:  make(map[string]bool),
		pathsInvalidated: make(map[string]bool),
		homeFromOS:       make(map[string]bool),
		homeInvalidated:  make(map[string]bool),
	}
	collectFieldListIdents(fn.Recv, scope.params)
	if fn.Type != nil {
		if fn.Type.Params != nil {
			idx := 0
			for _, field := range fn.Type.Params.List {
				if _, ok := field.Type.(*ast.Ellipsis); ok {
					scope.hasVariadic = true
				}
				if len(field.Names) == 0 {
					idx++
					continue
				}
				for _, ident := range field.Names {
					if ident.Name != "_" {
						scope.params[ident.Name] = true
						scope.paramIndex[ident.Name] = idx
					}
					idx++
				}
			}
			scope.paramCount = idx
		}
		collectFieldListIdents(fn.Type.Results, scope.params)
	}

	recordAssignment := func(lhs ast.Expr, rhs ast.Expr) {
		switch target := unwrapParens(lhs).(type) {
		case *ast.Ident:
			if target.Name == "_" {
				return
			}
			scope.bindings[target.Name] = append(scope.bindings[target.Name], rhs)
			if isConfigPathsForHomeCall(rhs, imports) {
				if !scope.pathsInvalidated[target.Name] {
					scope.pathsFromConfig[target.Name] = true
				}
			} else {
				scope.pathsInvalidated[target.Name] = true
				delete(scope.pathsFromConfig, target.Name)
			}
			if isOSUserHomeDirCall(rhs, imports) {
				if !scope.homeInvalidated[target.Name] {
					scope.homeFromOS[target.Name] = true
				}
			} else {
				scope.homeInvalidated[target.Name] = true
				delete(scope.homeFromOS, target.Name)
			}
		case *ast.SelectorExpr:
			if target.Sel != nil && target.Sel.Name == "Root" {
				if base, ok := unwrapParens(target.X).(*ast.Ident); ok {
					scope.pathsInvalidated[base.Name] = true
					delete(scope.pathsFromConfig, base.Name)
				}
			}
		}
	}

	ast.Inspect(fn.Body, func(n ast.Node) bool {
		switch stmt := n.(type) {
		case *ast.FuncLit:
			if stmt.Type != nil {
				collectFieldListIdents(stmt.Type.Params, scope.funcLitParams)
				collectFieldListIdents(stmt.Type.Results, scope.funcLitParams)
			}
		case *ast.AssignStmt:
			if stmt.Tok != token.ASSIGN && stmt.Tok != token.DEFINE {
				for _, lhs := range stmt.Lhs {
					recordAssignment(lhs, &ast.BadExpr{})
				}
			} else if len(stmt.Rhs) == 1 && len(stmt.Lhs) >= 1 {
				recordAssignment(stmt.Lhs[0], stmt.Rhs[0])
				for _, lhs := range stmt.Lhs[1:] {
					recordAssignment(lhs, &ast.BadExpr{})
				}
			} else if len(stmt.Rhs) == len(stmt.Lhs) {
				for i, lhs := range stmt.Lhs {
					recordAssignment(lhs, stmt.Rhs[i])
				}
			}
		case *ast.ValueSpec:
			if len(stmt.Values) == 1 && len(stmt.Names) > 1 {
				recordAssignment(stmt.Names[0], stmt.Values[0])
				for _, ident := range stmt.Names[1:] {
					recordAssignment(ident, &ast.BadExpr{})
				}
			} else {
				for i, ident := range stmt.Names {
					if ident.Name == "_" {
						continue
					}
					if i < len(stmt.Values) {
						recordAssignment(ident, stmt.Values[i])
					} else {
						scope.pathsInvalidated[ident.Name] = true
						delete(scope.pathsFromConfig, ident.Name)
						scope.homeInvalidated[ident.Name] = true
						delete(scope.homeFromOS, ident.Name)
					}
				}
			}
		}
		return true
	})
	return scope
}

func isConfigPathsForHomeCall(expr ast.Expr, imports map[string]string) bool {
	call, ok := unwrapParens(expr).(*ast.CallExpr)
	if !ok {
		return false
	}
	sel, ok := unwrapParens(call.Fun).(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "PathsForHome" {
		return false
	}
	pkgIdent, ok := unwrapParens(sel.X).(*ast.Ident)
	if !ok {
		return false
	}
	return imports[pkgIdent.Name] == configImportPath
}

func isOSUserHomeDirCall(expr ast.Expr, imports map[string]string) bool {
	call, ok := unwrapParens(expr).(*ast.CallExpr)
	if !ok {
		return false
	}
	sel, ok := unwrapParens(call.Fun).(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "UserHomeDir" {
		return false
	}
	pkgIdent, ok := unwrapParens(sel.X).(*ast.Ident)
	if !ok {
		return false
	}
	return imports[pkgIdent.Name] == osImportPath
}

func resolveLocalfsCall(fun ast.Expr, currentImportPath string, imports map[string]string) (string, token.Pos) {
	unwrapped := unwrapParens(fun)
	switch expr := unwrapped.(type) {
	case *ast.Ident:
		if currentImportPath == localfsImportPath {
			return expr.Name, expr.Pos()
		}
	case *ast.SelectorExpr:
		if pkgIdent, ok := unwrapParens(expr.X).(*ast.Ident); ok && imports[pkgIdent.Name] == localfsImportPath {
			return expr.Sel.Name, expr.Pos()
		}
	}
	return "", token.NoPos
}

func isSelector(expr ast.Expr, receiver, field string) bool {
	sel, ok := unwrapParens(expr).(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != field {
		return false
	}
	ident, ok := unwrapParens(sel.X).(*ast.Ident)
	return ok && ident.Name == receiver
}

func isKnownHomeExpr(expr ast.Expr, scope funcScope) bool {
	ident, ok := unwrapParens(expr).(*ast.Ident)
	if !ok {
		return false
	}
	if scope.homeFromOS[ident.Name] && !scope.homeInvalidated[ident.Name] {
		return true
	}
	return ident.Name == "home" && scope.params[ident.Name] && !scope.homeInvalidated[ident.Name]
}

func (r *inventoryResolver) isCanonicalDataRoot(
	rootExpr ast.Expr,
	pf parsedProductionFile,
	scope funcScope,
) bool {
	unwrapped := unwrapParens(rootExpr)
	if sel, ok := unwrapped.(*ast.SelectorExpr); ok && sel.Sel.Name == "Root" {
		if ident, ok := unwrapParens(sel.X).(*ast.Ident); ok &&
			scope.pathsFromConfig[ident.Name] && !scope.pathsInvalidated[ident.Name] {
			return true
		}
	}
	if call, ok := unwrapped.(*ast.CallExpr); ok && len(call.Args) == 2 {
		if sel, ok := unwrapParens(call.Fun).(*ast.SelectorExpr); ok && sel.Sel.Name == "Join" {
			if pkgIdent, ok := unwrapParens(sel.X).(*ast.Ident); ok && pf.imports[pkgIdent.Name] == filepathImportPath {
				if isKnownHomeExpr(call.Args[0], scope) {
					dirs, ok := r.resolveStringExpr(call.Args[1], pf.importPath, pf.imports, scope, nil)
					if ok && len(dirs) == 1 && dirs[0] == config.StateDirName {
						return true
					}
				}
			}
		}
	}
	if pf.relPath == clientPresProdFile && scope.name == "loadProductionClientPresentationLKGWithVerifier" {
		if ident, ok := unwrapped.(*ast.Ident); ok && ident.Name == "root" && scope.params["root"] && len(scope.bindings["root"]) == 0 {
			return true
		}
	}
	return false
}

type helperCallSite struct {
	pf    parsedProductionFile
	scope funcScope
	arg   ast.Expr
}

func collectHelperCallSites(
	files []parsedProductionFile,
	helperName string,
	expectedParamCount int,
	paramIdx int,
) ([]helperCallSite, bool) {
	verified := make(map[*ast.Ident]bool)
	ignored := make(map[*ast.Ident]bool)
	var sites []helperCallSite
	invalid := false

	for _, pf := range files {
		if pf.file.Name != nil {
			ignored[pf.file.Name] = true
		}
		for _, imp := range pf.file.Imports {
			if imp.Name != nil {
				ignored[imp.Name] = true
			}
		}
		for _, decl := range pf.file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok {
				continue
			}
			if fn.Name != nil {
				ignored[fn.Name] = true
			}
			if fn.Body == nil {
				continue
			}
			callerScope := collectFuncScope(fn, pf.imports)
			shadowed := callerScope.params[helperName] || callerScope.funcLitParams[helperName] || len(callerScope.bindings[helperName]) > 0
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				callee, ok := unwrapParens(call.Fun).(*ast.Ident)
				if !ok || callee.Name != helperName {
					return true
				}
				if shadowed || call.Ellipsis != token.NoPos || len(call.Args) != expectedParamCount {
					invalid = true
					return true
				}
				verified[callee] = true
				sites = append(sites, helperCallSite{
					pf:    pf,
					scope: callerScope,
					arg:   call.Args[paramIdx],
				})
				return true
			})
		}
		if invalid {
			return nil, false
		}
		ast.Inspect(pf.file, func(n ast.Node) bool {
			if invalid {
				return false
			}
			switch node := n.(type) {
			case *ast.SelectorExpr:
				if node.Sel != nil {
					ignored[node.Sel] = true
				}
			case *ast.TypeSpec:
				if node.Name != nil {
					ignored[node.Name] = true
				}
			case *ast.Field:
				for _, name := range node.Names {
					ignored[name] = true
				}
			case *ast.LabeledStmt:
				if node.Label != nil {
					ignored[node.Label] = true
				}
			case *ast.BranchStmt:
				if node.Label != nil {
					ignored[node.Label] = true
				}
			case *ast.Ident:
				if node.Name != helperName {
					return true
				}
				if ignored[node] || verified[node] {
					return true
				}
				invalid = true
				return false
			}
			return true
		})
		if invalid {
			return nil, false
		}
	}
	if len(sites) == 0 {
		return nil, false
	}
	return sites, true
}

func (r *inventoryResolver) resolveHelperParam(
	pkgImportPath string,
	scope funcScope,
	paramName string,
	visited map[string]bool,
) ([]string, bool) {
	if scope.name == "" || scope.isMethod || scope.exported || scope.hasVariadic {
		return nil, false
	}
	paramIdx, ok := scope.paramIndex[paramName]
	if !ok {
		return nil, false
	}
	key := "param:" + pkgImportPath + "." + scope.name + "#" + strconv.Itoa(paramIdx)
	if visited[key] {
		return nil, false
	}
	visited[key] = true
	defer delete(visited, key)

	sites, ok := collectHelperCallSites(r.pkgFiles[pkgImportPath], scope.name, scope.paramCount, paramIdx)
	if !ok || len(sites) == 0 {
		return nil, false
	}
	var values []string
	for _, site := range sites {
		resolved, ok := r.resolveStringExpr(site.arg, site.pf.importPath, site.pf.imports, site.scope, visited)
		if !ok || len(resolved) == 0 {
			return nil, false
		}
		values = append(values, resolved...)
	}
	return dedupeStrings(values), true
}

func (r *inventoryResolver) resolveStringExpr(
	expr ast.Expr,
	pkgImportPath string,
	imports map[string]string,
	scope funcScope,
	visited map[string]bool,
) ([]string, bool) {
	if expr == nil {
		return nil, false
	}
	if visited == nil {
		visited = make(map[string]bool)
	}
	switch node := unwrapParens(expr).(type) {
	case *ast.BasicLit:
		if node.Kind != token.STRING {
			return nil, false
		}
		value, err := strconv.Unquote(node.Value)
		if err != nil {
			return nil, false
		}
		return []string{value}, true
	case *ast.Ident:
		if scope.funcLitParams[node.Name] {
			return nil, false
		}
		var values []string
		resolvedAny := false
		if exprs, ok := scope.bindings[node.Name]; ok && len(exprs) > 0 {
			key := "local:" + pkgImportPath + "." + scope.name + "." + node.Name
			if visited[key] {
				return nil, false
			}
			visited[key] = true
			defer delete(visited, key)
			for _, bound := range exprs {
				resolved, ok := r.resolveStringExpr(bound, pkgImportPath, imports, scope, visited)
				if !ok || len(resolved) == 0 {
					return nil, false
				}
				values = append(values, resolved...)
			}
			resolvedAny = true
		}
		if scope.params[node.Name] {
			paramValues, ok := r.resolveHelperParam(pkgImportPath, scope, node.Name, visited)
			if !ok || len(paramValues) == 0 {
				return nil, false
			}
			values = append(values, paramValues...)
			resolvedAny = true
		}
		if resolvedAny {
			return dedupeStrings(values), true
		}
		return r.resolvePackageConst(pkgImportPath, node.Name, visited)
	case *ast.SelectorExpr:
		pkgIdent, ok := unwrapParens(node.X).(*ast.Ident)
		if !ok {
			return nil, false
		}
		targetImport := imports[pkgIdent.Name]
		if targetImport == "" {
			return nil, false
		}
		return r.resolvePackageConst(targetImport, node.Sel.Name, visited)
	case *ast.CallExpr:
		callee, _ := resolveLocalfsCall(node.Fun, pkgImportPath, imports)
		if callee == "NewEntryName" && len(node.Args) == 1 {
			return r.resolveStringExpr(node.Args[0], pkgImportPath, imports, scope, visited)
		}
		return nil, false
	default:
		return nil, false
	}
}

func (r *inventoryResolver) resolvePackageConst(
	targetImport string,
	constName string,
	visited map[string]bool,
) ([]string, bool) {
	key := "const:" + targetImport + "." + constName
	if visited[key] {
		return nil, false
	}
	consts := r.pkgConsts[targetImport]
	if consts == nil {
		return nil, false
	}
	expr, ok := consts[constName]
	if !ok {
		return nil, false
	}
	visited[key] = true
	defer delete(visited, key)

	return r.resolveStringExpr(expr, targetImport, r.pkgImports[targetImport], funcScope{}, visited)
}

func dedupeStrings(values []string) []string {
	slices.Sort(values)
	return slices.Compact(values)
}

func TestResolveHelperParamFailClosed(t *testing.T) {
	t.Parallel()

	const synthImport = inventoryModulePath + "/internal/synth"
	buildResolver := func(t *testing.T, sources map[string]string) (*inventoryResolver, parsedProductionFile, *ast.FuncDecl, ast.Expr) {
		t.Helper()
		fset := token.NewFileSet()
		var files []parsedProductionFile
		pkgConsts := map[string]map[string]ast.Expr{synthImport: {}}
		pkgImports := map[string]map[string]string{synthImport: {}}

		var helperFile parsedProductionFile
		var helperDecl *ast.FuncDecl
		var targetArg ast.Expr

		for name, src := range sources {
			file, err := parser.ParseFile(fset, name, src, 0)
			if err != nil {
				t.Fatalf("parse %s: %v", name, err)
			}
			imports := extractImports(file)
			pf := parsedProductionFile{
				relPath:    "internal/synth/" + name,
				importPath: synthImport,
				file:       file,
				imports:    imports,
			}
			files = append(files, pf)
			for alias, imp := range imports {
				pkgImports[synthImport][alias] = imp
			}
			for _, decl := range file.Decls {
				if gen, ok := decl.(*ast.GenDecl); ok && gen.Tok == token.CONST {
					for _, spec := range gen.Specs {
						vs, ok := spec.(*ast.ValueSpec)
						if !ok {
							continue
						}
						for i, ident := range vs.Names {
							if i < len(vs.Values) {
								pkgConsts[synthImport][ident.Name] = vs.Values[i]
							}
						}
					}
				}
				fn, ok := decl.(*ast.FuncDecl)
				if !ok || fn.Body == nil {
					continue
				}
				ast.Inspect(fn.Body, func(n ast.Node) bool {
					call, ok := n.(*ast.CallExpr)
					if !ok {
						return true
					}
					callee, _ := resolveLocalfsCall(call.Fun, pf.importPath, pf.imports)
					if callee == "NewScopedEntry" && len(call.Args) == 3 {
						helperFile = pf
						helperDecl = fn
						targetArg = call.Args[1]
					}
					return true
				})
			}
		}
		if helperDecl == nil || targetArg == nil {
			t.Fatal("synthetic fixture missing NewScopedEntry call")
		}
		return newInventoryResolver(files, pkgConsts, pkgImports), helperFile, helperDecl, targetArg
	}

	t.Run("resolves static intra-package helper call sites across files", func(t *testing.T) {
		t.Parallel()
		resolver, pf, fn, targetArg := buildResolver(t, map[string]string{
			"a.go": `package synth
import "github.com/abenzerps/w8ro/internal/localfs"
const fileA = "a.json"
func entry(home, name string) (*localfs.ScopedEntry, error) {
	t, _ := localfs.NewEntryName(name)
	l, _ := localfs.NewEntryName("mutation.lock")
	return localfs.NewScopedEntry(home, t, l)
}
func callerA(home string, alt bool) {
	name := fileA
	if alt {
		name = "b.json"
	}
	_, _ = entry(home, name)
}`,
			"b.go": `package synth
func callerB(home string) {
	_, _ = entry(home, "c.json")
}`,
		})
		got, ok := resolver.resolveStringExpr(targetArg, pf.importPath, pf.imports, collectFuncScope(fn, pf.imports), nil)
		want := []string{"a.json", "b.json", "c.json"}
		if !ok || !slices.Equal(got, want) {
			t.Fatalf("resolveStringExpr = %v, %t; want %v, true", got, ok, want)
		}
	})

	t.Run("unions parameter and local reassignment values", func(t *testing.T) {
		t.Parallel()
		resolver, pf, fn, targetArg := buildResolver(t, map[string]string{
			"a.go": `package synth
import "github.com/abenzerps/w8ro/internal/localfs"
func entry(home, name string) (*localfs.ScopedEntry, error) {
	if home == "" {
		name = "override.json"
	}
	t, _ := localfs.NewEntryName(name)
	l, _ := localfs.NewEntryName("mutation.lock")
	return localfs.NewScopedEntry(home, t, l)
}
func caller(home string) {
	_, _ = entry(home, "caller.json")
}`,
		})
		got, ok := resolver.resolveStringExpr(targetArg, pf.importPath, pf.imports, collectFuncScope(fn, pf.imports), nil)
		want := []string{"caller.json", "override.json"}
		if !ok || !slices.Equal(got, want) {
			t.Fatalf("resolveStringExpr = %v, %t; want %v, true", got, ok, want)
		}
	})

	negativeCases := []struct {
		name string
		src  string
	}{
		{
			name: "exported helper rejected",
			src: `package synth
import "github.com/abenzerps/w8ro/internal/localfs"
func Entry(home, name string) (*localfs.ScopedEntry, error) {
	t, _ := localfs.NewEntryName(name)
	l, _ := localfs.NewEntryName("mutation.lock")
	return localfs.NewScopedEntry(home, t, l)
}
func caller(home string) { _, _ = Entry(home, "a.json") }`,
		},
		{
			name: "method helper rejected",
			src: `package synth
import "github.com/abenzerps/w8ro/internal/localfs"
type s struct{}
func (s) entry(home, name string) (*localfs.ScopedEntry, error) {
	t, _ := localfs.NewEntryName(name)
	l, _ := localfs.NewEntryName("mutation.lock")
	return localfs.NewScopedEntry(home, t, l)
}
func caller(x s, home string) { _, _ = x.entry(home, "a.json") }`,
		},
		{
			name: "zero call sites rejected",
			src: `package synth
import "github.com/abenzerps/w8ro/internal/localfs"
func entry(home, name string) (*localfs.ScopedEntry, error) {
	t, _ := localfs.NewEntryName(name)
	l, _ := localfs.NewEntryName("mutation.lock")
	return localfs.NewScopedEntry(home, t, l)
}`,
		},
		{
			name: "partial dynamic call site rejected",
			src: `package synth
import "github.com/abenzerps/w8ro/internal/localfs"
func entry(home, name string) (*localfs.ScopedEntry, error) {
	t, _ := localfs.NewEntryName(name)
	l, _ := localfs.NewEntryName("mutation.lock")
	return localfs.NewScopedEntry(home, t, l)
}
func good(home string) { _, _ = entry(home, "a.json") }
func Bad(home, dynamic string) { _, _ = entry(home, dynamic) }`,
		},
		{
			name: "escaping package-level function value rejected",
			src: `package synth
import "github.com/abenzerps/w8ro/internal/localfs"
var leaked = entry
func entry(home, name string) (*localfs.ScopedEntry, error) {
	t, _ := localfs.NewEntryName(name)
	l, _ := localfs.NewEntryName("mutation.lock")
	return localfs.NewScopedEntry(home, t, l)
}
func good(home string) { _, _ = entry(home, "a.json") }`,
		},
		{
			name: "package-level call outside function body rejected",
			src: `package synth
import "github.com/abenzerps/w8ro/internal/localfs"
var dyn string
var _, _ = entry("/home", dyn)
func entry(home, name string) (*localfs.ScopedEntry, error) {
	t, _ := localfs.NewEntryName(name)
	l, _ := localfs.NewEntryName("mutation.lock")
	return localfs.NewScopedEntry(home, t, l)
}
func good(home string) { _, _ = entry(home, "a.json") }`,
		},
		{
			name: "local escaping function value rejected",
			src: `package synth
import "github.com/abenzerps/w8ro/internal/localfs"
func entry(home, name string) (*localfs.ScopedEntry, error) {
	t, _ := localfs.NewEntryName(name)
	l, _ := localfs.NewEntryName("mutation.lock")
	return localfs.NewScopedEntry(home, t, l)
}
func good(home string) {
	fn := entry
	_, _ = fn(home, "a.json")
	_, _ = entry(home, "a.json")
}`,
		},
		{
			name: "cyclic helpers rejected",
			src: `package synth
import "github.com/abenzerps/w8ro/internal/localfs"
func entry(home, name string) (*localfs.ScopedEntry, error) {
	t, _ := localfs.NewEntryName(name)
	l, _ := localfs.NewEntryName("mutation.lock")
	return localfs.NewScopedEntry(home, t, l)
}
func loopA(home, name string) { _, _ = entry(home, name); loopB(home, name) }
func loopB(home, name string) { loopA(home, name) }`,
		},
		{
			name: "reassigned parameter with dynamic caller rejected",
			src: `package synth
import "github.com/abenzerps/w8ro/internal/localfs"
func entry(home, name string) (*localfs.ScopedEntry, error) {
	if home == "" {
		name = "fallback.json"
	}
	t, _ := localfs.NewEntryName(name)
	l, _ := localfs.NewEntryName("mutation.lock")
	return localfs.NewScopedEntry(home, t, l)
}
func Bad(home, dynamic string) { _, _ = entry(home, dynamic) }`,
		},
		{
			name: "func literal parameter shadowing rejected",
			src: `package synth
import "github.com/abenzerps/w8ro/internal/localfs"
const name = "const.json"
func entry(home, target string) (*localfs.ScopedEntry, error) {
	t, _ := localfs.NewEntryName(target)
	l, _ := localfs.NewEntryName("mutation.lock")
	return localfs.NewScopedEntry(home, t, l)
}
func caller(home string) {
	fn := func(name string) { _, _ = entry(home, name) }
	fn(home)
}`,
		},
		{
			name: "variadic helper rejected",
			src: `package synth
import "github.com/abenzerps/w8ro/internal/localfs"
func entry(home string, name ...string) (*localfs.ScopedEntry, error) {
	t, _ := localfs.NewEntryName(name[0])
	l, _ := localfs.NewEntryName("mutation.lock")
	return localfs.NewScopedEntry(home, t, l)
}
func caller(home string) { _, _ = entry(home, "a.json") }`,
		},
		{
			name: "wrong argument count rejected",
			src: `package synth
import "github.com/abenzerps/w8ro/internal/localfs"
func entry(home, name string) (*localfs.ScopedEntry, error) {
	t, _ := localfs.NewEntryName(name)
	l, _ := localfs.NewEntryName("mutation.lock")
	return localfs.NewScopedEntry(home, t, l)
}
func pair() (string, string) { return "/h", "a.json" }
func caller() { _, _ = entry(pair()) }`,
		},
		{
			name: "multi-target assignment overwrites static variable",
			src: `package synth
import "github.com/abenzerps/w8ro/internal/localfs"
func entry(home, name string) (*localfs.ScopedEntry, error) {
	t, _ := localfs.NewEntryName(name)
	l, _ := localfs.NewEntryName("mutation.lock")
	return localfs.NewScopedEntry(home, t, l)
}
func pair() (int, string) { return 0, "dynamic.json" }
func caller(home string) {
	name := "a.json"
	_, name = pair()
	_, _ = entry(home, name)
}`,
		},
		{
			name: "multi-name value spec overwrites static variable",
			src: `package synth
import "github.com/abenzerps/w8ro/internal/localfs"
func entry(home, name string) (*localfs.ScopedEntry, error) {
	t, _ := localfs.NewEntryName(name)
	l, _ := localfs.NewEntryName("mutation.lock")
	return localfs.NewScopedEntry(home, t, l)
}
func pair() (int, string) { return 0, "dynamic.json" }
func caller(home string) {
	var _, name = pair()
	_, _ = entry(home, name)
}`,
		},
		{
			name: "compound assignment invalidates static variable",
			src: `package synth
import "github.com/abenzerps/w8ro/internal/localfs"
func entry(home, name string) (*localfs.ScopedEntry, error) {
	t, _ := localfs.NewEntryName(name)
	l, _ := localfs.NewEntryName("mutation.lock")
	return localfs.NewScopedEntry(home, t, l)
}
func caller(home string) {
	name := "a"
	name += ".json"
	_, _ = entry(home, name)
}`,
		},
		{
			name: "shadowed helper parameter rejected",
			src: `package synth
import "github.com/abenzerps/w8ro/internal/localfs"
func entry(home, name string) (*localfs.ScopedEntry, error) {
	t, _ := localfs.NewEntryName(name)
	l, _ := localfs.NewEntryName("mutation.lock")
	return localfs.NewScopedEntry(home, t, l)
}
func caller(entry func(string, string) (*localfs.ScopedEntry, error), home string) {
	_, _ = entry(home, "a.json")
}`,
		},
		{
			name: "shadowed helper local binding rejected",
			src: `package synth
import "github.com/abenzerps/w8ro/internal/localfs"
func entry(home, name string) (*localfs.ScopedEntry, error) {
	t, _ := localfs.NewEntryName(name)
	l, _ := localfs.NewEntryName("mutation.lock")
	return localfs.NewScopedEntry(home, t, l)
}
func caller(home string, other func(string, string) (*localfs.ScopedEntry, error)) {
	entry := other
	_, _ = entry(home, "a.json")
}`,
		},
		{
			name: "shadowed helper func literal parameter rejected",
			src: `package synth
import "github.com/abenzerps/w8ro/internal/localfs"
func entry(home, name string) (*localfs.ScopedEntry, error) {
	t, _ := localfs.NewEntryName(name)
	l, _ := localfs.NewEntryName("mutation.lock")
	return localfs.NewScopedEntry(home, t, l)
}
func caller(home string) {
	fn := func(entry func(string, string) (*localfs.ScopedEntry, error)) {
		_, _ = entry(home, "a.json")
	}
	_ = fn
}`,
		},
	}

	for _, tc := range negativeCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			resolver, pf, fn, targetArg := buildResolver(t, map[string]string{"a.go": tc.src})
			if got, ok := resolver.resolveStringExpr(targetArg, pf.importPath, pf.imports, collectFuncScope(fn, pf.imports), nil); ok {
				t.Fatalf("resolveStringExpr unexpectedly succeeded with %v", got)
			}
		})
	}
}

func TestLocalfsDotImportRejected(t *testing.T) {
	t.Parallel()

	fset := token.NewFileSet()
	dotFile, err := parser.ParseFile(fset, "dot.go", `package synth
import . "github.com/abenzerps/w8ro/internal/localfs"
`, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !hasLocalfsDotImport(dotFile) {
		t.Fatal("hasLocalfsDotImport did not detect localfs dot-import")
	}

	normalFile, err := parser.ParseFile(fset, "normal.go", `package synth
import lfs "github.com/abenzerps/w8ro/internal/localfs"
var _ = lfs.CodeCanceled
`, 0)
	if err != nil {
		t.Fatal(err)
	}
	if hasLocalfsDotImport(normalFile) {
		t.Fatal("hasLocalfsDotImport falsely flagged aliased localfs import")
	}
}
