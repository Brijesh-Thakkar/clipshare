package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
)

// TestNoSensitiveValuesReachLogCalls is a static guard for the project rule
// "never log clipboard contents, passwords or key material". It parses every
// non-test Go file and fails if a log.* call mentions an identifier that
// holds payload or secret bytes. len(x) is allowed (size is metadata).
//
// It is a tripwire, not a proof: it catches the obvious regressions
// (log.Printf("%s", item.Data))
// or the slog equivalents and forces a reviewer to think when it fires.
func TestNoSensitiveValuesReachLogCalls(t *testing.T) {
	sensitive := map[string]bool{
		"Data": true, "data": true, "plaintext": true, "ciphertext": true,
		"password": true, "pw": true, "key": true, "master": true,
		"msgKey": true, "beaconKey": true, "secret": true,
		"decryptedData": true, "encryptedData": true,
	}

	isLogCall := func(c *ast.CallExpr) bool {
		if id, ok := c.Fun.(*ast.Ident); ok && (id.Name == "fatalf" || id.Name == "fatalConfig") {
			return true
		}
		sel, ok := c.Fun.(*ast.SelectorExpr)
		if !ok {
			return false
		}
		id, ok := sel.X.(*ast.Ident)
		return ok && (id.Name == "log" || id.Name == "slog")
	}

	// containsSensitive reports the first sensitive identifier in n that is
	// not wrapped in len(...).
	var containsSensitive func(n ast.Node) string
	containsSensitive = func(n ast.Node) string {
		found := ""
		ast.Inspect(n, func(n ast.Node) bool {
			if found != "" {
				return false
			}
			switch x := n.(type) {
			case *ast.CallExpr:
				if id, ok := x.Fun.(*ast.Ident); ok && id.Name == "len" {
					return false // size only
				}
			case *ast.Ident:
				if sensitive[x.Name] {
					found = x.Name
				}
			case *ast.SelectorExpr:
				if sensitive[x.Sel.Name] {
					found = x.Sel.Name
				}
			}
			return true
		})
		return found
	}

	fset := token.NewFileSet()
	checked := 0

	for _, root := range []string{".", "../../pkg"} {
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return err
			}
			f, err := parser.ParseFile(fset, path, nil, 0)
			if err != nil {
				return err
			}
			ast.Inspect(f, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok || !isLogCall(call) {
					return true
				}
				checked++
				for _, arg := range call.Args {
					if name := containsSensitive(arg); name != "" {
						t.Errorf("%s: log call references sensitive identifier %q", fset.Position(call.Pos()), name)
					}
				}
				return true
			})
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}

	if checked < 10 {
		t.Fatalf("only %d log calls inspected; the scanner is probably broken", checked)
	}
}
