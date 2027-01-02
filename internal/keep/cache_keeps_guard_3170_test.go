package keep_test

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/keep"
)

// cacheKeeps are the functions that write over, or remove, a record of
// keep.KindCache with keep.Record's plain Replace or Remove, which keep
// this release's own older form of the record and a damaged one, each
// with why that write or removal isn't a sound replacement (#3170 review,
// round 6, finding 5). Every other write over, and removal of, a cache
// record is a sound replacement (ReplaceSound, RemoveSound), which
// soundReplacements names with what makes it sound. A function in both is
// sound on one path and not on the other.
//
// The class is a removal, or a write, of a cache record that forgot its
// sound form: DeleteParentSnapshot removed the snapshot of an upload whose
// run was over with Remove, so it kept a damaged one, with no resume state
// left for it, and Store.Delete kept a damaged record of a source it
// removed.
var cacheKeeps = map[string]string{
	"pkg/manifestcache.Store.install": "a Save with no stamp of the bytes it caches (neither WithStamp nor " +
		"WithListedStamp): S3 vouches for none of them, so it writes over no entry a read refuses",
	"pkg/manifestcache.Store.SaveRewrites": "a record of the versions found rewritten, or its removal (SaveRewrites " +
		"of none), that no full version the store confirmed holds the place of: a damaged record is what makes the " +
		"next cycle upload a full version, so it stays (ClearRewrites is the sound removal)",
	"pkg/resume.saveParentSnapshot": "SaveParentSnapshot, a snapshot its caller doesn't say is a fresh listing of " +
		"the version made now (fresh unset), which vouches for nothing in place of the one there",
}

// recordTracer traces an expression in an owner's code to the Names of the
// keep.Records it may be: from the keep.Record literals the owners build,
// the functions that return them, and the variables made from either.
type recordTracer struct {
	consts map[string]keep.Name
	// results holds, by "dir.name" (a method's without its receiver), the
	// Names each result of a function that returns a keep.Record may be.
	results map[string][]map[keep.Name]bool
}

// traceIn is where an expression is traced: its package's directory, the
// imports of its file, and the body of the function it is in.
type traceIn struct {
	dir  string
	imp  map[string]string
	body *ast.BlockStmt
	seen map[string]bool // the variables being traced, against a cycle
}

// newRecordTracer learns, from files, the Names each function of the
// owners that returns a keep.Record may return, to a fixed point, as one
// that returns another's record learns it once the other is learned.
func newRecordTracer(files []parsed, consts map[string]keep.Name) *recordTracer {
	rt := &recordTracer{consts: consts, results: map[string][]map[keep.Name]bool{}}
	for changed := true; changed; {
		changed = false
		for _, pf := range files {
			if !slices.Contains(owners, pf.dir) {
				continue
			}
			imp := imports(pf.file)
			for _, decl := range pf.file.Decls {
				d, ok := decl.(*ast.FuncDecl)
				if ok && d.Body != nil && rt.learn(traceIn{dir: pf.dir, imp: imp, body: d.Body}, d) {
					changed = true
				}
			}
		}
	}
	return rt
}

// recordResults returns the indexes of d's results that are a keep.Record.
func recordResults(d *ast.FuncDecl) []int {
	var out []int
	if d.Type.Results == nil {
		return nil
	}
	i := 0
	for _, f := range d.Type.Results.List {
		n := max(len(f.Names), 1)
		for range n {
			if isRecordType(f.Type) {
				out = append(out, i)
			}
			i++
		}
	}
	return out
}

// learn adds the Names each keep.Record result of d, a function in, may
// be, from its return statements, and reports whether it learned one.
func (rt *recordTracer) learn(in traceIn, d *ast.FuncDecl) bool {
	idx := recordResults(d)
	if len(idx) == 0 {
		return false
	}
	key := in.dir + "." + d.Name.Name
	for len(rt.results[key]) <= slices.Max(idx) {
		rt.results[key] = append(rt.results[key], map[keep.Name]bool{})
	}
	learned := false
	ast.Inspect(d.Body, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.FuncLit:
			return false // its returns are its own
		case *ast.ReturnStmt:
			for _, i := range idx {
				if i >= len(n.Results) {
					continue
				}
				in.seen = map[string]bool{}
				for name := range rt.of(in, n.Results[i], 0) {
					if !rt.results[key][i][name] {
						rt.results[key][i][name], learned = true, true
					}
				}
			}
		}
		return true
	})
	return learned
}

