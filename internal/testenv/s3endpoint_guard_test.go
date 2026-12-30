package testenv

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
)

const (
	s3Path  = "github.com/aws/aws-sdk-go-v2/service/s3"
	awsPath = "github.com/aws/aws-sdk-go-v2/aws"
)

// TestNoTestS3ClientWithoutEndpoint fails on each S3 client a test builds
// from a config it writes out itself, an aws.Config or s3.Options literal,
// with no endpoint of its own: such a client sends its requests to real S3
// (#3074). pkg/s3optimization's unit tests built one, anonymously, and sent
// GETs and PUTs to a bucket a stranger owns.
//
// A literal has an endpoint of its own when it sets BaseEndpoint, or
// EndpointResolverV2 for s3.Options, or the code that builds the client
// sets one on it: an option func that does, or an assignment to the
// variable's BaseEndpoint in the same function. So does one whose requests
// never leave the test: middleware (APIOptions) that answers them, or an
// HTTPClient of the test's own, not net/http's. A client built from a
// loaded config (config.LoadDefaultConfig, and the wrappers of it) isn't
// looked at: it takes its endpoint from the environment, as the emulator's
// tests set it, and the tests that run against real AWS on purpose build
// theirs so. Nor is one built with an option this can't read (a named func
// rather than a func literal), which may set it.
func TestNoTestS3ClientWithoutEndpoint(t *testing.T) {
	root := moduleRoot(t)
	var found []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			name := d.Name()
			if path != root && (strings.HasPrefix(name, ".") || name == "vendor" || name == "testdata" ||
				name == "node_modules" || isModule(path)) {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, "_test.go") {
			return nil
		}
		rel, _ := filepath.Rel(root, path)
		found = append(found, clientsWithoutEndpoint(t, path, filepath.ToSlash(rel))...)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(found) > 0 {
		t.Fatalf("these tests build an S3 client with no endpoint, which sends its requests to real S3 (#3074); "+
			"point it at a local server (httptest.NewServer, or the Substrate emulator) with BaseEndpoint and "+
			"UsePathStyle:\n  %s", strings.Join(found, "\n  "))
	}
}

// TestClientsWithoutEndpoint pins what the guard above takes as a client
// with no endpoint, and what it lets through.
func TestClientsWithoutEndpoint(t *testing.T) {
	const head = "package p\n\nimport (\n\t\"context\"\n\t\"net/http\"\n\n" +
		"\t\"github.com/aws/aws-sdk-go-v2/aws\"\n\t\"github.com/aws/aws-sdk-go-v2/config\"\n" +
		"\t%s \"github.com/aws/aws-sdk-go-v2/service/s3\"\n)\n\n" +
		"var _, _, _ = context.Background, http.DefaultClient, config.LoadDefaultConfig\n\nfunc f() {\n%s\n}\n"
	for _, tc := range []struct {
		name, alias, body string
		flagged           bool
	}{
		{"an aws.Config literal", "s3", `_ = s3.NewFromConfig(aws.Config{Region: "us-east-1"})`, true},
		{"with BaseEndpoint", "s3", `_ = s3.NewFromConfig(aws.Config{BaseEndpoint: aws.String("http://127.0.0.1:1")})`, false},
		{"a variable", "s3", "cfg := aws.Config{Region: \"us-east-1\"}\n_ = s3.NewFromConfig(cfg)", true},
		{"a variable given one", "s3",
			"cfg := aws.Config{}\ncfg.BaseEndpoint = aws.String(\"http://127.0.0.1:1\")\n_ = s3.NewFromConfig(cfg)", false},
		{"an option that sets one", "s3",
			`_ = s3.NewFromConfig(aws.Config{}, func(o *s3.Options) { o.BaseEndpoint = aws.String("http://x") })`, false},
		{"an option that sets none", "s3", `_ = s3.NewFromConfig(aws.Config{}, func(o *s3.Options) { o.UsePathStyle = true })`,
			true},
		{"an s3.Options literal", "s3", `_ = s3.New(s3.Options{Region: "us-east-1"})`, true},
		{"one with middleware", "s3", `_ = s3.New(s3.Options{APIOptions: nil})`, false},
		{"one with net/http's client", "s3", `_ = s3.New(s3.Options{HTTPClient: &http.Client{}})`, true},
		{"one with net/http's default client", "s3", `_ = s3.New(s3.Options{HTTPClient: http.DefaultClient})`, true},
		{"one with a client of the test's own", "s3", `_ = s3.New(s3.Options{HTTPClient: refusing{}})`, false},
		{"a loaded config", "s3", "cfg, _ := config.LoadDefaultConfig(context.Background())\n_ = s3.NewFromConfig(cfg)",
			false},
		{"s3 under another name", "awss3", `_ = awss3.NewFromConfig(aws.Config{Region: "us-east-1"})`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "x_test.go")
			src := strings.Replace(strings.Replace(head, "%s", tc.alias, 1), "%s", tc.body, 1)
			if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
				t.Fatal(err)
			}
			if got := clientsWithoutEndpoint(t, path, "x_test.go"); (len(got) > 0) != tc.flagged {
				t.Fatalf("flagged %q, want flagged %v, in:\n%s", got, tc.flagged, src)
			}
		})
	}
}

