package s3list_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// listings are the S3 operations that list keys, and take EncodingType.
var listings = map[string]bool{
	"ListObjectsV2": true, "ListObjects": true, "ListMultipartUploads": true, "ListObjectVersions": true,
}

// paginators are the SDK's paginators of listings.
var paginators = map[string]bool{
	"NewListObjectsV2Paginator": true, "NewListMultipartUploadsPaginator": true, "NewListObjectVersionsPaginator": true,
}

// TestNoRawListings fails on each listing in the module's code that doesn't
// go through this package (#2610). A listing that doesn't ask for its keys
// URL-encoded fails on a key holding a control character, and reads a CR in
// one as an LF, so it compares, deletes or books a key S3 doesn't hold.
//
// A listing is let through in two places: a method of the listing's own
// name, which hands the call on (a cache, a counter, a test double's
// wrapper), and a function that asks for the keys URL-encoded itself and
// decodes them (listStoredSizes), which this package's decoding mirrors.
func TestNoRawListings(t *testing.T) {
	root := moduleRoot(t)
	self := filepath.Join(root, "internal", "s3list")
	var found []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			name := d.Name()
			if path != root && (strings.HasPrefix(name, ".") || name == "vendor" || name == "testdata" ||
				name == "node_modules" || path == self || isModule(path)) {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		rel, _ := filepath.Rel(root, path)
		found = append(found, rawListings(t, path, filepath.ToSlash(rel))...)
		return nil
	})
	require.NoError(t, err)
	require.Empty(t, found, "these list S3 keys as XML carries them, which can't carry a control character "+
		"and reads a CR as an LF (#2610); list with internal/s3list (s3list.NewListObjectsV2Paginator, "+
		"s3list.ListObjectsV2, and the multipart and versions ones) instead")
}

// moduleRoot is the directory of the go.mod above the test's.
func moduleRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	require.NoError(t, err)
	for !isModule(dir) {
		parent := filepath.Dir(dir)
		require.NotEqual(t, dir, parent, "no go.mod above the test")
		dir = parent
	}
	return dir
}

func isModule(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, "go.mod"))
	return err == nil
}

// rawListings returns where file lists S3 keys other than through s3list,
// as rel:line: the call.
func rawListings(t *testing.T, file, rel string) []string {
	t.Helper()
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, file, nil, parser.SkipObjectResolution)
	require.NoError(t, err)
	s3Name, s3listName, urlName := "", "", ""
	for _, imp := range f.Imports {
		p, _ := strconv.Unquote(imp.Path.Value)
		name := p[strings.LastIndex(p, "/")+1:]
		if imp.Name != nil {
			name = imp.Name.Name
		}
		switch p {
		case "github.com/aws/aws-sdk-go-v2/service/s3":
			s3Name = name
		case "github.com/scttfrdmn/cargoship/internal/s3list":
			s3listName = name
		case "net/url":
			urlName = name
		}
	}
	var out []string
	for _, decl := range f.Decls {
		fn, _ := decl.(*ast.FuncDecl)
		if fn != nil && encodesItself(fn, urlName) {
			continue
		}
		ast.Inspect(decl, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			pkg, _ := sel.X.(*ast.Ident)
			name := sel.Sel.Name
			raw := false
			switch {
			case pkg != nil && s3listName != "" && pkg.Name == s3listName:
			case pkg != nil && s3Name != "" && pkg.Name == s3Name:
				raw = paginators[name]
			case listings[name]:
				raw = fn == nil || fn.Recv == nil || fn.Name.Name != name
			}
			if raw {
				out = append(out, rel+":"+strconv.Itoa(fset.Position(call.Pos()).Line)+": "+name)
			}
			return true
		})
	}
	return out
}

// encodesItself reports whether fn asks for keys URL-encoded
// (EncodingType: types.EncodingTypeUrl) and decodes them with
// url.QueryUnescape, as listStoredSizes does.
func encodesItself(fn *ast.FuncDecl, urlName string) bool {
	if fn.Body == nil || urlName == "" {
		return false
	}
	asks, decodes := false, false
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.KeyValueExpr:
			k, _ := n.Key.(*ast.Ident)
			v, _ := n.Value.(*ast.SelectorExpr)
			asks = asks || k != nil && k.Name == "EncodingType" && v != nil && v.Sel.Name == "EncodingTypeUrl"
		case *ast.SelectorExpr:
			x, _ := n.X.(*ast.Ident)
			decodes = decodes || x != nil && x.Name == urlName && n.Sel.Name == "QueryUnescape"
		}
		return true
	})
	return asks && decodes
}
