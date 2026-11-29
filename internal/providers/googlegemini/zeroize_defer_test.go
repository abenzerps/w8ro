package googlegemini

import (
	"bytes"
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/abenzerps/w8ro/internal/app"
)

func allBytesZero(buf []byte) bool {
	for _, b := range buf {
		if b != 0 {
			return false
		}
	}
	return true
}

func TestParseSSEExecutionZeroizesGrownBufferOnEarlyErrorAndCancel(t *testing.T) {
	t.Run("early_consumer_error_zeroizes_grown_event_buffer", func(t *testing.T) {
		payload := bytes.Repeat([]byte("A"), 8192)
		stream := bytes.NewReader(append(append([]byte("data: "), payload...), '\n', '\n'))
		var retained []byte
		stopErr := errors.New("stop_early_sentinel")

		err := parseSSEExecution(t.Context(), stream, func(data []byte) error {
			if len(data) != len(payload) || cap(data) <= 4096 {
				t.Fatalf("expected grown event buffer (>4096B), got len=%d cap=%d", len(data), cap(data))
			}
			retained = data[:cap(data)]
			return stopErr
		})
		if !errors.Is(err, stopErr) {
			t.Fatalf("parseSSEExecution err = %v, want %v", err, stopErr)
		}
		if len(retained) <= 4096 {
			t.Fatalf("retained backing slice too small: %d", len(retained))
		}
		if !allBytesZero(retained) {
			t.Fatal("grown SSE event buffer was not zeroed on early consumer error")
		}
	})

	t.Run("mid_event_cancellation_zeroizes_grown_event_buffer", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		first := append(append([]byte("data: "), bytes.Repeat([]byte("X"), 8192)...), '\n', '\n')
		secondPartial := append(append([]byte("data: "), bytes.Repeat([]byte("Y"), 5000)...), '\n')
		reader := &cancelAfterChunkReader{
			chunks: [][]byte{first, secondPartial},
			cancel: cancel,
		}
		var retained []byte
		err := parseSSEExecution(ctx, reader, func(data []byte) error {
			if cap(data) <= 4096 {
				t.Fatalf("expected grown buffer (>4096B), got cap=%d", cap(data))
			}
			retained = data[:cap(data)]
			return nil
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("parseSSEExecution err = %v, want context.Canceled", err)
		}
		if len(retained) <= 4096 {
			t.Fatalf("retained backing slice too small: %d", len(retained))
		}
		if !allBytesZero(retained) {
			t.Fatal("grown SSE event buffer was not zeroed after mid-event cancellation")
		}
	})
}

type cancelAfterChunkReader struct {
	chunks [][]byte
	index  int
	cancel context.CancelFunc
}

func (r *cancelAfterChunkReader) Read(p []byte) (int, error) {
	if r.index >= len(r.chunks) {
		r.cancel()
		return 0, io.EOF
	}
	chunk := r.chunks[r.index]
	n := copy(p, chunk)
	if n == len(chunk) {
		r.index++
	} else {
		r.chunks[r.index] = chunk[n:]
	}
	return n, nil
}

