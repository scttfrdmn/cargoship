package manifest_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// manifestPkg is the import path of the package that defines Manifest.
const manifestPkg = "github.com/scttfrdmn/cargoship/pkg/manifest"

// viewReaders are the packages allowed to read a manifest with a view's
// state (FromViewJSON): the manifest cache, which saves a view with it.
var viewReaders = map[string]bool{"pkg/manifestcache": true}

// decodeBodies are the functions of pkg/manifest allowed to decode JSON
// into a Manifest: decodeManifest, the body of FromJSON and FromViewJSON,
// and parseListedJSON, which does so only after FromJSON refused the data
// as below the floor, to say why, and returns no manifest of it.
var decodeBodies = map[string]bool{"decodeManifest": true, "parseListedJSON": true}

// TestManifestsAreDecodedOnlyThroughTheEntryPoints pins the #3168 review.
// FromJSON is where a manifest's format, its floor, and the forms of the
// prefix, the upload IDs and the keys it records are checked, once, for
// every reader; FromViewJSON reads a merged view with its state, which
// records the prefix each entry is of, through the same checks. Production
// code that decodes into a Manifest itself, with json.Unmarshal or a
// Decoder, or a type that holds one, reads a manifest none of them checked:
// this fails on each such decode, and on each use of FromViewJSON outside
// the manifest cache, the one reader of a view's state.
func TestManifestsAreDecodedOnlyThroughTheEntryPoints(t *testing.T) {
	root := moduleRoot3168(t)
	found := decodeBypasses(t, root)
	require.Empty(t, found, "these decode a manifest without FromJSON, or read one with a view's state outside "+
		"pkg/manifestcache (#3168): read a manifest with manifest.FromJSON (or FromJSONAuto, ReadManifest), "+
		"which checks what it records, and a cached view only through pkg/manifestcache")
}

// decodeBypasses returns each decode into a Manifest, and each use of
// FromViewJSON, that the entry point rule doesn't allow in the Go files,
// tests aside, of the module at root and the modules under it, as
// rel:line: what.
func decodeBypasses(t *testing.T, root string) []string {
	t.Helper()
	dirs := map[string][]string{} // directory -> its Go files, tests aside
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
		if strings.HasSuffix(path, ".go") && !strings.HasSuffix(path, "_test.go") {
			dirs[filepath.Dir(path)] = append(dirs[filepath.Dir(path)], path)
		}
		return nil
	})
	require.NoError(t, err)
	var found []string
	for dir, files := range dirs {
		rel, _ := filepath.Rel(root, dir)
		found = append(found, packageBypasses(t, root, filepath.ToSlash(rel), files)...)
	}
	sort.Strings(found)
	return found
}

// packageBypasses is decodeBypasses of the package in files, at rel.
func packageBypasses(t *testing.T, root, rel string, files []string) []string {
	t.Helper()
	fset := token.NewFileSet()
	var parsed []*ast.File
	for _, path := range files {
		f, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		require.NoError(t, err)
		parsed = append(parsed, f)
	}
	self := rel == "pkg/manifest"
	// A type of the package that holds a Manifest, as a field, an element or
	// its definition, is one a decode into fills a Manifest of.
	holders := map[string]bool{}
	for changed := true; changed; {
		changed = false
		for _, f := range parsed {
			q := manifestName(f, self)
			for _, decl := range f.Decls {
				g, ok := decl.(*ast.GenDecl)
				if !ok || g.Tok != token.TYPE {
					continue
				}
				for _, spec := range g.Specs {
					ts := spec.(*ast.TypeSpec)
					if !holders[ts.Name.Name] && holdsManifest(ts.Type, q, self, holders) {
						holders[ts.Name.Name], changed = true, true
					}
				}
			}
		}
	}
	var out []string
	for i, f := range parsed {
		at := func(n ast.Node, what string) {
			p := fset.Position(n.Pos())
			r, _ := filepath.Rel(root, files[i])
			out = append(out, filepath.ToSlash(r)+":"+strconv.Itoa(p.Line)+": "+what)
		}
		q := manifestName(f, self)
		if q == "" && !self {
			continue // the file doesn't import pkg/manifest, and can name none of its types
		}
		// FromViewJSON, named anywhere but in the manifest cache.
		if !viewReaders[rel] {
			ast.Inspect(f, func(n ast.Node) bool {
				switch n := n.(type) {
				case *ast.SelectorExpr:
					if x, ok := n.X.(*ast.Ident); ok && !self && x.Name == q && n.Sel.Name == "FromViewJSON" {
						at(n, "uses manifest.FromViewJSON outside pkg/manifestcache")
					}
				case *ast.FuncDecl:
					if self && n.Name.Name == "FromViewJSON" && n.Recv == nil {
						return false // its definition
					}
				case *ast.Ident:
					if self && n.Name == "FromViewJSON" {
						at(n, "uses FromViewJSON outside pkg/manifestcache")
					}
				}
				return true
			})
		}
		for _, decl := range f.Decls {
			fn, _ := decl.(*ast.FuncDecl)
			if self && fn != nil && fn.Recv == nil && decodeBodies[fn.Name.Name] {
				continue
			}
			held := heldNames(decl, q, self, holders)
			ast.Inspect(decl, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				if dst := decodeTarget(call); dst != nil && fills(dst, q, self, holders, held) {
					at(call, "decodes into a Manifest")
				}
				return true
			})
		}
	}
	return out
}

