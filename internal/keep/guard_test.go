package keep_test

import (
	"fmt"
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/keep"
)

// The guard reads the module type-checked (guard_load_test.go, #3170
// review, round 7, finding 3): each call, and each other use, of a
// function or a method is of the object go/types resolves it to
// (types.Info.Uses), by its key, "dir.name" or "dir.Type.name", where dir
// is the package's directory from the module root, or its import path
// outside the module ("os.Remove", "os.File.WriteAt"). A name written
// otherwise, by an alias of its import, a dot import, a method value, a
// generic function's type arguments, or an interface a mutator's type
// satisfies, is the same object, so no spelling of a call goes unseen. It
// reads the files the platform it runs on builds, so each platform CI runs
// it on (ciPlatforms) checks its own files; a file none of them builds is
// parsed and checked by unbuiltWrites.

// owners are the packages that keep the records of local state the keep
// package is the rule for (#3170 review, round 3): a resume state and its
// parent snapshot, a restore job, and the manifest cache's records.
var owners = []string{"pkg/resume", "pkg/restore", "pkg/manifestcache"}

// rawWriters are the functions of the owners that write a record's file,
// each with what it writes. Each is used only in a write that a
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

// soundReplacements are the functions that use keep.Record.ReplaceSound or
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
	"pkg/resume.deleteStateNoting": "the removal of the parent snapshot beside a resume state once the state, its " +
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
var soundMethods = []string{"internal/keep.Record.ReplaceSound", "internal/keep.Record.RemoveSound"}

// mutatorPrefixes are the names of the owners' functions that write over,
// remove or change a record (#3170 review, round 3, item 3): each declared
// in an owner that returns an error is a mutator (guard.ownerMutators),
// whose error no caller may discard, and which no code uses but by calling
// it.
var mutatorPrefixes = []string{"Save", "Delete", "Remove", "Replace", "Record", "Update", "Mark", "Cleanup", "Clean",
	"Refresh", "save", "delete", "remove", "replace"}

// keepMutators are the keep package's own whose error no caller may
// discard: a keep.Record's writes and removals, and the checks of records
// that are one unit. Whether each is a function or a method the guard reads
// from internal/keep's declarations, not from this list.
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

// recordWrites and recordRemovals are the keep.Record methods that run a
// write, or a removal, they are given once a read of the record lets them.
var (
	recordWrites   = []string{"internal/keep.Record.Replace", "internal/keep.Record.ReplaceSound"}
	recordRemovals = []string{"internal/keep.Record.Remove", "internal/keep.Record.RemoveSound",
		"internal/keep.Record.RemoveAsAsked"}
)

// osMutators are the os functions, and the file methods, that write,
// create, move or remove a file. An os.OpenFile whose flags are a constant
// that neither writes nor creates is a read.
var osMutators = map[string]bool{"os.Remove": true, "os.RemoveAll": true, "os.Rename": true, "os.WriteFile": true,
	"os.Truncate": true, "os.Create": true, "os.OpenFile": true, "os.Link": true, "os.Symlink": true,
	"os.File.WriteAt": true, "os.File.Truncate": true}

// statePaths are what makes a local state's path, a record's, in a package
// that doesn't own it: an os call given one, or a variable made from one,
// writes or removes a record outside its owner's keep.Record.
var statePaths = map[string]bool{"pkg/resume.GetStateDir": true, "pkg/resume.StateFileExtension": true,
	"pkg/resume.StateTempExtension": true, "pkg/resume.ParentSnapshotExtension": true,
	"pkg/restore.DefaultStoreDir": true, "pkg/manifestcache.Store.PendingPath": true,
	"pkg/manifestcache.Store.LastScanPath": true, "pkg/manifestcache.Store.RewritesPath": true,
	"pkg/manifestcache.Store.EntryPath": true, "cmd/cargoship/cmd.skippedStatePath": true}

// keepPath is internal/keep's import path.
const keepPath = modulePath + "/internal/keep"

// key names obj as the guard's lists do (see above), or "" for one of no
// package.
func key(obj types.Object) string {
	if obj == nil || obj.Pkg() == nil {
		return ""
	}
	path := obj.Pkg().Path()
	if dir, ok := strings.CutPrefix(path, modulePath+"/"); ok {
		path = dir
	}
	if fn, ok := obj.(*types.Func); ok {
		fn = fn.Origin()
		if recv := fn.Signature().Recv(); recv != nil {
			if n := namedOf(recv.Type()); n != nil {
				return path + "." + n.Obj().Name() + "." + fn.Name()
			}
		}
		return path + "." + fn.Name()
	}
	return path + "." + obj.Name()
}

// namedOf is the named type t is, or points to, as declared, or nil.
func namedOf(t types.Type) *types.Named {
	t = types.Unalias(t)
	if p, ok := t.(*types.Pointer); ok {
		t = types.Unalias(p.Elem())
	}
	n, _ := t.(*types.Named)
	if n != nil {
		n = n.Origin()
	}
	return n
}

// typeKey is the key of t's named type, or "".
func typeKey(t types.Type) string {
	if n := namedOf(t); n != nil {
		return key(n.Obj())
	}
	return ""
}

// nameOf returns the identifier e names: itself, a selector's, through
// parentheses and a generic function's type arguments (f[T]), or nil.
func nameOf(e ast.Expr) *ast.Ident {
	for {
		switch x := e.(type) {
		case *ast.ParenExpr:
			e = x.X
		case *ast.IndexExpr:
			e = x.X
		case *ast.IndexListExpr:
			e = x.X
		case *ast.Ident:
			return x
		case *ast.SelectorExpr:
			return x.Sel
		default:
			return nil
		}
	}
}

// calleeOf is the function or method call calls, or nil for a call of a
// value, a conversion or a builtin.
func calleeOf(info *types.Info, call *ast.CallExpr) *types.Func {
	id := nameOf(call.Fun)
	if id == nil {
		return nil
	}
	fn, _ := info.Uses[id].(*types.Func)
	return fn
}

// returnsError reports whether fn's last result is an error.
func returnsError(fn *types.Func) bool {
	r := fn.Signature().Results()
	return r.Len() > 0 && types.Identical(r.At(r.Len()-1).Type(), types.Universe.Lookup("error").Type())
}

// span is a source range, [pos, end).
type span struct{ pos, end token.Pos }

func (s span) holds(p token.Pos) bool { return p >= s.pos && p < s.end }

// within reports whether p is in one of spans.
func within(spans []span, p token.Pos) bool {
	return slices.ContainsFunc(spans, func(s span) bool { return s.holds(p) })
}

// argSpans returns the ranges of the arguments of each call in n of a
// function or method of keys: of a keep.Record method, the write or the
// removal it runs, a literal or a value.
func argSpans(info *types.Info, n ast.Node, keys []string) []span {
	var out []span
	ast.Inspect(n, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		if fn := calleeOf(info, call); fn != nil && slices.Contains(keys, key(fn)) {
			for _, a := range call.Args {
				out = append(out, span{a.Pos(), a.End()})
			}
		}
		return true
	})
	return out
}

// scope is a top-level declaration's range and the key of what it declares.
type scope struct {
	span
	key string
}

