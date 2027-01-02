package keep_test

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// owners are the packages that keep the records of local state the keep
// package is the rule for (#3170 review, round 3): a resume state and its
// parent snapshot, a restore job, and the manifest cache's records.
var owners = []string{"pkg/resume", "pkg/restore", "pkg/manifestcache"}

// rawWriters are the functions of the owners that write a record's file,
// each with what it writes. Each is called only in a write that a
// keep.Record's Replace (or, for the one exception, ReplaceFromStore)
// runs, so it writes only over none or a sound record.
var rawWriters = map[string]string{
	"pkg/resume.writeAtomic":                  "a state or a parent snapshot (saveState, saveParentSnapshot)",
	"pkg/restore.Store.writeJob":              "a restore job (Store.Save)",
	"pkg/manifestcache.Store.installEntry":    "an entry (install)",
	"pkg/manifestcache.Store.installPending":  "a pending version (SavePending)",
	"pkg/manifestcache.Store.installLastScan": "a last scan (SaveLastScan)",
	"pkg/manifestcache.Store.installRewrites": "a record of the versions found rewritten (SaveRewrites)",
}

// others are the other functions of the owners that write, or remove, a
// file outside a keep.Record's write or removal, each with its reason:
// none of those files is a record.
var others = map[string]string{
	"pkg/manifestcache.markLastScanWritten": "the LastScan's lock file, the mark that a record was written " +
		"(lastScanLockSuffix): no record",
	"pkg/manifestcache.Store.unmarkLastScan": "empties that lock file: no record",
	"pkg/manifestcache.lockRecord": "opens, creating it, the lock file of an entry's or a LastScan's writes " +
		"(entryLockSuffix, lastScanLockSuffix): no record",
	"pkg/manifestcache.Store.Delete": "removes the entry's and the LastScan's lock files, no records, once each " +
		"record is removed through its keep.Record",
}

// exceptions are the functions that call keep.Record.ReplaceFromStore, the
// one exception to keep.MustKeep, each with its reason.
var exceptions = map[string]string{
	"pkg/manifestcache.Store.install": "a cache of store data: this release's own older form is re-read from the " +
		"store, #3170",
}

// recordWrites and recordRemovals are the keep.Record methods that run a
// write, or a removal, they are given once a read of the record lets them.
var (
	recordWrites   = []string{"Replace", "ReplaceFromStore"}
	recordRemovals = []string{"Remove", "RemoveAsAsked"}
)

// mutators are the os functions that write, create, move or remove a file.
var mutators = []string{"Remove", "RemoveAll", "Rename", "WriteFile", "Truncate", "Create", "OpenFile", "Link",
	"Symlink"}

// statePaths are the names that make a local state's path, a record's, in a
// package that doesn't own it: an os call given one, or a variable made
// from one, writes or removes a record outside its owner's keep.Record.
var statePaths = []string{"GetStateDir", "StateFileExtension", "StateTempExtension", "ParentSnapshotExtension",
	"DefaultStoreDir", "PendingPath", "LastScanPath", "RewritesPath", "EntryPath", "skippedStatePath"}

// parsed is a non-test Go file of the module, parsed.
type parsed struct {
	dir  string // its package's directory, from the module root, slash-separated
	path string
	file *ast.File
	fset *token.FileSet
}

// moduleFiles parses every non-test Go file under cmd, pkg and internal.
func moduleFiles(t *testing.T) []parsed {
	t.Helper()
	root := filepath.Join("..", "..")
	var out []parsed
	for _, top := range []string{"cmd", "pkg", "internal"} {
		err := filepath.WalkDir(filepath.Join(root, top), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				if d.Name() == "testdata" || d.Name() == "vendor" {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			fset := token.NewFileSet()
			f, err := parser.ParseFile(fset, path, nil, 0)
			if err != nil {
				return err
			}
			rel, err := filepath.Rel(root, filepath.Dir(path))
			if err != nil {
				return err
			}
			out = append(out, parsed{dir: filepath.ToSlash(rel), path: path, file: f, fset: fset})
			return nil
		})
		require.NoError(t, err)
	}
	require.NotEmpty(t, out)
	return out
}