func TestDeferredZeroizeParsersPreserveReturnedValues(t *testing.T) {
	token, err := parseTokenResponse([]byte(`{"access_token":"SENTINEL_ACCESS_TOKEN_VAL","refresh_token":"SENTINEL_REFRESH_TOKEN_VAL","token_type":"Bearer","expires_in":3600}`))
	if err != nil {
		t.Fatalf("parseTokenResponse valid error: %v", err)
	}
	defer token.Dispose()
	var gotAccess string
	if err := token.withAccessToken(func(raw []byte) error {
		gotAccess = string(raw)
		return nil
	}); err != nil || gotAccess != "SENTINEL_ACCESS_TOKEN_VAL" {
		t.Fatalf("token access after deferred clear = (%q, %v)", gotAccess, err)
	}
	gotRefresh, err := token.takeRefreshToken()
	defer clear(gotRefresh)
	if err != nil || string(gotRefresh) != "SENTINEL_REFRESH_TOKEN_VAL" {
		t.Fatalf("token refresh after deferred clear = (%q, %v)", string(gotRefresh), err)
	}
	if _, err := parseTokenResponse([]byte(`{"access_token":"SENTINEL_ACCESS_TOKEN_VAL","refresh_token":"SENTINEL_REFRESH_TOKEN_VAL","token_type":"Basic"}`)); err == nil {
		t.Fatal("parseTokenResponse accepted non-Bearer token_type")
	}

	userInfo, err := parseUserInfoResponse([]byte(`{"sub":"sentinel-sub-123","email":"sentinel@example.invalid","email_verified":true}`))
	if err != nil {
		t.Fatalf("parseUserInfoResponse valid error: %v", err)
	}
	if userInfo.Identity().String() != "sentinel-sub-123" || userInfo.DisplayLabel().String() != "sentinel@example.invalid" {
		t.Fatalf("userInfo corrupted after deferred clear: %q / %q", userInfo.Identity().String(), userInfo.DisplayLabel().String())
	}
	if _, err := parseUserInfoResponse([]byte(`{"sub":"sentinel-sub-123","email":"invalid-email"}`)); err == nil {
		t.Fatal("parseUserInfoResponse accepted invalid email")
	}

	refreshed, err := parseRefreshSuccess([]byte(`{"access_token":"SENTINEL_REFRESHED_ACCESS","refresh_token":"SENTINEL_ROTATED_REFRESH","token_type":"Bearer","expires_in":1800}`))
	if err != nil {
		t.Fatalf("parseRefreshSuccess valid error: %v", err)
	}
	defer refreshed.Dispose()
	if string(refreshed.accessToken) != "SENTINEL_REFRESHED_ACCESS" || !refreshed.refreshPresent || string(refreshed.refreshToken) != "SENTINEL_ROTATED_REFRESH" {
		t.Fatalf("parseRefreshSuccess corrupted returned tokens")
	}
	if _, err := parseRefreshSuccess([]byte(`{"access_token":"SENTINEL_REFRESHED_ACCESS","token_type":"MAC"}`)); err == nil {
		t.Fatal("parseRefreshSuccess accepted non-Bearer token_type")
	}

	left, err := app.NewEncodedCredential(1, []byte("SENTINEL_CRED_PAYLOAD"))
	if err != nil {
		t.Fatal(err)
	}
	right, err := app.NewEncodedCredential(1, []byte("SENTINEL_CRED_PAYLOAD"))
	if err != nil {
		t.Fatal(err)
	}
	other, err := app.NewEncodedCredential(1, []byte("SENTINEL_OTHER_PAYLOAD"))
	if err != nil {
		t.Fatal(err)
	}
	if !encodedEqual(t, left, right) || encodedEqual(t, left, other) {
		t.Fatal("encodedEqual result changed after closure-deferred clear")
	}
}

// TestDeferredClearDoesNotCaptureNilOrReassignedSliceInPackage statically guards
// every Go file in this package against defer clear(x) capturing a nil, len=0,
// or later-reassigned slice header.
func TestDeferredClearDoesNotCaptureNilOrReassignedSliceInPackage(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	requiredClosureFunctions := map[string]bool{
		"parseTokenResponse":    false,
		"parseUserInfoResponse": false,
		"parseRefreshSuccess":   false,
		"parseSSEExecution":     false,
		"encodedEqual":          false,
	}
	sseClearFullCap := false

	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".go" {
			continue
		}
		file, err := parser.ParseFile(fset, entry.Name(), nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", entry.Name(), err)
		}
		ast.Inspect(file, func(n ast.Node) bool {
			var body *ast.BlockStmt
			var funcName string
			switch fn := n.(type) {
			case *ast.FuncDecl:
				body = fn.Body
				funcName = fn.Name.Name
			case *ast.FuncLit:
				body = fn.Body
			default:
				return true
			}
			if body == nil {
				return true
			}
			if _, tracked := requiredClosureFunctions[funcName]; tracked {
				if hasDeferredClosureClear(body) {
					requiredClosureFunctions[funcName] = true
				}
				if funcName == "parseSSEExecution" && hasDeferredClosureClearCap(body, "event") {
					sseClearFullCap = true
				}
			}
			checkBlockDirectDeferClear(t, fset, body)
			return true
		})
	}
	for name, ok := range requiredClosureFunctions {
		if !ok {
			t.Fatalf("expected deferred closure clear(...) in %s", name)
		}
	}
	if !sseClearFullCap {
		t.Fatal("expected parseSSEExecution to zeroize event[:cap(event)] inside a deferred closure")
	}
}

func hasDeferredClosureClear(body *ast.BlockStmt) bool {
	found := false
	ast.Inspect(body, func(n ast.Node) bool {
		ds, ok := n.(*ast.DeferStmt)
		if !ok {
			return true
		}
		fl, ok := ds.Call.Fun.(*ast.FuncLit)
		if !ok {
			return true
		}
		ast.Inspect(fl.Body, func(inner ast.Node) bool {
			call, ok := inner.(*ast.CallExpr)
			if !ok {
				return true
			}
			if ident, ok := call.Fun.(*ast.Ident); ok && ident.Name == "clear" {
				found = true
			}
			return true
		})
		return true
	})
	return found
}