// clientsWithoutEndpoint returns where the file at path, rel to the module
// root, builds an S3 client from a literal config with no endpoint.
func clientsWithoutEndpoint(t *testing.T, path, rel string) []string {
	t.Helper()
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
	if err != nil {
		t.Fatalf("parse %s: %v", rel, err)
	}
	s3Name, awsName := importName(f, s3Path), importName(f, awsPath)
	if s3Name == "" {
		return nil
	}
	var found []string
	for _, decl := range f.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok || len(call.Args) == 0 {
				return true
			}
			var lit *ast.CompositeLit
			var name string
			switch {
			case isSel(call.Fun, s3Name, "NewFromConfig"):
				lit, name = literalOf(fn.Body, call.Args[0], awsName, "Config")
			case isSel(call.Fun, s3Name, "New"):
				lit, name = literalOf(fn.Body, call.Args[0], s3Name, "Options")
			}
			if lit == nil || routes(lit) || name != "" && setsEndpoint(fn.Body, name) ||
				optionsMaySetEndpoint(call.Args[1:]) {
				return true
			}
			found = append(found, rel+":"+strconv.Itoa(fset.Position(call.Pos()).Line))
			return true
		})
	}
	return found
}

// importName is the name file f imports path under, "" when it doesn't.
func importName(f *ast.File, path string) string {
	for _, imp := range f.Imports {
		if p, _ := strconv.Unquote(imp.Path.Value); p == path {
			if imp.Name != nil {
				return imp.Name.Name
			}
			return path[strings.LastIndex(path, "/")+1:]
		}
	}
	return ""
}

// isSel reports whether e is pkg.name.
func isSel(e ast.Expr, pkg, name string) bool {
	s, ok := e.(*ast.SelectorExpr)
	if !ok || s.Sel.Name != name {
		return false
	}
	id, ok := s.X.(*ast.Ident)
	return ok && id.Name == pkg
}

// literalOf returns the pkg.typ composite literal arg is, or, for an ident,
// the one body assigns it, with its name; nil for any other config.
func literalOf(body *ast.BlockStmt, arg ast.Expr, pkg, typ string) (*ast.CompositeLit, string) {
	if u, ok := arg.(*ast.UnaryExpr); ok && u.Op == token.AND {
		arg = u.X
	}
	if lit, ok := arg.(*ast.CompositeLit); ok && isSel(lit.Type, pkg, typ) {
		return lit, ""
	}
	id, ok := arg.(*ast.Ident)
	if !ok {
		return nil, ""
	}
	var lit *ast.CompositeLit
	ast.Inspect(body, func(n ast.Node) bool {
		var lhs []ast.Expr
		var rhs []ast.Expr
		switch s := n.(type) {
		case *ast.AssignStmt:
			lhs, rhs = s.Lhs, s.Rhs
		case *ast.ValueSpec:
			for _, name := range s.Names {
				lhs = append(lhs, name)
			}
			rhs = s.Values
		default:
			return true
		}
		for i, l := range lhs {
			if li, ok := l.(*ast.Ident); ok && li.Name == id.Name && i < len(rhs) {
				if c, ok := rhs[i].(*ast.CompositeLit); ok && isSel(c.Type, pkg, typ) {
					lit = c
				}
			}
		}
		return true
	})
	return lit, id.Name
}

// routing is the fields of a config that decide where its client's requests
// go, or answer them before they go: an endpoint, middleware, or an HTTP
// client of the test's own.
var routing = []string{"BaseEndpoint", "EndpointResolverV2", "APIOptions", "HTTPClient"}

// routes reports whether lit sets one of routing, other than an HTTPClient
// that is net/http's own (http.DefaultClient, or an http.Client literal),
// which sends where the endpoint says.
func routes(lit *ast.CompositeLit) bool {
	for _, e := range lit.Elts {
		kv, ok := e.(*ast.KeyValueExpr)
		if !ok {
			continue
		}
		k, ok := kv.Key.(*ast.Ident)
		if !ok || !slicesContains(routing, k.Name) {
			continue
		}
		if k.Name == "HTTPClient" && stdlibClient(kv.Value) {
			continue
		}
		return true
	}
	return false
}

// stdlibClient reports whether e is http.DefaultClient or an http.Client
// literal, or its address.
func stdlibClient(e ast.Expr) bool {
	if u, ok := e.(*ast.UnaryExpr); ok && u.Op == token.AND {
		e = u.X
	}
	if c, ok := e.(*ast.CompositeLit); ok {
		e = c.Type
	}
	return isSel(e, "http", "Client") || isSel(e, "http", "DefaultClient")
}

// setsEndpoint reports whether body assigns name's BaseEndpoint.
func setsEndpoint(body ast.Node, name string) bool {
	set := false
	ast.Inspect(body, func(n ast.Node) bool {
		a, ok := n.(*ast.AssignStmt)
		if !ok {
			return true
		}
		for _, l := range a.Lhs {
			if s, ok := l.(*ast.SelectorExpr); ok && s.Sel.Name == "BaseEndpoint" {
				if id, ok := s.X.(*ast.Ident); ok && id.Name == name {
					set = true
				}
			}
		}
		return true
	})
	return set
}

// optionsMaySetEndpoint reports whether one of opts, an s3 client's option
// funcs, sets where its requests go, or may: a func literal that names one
// of routing, or any option that isn't a func literal, which this can't
// read.
func optionsMaySetEndpoint(opts []ast.Expr) bool {
	for _, o := range opts {
		fl, ok := o.(*ast.FuncLit)
		if !ok {
			return true
		}
		set := false
		ast.Inspect(fl.Body, func(n ast.Node) bool {
			if s, ok := n.(*ast.SelectorExpr); ok && slicesContains(routing, s.Sel.Name) {
				set = true
			}
			return true
		})
		if set {
			return true
		}
	}
	return false
}

// slicesContains reports whether s holds v.
func slicesContains(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}

// moduleRoot is the directory of the go.mod above the test's.
func moduleRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for !isModule(dir) {
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("no go.mod above the test")
		}
		dir = parent
	}
	return dir
}

// isModule reports whether dir holds a go.mod.
func isModule(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, "go.mod"))
	return err == nil
}
