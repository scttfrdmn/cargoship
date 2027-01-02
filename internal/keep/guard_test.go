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

	"github.com/scttfrdmn/cargoship/internal/keep"
)

// owners are the packages that keep the records of local state the keep
// package is the rule for (#3170 review, round 3): a resume state and its
// parent snapshot, a restore job, and the manifest cache's records.
var owners = []string{"pkg/resume", "pkg/restore", "pkg/manifestcache"}

// rawWriters are the functions of the owners that write a record's file,
// each with what it writes. Each is called only in a write that a
// keep.Record's Replace (or, for a sound replacement, ReplaceSound) runs,
// so it writes only over none or a sound record, or over what a sound
// replacement replaces.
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

// soundReplacements are the functions that call keep.Record.ReplaceSound or
// RemoveSound, the sound replacements of a record of keep.KindCache, which
// write over, or remove, this release's own older form of it and a damaged
// one too (#3170 review, round 4, rule C), each with what makes it sound.
var soundReplacements = map[string]string{
	"pkg/manifestcache.Store.install": "an entry whose bytes S3's stamp ties to the store: a PUT's or a GET's of " +
		"them (WithStamp), or a listing's whose ETag is theirs (WithListedStamp)",
	"pkg/manifestcache.Store.SaveLastScan": "a fresh scan's count, or one UpdateLastScan made from a sound record",
	"pkg/manifestcache.Store.ClearRewrites": "the removal once a full version S3's stamp confirms stored holds " +
		"the record's place (cacheEffective, settlePendingVersion)",
	"pkg/resume.saveParentSnapshot": "a fresh snapshot, a listing of the version made now, when fresh is set " +
		"(ReplaceParentSnapshot)",
	"pkg/resume.DeleteStateNoting": "the removal of the parent snapshot beside a resume state once the state, its " +
		"owner, is removed, which CheckSound let (#3170 review, round 4, finding 4)",
	"pkg/resume.DeleteParentSnapshotNoting": "the removal of the parent snapshot of an upload once its run, the " +
		"snapshot's owner, is over and left no state to resume (saveParentSnapshot's drop; #3170 review, round 6, " +
		"finding 5)",
	"pkg/manifestcache.Store.Delete": "the removal of every record of a source no cycle runs for, their owner, " +
		"which CheckSound let (#3170 review, round 6, finding 5)",
	"pkg/resume.CleanupOrphanedParentSnapshots": "the removal of a parent snapshot no resume state is left for, " +
		"its owner gone, once it is older than a running upload's first save (#3170 review, round 4)",
}

// soundMethods are the keep.Record methods of a sound replacement.
var soundMethods = []string{"ReplaceSound", "RemoveSound"}

// mutatorPrefixes are the names of the owners' functions that write over,
// remove or change a record (#3170 review, round 3, item 3): each declared
// in an owner that returns an error is a mutator (ownerMutators), whose
// error no caller may discard.
var mutatorPrefixes = []string{"Save", "Delete", "Remove", "Replace", "Record", "Update", "Mark", "Cleanup", "Clean",
	"Refresh", "save", "delete", "remove", "replace"}

// keepMutators are the keep package's own whose error no caller may
// discard: a keep.Record's writes and removals, and the checks of records
// that are one unit. Whether each is a function or a method the guard reads
// from internal/keep's declarations (ownerMutators), not from this list:
// #3170 review, round 6: the list's split took every name but Check for a
// method, so a discarded keep.CheckSound, a function, went unseen.
var keepMutators = map[string]bool{"Replace": true, "ReplaceSound": true, "Remove": true, "RemoveSound": true,
	"RemoveAsAsked": true, "Check": true, "CheckSound": true}

// keepNotMutators are internal/keep's exported functions and methods that
// return an error but write and remove nothing, each with what it does.
// Every exported one that returns an error is named here or in
// keepMutators, so a new one is classed before the guard passes.
var keepNotMutators = map[string]string{
	"AsOlder":   "tags an error as a read of this release's own older form of a record",
	"AsDamaged": "tags an error as a read of a damaged record",
	"Kept":      "builds the error of a write or a removal a record kept",
}

