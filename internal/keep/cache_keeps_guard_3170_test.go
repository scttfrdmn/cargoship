package keep_test

import (
	"fmt"
	"go/ast"
	"go/constant"
	"go/types"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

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
// keep.Records it may be, type-checked: from the keep.Record literals the
// owners build, the functions and methods that return them, by the object
// each call resolves to, and the variables made from either, by object.
type recordTracer struct {
	pkgs []*checked
	// results holds, by the key of a function or a method that returns a
	// keep.Record, the Names each of its results may be.
	results map[string][]map[keep.Name]bool
}

// newRecordTracer learns, from pkgs' owners, the Names each function that
// returns a keep.Record may return, to a fixed point, as one that returns
// another's record learns it once the other is learned.
func newRecordTracer(pkgs []*checked) *recordTracer {
	rt := &recordTracer{pkgs: pkgs, results: map[string][]map[keep.Name]bool{}}
	for changed := true; changed; {
		changed = false
		for _, c := range pkgs {
			if !slices.Contains(owners, c.dir) {
				continue
			}
			for _, cf := range c.files {
				for _, decl := range cf.file.Decls {
					d, ok := decl.(*ast.FuncDecl)
					if ok && d.Body != nil && rt.learn(c, d) {
						changed = true
					}
				}
			}
		}
	}
	return rt
}

// recordResults returns the indexes of fn's results that are a keep.Record.
func recordResults(fn *types.Func) []int {
	var out []int
	r := fn.Signature().Results()
	for i := range r.Len() {
		if typeKey(r.At(i).Type()) == "internal/keep.Record" {
			out = append(out, i)
		}
	}
	return out
}

// learn adds the Names each keep.Record result of d, a function of c, may
// be, from its return statements, and reports whether it learned one.
func (rt *recordTracer) learn(c *checked, d *ast.FuncDecl) bool {
	fn, ok := c.info.Defs[d.Name].(*types.Func)
	if !ok {
		return false
	}
	idx := recordResults(fn)
	if len(idx) == 0 {
		return false
	}
	k := key(fn)
	for len(rt.results[k]) <= slices.Max(idx) {
		rt.results[k] = append(rt.results[k], map[keep.Name]bool{})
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
				for name := range rt.of(c, n.Results[i], 0, map[types.Object]bool{}) {
					if !rt.results[k][i][name] {
						rt.results[k][i][name], learned = true, true
					}
				}
			}
		}
		return true
	})
	return learned
}

// of returns the Names e, in c, may be: of its result i, for a call.
func (rt *recordTracer) of(c *checked, e ast.Expr, i int, seen map[types.Object]bool) map[keep.Name]bool {
	out := map[keep.Name]bool{}
	switch e := ast.Unparen(e).(type) {
	case *ast.IndexExpr:
		return rt.of(c, e.X, 0, seen)
	case *ast.CompositeLit:
		if typeKey(c.info.Types[e].Type) == "internal/keep.Record" {
			if n, ok := litName(c.info, e); ok {
				out[n] = true
			}
			return out
		}
		for _, el := range e.Elts { // a slice or an array of records
			if kv, ok := el.(*ast.KeyValueExpr); ok {
				el = kv.Value
			}
			maps.Copy(out, rt.of(c, el, 0, seen))
		}
	case *ast.CallExpr:
		if fn := calleeOf(c.info, e); fn != nil {
			if rs := rt.results[key(fn)]; i < len(rs) {
				maps.Copy(out, rs[i])
			}
		}
	case *ast.Ident:
		obj := c.info.Uses[e]
		if obj == nil || seen[obj] {
			return out
		}
		seen[obj] = true
		defer delete(seen, obj)
		maps.Copy(out, rt.defs(c, obj, seen))
	}
	return out
}

// defs returns the Names obj, a variable of c, may be, by each assignment
// to it, its declaration, and each range over records whose value it is.
func (rt *recordTracer) defs(c *checked, obj types.Object, seen map[types.Object]bool) map[keep.Name]bool {
	out := map[keep.Name]bool{}
	is := func(e ast.Expr) bool {
		id, ok := e.(*ast.Ident)
		return ok && (c.info.Defs[id] == obj || c.info.Uses[id] == obj)
	}
	assigned := func(lhs, rhs []ast.Expr) {
		for i, l := range lhs {
			switch {
			case !is(l):
			case len(rhs) == 1:
				maps.Copy(out, rt.of(c, rhs[0], i, seen)) // a, b := f(), or a := b
			case i < len(rhs):
				maps.Copy(out, rt.of(c, rhs[i], 0, seen))
			}
		}
	}
	for _, cf := range c.files {
		ast.Inspect(cf.file, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.AssignStmt:
				assigned(n.Lhs, n.Rhs)
			case *ast.ValueSpec:
				lhs := make([]ast.Expr, len(n.Names))
				for i, id := range n.Names {
					lhs[i] = id
				}
				assigned(lhs, n.Values)
			case *ast.RangeStmt:
				if n.Value != nil && is(n.Value) {
					maps.Copy(out, rt.of(c, n.X, 0, seen))
				}
			}
			return true
		})
	}
	return out
}