// of returns the Names e, in in, may be: of its result i, for a call.
func (rt *recordTracer) of(in traceIn, e ast.Expr, i int) map[keep.Name]bool {
	out := map[keep.Name]bool{}
	switch e := e.(type) {
	case *ast.ParenExpr:
		return rt.of(in, e.X, i)
	case *ast.IndexExpr:
		return rt.of(in, e.X, 0)
	case *ast.CompositeLit:
		if isRecordType(e.Type) {
			if n, ok := rt.litName(e); ok {
				out[n] = true
			}
			return out
		}
		for _, el := range e.Elts { // a slice or an array of records
			if kv, ok := el.(*ast.KeyValueExpr); ok {
				el = kv.Value
			}
			maps.Copy(out, rt.of(in, el, 0))
		}
	case *ast.CallExpr:
		if rs := rt.results[rt.callKey(in, e)]; i < len(rs) {
			maps.Copy(out, rs[i])
		}
	case *ast.Ident:
		if in.seen[e.Name] {
			return out
		}
		in.seen[e.Name] = true
		defer delete(in.seen, e.Name)
		maps.Copy(out, rt.defs(in, e.Name))
	}
	return out
}

// defs returns the Names a variable named name, in in's body, may be, by
// each assignment to it, its declarations, and each range over records
// whose value it is.
func (rt *recordTracer) defs(in traceIn, name string) map[keep.Name]bool {
	out := map[keep.Name]bool{}
	assigned := func(lhs []*ast.Ident, rhs []ast.Expr) {
		for i, id := range lhs {
			switch {
			case id.Name != name:
			case len(rhs) == 1:
				maps.Copy(out, rt.of(in, rhs[0], i)) // a, b := f(), or a := b
			case i < len(rhs):
				maps.Copy(out, rt.of(in, rhs[i], 0))
			}
		}
	}
	ast.Inspect(in.body, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.AssignStmt:
			var lhs []*ast.Ident
			for _, l := range n.Lhs {
				id, _ := l.(*ast.Ident)
				if id == nil {
					id = &ast.Ident{Name: "_"}
				}
				lhs = append(lhs, id)
			}
			assigned(lhs, n.Rhs)
		case *ast.ValueSpec:
			assigned(n.Names, n.Values)
		case *ast.RangeStmt:
			if id, ok := n.Value.(*ast.Ident); ok && id.Name == name {
				maps.Copy(out, rt.of(in, n.X, 0))
			}
		}
		return true
	})
	return out
}

// callKey is the "dir.name" of the function call, in in, calls.
func (rt *recordTracer) callKey(in traceIn, call *ast.CallExpr) string {
	switch fun := call.Fun.(type) {
	case *ast.Ident:
		return in.dir + "." + fun.Name
	case *ast.SelectorExpr:
		if x, ok := fun.X.(*ast.Ident); ok && in.imp[x.Name] != "" {
			return in.imp[x.Name] + "." + fun.Sel.Name
		}
		return in.dir + "." + fun.Sel.Name
	}
	return ""
}

// litName is the Name lit, a keep.Record literal, is built with.
func (rt *recordTracer) litName(lit *ast.CompositeLit) (keep.Name, bool) {
	for _, e := range lit.Elts {
		kv, ok := e.(*ast.KeyValueExpr)
		if k, isIdent := kvKey(kv); !ok || !isIdent || k != "Name" {
			continue
		}
		sel, ok := kv.Value.(*ast.SelectorExpr)
		if !ok {
			return "", false
		}
		n, ok := rt.consts[sel.Sel.Name]
		return n, ok
	}
	return "", false
}

// kvKey is kv's key, when it is an identifier.
func kvKey(kv *ast.KeyValueExpr) (string, bool) {
	if kv == nil {
		return "", false
	}
	id, ok := kv.Key.(*ast.Ident)
	if !ok {
		return "", false
	}
	return id.Name, true
}

// plainMethods are keep.Record's writes and removals that aren't a sound
// replacement, which keep a record of keep.KindCache a read finds this
// release's own older form or damaged.
var plainMethods = []string{"Replace", "Remove"}

// cacheKept finds, in the owners' files of files, each call of a
// keep.Record's plain Replace or Remove on a record that may be of
// keep.KindCache, outside the functions cacheKeeps names, and each whose
// receiver the guard can't trace to a Name. hit holds each cacheKeeps
// function that calls one; checked counts the calls traced.
func cacheKept(files []parsed, consts map[string]keep.Name) (found []string, hit map[string]bool, checked int) {
	rt := newRecordTracer(files, consts)
	hit = map[string]bool{}
	for _, pf := range files {
		if !slices.Contains(owners, pf.dir) {
			continue
		}
		imp := imports(pf.file)
		for _, decl := range pf.file.Decls {
			d, ok := decl.(*ast.FuncDecl)
			if !ok || d.Body == nil {
				continue
			}
			key := funcKey(pf.dir, d)
			ast.Inspect(d.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				sel, isSel := selectorOf(call)
				if !ok || !isSel || !slices.Contains(plainMethods, sel.Sel.Name) || len(call.Args) != 1 {
					return true
				}
				if x, ok := sel.X.(*ast.Ident); ok && imp[x.Name] != "" {
					return true // a package's function, as strings.Replace
				}
				recv := types.ExprString(sel.X)
				if _, ok := notRecords[key+" "+recv]; ok {
					return true
				}
				checked++
				names := rt.of(traceIn{dir: pf.dir, imp: imp, body: d.Body, seen: map[string]bool{}}, sel.X, 0)
				at := pf.fset.Position(call.Pos())
				switch {
				case len(names) == 0:
					found = append(found, fmt.Sprintf("%s: %s calls %s.%s, which the guard can't trace to a "+
						"keep.Record's Name, so of no kind it knows", at, key, recv, sel.Sel.Name))
				case !cacheName(names):
				case cacheKeeps[key] != "":
					hit[key] = true
				default:
					found = append(found, fmt.Sprintf("%s: %s calls keep.Record.%s of %s (%s), a record of "+
						"keep.KindCache, which keeps this release's own older form of it and a damaged one: a sound "+
						"replacement is %sSound, with what makes it sound in soundReplacements, and one that isn't "+
						"says why it keeps in cacheKeeps", at, key, sel.Sel.Name, recv, nameList(names),
						sel.Sel.Name))
				}
				return true
			})
		}
	}
	slices.Sort(found)
	return found, hit, checked
}