// funcKey names d, a function of the package at dir: "dir.name", or
// "dir.Recv.name" for a method.
func funcKey(dir string, d *ast.FuncDecl) string {
	name := d.Name.Name
	if d.Recv != nil && len(d.Recv.List) > 0 {
		typ := d.Recv.List[0].Type
		if s, ok := typ.(*ast.StarExpr); ok {
			typ = s.X
		}
		if id, ok := typ.(*ast.Ident); ok {
			name = id.Name + "." + name
		}
	}
	return dir + "." + name
}

// span is a source range, [pos, end).
type span struct{ pos, end token.Pos }

func (s span) holds(p token.Pos) bool { return p >= s.pos && p < s.end }

// recordFuncs returns the ranges of the function literals body hands a
// keep.Record method named one of methods, directly, as its argument.
func recordFuncs(body ast.Node, methods []string) []span {
	var out []span
	ast.Inspect(body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || !slices.Contains(methods, sel.Sel.Name) {
			return true
		}
		for _, a := range call.Args {
			if lit, ok := a.(*ast.FuncLit); ok {
				out = append(out, span{lit.Pos(), lit.End()})
			}
		}
		return true
	})
	return out
}

// within reports whether p is in one of spans.
func within(spans []span, p token.Pos) bool {
	return slices.ContainsFunc(spans, func(s span) bool { return s.holds(p) })
}

// mutation returns the name of the os function, or the file method, call
// makes that writes, creates, moves or removes a file, or "". An
// os.OpenFile whose flags neither write nor create is a read; a Truncate
// of a literal size and a WriteAt are a file's, as a lock's.
func mutation(call *ast.CallExpr) string {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return ""
	}
	if id, ok := sel.X.(*ast.Ident); ok && id.Name == "os" {
		switch {
		case !slices.Contains(mutators, sel.Sel.Name):
			return ""
		case sel.Sel.Name == "OpenFile" && len(call.Args) > 1 && !writesFlags(call.Args[1]):
			return ""
		}
		return "os." + sel.Sel.Name
	}
	switch {
	case sel.Sel.Name == "WriteAt" && len(call.Args) == 2:
		return "." + sel.Sel.Name
	case sel.Sel.Name == "Truncate" && len(call.Args) == 1:
		if _, lit := call.Args[0].(*ast.BasicLit); lit {
			return "." + sel.Sel.Name
		}
	}
	return ""
}

// writesFlags reports whether flags, an os.OpenFile's, write or create.
func writesFlags(flags ast.Expr) bool {
	found := false
	ast.Inspect(flags, func(n ast.Node) bool {
		if sel, ok := n.(*ast.SelectorExpr); ok && slices.Contains([]string{"O_WRONLY", "O_RDWR", "O_CREATE",
			"O_TRUNC", "O_APPEND"}, sel.Sel.Name) {
			found = true
		}
		return !found
	})
	return found
}

// calledName is the name call calls: an identifier's, or a selector's.
func calledName(call *ast.CallExpr) string {
	switch fun := call.Fun.(type) {
	case *ast.Ident:
		return fun.Name
	case *ast.SelectorExpr:
		return fun.Sel.Name
	}
	return ""
}

