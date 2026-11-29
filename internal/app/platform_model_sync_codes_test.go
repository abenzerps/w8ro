package app

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"sort"
	"strconv"
	"testing"
	"time"
)

func declaredAdapterModelSyncCodes(t *testing.T, adapter string) []PlatformErrorCode {
	t.Helper()
	switch adapter {
	case "hermes":
		path := filepath.Join("..", "platforms", "hermes", "types.go")
		file, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		constants := map[string]string{}
		for _, decl := range file.Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok || gen.Tok != token.CONST {
				continue
			}
			for _, spec := range gen.Specs {
				vs, ok := spec.(*ast.ValueSpec)
				if !ok || len(vs.Names) != 1 || len(vs.Values) != 1 {
					continue
				}
				lit, ok := vs.Values[0].(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					continue
				}
				val, err := strconv.Unquote(lit.Value)
				if err != nil {
					t.Fatal(err)
				}
				constants[vs.Names[0].Name] = val
			}
		}
		var codes []PlatformErrorCode
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Name.Name != "modelSyncErrorCodes" {
				continue
			}
			ast.Inspect(fn.Body, func(node ast.Node) bool {
				comp, ok := node.(*ast.CompositeLit)
				if !ok {
					return true
				}
				for _, elt := range comp.Elts {
					call, ok := elt.(*ast.CallExpr)
					if !ok || len(call.Args) != 1 {
						continue
					}
					ident, ok := call.Args[0].(*ast.Ident)
					if !ok {
						continue
					}
					value, exists := constants[ident.Name]
					if !exists {
						t.Fatalf("unresolved hermes constant %s", ident.Name)
					}
					codes = append(codes, PlatformErrorCode(value))
				}
				return false
			})
		}
		return codes
	case "openclaw", "opencode":
		path := filepath.Join("..", "platforms", adapter, "port.go")
		file, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		var codes []PlatformErrorCode
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Name.Name != "platformDescriptor" {
				continue
			}
			ast.Inspect(fn.Body, func(node ast.Node) bool {
				kv, ok := node.(*ast.KeyValueExpr)
				if !ok {
					return true
				}
				key, ok := kv.Key.(*ast.Ident)
				if !ok || key.Name != "ModelSyncErrorCodes" {
					return true
				}
				comp, ok := kv.Value.(*ast.CompositeLit)
				if !ok {
					return true
				}
				for _, elt := range comp.Elts {
					lit, ok := elt.(*ast.BasicLit)
					if !ok || lit.Kind != token.STRING {
						continue
					}
					value, err := strconv.Unquote(lit.Value)
					if err != nil {
						t.Fatal(err)
					}
					codes = append(codes, PlatformErrorCode(value))
				}
				return false
			})
		}
		return codes
	default:
		t.Fatalf("unknown adapter %s", adapter)
		return nil
	}
}

func adapterAllowlistForTest(t *testing.T, adapter string) PlatformSyncCodeAllowlist {
	t.Helper()
	descriptor := platformDescriptorFixture()
	descriptor.ID = adapter
	descriptor.Capabilities = append(descriptor.Capabilities, PlatformCapabilityStaticModelList)
	descriptor.ModelSyncErrorCodes = declaredAdapterModelSyncCodes(t, adapter)
	allowlist, err := NewPlatformSyncCodeAllowlist(descriptor)
	if err != nil {
		t.Fatalf("allowlist for %s failed: %v", adapter, err)
	}
	return allowlist
}