// declScopes returns the ranges of f's top-level declarations, each with
// the key of what it declares: a function's or a method's, or a
// package-level variable's, by its first name, whose initializer, as a
// function literal, is code as a function's is.
func declScopes(c *checked, f *ast.File) []scope {
	var out []scope
	for _, decl := range f.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			k := key(c.info.Defs[d.Name])
			if k == "" {
				k = c.dir + "." + d.Name.Name
			}
			out = append(out, scope{span{d.Pos(), d.End()}, k})
		case *ast.GenDecl:
			for _, s := range d.Specs {
				if vs, ok := s.(*ast.ValueSpec); ok && len(vs.Names) > 0 {
					out = append(out, scope{span{vs.Pos(), vs.End()}, c.dir + "." + vs.Names[0].Name})
				}
			}
		}
	}
	return out
}

// enclosing is the key of the declaration of scopes p is in, or "".
func enclosing(scopes []scope, p token.Pos) string {
	for _, s := range scopes {
		if s.holds(p) {
			return s.key
		}
	}
	return ""
}

// finding is a bypass the guard found: where, by which rule, and what.
type finding struct {
	at   token.Position
	rule string
	text string
}

func (f finding) String() string { return fmt.Sprintf("%s: %s", f.at, f.text) }

// lines are the findings of fs as the guard reports them, sorted.
func lines(fs []finding) []string {
	out := make([]string, 0, len(fs))
	for _, f := range fs {
		out = append(out, f.String())
	}
	slices.Sort(out)
	return out
}

// planted are the findings of fs as "LINE rule", sorted, for the tests of
// a planted source.
func planted(fs []finding) []string {
	out := make([]string, 0, len(fs))
	for _, f := range fs {
		out = append(out, fmt.Sprintf("%d %s", f.at.Line, f.rule))
	}
	slices.Sort(out)
	return out
}

// guard is the rule of the #3170 review's round 3, type-checked: the
// functions and methods whose error no caller may discard (mutators), and
// the types whose mutator methods a call of an interface's may run (impls).
type guard struct {
	m        *module
	mutators map[string]bool
	impls    []types.Type
	problems []string
}

// newGuard builds the guard of m's owners and internal/keep, and of
// plants', the packages a test planted. Its problems name each
// keepMutators and keepNotMutators name internal/keep doesn't declare, and
// each exported function or method of internal/keep that returns an error
// and neither names.
func newGuard(t *testing.T, m *module, plants ...*checked) *guard {
	t.Helper()
	g := &guard{m: m, mutators: map[string]bool{}}
	keepDecls := map[string]bool{}
	for _, c := range append(slices.Clone(m.pkgs), plants...) {
		switch {
		case c.dir == "internal/keep":
			g.keepMutators(c, keepDecls)
		case slices.Contains(owners, c.dir):
			g.ownerMutators(c)
		}
	}
	for name := range keepMutators {
		if !keepDecls[name] {
			g.problems = append(g.problems, fmt.Sprintf("the guard's keepMutators names %s, which internal/keep "+
				"doesn't declare as a function or method that returns an error", name))
		}
	}
	for name := range keepNotMutators {
		if !keepDecls[name] {
			g.problems = append(g.problems, fmt.Sprintf("the guard's keepNotMutators names %s, which internal/keep "+
				"doesn't declare as a function or method that returns an error", name))
		}
	}
	for _, dir := range append(slices.Clone(owners), "internal/keep") {
		pkg, err := m.imp.Import(modulePath + "/" + dir)
		require.NoError(t, err)
		g.impls = append(g.impls, g.implsOf(pkg)...)
	}
	require.NotEmpty(t, g.impls, "the guard found no type of a mutator method")
	return g
}

// funcs returns each function and method c declares.
func funcs(c *checked) []*types.Func {
	var out []*types.Func
	for _, cf := range c.files {
		for _, decl := range cf.file.Decls {
			if d, ok := decl.(*ast.FuncDecl); ok {
				if fn, ok := c.info.Defs[d.Name].(*types.Func); ok {
					out = append(out, fn)
				}
			}
		}
	}
	return out
}

// ownerMutators adds each function and method of c, an owner, that returns
// an error and whose name has a mutatorPrefixes prefix.
func (g *guard) ownerMutators(c *checked) {
	for _, fn := range funcs(c) {
		if returnsError(fn) && slices.ContainsFunc(mutatorPrefixes, func(p string) bool {
			return strings.HasPrefix(fn.Name(), p)
		}) {
			g.mutators[key(fn)] = true
		}
	}
}

// keepMutators adds each keepMutators function and method c, internal/keep,
// declares, records in decls each exported one that returns an error, and
// notes a problem for each such one neither keepMutators nor
// keepNotMutators names.
func (g *guard) keepMutators(c *checked, decls map[string]bool) {
	for _, fn := range funcs(c) {
		if !fn.Exported() || !returnsError(fn) {
			continue
		}
		decls[fn.Name()] = true
		_, not := keepNotMutators[fn.Name()]
		switch {
		case keepMutators[fn.Name()]:
			g.mutators[key(fn)] = true
		case !not:
			g.problems = append(g.problems, fmt.Sprintf("%s: internal/keep declares %s, which returns an error, "+
				"and the guard's keepMutators and keepNotMutators name neither", g.m.fset.Position(fn.Pos()), fn.Name()))
		}
	}
}

// implsOf returns a pointer to each named type of pkg with a mutator
// method, as a call of an interface it satisfies may run one.
func (g *guard) implsOf(pkg *types.Package) []types.Type {
	var out []types.Type
	for _, name := range pkg.Scope().Names() {
		tn, ok := pkg.Scope().Lookup(name).(*types.TypeName)
		if !ok {
			continue
		}
		n, ok := tn.Type().(*types.Named)
		if !ok {
			continue
		}
		for m := range n.Methods() {
			if g.mutators[key(m)] {
				out = append(out, types.NewPointer(n))
				break
			}
		}
	}
	return out
}

// mutator returns the key of the mutator fn is, or runs: itself, or, for a
// method of an interface, the mutator method of a type of impls, or of c's
// own when c is an owner, that satisfies it. "" when it is none.
func (g *guard) mutator(c *checked, fn *types.Func) string {
	if fn == nil {
		return ""
	}
	if k := key(fn); g.mutators[k] {
		return k
	}
	recv := fn.Signature().Recv()
	if recv == nil {
		return ""
	}
	iface, ok := recv.Type().Underlying().(*types.Interface)
	if !ok {
		return ""
	}
	impls := g.impls
	if slices.Contains(owners, c.dir) || c.dir == "internal/keep" {
		impls = append(slices.Clone(impls), g.implsOf(c.pkg)...)
	}
	for _, t := range impls {
		if !types.Implements(t, iface) {
			continue
		}
		obj, _, _ := types.LookupFieldOrMethod(t, true, fn.Pkg(), fn.Name())
		if m, ok := obj.(*types.Func); ok && g.mutators[key(m)] {
			return key(m) + ", through " + key(fn)
		}
	}
	return ""
}

// report is what the guard's check of packages found.
type report struct {
	found    []finding
	checked  int // the writes it checked in the owners
	pathUses int // the local state paths outside their owners
	built    int // the keep.Records built
	declared map[string]bool
}