// selectorOf is call's function, when it is a selector; false for a nil
// call.
func selectorOf(call *ast.CallExpr) (*ast.SelectorExpr, bool) {
	if call == nil {
		return nil, false
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	return sel, ok
}

// cacheName reports whether one of names is of keep.KindCache.
func cacheName(names map[keep.Name]bool) bool {
	for n := range names {
		if n.Kind() == keep.KindCache {
			return true
		}
	}
	return false
}

// nameList lists names, sorted.
func nameList(names map[keep.Name]bool) string {
	var out []string
	for n := range names {
		out = append(out, string(n))
	}
	slices.Sort(out)
	return strings.Join(out, ", ")
}

// TestCacheRecordsKeepOnlyWhereTheGuardSaysWhy is the guard of #3170
// review, round 6, finding 5: every write over, and removal of, a record
// of keep.KindCache is a sound replacement (ReplaceSound, RemoveSound,
// named in soundReplacements) or a plain one cacheKeeps names with why it
// keeps. A removal that forgot RemoveSound kept a damaged record whose
// owner was gone, as DeleteParentSnapshot did, with no resume state left
// for the snapshot.
func TestCacheRecordsKeepOnlyWhereTheGuardSaysWhy(t *testing.T) {
	found, hit, checked := cacheKept(moduleFiles(t), keepNames(t))
	assert.Empty(t, found, "a plain write over, or removal of, a cache record:\n%s", strings.Join(found, "\n"))
	assert.GreaterOrEqual(t, checked, 8, "the guard traced next to no keep.Record's Replace or Remove")
	for key := range cacheKeeps {
		assert.True(t, hit[key], "cacheKeeps names %s, which makes no plain write or removal of a cache record", key)
	}
}

// TestGuard_FindsAPlainRemovalOfACacheRecord pins cacheKept on a planted
// owner's source: a plain Remove or Replace of a parent snapshot, directly,
// by a variable a function's second result made, and in a range over
// records, and a Remove of a record given as a parameter, which the guard
// can't trace, are found; the resume state's, of KindState, and the sound
// removal aren't.
func TestGuard_FindsAPlainRemovalOfACacheRecord(t *testing.T) {
	const src = `package resume
import "github.com/scttfrdmn/cargoship/internal/keep"
func snapshotRecord(id string) keep.Record { return keep.Record{Name: keep.ParentSnapshot, What: id} }
func stateRecord(id string) keep.Record { return keep.Record{Name: keep.ResumeState, What: id} }
func stateRecords(id string) (keep.Record, keep.Record, error) { return stateRecord(id), snapshotRecord(id), nil }
func f(id string, given keep.Record) error {
	if err := snapshotRecord(id).Remove(nil); err != nil {
		return err
	}
	state, snap, _ := stateRecords(id)
	if err := state.Remove(nil); err != nil {
		return err
	}
	if err := snap.Replace(nil); err != nil {
		return err
	}
	for _, r := range []keep.Record{stateRecord(id), snapshotRecord(id)} {
		if err := r.Remove(nil); err != nil {
			return err
		}
	}
	if _, err := snap.RemoveSound(nil); err != nil {
		return err
	}
	return given.Remove(nil)
}`
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "p.go", src, 0)
	require.NoError(t, err)
	found, _, checked := cacheKept([]parsed{{dir: "pkg/resume", path: "p.go", file: f, fset: fset}}, keepNames(t))
	var lines []string
	for _, l := range found {
		_, at, _ := strings.Cut(l, "p.go:")
		lines = append(lines, at[:strings.Index(at, ":")])
	}
	assert.Equal(t, []string{"14", "18", "25", "7"}, lines, "the snapshot's plain Remove, its Replace, the "+
		"range's Remove, and the untraced one, and not the state's:\n%s", strings.Join(found, "\n"))
	assert.Equal(t, 5, checked)
}