// litName is the Name lit, a keep.Record literal, is built with: the
// keep constant its Name resolves to.
func litName(info *types.Info, lit *ast.CompositeLit) (keep.Name, bool) {
	for _, e := range lit.Elts {
		kv, ok := e.(*ast.KeyValueExpr)
		if !ok {
			continue
		}
		if k, ok := kv.Key.(*ast.Ident); !ok || k.Name != "Name" {
			continue
		}
		id := nameOf(kv.Value)
		if id == nil {
			return "", false
		}
		cst, ok := info.Uses[id].(*types.Const)
		if !ok || cst.Pkg() == nil || cst.Pkg().Path() != keepPath || cst.Val().Kind() != constant.String {
			return "", false
		}
		return keep.Name(constant.StringVal(cst.Val())), true
	}
	return "", false
}

// plainMethods are keep.Record's writes and removals that aren't a sound
// replacement, which keep a record of keep.KindCache a read finds this
// release's own older form or damaged.
var plainMethods = []string{"internal/keep.Record.Replace", "internal/keep.Record.Remove"}

// cacheKept finds, in pkgs' owners, each call of a keep.Record's plain
// Replace or Remove, as go/types resolves it, on a record that may be of
// keep.KindCache, outside the functions cacheKeeps names, and each whose
// receiver the guard can't trace to a Name. hit holds each cacheKeeps
// function that calls one; checked counts the calls traced.
func cacheKept(m *module, pkgs []*checked) (found []string, hit map[string]bool, checked int) {
	rt := newRecordTracer(pkgs)
	hit = map[string]bool{}
	for _, c := range pkgs {
		if !slices.Contains(owners, c.dir) {
			continue
		}
		for _, cf := range c.files {
			scopes := declScopes(c, cf.file)
			ast.Inspect(cf.file, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				fn := calleeOf(c.info, call)
				sel, isSel := ast.Unparen(call.Fun).(*ast.SelectorExpr)
				if fn == nil || !isSel || !slices.Contains(plainMethods, key(fn)) {
					return true
				}
				checked++
				in := enclosing(scopes, call.Pos())
				names := rt.of(c, sel.X, 0, map[types.Object]bool{})
				recv := types.ExprString(sel.X)
				at := m.fset.Position(call.Pos())
				switch {
				case len(names) == 0:
					found = append(found, fmt.Sprintf("%s: %s calls %s.%s, which the guard can't trace to a "+
						"keep.Record's Name, so of no kind it knows", at, in, recv, sel.Sel.Name))
				case !cacheName(names):
				case cacheKeeps[in] != "":
					hit[in] = true
				default:
					found = append(found, fmt.Sprintf("%s: %s calls keep.Record.%s of %s (%s), a record of "+
						"keep.KindCache, which keeps this release's own older form of it and a damaged one: a sound "+
						"replacement is %sSound, with what makes it sound in soundReplacements, and one that isn't "+
						"says why it keeps in cacheKeeps", at, in, sel.Sel.Name, recv, nameList(names), sel.Sel.Name))
				}
				return true
			})
		}
	}
	slices.Sort(found)
	return found, hit, checked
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
	m := moduleOf(t)
	found, hit, checked := cacheKept(m, m.pkgs)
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
}
`
	m := moduleOf(t)
	p := m.plant(t, "pkg/resume", "plant.go", src)
	found, _, checked := cacheKept(m, []*checked{p})
	var lines []string
	for _, l := range found {
		_, at, _ := strings.Cut(l, "plant.go:")
		lines = append(lines, at[:strings.Index(at, ":")])
	}
	assert.Equal(t, []string{"12", "19", "23", "30"}, lines, "the snapshot's plain Remove, its Replace, the "+
		"range's Remove, and the untraced one, and not the state's:\n%s", strings.Join(found, "\n"))
	assert.Equal(t, 5, checked)
}