// check is the guard of the #3170 review's round-3 rule on pkgs: each
// write over, and each removal of, a local resume state, a parent
// snapshot, a restore job or a manifest cache record goes through a
// keep.Record, which reads it first and keeps it when the read refuses it
// (keep.MustKeep). In the packages that own them, each use of an os
// function that writes, moves or removes a file is in a write or a removal
// a keep.Record runs, in a raw writer, which only such a write uses, or in
// a function of others, with its reason. Anywhere in the module, one given
// a local state's path, or a variable made from one, is a bypass;
// keep.Record.ReplaceSound and RemoveSound, a sound replacement's, are
// used only where soundReplacements names it; no mutator's error is
// discarded; no mutator is used but by a call, or, an owner's, bound to a
// variable of the package, whose calls are then the mutator's (mutVals);
// internal/keep is imported by no dot import; and every keep.Record is
// built with a Name the table of kinds lists, of listed (round 4, rule F).
func (g *guard) check(pkgs []*checked, listed map[keep.Name]bool) *report {
	r := &report{declared: map[string]bool{}}
	for _, c := range pkgs {
		w := &walk{g: g, c: c, r: r, owner: slices.Contains(owners, c.dir)}
		if !w.owner {
			w.tainted, w.osVars = g.taint(c)
		}
		w.vals, w.binds = g.mutVals(c)
		for _, cf := range c.files {
			w.file(cf.file)
			r.found = append(r.found, recordNames(g.m, c, cf.file, listed, &r.built)...)
		}
	}
	return r
}

// walk is the guard's check of the files of a package, c.
type walk struct {
	g       *guard
	c       *checked
	r       *report
	owner   bool
	tainted map[types.Object]bool // made from a local state's path (taint)
	osVars  map[types.Object]bool // holding an os function that writes (taint)
	vals    map[types.Object]string
	binds   map[*ast.Ident]types.Object

	// Of the file it walks:
	scopes       []scope
	writes, runs []span
	called       map[*ast.Ident]*ast.CallExpr
}

// add adds the finding of rule at n.
func (w *walk) add(n ast.Node, rule, format string, args ...any) {
	w.r.found = append(w.r.found, finding{w.g.m.fset.Position(n.Pos()), rule, fmt.Sprintf(format, args...)})
}

// file is the check of f.
func (w *walk) file(f *ast.File) {
	c := w.c
	w.scopes = declScopes(c, f)
	for _, s := range w.scopes {
		w.r.declared[s.key] = true
	}
	w.writes = argSpans(c.info, f, recordWrites)
	w.runs = append(argSpans(c.info, f, recordRemovals), w.writes...)
	w.called = map[*ast.Ident]*ast.CallExpr{}
	ast.Inspect(f, func(n ast.Node) bool {
		if call, ok := n.(*ast.CallExpr); ok {
			if id := nameOf(call.Fun); id != nil {
				w.called[id] = call
			}
		}
		return true
	})
	for _, spec := range f.Imports {
		if spec.Name != nil && spec.Name.Name == "." && strings.Trim(spec.Path.Value, `"`) == keepPath {
			w.add(spec, "dot", "a dot import of internal/keep, whose names then read as the file's own")
		}
	}
	ast.Inspect(f, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.Ident:
			w.use(n)
		case *ast.CallExpr:
			if !w.owner && w.g.givesStatePath(c, n, w.tainted, w.osVars) {
				w.add(n, "path", "%s calls %s with a local state's path, outside its owner",
					enclosing(w.scopes, n.Pos()), exprString(n.Fun))
			}
		}
		return true
	})
	for call, form := range discardedCalls(f) {
		if k := w.mutator(call); k != "" {
			w.add(call, "discard", "%s discards the error of %s, a write or a removal of a local state record, %s",
				enclosing(w.scopes, call.Pos()), k, form)
		}
	}
}

// mutator returns the key of the mutator call runs: a function's or a
// method's, an interface's a mutator's type satisfies, or one a variable
// of mutVals holds. "" when it runs none.
func (w *walk) mutator(call *ast.CallExpr) string {
	if k := w.g.mutator(w.c, calleeOf(w.c.info, call)); k != "" {
		return k
	}
	if id := nameOf(call.Fun); id != nil {
		if k, ok := w.vals[w.c.info.Uses[id]]; ok {
			return k + ", through " + id.Name
		}
	}
	return ""
}

// use is the check of id, a use of an object.
func (w *walk) use(id *ast.Ident) {
	c := w.c
	obj := c.info.Uses[id]
	k := key(obj)
	if k == "" {
		return
	}
	in := enclosing(w.scopes, id.Pos())
	if !w.owner && statePaths[k] {
		w.r.pathUses++
	}
	call := w.called[id]
	if held, ok := w.vals[obj]; ok && call == nil && w.binds[id] == nil {
		w.add(id, "value", "%s uses %s, which holds %s, a write or a removal of a local state record, as a "+
			"value, which hides its error from the guard: call it, and handle the error", in, id.Name, held)
	}
	if _, ok := obj.(*types.Func); !ok {
		return
	}
	_, raw := rawWriters[in]
	_, other := others[in]
	if _, ok := soundReplacements[in]; !ok && slices.Contains(soundMethods, k) && c.dir != "internal/keep" {
		w.add(id, "sound", "%s uses %s, a sound replacement's, which only the functions the guard's "+
			"soundReplacements name may", in, k)
	}
	switch {
	case w.owner && osMutators[k]:
		if k == "os.OpenFile" && call != nil && len(call.Args) > 1 && !writesFlags(c.info, call.Args[1]) {
			break
		}
		w.r.checked++
		if !raw && !other && !within(w.runs, id.Pos()) {
			w.add(id, "outside", "%s uses %s outside a keep.Record's write or removal", in, k)
		}
	case w.owner && rawWriters[k] != "" && !raw:
		w.r.checked++
		if !within(w.writes, id.Pos()) {
			w.add(id, "raw", "%s uses %s, a raw writer of a record, outside a write a keep.Record's Replace runs",
				in, k)
		}
	}
	if call != nil || !w.g.mutators[k] {
		return
	}
	switch to := w.binds[id]; {
	case to == nil, strings.HasPrefix(k, "internal/keep."):
		w.add(id, "value", "%s uses %s, a write or a removal of a local state record, as a value, which hides its "+
			"error from the guard: call it, and handle the error", in, k)
	case to.Exported() && to.Parent() == c.pkg.Scope():
		w.add(id, "value", "%s binds %s, a write or a removal of a local state record, to %s, which other "+
			"packages may call unseen: keep it to the package", in, k, to.Name())
	}
}

// blank is what a value assigned to _ is bound to.
var blank = types.NewVar(token.NoPos, nil, "_", types.Typ[types.Invalid])

// mutVals returns c's variables, and struct fields, that hold an owner's
// mutator, or hold what one of them holds, each with the mutator's key
// (vals), by assignment or declaration of that alone, and the identifiers
// of those values each with the variable it is bound to (binds). A call of
// one of vals is a call of its mutator, so the guard sees its error too.
func (g *guard) mutVals(c *checked) (vals map[types.Object]string, binds map[*ast.Ident]types.Object) {
	vals, binds = map[types.Object]string{}, map[*ast.Ident]types.Object{}
	for changed := true; changed; {
		changed = false
		mark := func(lhs, rhs []ast.Expr) {
			if len(lhs) != len(rhs) {
				return
			}
			for i, l := range lhs {
				id, val := nameOf(l), nameOf(rhs[i])
				if id == nil || val == nil {
					continue
				}
				obj := c.info.Defs[id]
				if obj == nil {
					obj = c.info.Uses[id]
				}
				if id.Name == "_" {
					obj = blank // a value dropped, which nothing can call
				}
				held := ""
				if fn, ok := c.info.Uses[val].(*types.Func); ok && g.mutators[key(fn)] {
					held = key(fn)
				} else if k, ok := vals[c.info.Uses[val]]; ok {
					held = k
				}
				if obj == nil || held == "" {
					continue
				}
				binds[val] = obj
				if _, ok := vals[obj]; !ok && obj != blank {
					vals[obj], changed = held, true
				}
			}
		}
		for _, cf := range c.files {
			ast.Inspect(cf.file, func(n ast.Node) bool {
				switch n := n.(type) {
				case *ast.AssignStmt:
					mark(n.Lhs, n.Rhs)
				case *ast.ValueSpec:
					lhs := make([]ast.Expr, len(n.Names))
					for i, id := range n.Names {
						lhs[i] = id
					}
					mark(lhs, n.Values)
				case *ast.KeyValueExpr:
					mark([]ast.Expr{n.Key}, []ast.Expr{n.Value})
				}
				return true
			})
		}
	}
	return vals, binds
}