// TestLocalStateWritesGoThroughKeep is the guard of the #3170 review's
// round-3 rule: each write over, and each removal of, a local resume state,
// a parent snapshot, a restore job or a manifest cache record goes through
// a keep.Record, which reads it first and keeps it when the read refuses it
// (keep.MustKeep). In the packages that own them, an os call that writes,
// moves or removes a file is in a write or a removal a keep.Record runs, in
// a raw writer, which only such a write calls, or in a function of others,
// with its reason. Anywhere in the module, one given a local state's path,
// or a variable made from one, is a bypass, and keep.Record.ReplaceFromStore,
// the one exception, is called only where exceptions names it.
func TestLocalStateWritesGoThroughKeep(t *testing.T) {
	files := moduleFiles(t)
	declared := map[string]bool{}
	rawNames := map[string]map[string]bool{} // owner dir -> raw writers' names
	for key := range rawWriters {
		dir, name, _ := strings.Cut(key, ".")
		if rawNames[dir] == nil {
			rawNames[dir] = map[string]bool{}
		}
		rawNames[dir][name[strings.LastIndex(name, ".")+1:]] = true
	}
	var checked, pathUses int
	var bypasses []string
	for _, pf := range files {
		owner := slices.Contains(owners, pf.dir)
		for _, decl := range pf.file.Decls {
			d, ok := decl.(*ast.FuncDecl)
			if !ok || d.Body == nil {
				continue
			}
			key := funcKey(pf.dir, d)
			declared[key] = true
			writes := recordFuncs(d.Body, recordWrites)
			runs := append(recordFuncs(d.Body, recordRemovals), writes...)
			_, raw := rawWriters[key]
			_, other := others[key]
			tainted := taint(d.Body)
			ast.Inspect(d.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				at := pf.fset.Position(call.Pos())
				if _, ok := exceptions[key]; !ok && calledName(call) == "ReplaceFromStore" {
					bypasses = append(bypasses, fmt.Sprintf("%s: %s calls keep.Record.ReplaceFromStore, the one "+
						"exception to keep.MustKeep, which only the functions the guard's exceptions name may", at, key))
				}
				m := mutation(call)
				switch {
				case owner && m != "":
					checked++
					if !raw && !other && !within(runs, call.Pos()) {
						bypasses = append(bypasses, fmt.Sprintf("%s: %s calls %s outside a keep.Record's write or "+
							"removal", at, key, m))
					}
				case owner && rawNames[pf.dir][calledName(call)] && !raw:
					checked++
					if !within(writes, call.Pos()) {
						bypasses = append(bypasses, fmt.Sprintf("%s: %s calls %s, a raw writer of a record, outside "+
							"a write a keep.Record's Replace runs", at, key, calledName(call)))
					}
				case !owner && strings.HasPrefix(m, "os.") && holdsStatePath(call.Args, tainted):
					bypasses = append(bypasses, fmt.Sprintf("%s: %s calls %s with a local state's path, outside "+
						"its owner", at, key, m))
				}
				return true
			})
			if !owner {
				pathUses += countStatePaths(d.Body)
			}
		}
	}
	assert.Empty(t, bypasses, "a write over or a removal of a local state, a parent snapshot, a restore job or a "+
		"manifest cache record goes through a keep.Record (#3170 review, round 3), or the guard's lists name the "+
		"function, with the reason:\n%s", strings.Join(bypasses, "\n"))
	for _, list := range []map[string]string{rawWriters, others, exceptions} {
		for key, why := range list {
			assert.True(t, declared[key], "the guard names %s (%s), which is declared nowhere", key, why)
			assert.NotEmpty(t, why, "%s: the guard gives no reason", key)
		}
	}
	assert.Greater(t, checked, 15, "the guard found next to no writes in the packages that own the records")
	assert.Greater(t, pathUses, 5, "the guard found next to no local state paths outside their owners")
}

// isStatePath reports whether n names a local state's path (statePaths).
func isStatePath(n ast.Node) bool {
	switch n := n.(type) {
	case *ast.Ident:
		return slices.Contains(statePaths, n.Name)
	case *ast.SelectorExpr:
		return slices.Contains(statePaths, n.Sel.Name)
	}
	return false
}

// holds reports whether any of nodes names a local state's path or one of
// tainted, the variables made from one.
func holds(nodes []ast.Expr, tainted map[string]bool) bool {
	found := false
	for _, e := range nodes {
		ast.Inspect(e, func(n ast.Node) bool {
			if isStatePath(n) {
				found = true
			}
			if id, ok := n.(*ast.Ident); ok && tainted[id.Name] {
				found = true
			}
			return !found
		})
	}
	return found
}