// notRecords are the calls, by the calling function and the receiver as
// written, of a method another type shares a mutator's name with, each with
// what it is: none writes or removes a record, so its error, or its result,
// may be discarded.
var notRecords = map[string]string{
	"pkg/aws/cost.s3Store.Save s.mirror": "the budget store's best-effort local mirror of the state it wrote to " +
		"S3 (cost.FileStore), no local state record",
	"pkg/manifest.ChunkCache.put c.order":               "a container/list.List's Remove, in memory",
	"pkg/pipeline.mmapLRUCache.evictLRU c.lruList":      "a container/list.List's Remove, in memory",
	"pkg/staging.ChunkDeduplicator.removeLocked cd.lru": "a container/list.List's Remove, in memory",
}

// recordWrites and recordRemovals are the keep.Record methods that run a
// write, or a removal, they are given once a read of the record lets them.
var (
	recordWrites   = []string{"Replace", "ReplaceSound"}
	recordRemovals = []string{"Remove", "RemoveSound", "RemoveAsAsked"}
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
// or a variable made from one, is a bypass, and keep.Record.ReplaceSound
// and RemoveSound, a sound replacement's, are called only where
// soundReplacements names it. Round 4, rule F: every keep.Record is built
// with a Name the table of kinds lists (recordNames).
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
				if _, ok := soundReplacements[key]; !ok && slices.Contains(soundMethods, calledName(call)) {
					bypasses = append(bypasses, fmt.Sprintf("%s: %s calls keep.Record.%s, a sound replacement's, "+
						"which only the functions the guard's soundReplacements name may", at, key, calledName(call)))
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
	ms, problems := ownerMutators(files)
	discarded, matched := discards(files, ms)
	bypasses = append(bypasses, problems...)
	bypasses = append(bypasses, discarded...)
	bypasses = append(bypasses, recordNames(t, files)...)
	assert.Empty(t, bypasses, "a write over or a removal of a local state, a parent snapshot, a restore job or a "+
		"manifest cache record goes through a keep.Record (#3170 review, round 3), or the guard's lists name the "+
		"function, with the reason:\n%s", strings.Join(bypasses, "\n"))
	for key, why := range notRecords {
		assert.True(t, matched[key], "the guard's notRecords names %s (%s), which no discarded call is", key, why)
	}
	for _, list := range []map[string]string{rawWriters, others, soundReplacements} {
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

// mutatorSet is the functions and methods, by name, whose error no caller
// may discard: funcs, the package-level ones, by owner directory, and
// methods, by name, whatever their receiver.
type mutatorSet struct {
	funcs   map[string]map[string]bool
	methods map[string]bool
}

// ownerMutators finds, in files, each function and method of an owner that
// returns an error and whose name has a mutatorPrefixes prefix, and adds the
// keep package's (keepMutators), each a function or a method as
// internal/keep declares it. problems names each keepMutators and
// keepNotMutators name internal/keep doesn't declare, and each exported
// function or method of internal/keep that returns an error and neither
// names.
func ownerMutators(files []parsed) (m mutatorSet, problems []string) {
	m = mutatorSet{funcs: map[string]map[string]bool{"internal/keep": {}}, methods: map[string]bool{}}
	keepDecls := map[string]bool{}
	for _, pf := range files {
		if pf.dir == "internal/keep" {
			problems = append(problems, keepDeclMutators(pf, m, keepDecls)...)
			continue
		}
		if !slices.Contains(owners, pf.dir) {
			continue
		}
		for _, decl := range pf.file.Decls {
			d, ok := decl.(*ast.FuncDecl)
			if !ok || !returnsError(d) || !slices.ContainsFunc(mutatorPrefixes, func(p string) bool {
				return strings.HasPrefix(d.Name.Name, p)
			}) {
				continue
			}
			if d.Recv != nil {
				m.methods[d.Name.Name] = true
				continue
			}
			if m.funcs[pf.dir] == nil {
				m.funcs[pf.dir] = map[string]bool{}
			}
			m.funcs[pf.dir][d.Name.Name] = true
		}
	}
	for name := range keepMutators {
		if !keepDecls[name] {
			problems = append(problems, fmt.Sprintf("the guard's keepMutators names %s, which internal/keep doesn't "+
				"declare as a function or method that returns an error", name))
		}
	}
	for name := range keepNotMutators {
		if !keepDecls[name] {
			problems = append(problems, fmt.Sprintf("the guard's keepNotMutators names %s, which internal/keep "+
				"doesn't declare as a function or method that returns an error", name))
		}
	}
	return m, problems
}

// keepDeclMutators adds to m each keepMutators name pf, a file of
// internal/keep, declares: as a method when it has a receiver, else as a
// function. It records in decls each exported function or method pf
// declares that returns an error, and returns a problem for each such one
// that neither keepMutators nor keepNotMutators names.
func keepDeclMutators(pf parsed, m mutatorSet, decls map[string]bool) []string {
	var problems []string
	for _, decl := range pf.file.Decls {
		d, ok := decl.(*ast.FuncDecl)
		if !ok || !d.Name.IsExported() || !returnsError(d) {
			continue
		}
		name := d.Name.Name
		decls[name] = true
		_, not := keepNotMutators[name]
		switch {
		case keepMutators[name] && d.Recv != nil:
			m.methods[name] = true
		case keepMutators[name]:
			m.funcs["internal/keep"][name] = true
		case !not:
			problems = append(problems, fmt.Sprintf("%s: internal/keep declares %s, which returns an error, and "+
				"the guard's keepMutators and keepNotMutators name neither", pf.fset.Position(d.Pos()), name))
		}
	}
	return problems
}

// returnsError reports whether d's last result is an error.
func returnsError(d *ast.FuncDecl) bool {
	r := d.Type.Results
	if r == nil || len(r.List) == 0 {
		return false
	}
	id, ok := r.List[len(r.List)-1].Type.(*ast.Ident)
	return ok && id.Name == "error"
}

// imports maps the names f imports its packages by to their module
// directories: "resume" to "pkg/resume", for the module's own.
func imports(f *ast.File) map[string]string {
	out := map[string]string{}
	for _, spec := range f.Imports {
		path := strings.Trim(spec.Path.Value, `"`)
		dir, ok := strings.CutPrefix(path, "github.com/scttfrdmn/cargoship/")
		if !ok {
			dir = path
		}
		name := path[strings.LastIndex(path, "/")+1:]
		if spec.Name != nil {
			name = spec.Name.Name
		}
		out[name] = dir
	}
	return out
}

// mutatorCall reports whether call calls one of ms, from a file of the
// package at dir that imports imp, and the receiver as written for a
// method's call ("" for a function's).
func mutatorCall(call *ast.CallExpr, dir string, imp map[string]string, ms mutatorSet) (bool, string) {
	switch fun := call.Fun.(type) {
	case *ast.Ident:
		return ms.funcs[dir][fun.Name], ""
	case *ast.SelectorExpr:
		if x, ok := fun.X.(*ast.Ident); ok {
			if pkg, ok := imp[x.Name]; ok {
				return ms.funcs[pkg][fun.Sel.Name], ""
			}
		}
		return ms.methods[fun.Sel.Name], exprString(fun.X)
	}
	return false, ""
}

// exprString is e as written, for the names of notRecords.
func exprString(e ast.Expr) string {
	switch e := e.(type) {
	case *ast.Ident:
		return e.Name
	case *ast.SelectorExpr:
		return exprString(e.X) + "." + e.Sel.Name
	case *ast.CallExpr:
		return exprString(e.Fun) + "()"
	case *ast.StarExpr:
		return "*" + exprString(e.X)
	case *ast.ParenExpr:
		return exprString(e.X)
	case *ast.IndexExpr:
		return exprString(e.X) + "[]"
	}
	return "?"
}

// discardedCalls returns the calls body discards the result of, each with
// the form it discards it in (#3170 review, round 3, item 3): to `_`, as a
// statement of its own, deferred or in a goroutine, or checked only for nil
// by an if with no else, which drops any error it returns.
func discardedCalls(body ast.Node) map[*ast.CallExpr]string {
	out := map[*ast.CallExpr]string{}
	ast.Inspect(body, func(n ast.Node) bool {
		switch s := n.(type) {
		case *ast.ExprStmt:
			if c, ok := s.X.(*ast.CallExpr); ok {
				out[c] = "as a statement of its own"
			}
		case *ast.DeferStmt:
			out[s.Call] = "deferred, unchecked"
		case *ast.GoStmt:
			out[s.Call] = "in a goroutine, unchecked"
		case *ast.AssignStmt:
			if c, ok := blankCall(s); ok {
				out[c] = "to _"
			}
		case *ast.IfStmt:
			if c, ok := nilOnly(s); ok {
				out[c] = "checked only for nil, by an if with no else"
			}
		}
		return true
	})
	return out
}

// blankCall returns the call s assigns, when s assigns one call's results
// to _ alone.
func blankCall(s *ast.AssignStmt) (*ast.CallExpr, bool) {
	if len(s.Rhs) != 1 {
		return nil, false
	}
	c, ok := s.Rhs[0].(*ast.CallExpr)
	if !ok {
		return nil, false
	}
	for _, l := range s.Lhs {
		if id, ok := l.(*ast.Ident); !ok || id.Name != "_" {
			return nil, false
		}
	}
	return c, true
}

// nilOnly returns the call whose error s, an if with no else, checks only
// for nil: "if err := f(); err == nil {…}", or "if f() == nil {…}".
func nilOnly(s *ast.IfStmt) (*ast.CallExpr, bool) {
	if s.Else != nil {
		return nil, false
	}
	cond, ok := s.Cond.(*ast.BinaryExpr)
	if !ok || cond.Op != token.EQL {
		return nil, false
	}
	if id, ok := cond.Y.(*ast.Ident); !ok || id.Name != "nil" {
		return nil, false
	}
	if c, ok := cond.X.(*ast.CallExpr); ok {
		return c, true
	}
	errVar, ok := cond.X.(*ast.Ident)
	if !ok || s.Init == nil {
		return nil, false
	}
	init, ok := s.Init.(*ast.AssignStmt)
	if !ok || len(init.Rhs) != 1 {
		return nil, false
	}
	c, ok := init.Rhs[0].(*ast.CallExpr)
	if !ok {
		return nil, false
	}
	last, ok := init.Lhs[len(init.Lhs)-1].(*ast.Ident)
	return c, ok && last.Name == errVar.Name
}

// discards returns, of files, each call of one of ms whose error its caller
// discards, and the notRecords entries it matched.
func discards(files []parsed, ms mutatorSet) (found []string, matched map[string]bool) {
	matched = map[string]bool{}
	for _, pf := range files {
		imp := imports(pf.file)
		for _, decl := range pf.file.Decls {
			d, ok := decl.(*ast.FuncDecl)
			if !ok || d.Body == nil {
				continue
			}
			key := funcKey(pf.dir, d)
			for call, form := range discardedCalls(d.Body) {
				is, recv := mutatorCall(call, pf.dir, imp, ms)
				if !is {
					continue
				}
				if _, ok := notRecords[key+" "+recv]; recv != "" && ok {
					matched[key+" "+recv] = true
					continue
				}
				found = append(found, fmt.Sprintf("%s: %s discards the error of %s, a write or a removal of a "+
					"local state record, %s", pf.fset.Position(call.Pos()), key, calledName(call), form))
			}
		}
	}
	slices.Sort(found)
	return found, matched
}

// TestGuard_FindsADiscardedError pins the discard rule on a planted source:
// each form a mutator's error is discarded in, of a function, of a method
// and of a keep.Record's, and none of those it is handled in.
func TestGuard_FindsADiscardedError(t *testing.T) {
	const src = `package p
import (
	"os"

	"github.com/scttfrdmn/cargoship/pkg/resume"
)
func f(store *restore.Store, rec keep.Record) error {
	_ = store.Save(job)
	resume.DeleteState(id)
	defer store.Delete(id)
	go resume.SaveState(s)
	if err := store.Delete(id); err == nil {
		n++
	}
	if resume.DeleteState(id) == nil {
		n++
	}
	_ = rec.Remove(func() error { return nil })
	if err := store.Save(job); err != nil {
		return err
	}
	err := resume.DeleteState(id)
	if err := store.Delete(id); err == nil {
		n++
	} else {
		return err
	}
	_ = os.Remove(p)
	return err
}`
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "p.go", src, 0)
	require.NoError(t, err)
	ms := mutatorSet{funcs: map[string]map[string]bool{"pkg/resume": {"DeleteState": true, "SaveState": true}},
		methods: map[string]bool{"Save": true, "Delete": true, "Remove": true}}
	found, _ := discards([]parsed{{dir: "cmd/p", path: "p.go", file: f, fset: fset}}, ms)
	var forms []string
	for _, l := range found {
		_, form, _ := strings.Cut(l, "a local state record, ")
		forms = append(forms, form)
	}
	slices.Sort(forms)
	assert.Equal(t, []string{"as a statement of its own", "checked only for nil, by an if with no else",
		"checked only for nil, by an if with no else", "deferred, unchecked", "in a goroutine, unchecked", "to _",
		"to _"}, forms, "each discard, and none of the handled calls:\n%s", strings.Join(found, "\n"))
}

// TestGuard_FindsADiscardedErrorOfTheKeepPackage pins #3170 review, round
// 6, on the guard's own set of mutators (ownerMutators): it took every
// keepMutators name but Check for a method, so a discarded keep.CheckSound,
// a function of the package, in either form, passed the guard. Each
// function and method of internal/keep is classed as it is declared now.
func TestGuard_FindsADiscardedErrorOfTheKeepPackage(t *testing.T) {
	const src = `package p
import "github.com/scttfrdmn/cargoship/internal/keep"
func f(state, snap keep.Record) {
	_ = keep.CheckSound("removed", state, snap)
	keep.CheckSound("removed", state, snap)
	_ = keep.Check("removed", state, snap)
	_, _ = snap.RemoveSound(nil)
	_ = keep.AsDamaged(nil)
}`
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "p.go", src, 0)
	require.NoError(t, err)
	ms, problems := ownerMutators(moduleFiles(t))
	require.Empty(t, problems)
	found, _ := discards([]parsed{{dir: "cmd/p", path: "p.go", file: f, fset: fset}}, ms)
	var lines []string
	for _, l := range found {
		_, at, _ := strings.Cut(l, "p.go:")
		lines = append(lines, at[:strings.Index(at, ":")])
	}
	slices.Sort(lines)
	assert.Equal(t, []string{"4", "5", "6", "7"}, lines, "the discards of keep.CheckSound, in both forms, keep.Check "+
		"and RemoveSound, and not of AsDamaged, which writes nothing:\n%s", strings.Join(found, "\n"))
}

// TestGuard_FindsAWriteOutsideAKeepRecord pins the guard's own rules on a
// planted source, so a guard that finds nothing is seen: a removal outside
// a keep.Record, a raw writer called outside a Replace, a removal of a
// local state's path in another package, and ReplaceSound called where no
// sound replacement is named.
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
	_, _ = s.rec.ReplaceSound(func() error { return nil })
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
			if slices.Contains(soundMethods, calledName(call)) {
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

// recordNames returns a line for each keep.Record built in files with no
// Name, or with one the table of kinds doesn't list (#3170 review, round 4,
// rule F): a Name is a constant of the keep package, keep.X, whose value
// keep.Names lists.
func recordNames(t *testing.T, files []parsed) []string {
	t.Helper()
	consts := keepNames(t)
	listed := map[keep.Name]bool{}
	for _, n := range keep.Names() {
		listed[n] = true
	}
	var found []string
	built := 0
	for _, pf := range files {
		if pf.dir == "internal/keep" {
			continue
		}
		ast.Inspect(pf.file, func(n ast.Node) bool {
			lit, ok := n.(*ast.CompositeLit)
			if !ok || !isRecordType(lit.Type) {
				return true
			}
			at := pf.fset.Position(lit.Pos())
			if len(lit.Elts) == 0 {
				return true // keep.Record{}, the zero record of an error
			}
			built++
			if why := unlistedName(lit, consts, listed); why != "" {
				found = append(found, fmt.Sprintf("%s: a keep.Record %s", at, why))
			}
			return true
		})
	}
	assert.Greater(t, built, 5, "the guard found next to no keep.Records built")
	return found
}

// isRecordType reports whether x is keep.Record.
func isRecordType(x ast.Expr) bool {
	sel, ok := x.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "Record" {
		return false
	}
	pkg, ok := sel.X.(*ast.Ident)
	return ok && pkg.Name == "keep"
}

// unlistedName says why lit, a keep.Record literal, names no record the
// table lists, given consts, the keep package's Name constants by
// identifier, and listed, the names the table lists; "" when it names one.
func unlistedName(lit *ast.CompositeLit, consts map[string]keep.Name, listed map[keep.Name]bool) string {
	for _, e := range lit.Elts {
		kv, ok := e.(*ast.KeyValueExpr)
		if !ok {
			return "built by position"
		}
		if k, ok := kv.Key.(*ast.Ident); !ok || k.Name != "Name" {
			continue
		}
		sel, ok := kv.Value.(*ast.SelectorExpr)
		if pkg, isIdent := selX(sel); !ok || !isIdent || pkg != "keep" {
			return "whose Name isn't a constant of the keep package"
		}
		if v, ok := consts[sel.Sel.Name]; !ok || !listed[v] {
			return fmt.Sprintf("named keep.%s, which the table of kinds doesn't list", sel.Sel.Name)
		}
		return ""
	}
	return "with no Name, so of no kind the table of kinds lists"
}

// selX is the package identifier of sel, a selector, and whether it has one.
func selX(sel *ast.SelectorExpr) (string, bool) {
	if sel == nil {
		return "", false
	}
	id, ok := sel.X.(*ast.Ident)
	if !ok {
		return "", false
	}
	return id.Name, true
}

// keepNames returns the keep package's constants of type Name, by
// identifier, as kinds.go declares them.
func keepNames(t *testing.T) map[string]keep.Name {
	t.Helper()
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "kinds.go", nil, 0)
	require.NoError(t, err)
	names := map[string]keep.Name{}
	for _, decl := range f.Decls {
		g, ok := decl.(*ast.GenDecl)
		if !ok || g.Tok != token.CONST {
			continue
		}
		for _, spec := range g.Specs {
			vs := spec.(*ast.ValueSpec)
			if typ, ok := vs.Type.(*ast.Ident); !ok || typ.Name != "Name" {
				continue
			}
			for i, id := range vs.Names {
				if lit, ok := vs.Values[i].(*ast.BasicLit); ok {
					names[id.Name] = keep.Name(strings.Trim(lit.Value, `"`))
				}
			}
		}
	}
	require.NotEmpty(t, names, "kinds.go declares no Name")
	return names
}

// TestKinds_EveryNameHasAKindAndAReason pins the table of kinds (#3170
// review, round 4, rule B): each Name the keep package declares is listed,
// with its kind and why, and the records of each kind are the ones the
// rule names.
func TestKinds_EveryNameHasAKindAndAReason(t *testing.T) {
	consts := keepNames(t)
	assert.Len(t, keep.Names(), len(consts), "each Name is in the table, and only those")
	for id, n := range consts {
		assert.NotZero(t, n.Kind(), "keep.%s has no kind", id)
		assert.NotEmpty(t, n.Why(), "keep.%s gives no reason", id)
	}
	for n, k := range map[keep.Name]keep.Kind{keep.ResumeState: keep.KindState, keep.RestoreJob: keep.KindState,
		keep.PendingVersion: keep.KindState, keep.CacheEntry: keep.KindCache, keep.LastScan: keep.KindCache,
		keep.Rewrites: keep.KindCache, keep.ParentSnapshot: keep.KindCache} {
		assert.Equal(t, k, n.Kind(), "%s", n)
	}
}

// TestGuard_FindsARecordOfNoKind pins recordNames on a planted source: a
// keep.Record with no Name, one with a Name the table doesn't list, and one
// whose Name isn't a keep constant are each found; one the table lists,
// and the zero record, aren't.
func TestGuard_FindsARecordOfNoKind(t *testing.T) {
	const src = `package p
func a() keep.Record { return keep.Record{What: "x", Path: "p"} }
func b() keep.Record { return keep.Record{Name: keep.NoSuchRecord, What: "x"} }
func c() keep.Record { return keep.Record{Name: "resume state", What: "x"} }
func d() keep.Record { return keep.Record{Name: keep.ResumeState, What: "x"} }
func e() (keep.Record, error) { return keep.Record{}, nil }`
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "p.go", src, 0)
	require.NoError(t, err)
	consts := keepNames(t)
	listed := map[keep.Name]bool{}
	for _, n := range keep.Names() {
		listed[n] = true
	}
	var found []string
	ast.Inspect(f, func(n ast.Node) bool {
		if lit, ok := n.(*ast.CompositeLit); ok && isRecordType(lit.Type) && len(lit.Elts) > 0 {
			if why := unlistedName(lit, consts, listed); why != "" {
				found = append(found, why)
			}
		}
		return true
	})
	assert.Equal(t, []string{"with no Name, so of no kind the table of kinds lists",
		"named keep.NoSuchRecord, which the table of kinds doesn't list",
		"whose Name isn't a constant of the keep package"}, found)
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

// cycleFiles reports whether pf is of a cycle's code: the pipeline, which a
// cycle runs, and the commands' files of the sync and ghostship cycles.
func cycleFiles(pf parsed) bool {
	if pf.dir == "pkg/pipeline" {
		return true
	}
	base := filepath.Base(pf.path)
	return pf.dir == "cmd/cargoship/cmd" && (strings.HasPrefix(base, "sync") || strings.HasPrefix(base, "ghostship"))
}

// TestCycleCode_SaysWhatAStateRemovalDidInTheCycle pins #3170 review, round
// 6: a cycle's removal of a local resume state, its own once its run
// completes (the pipeline's) and a pending version's once it is settled,
// said what it did beside the removal, as a parent snapshot it removed
// with the state, on stderr (resume.DeleteState), which is neither the
// cycle's heartbeat nor the agent's log. Each goes through
// resume.DeleteStateNoting with the cycle's notes now, and the cycle's code
// calls no resume.DeleteState.
func TestCycleCode_SaysWhatAStateRemovalDidInTheCycle(t *testing.T) {
	var plain []string
	noting := 0
	for _, pf := range moduleFiles(t) {
		if !cycleFiles(pf) {
			continue
		}
		imp := imports(pf.file)
		ast.Inspect(pf.file, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			if x, ok := sel.X.(*ast.Ident); !ok || imp[x.Name] != "pkg/resume" {
				return true
			}
			switch sel.Sel.Name {
			case "DeleteState":
				plain = append(plain, fmt.Sprintf("%s: resume.DeleteState, which says its notes on stderr",
					pf.fset.Position(sel.Pos())))
			case "DeleteStateNoting":
				noting++
			}
			return true
		})
	}
	assert.Empty(t, plain, "a cycle's removal of a local resume state says its notes in the cycle "+
		"(resume.DeleteStateNoting with the cycle's notes):\n%s", strings.Join(plain, "\n"))
	assert.GreaterOrEqual(t, noting, 3, "the pipeline's removal, a pending version's and a retire's")
}