// manifestName is the name f refers to pkg/manifest by, "" when it doesn't
// import it. In pkg/manifest itself (self) it is "", and Manifest is named
// bare.
func manifestName(f *ast.File, self bool) string {
	if self {
		return ""
	}
	for _, imp := range f.Imports {
		if p, _ := strconv.Unquote(imp.Path.Value); p == manifestPkg {
			if imp.Name != nil {
				return imp.Name.Name
			}
			return "manifest"
		}
	}
	return ""
}

// namesManifest reports whether e is the type name Manifest of pkg/manifest,
// as a file that refers to it by q names it, or a holder of one.
func namesManifest(e ast.Expr, q string, self bool, holders map[string]bool) bool {
	switch e := e.(type) {
	case *ast.Ident:
		return (self && e.Name == "Manifest") || holders[e.Name]
	case *ast.SelectorExpr:
		x, ok := e.X.(*ast.Ident)
		return ok && !self && q != "" && x.Name == q && e.Sel.Name == "Manifest"
	}
	return false
}

// holdsManifest reports whether the type e is or holds a Manifest: it, a
// pointer to one, a slice, array or map of them, or a struct with a field
// that holds one.
func holdsManifest(e ast.Expr, q string, self bool, holders map[string]bool) bool {
	found := false
	ast.Inspect(e, func(n ast.Node) bool {
		if x, ok := n.(ast.Expr); ok && namesManifest(x, q, self, holders) {
			found = true
		}
		_, isFunc := n.(*ast.FuncType) // a func value's parameters hold nothing decoded
		return !found && !isFunc
	})
	return found
}

// heldNames returns the names decl declares of a type that holds a
// Manifest: its parameters and results, its variables, and those it
// assigns a composite literal or new of such a type to.
func heldNames(decl ast.Decl, q string, self bool, holders map[string]bool) map[string]bool {
	held := map[string]bool{}
	fields := func(l *ast.FieldList) {
		if l == nil {
			return
		}
		for _, f := range l.List {
			if holdsManifest(f.Type, q, self, holders) {
				for _, n := range f.Names {
					held[n.Name] = true
				}
			}
		}
	}
	if fn, ok := decl.(*ast.FuncDecl); ok {
		fields(fn.Recv)
		fields(fn.Type.Params)
		fields(fn.Type.Results)
	}
	ast.Inspect(decl, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.FuncLit:
			fields(n.Type.Params)
			fields(n.Type.Results)
		case *ast.ValueSpec:
			for i, name := range n.Names {
				if (n.Type != nil && holdsManifest(n.Type, q, self, holders)) ||
					(i < len(n.Values) && makesHolder(n.Values[i], q, self, holders)) {
					held[name.Name] = true
				}
			}
		case *ast.AssignStmt:
			for i, lhs := range n.Lhs {
				if id, ok := lhs.(*ast.Ident); ok && i < len(n.Rhs) && len(n.Lhs) == len(n.Rhs) &&
					makesHolder(n.Rhs[i], q, self, holders) {
					held[id.Name] = true
				}
			}
		}
		return true
	})
	return held
}

// makesHolder reports whether e makes a value of a type that holds a
// Manifest: a composite literal of it, its address, or new of it.
func makesHolder(e ast.Expr, q string, self bool, holders map[string]bool) bool {
	if u, ok := e.(*ast.UnaryExpr); ok && u.Op == token.AND {
		e = u.X
	}
	switch e := e.(type) {
	case *ast.CompositeLit:
		return e.Type != nil && holdsManifest(e.Type, q, self, holders)
	case *ast.CallExpr:
		id, ok := e.Fun.(*ast.Ident)
		return ok && id.Name == "new" && len(e.Args) == 1 && holdsManifest(e.Args[0], q, self, holders)
	}
	return false
}

// decodeTarget returns the destination of call when it decodes: the second
// argument of an Unmarshal(data, v), as encoding/json's and YAML's, or the
// one of a Decode(v), as a Decoder's. It is nil for any other call.
func decodeTarget(call *ast.CallExpr) ast.Expr {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return nil
	}
	switch {
	case sel.Sel.Name == "Unmarshal" && len(call.Args) == 2:
		return call.Args[1]
	case sel.Sel.Name == "Decode" && len(call.Args) == 1:
		return call.Args[0]
	}
	return nil
}

// fills reports whether a decode into dst fills a Manifest: dst, or the
// value it takes the address of, is a name held names, a value made of a
// type that holds one, or a conversion to such a type.
func fills(dst ast.Expr, q string, self bool, holders, held map[string]bool) bool {
	if makesHolder(dst, q, self, holders) {
		return true
	}
	if u, ok := dst.(*ast.UnaryExpr); ok && u.Op == token.AND {
		dst = u.X
	}
	switch d := dst.(type) {
	case *ast.Ident:
		return held[d.Name]
	case *ast.CallExpr: // a conversion, (*manifest.Manifest)(p)
		return len(d.Args) == 1 && holdsManifest(d.Fun, q, self, holders)
	case *ast.ParenExpr:
		return fills(d.X, q, self, holders, held)
	}
	return false
}

// moduleRoot3168 is the directory of the go.mod above the test's.
func moduleRoot3168(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	require.NoError(t, err)
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		require.NotEqual(t, dir, parent, "no go.mod above the test")
		dir = parent
	}
}
