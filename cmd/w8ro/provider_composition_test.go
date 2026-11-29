package main

import (
	"bytes"
	"context"
	"errors"
	"go/ast"
	"go/build"
	"go/parser"
	"go/printer"
	"go/token"
	"io/fs"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	"github.com/abenzerps/w8ro/internal/providers"
)

// Composition tests assert outcomes, not real-clock coordinator deadlines.
const compositionTestJobTimeout = 30 * time.Second

var neutralityGuardRoots = []string{
	"cmd/w8ro",
	"internal/core",
	"internal/app",
	"internal/gateway",
	"internal/state",
	"internal/catalog",
	"internal/quota",
	"internal/tui",
}

type neutralityProductionFile struct {
	relPath string
	pkgDir  string
	node    *ast.File
}

type neutralityLiteralException struct {
	file       string
	owner      string
	caseLabel  string
	exactValue string
	wantCount  int
	hits       int
}

func loadNeutralityProductionFiles(t *testing.T, fset *token.FileSet) ([]neutralityProductionFile, map[string]map[string]ast.Expr) {
	t.Helper()
	repoRoot := filepath.Clean(filepath.Join("..", ".."))
	var result []neutralityProductionFile
	pkgConsts := make(map[string]map[string]ast.Expr)
	for _, root := range neutralityGuardRoots {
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
			dir := filepath.Dir(path)
			selected := false
			for _, target := range []struct{ os, arch string }{{"darwin", "arm64"}, {"linux", "amd64"}} {
				ctx := build.Default
				ctx.GOOS, ctx.GOARCH = target.os, target.arch
				ctx.BuildTags = nil
				matches, err := ctx.MatchFile(dir, name)
				if err != nil {
					return err
				}
				selected = selected || matches
			}
			if !selected {
				return nil
			}
			node, err := parser.ParseFile(fset, path, nil, parser.ParseComments)
			if err != nil {
				return err
			}
			rel, err := filepath.Rel(repoRoot, path)
			if err != nil {
				return err
			}
			relSlash := filepath.ToSlash(rel)
			pkgDir := filepath.ToSlash(filepath.Dir(rel))
			result = append(result, neutralityProductionFile{
				relPath: relSlash,
				pkgDir:  pkgDir,
				node:    node,
			})
			for _, decl := range node.Decls {
				gen, ok := decl.(*ast.GenDecl)
				if !ok || gen.Tok != token.CONST {
					continue
				}
				if pkgConsts[pkgDir] == nil {
					pkgConsts[pkgDir] = make(map[string]ast.Expr)
				}
				for _, spec := range gen.Specs {
					vs, ok := spec.(*ast.ValueSpec)
					if !ok {
						continue
					}
					for i, ident := range vs.Names {
						if i < len(vs.Values) {
							pkgConsts[pkgDir][ident.Name] = vs.Values[i]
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
	if len(result) == 0 {
		t.Fatal("neutrality guard discovered no production files")
	}
	return result, pkgConsts
}

func walkNeutralityFile(
	file *ast.File,
	visit func(node ast.Node, owner string, caseLabel string),
) {
	var stack []ast.Node
	ast.Inspect(file, func(n ast.Node) bool {
		if n == nil {
			if len(stack) > 0 {
				stack = stack[:len(stack)-1]
			}
			return false
		}
		if _, isImport := n.(*ast.ImportSpec); isImport {
			return false
		}
		owner, caseLabel := neutralityContext(stack, n)
		visit(n, owner, caseLabel)
		stack = append(stack, n)
		return true
	})
}

func neutralityContext(ancestors []ast.Node, current ast.Node) (string, string) {
	owner := ""
	caseLabel := ""
	for i, ancestor := range ancestors {
		switch node := ancestor.(type) {
		case *ast.FuncDecl:
			owner = node.Name.Name
		case *ast.ValueSpec:
			if owner == "" && len(node.Names) == 1 {
				owner = node.Names[0].Name
			}
		case *ast.CaseClause:
			// Restrict caseLabel strictly to a string literal returned directly by a
			// top-level return statement inside the case body.
			if i+1 != len(ancestors)-1 {
				continue
			}
			retStmt, ok := ancestors[i+1].(*ast.ReturnStmt)
			if !ok {
				continue
			}
			directBodyReturn := false
			for _, stmt := range node.Body {
				if stmt == retStmt {
					directBodyReturn = true
					break
				}
			}
			if !directBodyReturn {
				continue
			}
			directReturnExpr := false
			for _, result := range retStmt.Results {
				if result == current {
					directReturnExpr = true
					break
				}
			}
			if directReturnExpr && len(node.List) == 1 {
				if lit, ok := node.List[0].(*ast.BasicLit); ok && lit.Kind == token.STRING {
					if unquoted, err := strconv.Unquote(lit.Value); err == nil {
						caseLabel = unquoted
					}
				}
			}
		}
	}
	return owner, caseLabel
}

func matchNeutralityException(
	exceptions []neutralityLiteralException,
	file, owner, caseLabel, value string,
) bool {
	for i := range exceptions {
		rule := &exceptions[i]
		if rule.file != file || rule.owner != owner {
			continue
		}
		if rule.caseLabel != "" {
			if caseLabel == rule.caseLabel {
				rule.hits++
				return true
			}
			continue
		}
		if rule.exactValue == value {
			rule.hits++
			return true
		}
	}
	return false
}

func unwrapNeutralityParens(expr ast.Expr) ast.Expr {
	for {
		paren, ok := expr.(*ast.ParenExpr)
		if !ok {
			return expr
		}
		expr = paren.X
	}
}

func resolvePositiveIntConst(
	expr ast.Expr,
	pkgDir string,
	pkgConsts map[string]map[string]ast.Expr,
	visited map[string]bool,
) (int64, bool) {
	switch node := unwrapNeutralityParens(expr).(type) {
	case *ast.BasicLit:
		if node.Kind != token.INT {
			return 0, false
		}
		n, err := strconv.ParseInt(node.Value, 0, 64)
		if err != nil || n < 1 {
			return 0, false
		}
		return n, true
	case *ast.Ident:
		consts := pkgConsts[pkgDir]
		if consts == nil {
			return 0, false
		}
		target, ok := consts[node.Name]
		if !ok {
			return 0, false
		}
		if visited == nil {
			visited = make(map[string]bool)
		}
		if visited[node.Name] {
			return 0, false
		}
		visited[node.Name] = true
		defer delete(visited, node.Name)
		return resolvePositiveIntConst(target, pkgDir, pkgConsts, visited)
	default:
		return 0, false
	}
}

func exactPositiveLenCollectionComparison(
	expr *ast.BinaryExpr,
	pkgDir string,
	pkgConsts map[string]map[string]ast.Expr,
) (string, int64, bool) {
	if expr.Op != token.EQL && expr.Op != token.NEQ {
		return "", 0, false
	}
	left := unwrapNeutralityParens(expr.X)
	right := unwrapNeutralityParens(expr.Y)
	var call *ast.CallExpr
	var countExpr ast.Expr
	if c, ok := left.(*ast.CallExpr); ok {
		call = c
		countExpr = right
	} else if c, ok := right.(*ast.CallExpr); ok {
		call = c
		countExpr = left
	}
	if call == nil || countExpr == nil {
		return "", 0, false
	}
	n, ok := resolvePositiveIntConst(countExpr, pkgDir, pkgConsts, nil)
	if !ok {
		return "", 0, false
	}
	fn, ok := unwrapNeutralityParens(call.Fun).(*ast.Ident)
	if !ok || fn.Name != "len" || len(call.Args) != 1 {
		return "", 0, false
	}
	argName := ""
	switch arg := unwrapNeutralityParens(call.Args[0]).(type) {
	case *ast.Ident:
		argName = arg.Name
	case *ast.SelectorExpr:
		argName = arg.Sel.Name
	case *ast.CallExpr:
		if subFn, ok := unwrapNeutralityParens(arg.Fun).(*ast.SelectorExpr); ok {
			argName = subFn.Sel.Name
		} else if subIdent, ok := unwrapNeutralityParens(arg.Fun).(*ast.Ident); ok {
			argName = subIdent.Name
		}
	}
	if argName == "" {
		return "", 0, false
	}
	return argName, n, true
}

func TestProductionProviderNeutralityAbsenceGuard(t *testing.T) {
	t.Parallel()
	fset := token.NewFileSet()
	files, pkgConsts := loadNeutralityProductionFiles(t, fset)

	exceptions := []neutralityLiteralException{
		{file: "cmd/w8ro/setup_cli.go", owner: "setupSingleTargetSubject", exactValue: "Google", wantCount: 2},
		{file: "cmd/w8ro/setup_cli.go", owner: "setupSingleTargetSubject", exactValue: "Google ", wantCount: 1},
		{file: "internal/app/app.go", owner: "CommandHelp", caseLabel: "account", wantCount: 1},
		{file: "internal/app/app.go", owner: "CommandHelp", caseLabel: "account add", wantCount: 1},
		{file: "internal/app/execution_observation.go", owner: "ExecutionObservationPersonalPostFinish", exactValue: "personal_post_finish", wantCount: 1},
		{file: "internal/tui/quota.go", owner: "quotaPresentation", exactValue: "No Personal quota data is available.", wantCount: 1},
	}

	boundCalls := 0
	catalogImports := 0
	for _, pf := range files {
		inCmd := strings.HasPrefix(pf.relPath, "cmd/w8ro/")
		for _, imp := range pf.node.Imports {
			path, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(path, "/internal/providers/") {
				t.Errorf("%s: forbidden concrete provider import %q", pf.relPath, path)
			}
			if inCmd && strings.HasSuffix(path, "/internal/providers") {
				catalogImports++
			}
		}
		walkNeutralityFile(pf.node, func(n ast.Node, owner, caseLabel string) {
			switch node := n.(type) {
			case *ast.BasicLit:
				if node.Kind != token.STRING {
					return
				}
				value, err := strconv.Unquote(node.Value)
				if err != nil {
					t.Fatal(err)
				}
				lower := strings.ToLower(value)
				if strings.Contains(lower, "google") ||
					strings.Contains(lower, "personal") ||
					strings.Contains(lower, "antigravity") {
					if !matchNeutralityException(exceptions, pf.relPath, owner, caseLabel, value) {
						t.Errorf("%s: forbidden provider/kind literal %q in %s at %v", pf.relPath, value, owner, fset.Position(node.Pos()))
					}
				}
			case *ast.CallExpr:
				if ident, ok := unwrapNeutralityParens(node.Fun).(*ast.Ident); ok && ident.Name == "boundProviderProfiles" {
					boundCalls++
					if pf.relPath != "cmd/w8ro/provider_composition.go" {
						t.Errorf("%s: binder call outside the single opaque seam", pf.relPath)
					}
				}
			case *ast.BinaryExpr:
				argName, count, ok := exactPositiveLenCollectionComparison(node, pf.pkgDir, pkgConsts)
				if !ok {
					return
				}
				low := strings.ToLower(argName)
				if strings.Contains(low, "provider") ||
					strings.Contains(low, "descriptor") ||
					strings.Contains(low, "registration") ||
					strings.Contains(low, "assembl") ||
					strings.Contains(low, "spec") {
					t.Errorf("%s: forbidden provider collection exact-%d assumption on %q at %v", pf.relPath, count, argName, fset.Position(node.Pos()))
				}
			}
		})
	}
	if catalogImports == 0 || boundCalls != 1 {
		t.Fatalf("catalog imports=%d binder calls=%d; want catalog use and exactly one binder call", catalogImports, boundCalls)
	}
	for _, rule := range exceptions {
		if rule.hits != rule.wantCount {
			t.Errorf("provider neutrality exception (%s %s case=%q val=%q): hits=%d, want %d", rule.file, rule.owner, rule.caseLabel, rule.exactValue, rule.hits, rule.wantCount)
		}
	}
}

func TestProviderAssemblyMalformedResultsFailWithCompositionErrors(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name   string
		result func(*int) []providers.Assembly
	}{
		{"missing", func(*int) []providers.Assembly { return nil }},
		{"nil-dispose", func(*int) []providers.Assembly { return []providers.Assembly{{}} }},
		{"extra", func(calls *int) []providers.Assembly {
			return []providers.Assembly{{Dispose: func() { *calls++ }}, {Dispose: func() { *calls++ }}}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			profiles := gatewayHarnessProfiles(t)
			defer profiles.Dispose()
			calls := 0
			factory := func(context.Context, providers.AssemblyInputs) ([]providers.Assembly, error) {
				return test.result(&calls), nil
			}
			gateway, err := composeGatewayServe(gatewayCompositionInput{
				ctx: context.Background(), home: t.TempDir(), profiles: profiles, roundTripper: http.DefaultTransport,
				entropy: strings.NewReader(strings.Repeat("S", 256)), clock: time.Now,
				serverFactory: productionGatewayServerFactory,
				startupGate:   func(context.Context) error { return nil }, clientPresentationFactory: factory,
			})
			if gateway != nil || !errors.Is(err, errGatewayComposition) {
				t.Fatal("malformed assembly did not return the typed gateway composition failure")
			}
			quota, err := composeQuotaRefresh(quotaRefreshCompositionInput{
				ctx: context.Background(), home: t.TempDir(), profiles: profiles, roundTripper: http.DefaultTransport,
				entropy: strings.NewReader(strings.Repeat("S", 256)), clock: time.Now, jobTimeout: compositionTestJobTimeout,
				clientPresentationLoad: factory,
			})
			if quota != nil || !errors.Is(err, errQuotaComposition) {
				t.Fatal("malformed assembly did not return the typed quota composition failure")
			}
			want := 0
			if test.name == "extra" {
				want = 4
			}
			if calls != want {
				t.Fatal("malformed assembly did not clean every transferred resource")
			}
		})
	}
}

// Compile the actual validation function against a fixture catalog containing
// two providers and only one profile spec. No production catalog seam is needed.
func TestProviderAssemblyCountIncludesProfilelessCatalogProvider(t *testing.T) {
	t.Parallel()
	fset := token.NewFileSet()
	source, err := parser.ParseFile(fset, "provider_composition.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var validation *ast.FuncDecl
	for _, declaration := range source.Decls {
		if function, ok := declaration.(*ast.FuncDecl); ok && function.Name.Name == "validProviderAssemblies" {
			validation = function
		}
	}
	if validation == nil {
		t.Fatal("production assembly validation is missing")
	}
	var fixture bytes.Buffer
	fixture.WriteString("package main\nimport \"fixture.invalid/providerassembly/providers\"\n")
	if err := printer.Fprint(&fixture, fset, validation); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "providers"), 0o700); err != nil {
		t.Fatal(err)
	}
	files := map[string][]byte{
		"go.mod":        []byte("module fixture.invalid/providerassembly\n\ngo 1.26.0\n"),
		"validation.go": fixture.Bytes(),
		"providers/catalog.go": []byte(`package providers
type Assembly struct { Dispose func() }
type Registration struct{}
func Registrations() ([]Registration, error) { return []Registration{{}, {}}, nil }
func Specs() []struct{} { return []struct{}{{}} }
`),
		"validation_test.go": []byte(`package main
import (
 "testing"
 "fixture.invalid/providerassembly/providers"
)
func TestProfilelessProvider(t *testing.T) {
	t.Parallel()
 registrations, err := providers.Registrations()
 if err != nil || len(registrations) != 2 || len(providers.Specs()) != 1 {
  t.Fatal("fixture must include one profileless catalog provider")
 }
 dispose := func() {}
 for _, test := range []struct { assemblies []providers.Assembly; valid bool }{
  {[]providers.Assembly{{Dispose:dispose}, {Dispose:dispose}}, true},
  {[]providers.Assembly{{Dispose:dispose}}, false},
  {[]providers.Assembly{{Dispose:dispose}, {Dispose:dispose}, {Dispose:dispose}}, false},
  {[]providers.Assembly{{Dispose:dispose}, {}}, false},
 } {
  if validProviderAssemblies(test.assemblies) != test.valid {
   t.Fatal("assembly count must follow the provider catalog, including its profileless entry")
  }
 }
}
`),
	}
	for path, content := range files {
		if err := os.WriteFile(filepath.Join(root, path), content, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	command := exec.Command(filepath.Join(runtime.GOROOT(), "bin", "go"), "test", "-count=1", "./...") //nolint:staticcheck // The harness executes the pinned build toolchain in place, before any binary relocation.
	command.Dir = root
	command.Env = append(os.Environ(), "GOTOOLCHAIN=local", "GOPROXY=off", "GOSUMDB=off", "GOWORK=off")
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("profileless fixture catalog failed: %v\n%s", err, output)
	}
}

func profilesFromSentinelValues(t testing.TB, values map[string][]byte) *providers.BoundProfiles {
	t.Helper()
	spec := providers.Specs()[0]
	table := providers.EncodedProfile{Provider: spec.Provider, ProfileID: spec.ProfileID, ProfileVersion: spec.ProfileVersion}
	for _, required := range spec.Values {
		value := values[required.Name]
		mask, cipher := make([]byte, len(value)), make([]byte, len(value))
		for i := range value {
			mask[i] = 0xa7
			cipher[i] = value[i] ^ mask[i]
		}
		table.Values = append(table.Values, providers.EncodedProfileValue{Name: required.Name, Mask: mask, Cipher: cipher})
	}
	profiles, present := providers.ResolveProfiles([]providers.EncodedProfile{table})
	if !present || profiles.Validate() != nil {
		t.Fatal("sentinel fixture profile rejected")
	}
	return profiles
}

type compositionObservationExecutor struct {
	snapshot app.ExecutionObservationSnapshot
	calls    int
}

func (executor *compositionObservationExecutor) Execute(
	context.Context,
	accounts.Account,
	app.ExecutionRequest,
	app.ExecutionEventConsumer,
) app.ExecutionFailure {
	executor.calls++
	return app.NoExecutionFailure()
}

func (executor *compositionObservationExecutor) ExecutionObservations() app.ExecutionObservationSnapshot {
	return executor.snapshot
}

func compositionObservationCounts() []app.ExecutionObservationCount {
	return []app.ExecutionObservationCount{
		{
			Kind: app.ExecutionObservationPersonalPostFinish, Fact: app.ExecutionObservationResponses,
			Stage: app.ExecutionObservationObserved, Count: 1,
		},
		{
			Kind: app.ExecutionObservationContinuationDecision, Fact: app.ExecutionObservationFallbackSignature,
			Stage: app.ExecutionObservationTolerated, Count: 1,
		},
	}
}

func TestAssembledProviderExecutorAggregatesObservations(t *testing.T) {
	t.Parallel()
	providerA, _ := accounts.ParseProviderID("provider-a")
	providerB, _ := accounts.ParseProviderID("provider-b")
	firstCounts := compositionObservationCounts()
	firstCounts[0].Count = 2
	secondCounts := compositionObservationCounts()
	secondCounts[0].Count = 3
	secondCounts[1].Fact = app.ExecutionObservationSyntheticUpstreamID
	executor := assembledProviderExecutor{registrations: []app.ProviderRegistration{
		{ProviderID: providerA, Executor: &compositionObservationExecutor{snapshot: app.ExecutionObservationSnapshot{
			SchemaVersion: app.ExecutionObservationSchemaVersion, Counts: firstCounts,
		}}},
		{ProviderID: providerB, Executor: &compositionObservationExecutor{snapshot: app.ExecutionObservationSnapshot{
			SchemaVersion: app.ExecutionObservationSchemaVersion, Counts: secondCounts,
		}}},
	}}
	snapshot := executor.ExecutionObservations()
	if err := snapshot.Validate(); err != nil {
		t.Fatalf("aggregated observations invalid: %v", err)
	}
	if len(snapshot.Counts) != 3 {
		t.Fatalf("aggregated counts = %+v, want three tuples", snapshot.Counts)
	}
	if snapshot.Counts[0].Fact != app.ExecutionObservationFallbackSignature ||
		snapshot.Counts[1].Fact != app.ExecutionObservationSyntheticUpstreamID {
		t.Fatalf("continuation tuples were not preserved: %+v", snapshot.Counts)
	}
	if snapshot.Counts[2].Fact != app.ExecutionObservationResponses || snapshot.Counts[2].Count != 5 {
		t.Fatalf("duplicate tuple was not saturating-summed: %+v", snapshot.Counts[2])
	}
}

func TestAssembledProviderExecutorFailsClosedOnInvalidSnapshot(t *testing.T) {
	t.Parallel()
	provider, _ := accounts.ParseProviderID("provider-a")
	invalid := app.ExecutionObservationSnapshot{
		SchemaVersion: app.ExecutionObservationSchemaVersion - 1,
		Counts:        compositionObservationCounts(),
	}
	executor := assembledProviderExecutor{registrations: []app.ProviderRegistration{
		{ProviderID: provider, Executor: &compositionObservationExecutor{snapshot: invalid}},
	}}
	if err := executor.ExecutionObservations().Validate(); err == nil {
		t.Fatal("invalid provider snapshot was not propagated fail-closed")
	}
}

func TestAssembledProviderExecutorSaturatesAggregation(t *testing.T) {
	t.Parallel()
	providerA, _ := accounts.ParseProviderID("provider-a")
	providerB, _ := accounts.ParseProviderID("provider-b")
	first := compositionObservationCounts()
	first[0].Count = math.MaxUint64 - 1
	second := compositionObservationCounts()
	second[0].Count = 2
	executor := assembledProviderExecutor{registrations: []app.ProviderRegistration{
		{ProviderID: providerA, Executor: &compositionObservationExecutor{snapshot: app.ExecutionObservationSnapshot{
			SchemaVersion: app.ExecutionObservationSchemaVersion, Counts: first,
		}}},
		{ProviderID: providerB, Executor: &compositionObservationExecutor{snapshot: app.ExecutionObservationSnapshot{
			SchemaVersion: app.ExecutionObservationSchemaVersion, Counts: second,
		}}},
	}}
	snapshot := executor.ExecutionObservations()
	if err := snapshot.Validate(); err != nil {
		t.Fatalf("saturated observations invalid: %v", err)
	}
	for _, count := range snapshot.Counts {
		if count.Fact == app.ExecutionObservationResponses && count.Count != math.MaxUint64 {
			t.Fatalf("aggregation did not saturate: %+v", count)
		}
	}
}

func TestBuildHasBoundProfilesAndUnboundCompositionErrorContract(t *testing.T) {
	t.Parallel()
	if buildHasBoundProfiles() {
		t.Fatal("tracked unbound build reported bound profiles")
	}
	for _, sentinel := range []error{
		errGatewayComposition,
		errModelsComposition,
		errQuotaComposition,
		errSetupComposition,
	} {
		wrapped := unboundCompositionError{sentinel: sentinel}
		if wrapped.Error() != sentinel.Error() {
			t.Fatalf("wrapped Error() = %q, want %q", wrapped.Error(), sentinel.Error())
		}
		if !errors.Is(wrapped, sentinel) {
			t.Fatalf("errors.Is(wrapped, %v) = false", sentinel)
		}
		if !isBuildProfilesUnbound(wrapped) {
			t.Fatalf("isBuildProfilesUnbound(%v) = false", wrapped)
		}
		if isBuildProfilesUnbound(sentinel) {
			t.Fatalf("isBuildProfilesUnbound(bare %v) = true", sentinel)
		}
	}
	nilSentinel := unboundCompositionError{}
	if nilSentinel.Error() != "" {
		t.Fatal("nil sentinel Error() must be empty")
	}
	unwrapped := nilSentinel.Unwrap()
	if len(unwrapped) != 1 || unwrapped[0] == nil {
		t.Fatalf("nil sentinel Unwrap() = %#v, want single non-nil buildProfilesUnboundError", unwrapped)
	}
	if !isBuildProfilesUnbound(nilSentinel) {
		t.Fatal("isBuildProfilesUnbound(unboundCompositionError{}) = false, want true")
	}
}