func hasDeferredClosureClearCap(body *ast.BlockStmt, name string) bool {
	found := false
	ast.Inspect(body, func(n ast.Node) bool {
		ds, ok := n.(*ast.DeferStmt)
		if !ok {
			return true
		}
		fl, ok := ds.Call.Fun.(*ast.FuncLit)
		if !ok {
			return true
		}
		ast.Inspect(fl.Body, func(inner ast.Node) bool {
			call, ok := inner.(*ast.CallExpr)
			if !ok || len(call.Args) != 1 {
				return true
			}
			ident, ok := call.Fun.(*ast.Ident)
			if !ok || ident.Name != "clear" {
				return true
			}
			sliceExpr, ok := call.Args[0].(*ast.SliceExpr)
			if !ok || sliceExpr.Low != nil || sliceExpr.High == nil {
				return true
			}
			xIdent, ok := sliceExpr.X.(*ast.Ident)
			if !ok || xIdent.Name != name {
				return true
			}
			capCall, ok := sliceExpr.High.(*ast.CallExpr)
			if !ok || len(capCall.Args) != 1 {
				return true
			}
			capFun, ok := capCall.Fun.(*ast.Ident)
			capArg, ok2 := capCall.Args[0].(*ast.Ident)
			if ok && ok2 && capFun.Name == "cap" && capArg.Name == name {
				found = true
			}
			return true
		})
		return true
	})
	return found
}

func checkBlockDirectDeferClear(t *testing.T, fset *token.FileSet, body *ast.BlockStmt) {
	t.Helper()
	nilOrEmptySlice := make(map[string]bool)
	deferredDirect := make(map[string]token.Pos)

	for _, stmt := range body.List {
		switch s := stmt.(type) {
		case *ast.DeclStmt:
			genDecl, ok := s.Decl.(*ast.GenDecl)
			if !ok || genDecl.Tok != token.VAR {
				continue
			}
			for _, spec := range genDecl.Specs {
				vs, ok := spec.(*ast.ValueSpec)
				if !ok {
					continue
				}
				if len(vs.Values) == 0 {
					for _, name := range vs.Names {
						nilOrEmptySlice[name.Name] = true
					}
				}
			}
		case *ast.AssignStmt:
			if s.Tok == token.DEFINE && len(s.Lhs) == 1 && len(s.Rhs) == 1 {
				if ident, ok := s.Lhs[0].(*ast.Ident); ok && isZeroLenMakeSlice(s.Rhs[0]) {
					nilOrEmptySlice[ident.Name] = true
				}
			}
			for _, rhs := range s.Rhs {
				inspectNestedAssignments(t, fset, rhs, nilOrEmptySlice, deferredDirect)
			}
			if s.Tok == token.ASSIGN {
				for _, lhs := range s.Lhs {
					if ident, ok := lhs.(*ast.Ident); ok {
						if pos, wasDeferred := deferredDirect[ident.Name]; wasDeferred {
							t.Errorf("%s: direct defer clear(%s) captured slice header before reassignment at %s", fset.Position(pos), ident.Name, fset.Position(s.Pos()))
						}
						delete(nilOrEmptySlice, ident.Name)
					}
				}
			}
		case *ast.DeferStmt:
			if ident, ok := s.Call.Fun.(*ast.Ident); ok && ident.Name == "clear" && len(s.Call.Args) == 1 {
				if arg, ok := s.Call.Args[0].(*ast.Ident); ok {
					if nilOrEmptySlice[arg.Name] {
						t.Errorf("%s: direct defer clear(%s) captures a nil or zero-length slice; wrap in a deferred closure", fset.Position(s.Pos()), arg.Name)
					}
					deferredDirect[arg.Name] = s.Pos()
				}
			}
		default:
			inspectNestedAssignments(t, fset, stmt, nilOrEmptySlice, deferredDirect)
		}
	}
}

func inspectNestedAssignments(
	t *testing.T,
	fset *token.FileSet,
	node ast.Node,
	nilOrEmptySlice map[string]bool,
	deferredDirect map[string]token.Pos,
) {
	t.Helper()
	if len(nilOrEmptySlice) == 0 && len(deferredDirect) == 0 {
		return
	}
	ast.Inspect(node, func(inner ast.Node) bool {
		assign, ok := inner.(*ast.AssignStmt)
		if !ok || assign.Tok != token.ASSIGN {
			return true
		}
		for _, lhs := range assign.Lhs {
			if ident, ok := lhs.(*ast.Ident); ok {
				if pos, wasDeferred := deferredDirect[ident.Name]; wasDeferred {
					t.Errorf("%s: direct defer clear(%s) captured slice header before nested reassignment at %s", fset.Position(pos), ident.Name, fset.Position(assign.Pos()))
				}
				delete(nilOrEmptySlice, ident.Name)
			}
		}
		return true
	})
}

func isZeroLenMakeSlice(expr ast.Expr) bool {
	call, ok := expr.(*ast.CallExpr)
	if !ok || len(call.Args) < 2 {
		return false
	}
	ident, ok := call.Fun.(*ast.Ident)
	if !ok || ident.Name != "make" {
		return false
	}
	if _, isSlice := call.Args[0].(*ast.ArrayType); !isSlice {
		return false
	}
	lit, ok := call.Args[1].(*ast.BasicLit)
	return ok && lit.Kind == token.INT && lit.Value == "0"
}
