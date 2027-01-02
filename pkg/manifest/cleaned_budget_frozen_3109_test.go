package manifest_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// frozenManifestNames are what pkg/manifest's cleaned_budget_frozen_3109.go
// keeps for the budget code alone (#3168, under #3109's patch freeze): the
// helpers of the direct files a release before v0.52.0 stored under a
// prefix as path.Join cleaned it, which no reader interprets since v0.58.0.
var frozenManifestNames = map[string]bool{
	"CleanedPrefix": true, "CleanedFilesRoot": true, "CleanedCopyKey": true, "IsCleanedLeftover": true,
	"CleanedLeftoverOf": true, "LeftoverFate": true, "LeftoverIgnored": true, "LeftoverHeld": true,
	"LeftoverNested": true, "LeftoverFree": true, "LeftoverUnchecked": true,
}

// frozenMethods are the methods of ObjectKeys the frozen file keeps.
var frozenMethods = map[string]bool{"InCleanedPrefix": true, "OwnObjectInCleanedPrefix": true}

// frozenManifestUnexported are the frozen file's own helpers in
// pkg/manifest.
var frozenManifestUnexported = map[string]bool{"cleanedPrefix": true, "plainPath": true}

// frozenCmdNames are what cmd's cleaned_budget_frozen_3109.go keeps for
// the budget code alone.
var frozenCmdNames = map[string]bool{
	"holdCleanedRoots": true, "whyHeldAtCleanedRoot": true, "finalManifestAmong": true, "sweptCleaned": true,
	"uploadCleanedCopies": true,
}

// budgetFile reports whether rel, a Go file of the module, is budget code,
// under #3109's patch freeze, or a frozen file of #3168.
func budgetFile(rel string) bool {
	base := filepath.Base(rel)
	switch {
	case strings.HasPrefix(rel, "pkg/aws/cost/"):
		return true
	case base == "cleaned_budget_frozen_3109.go":
		return true
	case strings.HasPrefix(rel, "cmd/cargoship/cmd/"):
		return base == "deletion_accrual.go" || base == "budget_reconcile.go" ||
			(strings.HasPrefix(base, "reconcile_") && strings.HasSuffix(base, ".go"))
	}
	return false
}

// TestCleanedHelpersAreBudgetsAlone pins #3168's budget freeze: the
// helpers the budget code still calls of the direct files a release before
// v0.52.0 stored under a prefix as path.Join cleaned it are kept, unchanged,
// in the two frozen files, for the budget code alone, until its redesign
// (#3109) removes them with its calls. This fails on each use of one by
// any other production code, which would read, resolve or act on that
// form again. A scuttle passes the budget record an empty sweptCleaned{},
// which is no use of what it held.
func TestCleanedHelpersAreBudgetsAlone(t *testing.T) {
	root := moduleRoot3168(t)
	var found []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			name := d.Name()
			if path != root && (strings.HasPrefix(name, ".") || name == "vendor" || name == "testdata" ||
				name == "node_modules") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		rel, _ := filepath.Rel(root, path)
		rel = filepath.ToSlash(rel)
		if budgetFile(rel) {
			return nil
		}
		found = append(found, frozenUses(t, path, rel)...)
		return nil
	})
	require.NoError(t, err)
	sort.Strings(found)
	require.Empty(t, found, "these use a helper kept for the budget code alone (#3168, frozen for #3109): "+
		"no command but the budget code reads, resolves or acts on the direct files stored under a prefix as "+
		"path.Join cleaned it")
}

// frozenUses returns where file, at rel, uses a frozen helper, as
// rel:line: name.
func frozenUses(t *testing.T, file, rel string) []string {
	t.Helper()
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, file, nil, parser.SkipObjectResolution)
	require.NoError(t, err)
	inManifest := filepath.Dir(rel) == "pkg/manifest"
	inCmd := filepath.Dir(rel) == "cmd/cargoship/cmd"
	q := ""
	for _, imp := range f.Imports {
		if p, _ := strconv.Unquote(imp.Path.Value); p == manifestPkg {
			q = "manifest"
			if imp.Name != nil {
				q = imp.Name.Name
			}
		}
	}
	var out []string
	at := func(n ast.Node, name string) {
		out = append(out, rel+":"+strconv.Itoa(fset.Position(n.Pos()).Line)+": "+name)
	}
	empty := map[*ast.Ident]bool{} // sweptCleaned{}, which passes nothing
	ast.Inspect(f, func(n ast.Node) bool {
		if c, ok := n.(*ast.CompositeLit); ok && len(c.Elts) == 0 {
			if id, ok := c.Type.(*ast.Ident); ok && id.Name == "sweptCleaned" {
				empty[id] = true
			}
		}
		return true
	})
	ast.Inspect(f, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.SelectorExpr:
			x, _ := n.X.(*ast.Ident)
			switch {
			case frozenMethods[n.Sel.Name]:
				at(n, n.Sel.Name)
			case x != nil && q != "" && x.Name == q && frozenManifestNames[n.Sel.Name]:
				at(n, q+"."+n.Sel.Name)
			}
		case *ast.FuncDecl:
			if n.Recv != nil && frozenMethods[n.Name.Name] {
				at(n, n.Name.Name)
			}
		case *ast.Ident:
			switch {
			case inManifest && (frozenManifestNames[n.Name] || frozenManifestUnexported[n.Name]):
				at(n, n.Name)
			case inCmd && frozenCmdNames[n.Name] && !empty[n]:
				at(n, n.Name)
			}
		}
		return true
	})
	return out
}