// writesFlags reports whether flags, an os.OpenFile's, write or create: a
// constant with a flag that writes or creates, or what isn't a constant.
func writesFlags(info *types.Info, flags ast.Expr) bool {
	tv, ok := info.Types[flags]
	if !ok || tv.Value == nil {
		return true
	}
	v, ok := constant.Int64Val(constant.ToInt(tv.Value))
	return !ok || v&int64(os.O_WRONLY|os.O_RDWR|os.O_CREATE|os.O_TRUNC|os.O_APPEND) != 0
}

// taint returns c's variables, and struct fields, made by assignment or
// declaration from a local state's path, or from one made from one
// (tainted), and those that hold an os function that writes, or one that
// holds one (osVars).
func (g *guard) taint(c *checked) (tainted, osVars map[types.Object]bool) {
	tainted, osVars = map[types.Object]bool{}, map[types.Object]bool{}
	for changed := true; changed; {
		changed = false
		mark := func(lhs, rhs []ast.Expr) {
			for i, l := range lhs {
				id := nameOf(l)
				if id == nil || id.Name == "_" {
					continue
				}
				obj := c.info.Defs[id]
				if obj == nil {
					obj = c.info.Uses[id]
				}
				if obj == nil {
					continue
				}
				if !tainted[obj] && slices.ContainsFunc(rhs, func(e ast.Expr) bool { return g.holds(c, e, tainted) }) {
					tainted[obj], changed = true, true
				}
				if len(lhs) == len(rhs) && !osVars[obj] && g.osValue(c, rhs[i], osVars) {
					osVars[obj], changed = true, true
				}
			}
		}
		for _, cf := range c.files {
			ast.Inspect(cf.file, func(n ast.Node) bool {
				switch n := n.(type) {
				case *ast.AssignStmt:
					mark(n.Lhs, n.Rhs)
				case *ast.ValueSpec:
					lhs := make([]ast.Expr, len(n.Names))
					for i, id := range n.Names {
						lhs[i] = id
					}
					mark(lhs, n.Values)
				case *ast.KeyValueExpr:
					mark([]ast.Expr{n.Key}, []ast.Expr{n.Value})
				}
				return true
			})
		}
	}
	return tainted, osVars
}

// holds reports whether e uses a local state's path or one of tainted.
func (g *guard) holds(c *checked, e ast.Expr, tainted map[types.Object]bool) bool {
	found := false
	ast.Inspect(e, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok {
			if obj := c.info.Uses[id]; obj != nil && (statePaths[key(obj)] || tainted[obj]) {
				found = true
			}
		}
		return !found
	})
	return found
}

// osValue reports whether e is an os function that writes, or one of
// osVars, as a value.
func (g *guard) osValue(c *checked, e ast.Expr, osVars map[types.Object]bool) bool {
	id := nameOf(e)
	if id == nil {
		return false
	}
	obj := c.info.Uses[id]
	return obj != nil && (osMutators[key(obj)] || osVars[obj])
}

// givesStatePath reports whether call, in c, which owns no record, gives a
// local state's path, or a variable made from one, to an os function that
// writes: as its call, as a call of a variable or a field that holds one,
// or as an argument beside one such function.
func (g *guard) givesStatePath(c *checked, call *ast.CallExpr, tainted, osVars map[types.Object]bool) bool {
	if !slices.ContainsFunc(call.Args, func(e ast.Expr) bool { return g.holds(c, e, tainted) }) {
		return false
	}
	return g.osValue(c, call.Fun, osVars) ||
		slices.ContainsFunc(call.Args, func(e ast.Expr) bool { return g.osValue(c, e, osVars) })
}

// exprString is e as written, for the guard's lines.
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

