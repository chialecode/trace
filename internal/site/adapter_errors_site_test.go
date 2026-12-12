package site

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Every error a site adapter builds must name its site: Error() no longer
// guesses one, and SiteOf drives login routing and per-site round stops.
func TestAdapterSiteErrorsAlwaysCarrySite(t *testing.T) {
	t.Parallel()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	checked := 0
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		files, err := filepath.Glob(filepath.Join(entry.Name(), "*.go"))
		if err != nil {
			t.Fatal(err)
		}
		for _, path := range files {
			if strings.HasSuffix(path, "_test.go") {
				continue
			}
			f, err := parser.ParseFile(fset, path, nil, 0)
			if err != nil {
				t.Fatal(err)
			}
			ast.Inspect(f, func(n ast.Node) bool {
				lit, ok := n.(*ast.CompositeLit)
				if !ok || !isSiteErrorType(lit.Type) {
					return true
				}
				checked++
				for _, elt := range lit.Elts {
					if kv, ok := elt.(*ast.KeyValueExpr); ok {
						if key, ok := kv.Key.(*ast.Ident); ok && key.Name == "Site" {
							return true
						}
					}
				}
				t.Errorf("%s: site error without Site", fset.Position(lit.Pos()))
				return true
			})
		}
	}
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
