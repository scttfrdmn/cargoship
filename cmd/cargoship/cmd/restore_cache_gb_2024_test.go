package cmd

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestExtractorsAreMadeOnlyByTheirHelpers pins #2024's second note, the
// #2021 review's surviving mutant M14. A command whose restore is one call
// keeps no chunk cache (#2008), and that rests on one line at each of its
// four call sites. No behaviour test sees it, because within one call a
// cache changes memory, not the number of GETs. So this test reads the
// package's sources:
//   - only oneCallExtractor and shellExtractor name
//     manifest.NewSelectiveExtractor;
//   - only shell.go names shellExtractor, which keeps a cache;
//   - restore, browse, download and restore jobs download each name
//     oneCallExtractor.
//
// A one-call command that makes its own extractor, or takes shell's, fails
// here.
func TestExtractorsAreMadeOnlyByTheirHelpers(t *testing.T) {
	const manifestPkg = "github.com/scttfrdmn/cargoship/pkg/manifest"
	fset := token.NewFileSet()
	paths, err := filepath.Glob("*.go")
	require.NoError(t, err)
	var makers, shellTakers []string
	oneCallTakers := map[string]bool{}
	for _, p := range paths {
		if strings.HasSuffix(p, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, p, nil, 0)
		require.NoError(t, err)
		pkg := "" // pkg/manifest's name in f, if f imports it
		for _, im := range f.Imports {
			if path, _ := strconv.Unquote(im.Path.Value); path == manifestPkg {
				pkg = "manifest"
				if im.Name != nil {
					pkg = im.Name.Name
				}
			}
		}
		require.NotEqual(t, ".", pkg, "%s dot-imports pkg/manifest, which this test can't read through", p)
		for _, d := range f.Decls {
			in, decl := "", (*ast.Ident)(nil)
			if fn, ok := d.(*ast.FuncDecl); ok {
				in, decl = fn.Name.Name, fn.Name
			}
			ast.Inspect(d, func(n ast.Node) bool {
				switch x := n.(type) {
				case *ast.SelectorExpr:
					if id, ok := x.X.(*ast.Ident); ok && pkg != "" && id.Name == pkg && x.Sel.Name == "NewSelectiveExtractor" {
						makers = append(makers, p+": "+in)
					}
				case *ast.Ident:
					if x == decl {
						break
					}
					switch {
					case x.Name == "shellExtractor" && p != "shell.go":
						shellTakers = append(shellTakers, fset.Position(x.Pos()).String())
					case x.Name == "oneCallExtractor":
						oneCallTakers[p] = true
					}
				}
				return true
			})
		}
	}
	sort.Strings(makers)
	assert.Equal(t, []string{"restore.go: oneCallExtractor", "shell.go: shellExtractor"}, makers,
		"only the two helpers make an extractor")
	assert.Empty(t, shellTakers, "only shell takes shell's cached extractor")
	for _, p := range []string{"restore.go", "browse.go", "download.go", "restore_jobs.go"} {
		assert.True(t, oneCallTakers[p], "%s doesn't take oneCallExtractor", p)
	}
}