// discardedCalls returns the calls n discards the error of, each with the
// form it discards it in (#3170 review, round 3, item 3): as a statement
// of its own, deferred or in a goroutine, the error, its last result, to
// `_` (round 7: with the results before it kept, too, as in
// "n, _ := f()"), or checked only for nil by an if with no else, which
// drops any error it returns. Every node is walked, a package-level
// variable's initializer's too.
func discardedCalls(n ast.Node) map[*ast.CallExpr]string {
	out := map[*ast.CallExpr]string{}
	ast.Inspect(n, func(n ast.Node) bool {
		switch s := n.(type) {
		case *ast.ExprStmt:
			if c, ok := ast.Unparen(s.X).(*ast.CallExpr); ok {
				out[c] = "as a statement of its own"
			}
		case *ast.DeferStmt:
			out[s.Call] = "deferred, unchecked"
		case *ast.GoStmt:
			out[s.Call] = "in a goroutine, unchecked"
		case *ast.AssignStmt:
			for _, c := range blankCalls(s.Lhs, s.Rhs) {
				out[c] = "to _"
			}
		case *ast.ValueSpec:
			lhs := make([]ast.Expr, len(s.Names))
			for i, id := range s.Names {
				lhs[i] = id
			}
			for _, c := range blankCalls(lhs, s.Values) {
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

// blankCalls returns the calls of rhs whose error, the last result, lhs
// assigns to _: of one call's results, "n, _ := f()", or of one result
// each, "_, _ = f(), g()".
func blankCalls(lhs, rhs []ast.Expr) []*ast.CallExpr {
	blank := func(e ast.Expr) bool {
		id, ok := e.(*ast.Ident)
		return ok && id.Name == "_"
	}
	if len(rhs) == 1 {
		if c, ok := ast.Unparen(rhs[0]).(*ast.CallExpr); ok && len(lhs) > 0 && blank(lhs[len(lhs)-1]) {
			return []*ast.CallExpr{c}
		}
		return nil
	}
	var out []*ast.CallExpr
	for i := range min(len(lhs), len(rhs)) {
		if c, ok := ast.Unparen(rhs[i]).(*ast.CallExpr); ok && blank(lhs[i]) {
			out = append(out, c)
		}
	}
	return out
}

// nilOnly returns the call whose error s, an if with no else, checks only
// for nil: "if err := f(); err == nil {…}", or "if f() == nil {…}", with
// nil on either side.
func nilOnly(s *ast.IfStmt) (*ast.CallExpr, bool) {
	if s.Else != nil {
		return nil, false
	}
	cond, ok := ast.Unparen(s.Cond).(*ast.BinaryExpr)
	if !ok || cond.Op != token.EQL {
		return nil, false
	}
	x := cond.X
	if id, ok := x.(*ast.Ident); ok && id.Name == "nil" {
		x = cond.Y
	} else if id, ok := cond.Y.(*ast.Ident); !ok || id.Name != "nil" {
		return nil, false
	}
	if c, ok := ast.Unparen(x).(*ast.CallExpr); ok {
		return c, true
	}
	errVar, ok := x.(*ast.Ident)
	if !ok || s.Init == nil {
		return nil, false
	}
	init, ok := s.Init.(*ast.AssignStmt)
	if !ok || len(init.Rhs) != 1 {
		return nil, false
	}
	c, ok := ast.Unparen(init.Rhs[0]).(*ast.CallExpr)
	if !ok {
		return nil, false
	}
	last, ok := init.Lhs[len(init.Lhs)-1].(*ast.Ident)
	return c, ok && last.Name == errVar.Name
}

// recordNames returns a finding for each keep.Record f, a file of c,
// builds, or names, with no Name, or with one listed, the table of kinds's
// names, doesn't list (#3170 review, round 4, rule F): a Name is a
// constant of the keep package, keep.X, whose value listed holds. A
// record's Name set by an assignment is held to the same rule. It counts
// in built the records built.
func recordNames(m *module, c *checked, f *ast.File, listed map[keep.Name]bool, built *int) []finding {
	if c.dir == "internal/keep" {
		return nil
	}
	var found []finding
	add := func(n ast.Node, why string) {
		found = append(found, finding{m.fset.Position(n.Pos()), "kind", "a keep.Record " + why})
	}
	ast.Inspect(f, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.CompositeLit:
			if typeKey(c.info.Types[n].Type) != "internal/keep.Record" || len(n.Elts) == 0 {
				return true // keep.Record{}, the zero record of an error, is no record
			}
			*built++
			if why := unlistedName(c.info, n, listed); why != "" {
				add(n, why)
			}
		case *ast.AssignStmt:
			for i, l := range n.Lhs {
				sel, ok := l.(*ast.SelectorExpr)
				if !ok || len(n.Lhs) != len(n.Rhs) {
					continue
				}
				if s := c.info.Selections[sel]; s != nil && s.Kind() == types.FieldVal && s.Obj().Name() == "Name" &&
					typeKey(s.Recv()) == "internal/keep.Record" {
					if why := nameWhy(c.info, n.Rhs[i], listed); why != "" {
						add(l, why+", set by an assignment")
					}
				}
			}
		}
		return true
	})
	return found
}

// unlistedName says why lit, a keep.Record literal, names no record listed
// holds; "" when it names one.
func unlistedName(info *types.Info, lit *ast.CompositeLit, listed map[keep.Name]bool) string {
	for _, e := range lit.Elts {
		kv, ok := e.(*ast.KeyValueExpr)
		if !ok {
			return "built by position"
		}
		if k, ok := kv.Key.(*ast.Ident); !ok || k.Name != "Name" {
			continue
		}
		return nameWhy(info, kv.Value, listed)
	}
	return "with no Name, so of no kind the table of kinds lists"
}

// nameWhy says why v, a keep.Record's Name, names no record listed holds;
// "" when it is a constant of the keep package that listed holds.
func nameWhy(info *types.Info, v ast.Expr, listed map[keep.Name]bool) string {
	id := nameOf(v)
	var cst *types.Const
	if id != nil {
		cst, _ = info.Uses[id].(*types.Const)
	}
	if cst == nil || cst.Pkg() == nil || cst.Pkg().Path() != keepPath || typeKey(cst.Type()) != "internal/keep.Name" {
		return "whose Name isn't a constant of the keep package"
	}
	if !listed[keep.Name(constant.StringVal(cst.Val()))] {
		return fmt.Sprintf("named keep.%s, which the table of kinds doesn't list", cst.Name())
	}
	return ""
}

// listedNames is the names the table of kinds lists.
func listedNames() map[keep.Name]bool {
	listed := map[keep.Name]bool{}
	for _, n := range keep.Names() {
		listed[n] = true
	}
	return listed
}

// unbuiltWrites returns a finding for each of files, the module's files no
// platform of ciPlatforms builds, which no lane type-checks, that imports
// internal/keep or an owner, or, in an owner, calls an os function that
// writes, by the file's name of os: it may do neither, so the guard's
// type-checked rules don't miss it.
func unbuiltWrites(m *module, files []checkedFile) []finding {
	var found []finding
	for _, cf := range files {
		osName := ""
		for _, spec := range cf.file.Imports {
			path := strings.Trim(spec.Path.Value, `"`)
			dir, _ := strings.CutPrefix(path, modulePath+"/")
			if path == keepPath || slices.Contains(owners, dir) {
				found = append(found, finding{m.fset.Position(spec.Pos()), "unbuilt", fmt.Sprintf("%s, which no "+
					"platform CI runs the guard on builds, imports %s", cf.path, dir)})
			}
			if path == "os" {
				osName = "os"
				if spec.Name != nil {
					osName = spec.Name.Name
				}
			}
		}
		if !slices.Contains(owners, m.dirOf(cf)) || osName == "" {
			continue
		}
		ast.Inspect(cf.file, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			if x, ok := sel.X.(*ast.Ident); ok && x.Name == osName && osMutators["os."+sel.Sel.Name] {
				found = append(found, finding{m.fset.Position(sel.Pos()), "unbuilt", fmt.Sprintf("%s, which no "+
					"platform CI runs the guard on builds, uses os.%s", cf.path, sel.Sel.Name)})
			}
			return true
		})
	}
	return found
}

// TestLocalStateWritesGoThroughKeep is the guard of the #3170 review's
// round-3 rule, type-checked (guard.check): each write over, and each
// removal of, a local state record goes through a keep.Record, and the
// guard's lists name each function they let, with the reason.
func TestLocalStateWritesGoThroughKeep(t *testing.T) {
	m := moduleOf(t)
	g := newGuard(t, m)
	r := g.check(m.pkgs, listedNames())
	found := append(slices.Clone(g.problems), lines(r.found)...)
	found = append(found, lines(unbuiltWrites(m, m.unbuilt))...)
	assert.Empty(t, found, "a write over or a removal of a local state, a parent snapshot, a restore job or a "+
		"manifest cache record goes through a keep.Record (#3170 review, round 3), or the guard's lists name the "+
		"function, with the reason:\n%s", strings.Join(found, "\n"))
	for _, list := range []map[string]string{rawWriters, others, soundReplacements} {
		for key, why := range list {
			assert.True(t, r.declared[key], "the guard names %s (%s), which is declared nowhere", key, why)
			assert.NotEmpty(t, why, "%s: the guard gives no reason", key)
		}
	}
	for key := range statePaths {
		assert.True(t, r.declared[key], "the guard's statePaths names %s, which is declared nowhere", key)
	}
	for _, k := range append(append(slices.Clone(soundMethods), recordWrites...), recordRemovals...) {
		assert.True(t, g.mutators[k], "the guard names %s, which isn't a mutator of internal/keep", k)
	}
	assert.Greater(t, r.checked, 15, "the guard found next to no writes in the packages that own the records")
	assert.Greater(t, r.pathUses, 5, "the guard found next to no local state paths outside their owners")
	assert.Greater(t, r.built, 5, "the guard found next to no keep.Records built")
}

// TestGuard_FindsADiscardedError pins the discard rule on a planted source,
// type-checked: each form a mutator's error is discarded in, of a function,
// of a method and of a keep.Record's, and none of those it is handled in.
// Round 7, finding 3: a partial blank assignment, "n, _ := f()", a callee
// in parentheses, an aliased import, a method expression and an interface
// a mutator's type satisfies were ways past the guard's names.
func TestGuard_FindsADiscardedError(t *testing.T) {
	const src = `package p

import (
	"os"

	"github.com/scttfrdmn/cargoship/internal/keep"
	"github.com/scttfrdmn/cargoship/pkg/restore"
	res "github.com/scttfrdmn/cargoship/pkg/resume"
)

type deleter interface{ Delete(id string) error }

type closer interface{ Close() error }

func f(store *restore.Store, job *restore.Job, s *res.UploadState, rec keep.Record, d deleter, c closer) error {
	_ = store.Save(job)
	res.SaveState(s)
	defer store.Delete("x")
	go res.SaveState(s)
	if err := store.Delete("x"); err == nil {
		return nil
	}
	if res.SaveState(s) == nil {
		return nil
	}
	_ = rec.Remove(func(string) error { return nil })
	n, _ := rec.RemoveSound(nil)
	(res.SaveState)(s)
	(*restore.Store).Delete(store, "x")
	d.Delete("x")
	if nil == store.Save(job) {
		return nil
	}
	if err := store.Save(job); err != nil {
		return err
	}
	err := res.SaveState(s)
	if err := store.Delete("x"); err == nil {
		_ = n
	} else {
		return err
	}
	c.Close()
	_ = os.Remove("p")
	return err
}
`
	m := moduleOf(t)
	p := m.plant(t, "cmd/p", "p.go", src)
	r := newGuard(t, m).check([]*checked{p}, listedNames())
	var got []string
	for _, f := range r.found {
		if f.rule == "discard" {
			_, form, _ := strings.Cut(f.text, "a local state record, ")
			got = append(got, fmt.Sprintf("%d %s", f.at.Line, form))
		}
	}
	slices.Sort(got)
	assert.Equal(t, []string{"16 to _", "17 as a statement of its own", "18 deferred, unchecked",
		"19 in a goroutine, unchecked", "20 checked only for nil, by an if with no else",
		"23 checked only for nil, by an if with no else", "26 to _", "27 to _", "28 as a statement of its own",
		"29 as a statement of its own", "30 as a statement of its own",
		"31 checked only for nil, by an if with no else"}, got,
		"each discard, and none of the handled calls:\n%s", strings.Join(lines(r.found), "\n"))
}

// TestGuard_FindsADiscardedErrorOfTheKeepPackage pins #3170 review, round
// 6, on the guard's own set of mutators: a discarded keep.CheckSound, a
// function of the package, in either form, keep.Check and RemoveSound are
// each found, and not AsDamaged, which writes nothing. Each function and
// method of internal/keep is classed as it is declared now.
func TestGuard_FindsADiscardedErrorOfTheKeepPackage(t *testing.T) {
	const src = `package p

import "github.com/scttfrdmn/cargoship/internal/keep"

func f(state, snap keep.Record) {
	_ = keep.CheckSound("removed", state, snap)
	keep.CheckSound("removed", state, snap)
	_ = keep.Check("removed", state, snap)
	_, _ = snap.RemoveSound(nil)
	_ = keep.AsDamaged(nil)
}
`
	m := moduleOf(t)
	g := newGuard(t, m)
	require.Empty(t, g.problems)
	r := g.check([]*checked{m.plant(t, "cmd/p", "p.go", src)}, listedNames())
	assert.Equal(t, []string{"6 discard", "7 discard", "8 discard", "9 discard", "9 sound"}, planted(r.found),
		"%s", strings.Join(lines(r.found), "\n"))
}

// TestGuard_FindsAWriteOutsideAKeepRecord pins the guard's own rules on
// planted sources, so a guard that finds nothing is seen: in an owner, a
// removal outside a keep.Record and a raw writer used outside a Replace,
// and not the ones in them; outside the owners, a removal of a local
// state's path, through a variable made from it, through a variable that
// holds os.Remove and beside os.Remove given as a value; and ReplaceSound
// used where no sound replacement is named.
func TestGuard_FindsAWriteOutsideAKeepRecord(t *testing.T) {
	const owner = `package restore

import (
	"os"

	"github.com/scttfrdmn/cargoship/internal/keep"
)

type Store struct{ rec keep.Record }

func (s *Store) record(string) keep.Record { return s.rec }

func (s *Store) jobPath(id string) string { return id }

func (s *Store) writeJob(string, []byte) error { return nil }

func (s *Store) Delete(id string) error {
	if err := s.record(id).Remove(func(p string) error { return os.Remove(p) }); err != nil {
		return err
	}
	if err := s.record(id).Remove(os.Remove); err != nil {
		return err
	}
	return os.Remove(s.jobPath(id))
}

func (s *Store) Save(id string) error {
	if err := s.record(id).Replace(func() error { return s.writeJob(id, nil) }); err != nil {
		return err
	}
	w := s.writeJob
	_ = w
	return s.writeJob(id, nil)
}

func (s *Store) read(p string) error {
	f, err := os.OpenFile(p, os.O_RDONLY, 0)
	if err != nil {
		return err
	}
	return f.Close()
}
`
	const other = `package p

import (
	"os"
	"path/filepath"

	"github.com/scttfrdmn/cargoship/internal/keep"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

type remover struct{ rm func(string) error }

func apply(rm func(string) error, p string) error { return rm(p) }

func clean(id string, rec keep.Record) error {
	dir, _ := resume.GetStateDir()
	file := filepath.Join(dir, id+resume.StateFileExtension)
	if _, err := rec.ReplaceSound(func() error { return nil }); err != nil {
		return err
	}
	rm := os.Remove
	if err := rm(file); err != nil {
		return err
	}
	x := remover{rm: os.Remove}
	if err := x.rm(file); err != nil {
		return err
	}
	if err := apply(os.Remove, file); err != nil {
		return err
	}
	if err := os.Remove("elsewhere"); err != nil {
		return err
	}
	return os.Remove(file)
}
`
	m := moduleOf(t)
	o := m.plant(t, "pkg/restore", "plant.go", owner)
	p := m.plant(t, "cmd/p", "p.go", other)
	r := newGuard(t, m, o).check([]*checked{o, p}, listedNames())
	assert.Equal(t, []string{"24 outside", "31 raw", "33 raw"}, planted(in(r.found, "plant.go")),
		"%s", strings.Join(lines(r.found), "\n"))
	assert.Equal(t, []string{"18 sound", "22 path", "26 path", "29 path", "35 path"}, planted(in(r.found, "p.go")),
		"%s", strings.Join(lines(r.found), "\n"))
}

// in returns those of fs in the file name.
func in(fs []finding, name string) []finding {
	var out []finding
	for _, f := range fs {
		if filepath.Base(f.at.Filename) == name {
			out = append(out, f)
		}
	}
	return out
}

// TestGuard_FindsAMutatorUsedAsAValue pins #3170 review, round 7, finding
// 3: a mutator used as a function value, or a method value, hid its error
// from every rule of the guard, as what calls the value may discard it. A
// keep mutator used but by a call is found, and so is an owner's given as
// an argument, or bound to an exported variable; one bound to a variable
// of the package is the mutator for the discard rule, so a discard of a
// call of the variable is found; and a function that writes nothing isn't.
func TestGuard_FindsAMutatorUsedAsAValue(t *testing.T) {
	const src = `package p

import (
	"github.com/scttfrdmn/cargoship/internal/keep"
	"github.com/scttfrdmn/cargoship/pkg/restore"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

var seam = resume.SaveState

var Seam = resume.SaveState

func run(f func(string, ...keep.Record) error) error { return f("x") }

func runSave(f func(*resume.UploadState) error) error { return f(nil) }

func f(store *restore.Store, rec keep.Record) error {
	save := resume.SaveState
	del := (*restore.Store).Delete
	rm := rec.Remove
	sv := store.Save
	tag := keep.AsDamaged
	_, _ = rm, tag
	save(nil)
	if err := del(store, "x"); err != nil {
		return err
	}
	_ = sv(nil)
	seam(nil)
	if err := runSave(save); err != nil {
		return err
	}
	return run(keep.CheckSound)
}
`
	m := moduleOf(t)
	r := newGuard(t, m).check([]*checked{m.plant(t, "cmd/p", "p.go", src)}, listedNames())
	assert.Equal(t, []string{"11 value", "20 value", "24 discard", "28 discard", "29 discard", "30 value",
		"33 value"}, planted(r.found), "%s", strings.Join(lines(r.found), "\n"))
}

// TestGuard_FindsADiscardOutsideAFunction pins #3170 review, round 7,
// finding 3: the guard read only the bodies of functions, so a
// package-level variable's initializer, a function literal or a call, went
// unseen. Every node of a file is read now.
func TestGuard_FindsADiscardOutsideAFunction(t *testing.T) {
	const src = `package p

import "github.com/scttfrdmn/cargoship/pkg/resume"

var g = func() { resume.SaveState(nil) }

var _ = resume.SaveState(nil)

var h = func() error { return resume.SaveState(nil) }
`
	m := moduleOf(t)
	r := newGuard(t, m).check([]*checked{m.plant(t, "cmd/p", "p.go", src)}, listedNames())
	assert.Equal(t, []string{"5 discard", "7 discard"}, planted(r.found), "%s", strings.Join(lines(r.found), "\n"))
	assert.Contains(t, lines(r.found)[0], "cmd/p.g discards")
}

// TestGuard_FindsADotImportOfKeep pins #3170 review, round 7, finding 3:
// a dot import of internal/keep is refused, and a discard through it is
// found as one through the package's name is.
func TestGuard_FindsADotImportOfKeep(t *testing.T) {
	const src = `package p

import . "github.com/scttfrdmn/cargoship/internal/keep"

func f(state Record) {
	CheckSound("removed", state)
	_ = Record{Name: ResumeState, What: "x"}
}
`
	m := moduleOf(t)
	r := newGuard(t, m).check([]*checked{m.plant(t, "cmd/p", "p.go", src)}, listedNames())
	assert.Equal(t, []string{"3 dot", "6 discard"}, planted(r.found), "%s", strings.Join(lines(r.found), "\n"))
	assert.Equal(t, 1, r.built, "the record is read through the dot import")
}

// TestGuard_FindsADiscardedErrorOfAGenericMutator pins #3170 review, round
// 7, finding 3: a generic function's call with its type arguments,
// "f[T](x)", and a generic type's method's, are calls of the mutator.
func TestGuard_FindsADiscardedErrorOfAGenericMutator(t *testing.T) {
	const src = `package restore

type Set[T any] struct{ v T }

func (s *Set[T]) SaveAll() error { return nil }

func SaveEach[T any](v T) error { return nil }

func use(s *Set[int]) {
	SaveEach[int](1)
	SaveEach(2)
	_ = s.SaveAll()
	f := SaveEach[string]
	f("x")
}
`
	m := moduleOf(t)
	o := m.plant(t, "pkg/restore", "plant.go", src)
	r := newGuard(t, m, o).check([]*checked{o}, listedNames())
	assert.Equal(t, []string{"10 discard", "11 discard", "12 discard", "14 discard"}, planted(r.found),
		"%s", strings.Join(lines(r.found), "\n"))
}

// TestGuard_ChecksTheFilesNoLaneBuilds pins the second line of the guard's
// reach: a file no platform CI runs the guard on builds isn't
// type-checked, so it may import neither internal/keep nor an owner, nor,
// in an owner, use an os function that writes.
func TestGuard_ChecksTheFilesNoLaneBuilds(t *testing.T) {
	const src = `//go:build plan9

package manifestcache

import (
	fs "os"

	"github.com/scttfrdmn/cargoship/internal/keep"
)

func drop(p string) error { _ = keep.Sound; _, _ = fs.Lstat(p); return fs.Remove(p) }
`
	m := moduleOf(t)
	f := m.parse(t, filepath.Join(m.root, "pkg", "manifestcache", "plant_other.go"), src)
	assert.Equal(t, []string{"11 unbuilt", "8 unbuilt"}, planted(unbuiltWrites(m, []checkedFile{f})))
	for _, cf := range m.unbuilt {
		assert.NotContains(t, cf.path, "_test.go")
	}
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

// keepNames returns the keep package's constants of type Name, by
// identifier, as the package declares them.
func keepNames(t *testing.T) map[string]keep.Name {
	t.Helper()
	names := map[string]keep.Name{}
	for _, c := range moduleOf(t).pkgs {
		if c.dir != "internal/keep" {
			continue
		}
		for _, id := range c.pkg.Scope().Names() {
			if cst, ok := c.pkg.Scope().Lookup(id).(*types.Const); ok && typeKey(cst.Type()) == "internal/keep.Name" {
				names[id] = keep.Name(constant.StringVal(cst.Val()))
			}
		}
	}
	require.NotEmpty(t, names, "internal/keep declares no Name")
	return names
}

// TestGuard_FindsARecordOfNoKind pins recordNames on a planted source: a
// keep.Record with no Name, one built by position, one whose Name isn't a
// keep constant, a string or a constant of the file's own, and one whose
// Name an assignment sets so are each found; one the table lists, and the
// zero record, aren't. One named by a keep constant the table doesn't list
// is found too.
func TestGuard_FindsARecordOfNoKind(t *testing.T) {
	const src = `package p

import "github.com/scttfrdmn/cargoship/internal/keep"

const mine keep.Name = "resume state"

func a() keep.Record { return keep.Record{What: "x", Path: "p"} }
func b() keep.Record { return keep.Record{Name: mine, What: "x"} }
func c() keep.Record { return keep.Record{Name: "resume state", What: "x"} }
func d() keep.Record { return keep.Record{Name: keep.ResumeState, What: "x"} }
func e() (keep.Record, error) { return keep.Record{}, nil }
func f() keep.Record { r := keep.Record{}; r.Name = "resume state"; return r }
func g() keep.Record { return keep.Record{keep.ResumeState, "x", "p", nil, nil} }
`
	m := moduleOf(t)
	p := m.plant(t, "cmd/p", "p.go", src)
	built := 0
	var why []string
	for _, f := range recordNames(m, p, p.files[0].file, listedNames(), &built) {
		why = append(why, fmt.Sprintf("%d %s", f.at.Line, f.text))
	}
	assert.Equal(t, []string{"7 a keep.Record with no Name, so of no kind the table of kinds lists",
		"8 a keep.Record whose Name isn't a constant of the keep package",
		"9 a keep.Record whose Name isn't a constant of the keep package",
		"12 a keep.Record whose Name isn't a constant of the keep package, set by an assignment",
		"13 a keep.Record built by position"}, why)
	assert.Equal(t, 5, built)
	unlisted := listedNames()
	delete(unlisted, keep.ResumeState)
	why = nil
	for _, f := range recordNames(m, p, p.files[0].file, unlisted, &built) {
		why = append(why, fmt.Sprintf("%d %s", f.at.Line, f.text))
	}
	assert.Contains(t, why, "10 a keep.Record named keep.ResumeState, which the table of kinds doesn't list")
}

// TestGuard_ParsesTheOwners checks the guard reads the packages it guards.
func TestGuard_ParsesTheOwners(t *testing.T) {
	seen := map[string]bool{}
	for _, c := range moduleOf(t).pkgs {
		seen[c.dir] = true
	}
	for _, o := range append(slices.Clone(owners), "internal/keep", "cmd/cargoship/cmd", "pkg/pipeline") {
		_, err := os.Stat(filepath.Join("..", "..", o))
		require.NoError(t, err, o)
		assert.True(t, seen[o], "the guard reads %s", o)
	}
}

// cycleFile reports whether cf, a file of c, is of a cycle's code by its
// package and name: the pipeline, which a cycle runs, and the commands'
// files of the sync and ghostship cycles. It is the second line of the
// cycle's notes (TestCycleCode_SaysWhatAStateRemovalDidInTheCycle): a
// cycle's code in a file named otherwise is outside it, and the
// integration tests of a cycle's notes
// (cmd/cargoship/cmd/cycle_completed_notes_3170_integration_test.go) are
// the first.
func cycleFile(c *checked, cf checkedFile) bool {
	if c.dir == "pkg/pipeline" {
		return true
	}
	base := filepath.Base(cf.path)
	return c.dir == "cmd/cargoship/cmd" && (strings.HasPrefix(base, "sync") || strings.HasPrefix(base, "ghostship"))
}

// cycleStderr are the functions of a cycle's code that give a state
// removal's notes stderr, each with why: each is of a run outside a cycle.
var cycleStderr = map[string]string{
	"cmd/cargoship/cmd.cycleNotes.notes": "the notes of a run with no cycle's notes (nil), the sync command's and " +
		"a dry run's, which say them where the CLI says its warnings",
	"pkg/pipeline.Pipeline.deleteLocalState": "a run whose PipelineConfig.StateNotes is unset, an upload's, which " +
		"says them where the CLI says its warnings; a cycle's run sets them (newSyncPipelineConfig, which the " +
		"cycle's integration tests pin)",
}

// stderrNotes returns a finding for each use of stderr, os.Stderr or
// termsafe.Stderr, that pkgs' cycle files give a local resume state's
// removal as its notes, outside the functions cycleStderr names: as an
// argument of a call of pkg/resume, in a resume.Notes, or set as one's
// field. It marks in matched each cycleStderr function it let.
func stderrNotes(m *module, pkgs []*checked, matched map[string]bool) []finding {
	var found []finding
	for _, c := range pkgs {
		for _, cf := range c.files {
			if !cycleFile(c, cf) {
				continue
			}
			scopes := declScopes(c, cf.file)
			var notes []span
			ast.Inspect(cf.file, func(n ast.Node) bool {
				switch n := n.(type) {
				case *ast.CallExpr:
					if fn := calleeOf(c.info, n); fn != nil && fn.Pkg() != nil && fn.Pkg().Path() == modulePath+"/pkg/resume" {
						for _, a := range n.Args {
							notes = append(notes, span{a.Pos(), a.End()})
						}
					}
				case *ast.CompositeLit:
					if typeKey(c.info.Types[n].Type) == "pkg/resume.Notes" {
						notes = append(notes, span{n.Pos(), n.End()})
					}
				case *ast.AssignStmt:
					for i, l := range n.Lhs {
						sel, ok := l.(*ast.SelectorExpr)
						if s := c.info.Selections[sel]; ok && s != nil && typeKey(s.Recv()) == "pkg/resume.Notes" &&
							i < len(n.Rhs) {
							notes = append(notes, span{n.Rhs[i].Pos(), n.Rhs[i].End()})
						}
					}
				}
				return true
			})
			ast.Inspect(cf.file, func(n ast.Node) bool {
				id, ok := n.(*ast.Ident)
				if !ok {
					return true
				}
				if k := key(c.info.Uses[id]); (k == "os.Stderr" || k == "internal/termsafe.Stderr") && within(notes, id.Pos()) {
					in := enclosing(scopes, id.Pos())
					if _, ok := cycleStderr[in]; ok {
						matched[in] = true
						return true
					}
					found = append(found, finding{m.fset.Position(id.Pos()), "stderr", fmt.Sprintf("%s gives a "+
						"local resume state's removal %s as its notes, which is neither the cycle's heartbeat nor "+
						"the agent's log", in, k)})
				}
				return true
			})
		}
	}
	return found
}

// TestCycleCode_SaysWhatAStateRemovalDidInTheCycle pins #3170 review,
// rounds 6 and 7: a cycle's removal of a local resume state, its own once
// its run completes (the pipeline's), a pending version's once it is
// settled, and a retire's, says what it did beside the removal in the
// cycle's notes, which its heartbeat carries and the agent logs, never on
// stderr. In the cycle's code (cycleFile), stderr given a removal as its
// notes fails, but for a run outside a cycle (cycleStderr).
func TestCycleCode_SaysWhatAStateRemovalDidInTheCycle(t *testing.T) {
	m := moduleOf(t)
	matched := map[string]bool{}
	found := lines(stderrNotes(m, m.pkgs, matched))
	assert.Empty(t, found, "a cycle's removal of a local resume state says its notes in the cycle:\n%s",
		strings.Join(found, "\n"))
	for key, why := range cycleStderr {
		assert.True(t, matched[key], "the guard's cycleStderr names %s (%s), which gives no removal stderr", key, why)
	}
}

// TestGuard_FindsStderrNotesInACycle pins stderrNotes on planted sources:
// in a cycle's file, stderr given a removal of a state, in resume.NotesTo,
// a resume.Notes, one's field, or as the writer of RemoveStateAsAsked, is
// found; the cycle's own notes aren't, and nor is the same code in a file
// that isn't a cycle's.
func TestGuard_FindsStderrNotesInACycle(t *testing.T) {
	const src = `package cmd

import (
	"io"
	"os"

	"github.com/scttfrdmn/cargoship/internal/termsafe"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

func f(id string, w io.Writer) error {
	if err := resume.DeleteStateNoting(id, resume.NotesTo(termsafe.Stderr())); err != nil {
		return err
	}
	say := resume.Notes{Replaced: w, Warnings: os.Stderr}
	say.Replaced = termsafe.Stderr()
	if err := resume.RemoveStateAsAsked(id, os.Stderr); err != nil {
		return err
	}
	return resume.DeleteStateNoting(id, resume.NotesTo(w))
}
`
	m := moduleOf(t)
	for _, c := range []struct {
		name string
		want []string
	}{{"syncplant.go", []string{"12 stderr", "15 stderr", "16 stderr", "17 stderr"}}, {"plant.go", nil}} {
		p := m.plant(t, "cmd/cargoship/cmd", c.name, src)
		got := planted(stderrNotes(m, []*checked{p}, map[string]bool{}))
		if c.want == nil {
			assert.Empty(t, got, c.name)
			continue
		}
		assert.Equal(t, c.want, got, c.name)
	}
}