// holdsStatePath is holds of args, a call's.
func holdsStatePath(args []ast.Expr, tainted map[string]bool) bool { return holds(args, tainted) }

// taint returns the variables body makes, by assignment or declaration, from
// a local state's path, or from a variable made from one.
func taint(body *ast.BlockStmt) map[string]bool {
	tainted := map[string]bool{}
	for changed := true; changed; {
		changed = false
		mark := func(lhs []ast.Expr, rhs []ast.Expr) {
			if !holds(rhs, tainted) {
				return
			}
			for _, l := range lhs {
				if id, ok := l.(*ast.Ident); ok && id.Name != "_" && !tainted[id.Name] {
					tainted[id.Name], changed = true, true
				}
			}
		}
		ast.Inspect(body, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.AssignStmt:
				mark(n.Lhs, n.Rhs)
			case *ast.ValueSpec:
				lhs := make([]ast.Expr, len(n.Names))
				for i, id := range n.Names {
					lhs[i] = id
				}
				mark(lhs, n.Values)
			}
			return true
		})
	}
	return tainted
}

// countStatePaths counts the local state paths body names.
func countStatePaths(body *ast.BlockStmt) int {
	n := 0
	ast.Inspect(body, func(node ast.Node) bool {
		if isStatePath(node) {
			n++
		}
		return true
	})
	return n
}

// TestGuard_FindsAWriteOutsideAKeepRecord pins the guard's own rules on a
// planted source, so a guard that finds nothing is seen: a removal outside
// a keep.Record, a raw writer called outside a Replace, a removal of a
// local state's path in another package, and ReplaceFromStore called where
// no exception names it.
func TestGuard_FindsAWriteOutsideAKeepRecord(t *testing.T) {
	const src = `package p
func (s *Store) Delete(id string) error {
	_ = s.record(id).Remove(func(p string) error { return os.Remove(p) })
	return os.Remove(s.jobPath(id))
}
func (s *Store) Save(id string) error {
	_ = s.record(id).Replace(func() error { return s.writeJob(id, nil) })
	return s.writeJob(id, nil)
}
func clean(id string) error {
	dir, _ := resume.GetStateDir()
	file := filepath.Join(dir, id+resume.StateFileExtension)
	_ = s.rec.ReplaceFromStore(func() error { return nil })
	return os.Remove(file)
}`
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "p.go", src, 0)
	require.NoError(t, err)
	var outside, rawOutside, pathRemovals, fromStore int
	for _, decl := range f.Decls {
		d := decl.(*ast.FuncDecl)
		runs := append(recordFuncs(d.Body, recordRemovals), recordFuncs(d.Body, recordWrites)...)
		writes := recordFuncs(d.Body, recordWrites)
		tainted := taint(d.Body)
		ast.Inspect(d.Body, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			if calledName(call) == "ReplaceFromStore" {
				fromStore++
			}
			if m := mutation(call); m != "" && !within(runs, call.Pos()) {
				if holdsStatePath(call.Args, tainted) {
					pathRemovals++
				} else {
					outside++
				}
			}
			if calledName(call) == "writeJob" && !within(writes, call.Pos()) {
				rawOutside++
			}
			return true
		})
	}
	assert.Equal(t, 1, outside, "the removal outside the keep.Record, and not the one in it")
	assert.Equal(t, 1, rawOutside, "the raw write outside the Replace, and not the one in it")
	assert.Equal(t, 1, pathRemovals, "the removal of a state's path, through a variable made from it")
	assert.Equal(t, 1, fromStore)
}

// TestGuard_ParsesTheOwners checks the guard reads the packages it guards.
func TestGuard_ParsesTheOwners(t *testing.T) {
	seen := map[string]bool{}
	for _, pf := range moduleFiles(t) {
		seen[pf.dir] = true
	}
	for _, o := range owners {
		_, err := os.Stat(filepath.Join("..", "..", o))
		require.NoError(t, err, o)
		assert.True(t, seen[o], "the guard parses %s", o)
	}
}