func TestAutomaticModelSyncPreservesAdapterErrorCodes(t *testing.T) {
	// OpenClaw runtime publication is skipped during synchronization. Hermes
	// can report partial mutation after the first file of a dual commit lands.
	allowlists := map[string]PlatformSyncCodeAllowlist{
		"hermes":   adapterAllowlistForTest(t, "hermes"),
		"openclaw": adapterAllowlistForTest(t, "openclaw"),
		"opencode": adapterAllowlistForTest(t, "opencode"),
	}
	expectedByPlatform := map[string]map[string]bool{
		"hermes": {
			"hermes_inspect_unavailable": true, "hermes_inspect_invalid": true, "hermes_inspect_too_large": true, "hermes_inspect_unsupported": true,
			"hermes_directory_unsafe": true, "hermes_home_unsafe": true, "hermes_apply_stale": true, "hermes_apply_unavailable": true,
			"hermes_apply_unsupported": true, "hermes_apply_uncertain": true, "hermes_apply_verification_failed": true, "hermes_apply_partial_mutation": true,
		},
		"openclaw": {
			"openclaw_inspect_unavailable": true, "openclaw_inspect_invalid": true, "openclaw_inspect_too_large": true,
			"openclaw_cli_unavailable": true, "openclaw_directory_unsafe": true,
		},
		"opencode": {
			"opencode_inspect_unavailable": true, "opencode_inspect_invalid": true, "opencode_inspect_too_large": true,
		},
	}
	for _, source := range []struct{ adapter, file string }{
		{"openclaw", "model_sync.go"}, {"openclaw", "apply.go"},
		{"opencode", "model_sync.go"}, {"opencode", "apply.go"}, {"opencode", "filesystem.go"},
	} {
		path := filepath.Join("..", "platforms", source.adapter, source.file)
		file, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(file, func(node ast.Node) bool {
			call, ok := node.(*ast.CallExpr)
			if !ok || len(call.Args) == 0 {
				return true
			}
			name, ok := call.Fun.(*ast.Ident)
			if !ok || name.Name != "failure" && name.Name != "configReadError" {
				return true
			}
			literal, ok := call.Args[0].(*ast.BasicLit)
			if !ok || literal.Kind != token.STRING {
				return true
			}
			code, err := strconv.Unquote(literal.Value)
			if err != nil {
				t.Fatal(err)
			}
			if source.adapter == "openclaw" && source.file == "apply.go" && code == "openclaw_apply_partial_mutation" {
				return true
			}
			expectedByPlatform[source.adapter][code] = true
			return true
		})
	}
	if !expectedByPlatform["openclaw"]["openclaw_apply_verification_failed"] {
		t.Fatal("source coverage lost openclaw_apply_verification_failed")
	}
	if !expectedByPlatform["opencode"]["opencode_apply_verification_failed"] {
		t.Fatal("source coverage lost opencode_apply_verification_failed")
	}

	now := time.Date(2026, 11, 14, 5, 0, 0, 0, time.UTC)
	for _, coreCode := range []PlatformErrorCode{
		PlatformCodeModelSyncUnavailable, PlatformCodeRegistryInvalid, PlatformCodeUnavailable, PlatformCodeInspectionInvalid,
	} {
		t.Run("core/"+string(coreCode), func(t *testing.T) {
			failure, err := NewPlatformError(coreCode, nil)
			if err != nil {
				t.Fatal(err)
			}
			got := NewPlatformModelSyncStatus(PlatformModelListUnavailable, failure, now, PlatformSyncCodeAllowlist{})
			if got.Validate() != nil || got.Result != "failed" || got.Code != coreCode {
				t.Fatalf("core code masked: got=%+v want=%s", got, coreCode)
			}
		})
	}

	for _, platformID := range []string{"hermes", "openclaw", "opencode"} {
		ordered := make([]string, 0, len(expectedByPlatform[platformID]))
		for code := range expectedByPlatform[platformID] {
			ordered = append(ordered, code)
		}
		sort.Strings(ordered)
		for _, code := range ordered {
			t.Run(platformID+"/"+code, func(t *testing.T) {
				failure, err := NewPlatformError(PlatformErrorCode(code), nil)
				if err != nil {
					t.Fatal(err)
				}
				got := NewPlatformModelSyncStatus(PlatformModelListUnavailable, failure, now, allowlists[platformID])
				if got.ValidateForPlatform(platformID, allowlists[platformID]) != nil || got.Result != "failed" || got.Code != PlatformErrorCode(code) {
					t.Fatalf("adapter code masked: got=%+v want=%s", got, code)
				}
				// Another platform's allowlist must mask and reject this code.
				for otherID, otherAllowlist := range allowlists {
					if otherID == platformID {
						continue
					}
					masked := NewPlatformModelSyncStatus(PlatformModelListUnavailable, failure, now, otherAllowlist)
					if masked.Code != PlatformCodeModelSyncUnavailable {
						t.Fatalf("%s allowlist accepted foreign code %s from %s", otherID, code, platformID)
					}
					if got.ValidateForPlatform(otherID, otherAllowlist) == nil {
						t.Fatalf("ValidateForPlatform(%s) accepted foreign code %s", otherID, code)
					}
				}
			})
		}
	}
}

func TestAutomaticModelSyncDoesNotExposeOtherHermesCodes(t *testing.T) {
	allowlist := adapterAllowlistForTest(t, "hermes")
	for _, code := range []PlatformErrorCode{
		"hermes_plan_invalid", "hermes_apply_invalid", "hermes_home_missing", "hermes_unknown",
	} {
		t.Run(string(code), func(t *testing.T) {
			failure, err := NewPlatformError(code, nil)
			if err != nil {
				t.Fatal(err)
			}
			got := NewPlatformModelSyncStatus(PlatformModelListUnavailable, failure, time.Date(2026, 11, 14, 5, 0, 0, 0, time.UTC), allowlist)
			if got.ValidateForPlatform("hermes", allowlist) != nil || got.Result != "failed" || got.Code != PlatformCodeModelSyncUnavailable {
				t.Fatalf("unexpected status %+v", got)
			}
			got.Code = code
			if got.ValidateForPlatform("hermes", allowlist) == nil {
				t.Fatalf("accepted unlisted code %s", code)
			}
		})
	}
}
