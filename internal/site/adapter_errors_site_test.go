package site

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"

	"trace.invalid/trace/internal/testutil"
)

// Every error a site adapter builds must name its site: Error() no longer
// guesses one, and SiteOf drives login routing and per-site round stops.
func TestAdapterSiteErrorsAlwaysCarrySite(t *testing.T) {
	t.Parallel()
	fset := token.NewFileSet()
	checked := 0
	err := filepath.WalkDir(".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		// Files directly in this directory are the shared dispatcher, whose
		// errors belong to no site; adapters live in subdirectories.
		if d.IsDir() || filepath.Dir(path) == "." || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return err
		}
		ast.Inspect(f, func(n ast.Node) bool {
			lit, ok := n.(*ast.CompositeLit)
			if !ok || !isSiteErrorType(lit.Type) {
				return true
			}
			checked++
			for _, elt := range lit.Elts {
				kv, ok := elt.(*ast.KeyValueExpr)
				if !ok {
					continue
				}
				if key, ok := kv.Key.(*ast.Ident); ok && key.Name == "Site" {
					if v, ok := kv.Value.(*ast.BasicLit); ok && v.Value == `""` {
						break
					}
					return true
				}
			}
			t.Errorf("%s: site error without Site", fset.Position(lit.Pos()))
			return true
		})
		return nil
	})
	testutil.NoError(t, err)
	if checked == 0 {
		t.Fatal("found no adapter site errors to check")
	}
}

func isSiteErrorType(expr ast.Expr) bool {
	switch typ := expr.(type) {
	case *ast.SelectorExpr:
		pkg, ok := typ.X.(*ast.Ident)
		return ok && pkg.Name == "site" && typ.Sel.Name == "Error"
	case *ast.Ident:
		return typ.Name == "SiteError"
	}
	return false
}
