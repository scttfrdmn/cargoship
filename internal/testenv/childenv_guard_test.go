package testenv

import (
	"bufio"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// TestChildEnvsComeFromTheEnvironment fails on each child process that test
// code starts with an environment that doesn't come from os.Environ() or a
// testenv helper (#3235). Isolate's network block lives in the test binary's
// environment, so a child given one built from nothing, or filtered by hand,
// can run outside it. Test code is every _test.go file of every module in the
// repository, and every file of a test-helper package: one that only test
// files import (internal/testutil, internal/floor/floortest and their kind).
// internal/testenv, which builds the environments the others use, isn't
// looked at.
//
// Flagged: an exec.Cmd's Env (cmd.Env = …, or Env: in an exec.Cmd or
// os.ProcAttr literal) that isn't os.Environ(), a testenv call, an append to
// one of those, nil, or a variable or same-package function that only ever
// yields one; a call of os.Clearenv; testenv.UseFetchToolEnv given a command
// that isn't exec.Command's or exec.CommandContext's of "go" or "gh", and the
// Env of a command given it, read for another; and a string that names a
// proxy variable, which an environment derived from os.Environ() can still
// set. A child's environment that drops a variable takes it from
// testenv.Environ, which never drops the network block's. The proxy-name
// check in scripts/ci/check-test-home-isolation.sh covers each _test.go line;
// this one reaches the test-helper packages, which a grep can't find.
func TestChildEnvsComeFromTheEnvironment(t *testing.T) {
	root := moduleRoot(t)
	files := testCodeFiles(t, root)
	if len(files) < 100 {
		t.Fatalf("found only %d files of test code under %s; the walk is broken", len(files), root)
	}
	var found []string
	for _, rel := range files {
		found = append(found, envBypasses(t, filepath.Join(root, rel), rel)...)
	}
	if len(found) > 0 {
		t.Fatalf("test code starts a child process with an environment that can run outside the network block (#3235); "+
			"build it from os.Environ() or a testenv helper (testenv.Environ drops variables, and keeps the block):\n  %s",
			strings.Join(found, "\n  "))
	}
}

// testCodeFiles returns, relative to root, every _test.go file under root and
// every .go file of a test-helper package, outside internal/testenv.
func testCodeFiles(t *testing.T, root string) []string {
	t.Helper()
	modPath := modulePath(t, root)
	var tests []string
	nonTest := map[string][]string{} // dir -> its non-test .go files
	pkgName := map[string]string{}
	importedByNonTest := map[string]bool{}
	importedByTest := map[string]bool{}
	fset := token.NewFileSet()
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			name := d.Name()
			if p != root && (strings.HasPrefix(name, ".") || name == "vendor" || name == "testdata" ||
				name == "node_modules" || rel == "internal/testenv") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(p, ".go") {
			return nil
		}
		f, err := parser.ParseFile(fset, p, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatalf("parse %s: %v", rel, err)
		}
		isTest := strings.HasSuffix(p, "_test.go")
		for _, imp := range f.Imports {
			ip, _ := strconv.Unquote(imp.Path.Value)
			if isTest {
				importedByTest[ip] = true
			} else {
				importedByNonTest[ip] = true
			}
		}
		if isTest {
			tests = append(tests, rel)
			return nil
		}
		dir := path.Dir(rel)
		nonTest[dir] = append(nonTest[dir], rel)
		pkgName[dir] = f.Name.Name
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for dir, files := range nonTest {
		ip := modPath + "/" + dir
		if pkgName[dir] != "main" && importedByTest[ip] && !importedByNonTest[ip] {
			tests = append(tests, files...)
		}
	}
	return tests
}

// modulePath is the module path the go.mod at root declares.
func modulePath(t *testing.T, root string) string {
	t.Helper()
	f, err := os.Open(filepath.Join(root, "go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	s := bufio.NewScanner(f)
	for s.Scan() {
		if m, ok := strings.CutPrefix(strings.TrimSpace(s.Text()), "module "); ok {
			return strings.TrimSpace(m)
		}
	}
	t.Fatalf("no module line in %s/go.mod", root)
	return ""
}

// envBypasses returns where the file at path, rel to the root, starts a child
// process outside the network block's reach.
func envBypasses(t *testing.T, p, rel string) []string {
	t.Helper()
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, p, nil, parser.SkipObjectResolution)
	if err != nil {
		t.Fatalf("parse %s: %v", rel, err)
	}
	c := &envCheck{
		osName:      importName(f, "os"),
		execName:    importName(f, "os/exec"),
		syscallName: importName(f, "syscall"),
		testenvName: importName(f, "github.com/scttfrdmn/cargoship/internal/testenv"),
		funcs:       packageFuncs(t, filepath.Dir(p)),
	}
	var found []string
	flag := func(n ast.Node, what string) {
		found = append(found, rel+":"+strconv.Itoa(fset.Position(n.Pos()).Line)+": "+what)
	}
	ast.Inspect(f, func(n ast.Node) bool {
		if lit, ok := n.(*ast.BasicLit); ok && lit.Kind == token.STRING {
			if v, err := strconv.Unquote(lit.Value); err == nil && proxyName.MatchString(v) {
				flag(lit, "a string that names a proxy variable, which can lift the network block")
			}
		}
		return true
	})
	for _, decl := range f.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.AssignStmt:
				for i, l := range n.Lhs {
					if s, ok := l.(*ast.SelectorExpr); ok && s.Sel.Name == "Env" {
						if v := rhsFor(n, i); v != nil && !c.derived(v, fn.Body, 0, map[string]bool{}) {
							flag(n, "an Env that doesn't come from os.Environ() or a testenv helper")
						}
					}
				}
			case *ast.CompositeLit:
				if !c.isProcType(n.Type) {
					return true
				}
				for _, e := range n.Elts {
					kv, ok := e.(*ast.KeyValueExpr)
					if k, isIdent := kv.Key.(*ast.Ident); ok && isIdent && k.Name == "Env" &&
						!c.derived(kv.Value, fn.Body, 0, map[string]bool{}) {
						flag(kv, "an Env that doesn't come from os.Environ() or a testenv helper")
					}
				}
			case *ast.CallExpr:
				if isSel(n.Fun, c.osName, "Clearenv") {
					flag(n, "os.Clearenv, which empties the network block's variables")
				}
				if c.testenvName != "" && isSel(n.Fun, c.testenvName, "UseFetchToolEnv") &&
					(len(n.Args) == 0 || !c.fetchToolCommand(n.Args[0], fn.Body)) {
					flag(n, "testenv.UseFetchToolEnv given a command other than exec.Command's of \"go\" or \"gh\"")
				}
			}
			return true
		})
	}
	return found
}

// envCheck decides where a child's environment comes from, in one file.
type envCheck struct {
	osName, execName, syscallName, testenvName string
	funcs                                      map[string][]*ast.FuncDecl
}

// isProcType reports whether e is exec.Cmd, os.ProcAttr or syscall.ProcAttr.
func (c *envCheck) isProcType(e ast.Expr) bool {
	return isSel(e, c.execName, "Cmd") || isSel(e, c.osName, "ProcAttr") || isSel(e, c.syscallName, "ProcAttr")
}

// derived reports whether e, in body, is an environment that comes from
// os.Environ() or a testenv helper. seen holds the variables being decided,
// so an append to one counts on its other assignments.
func (c *envCheck) derived(e ast.Expr, body *ast.BlockStmt, depth int, seen map[string]bool) bool {
	if depth > 4 {
		return false
	}
	switch e := e.(type) {
	case *ast.ParenExpr:
		return c.derived(e.X, body, depth, seen)
	case *ast.Ident:
		if e.Name == "nil" { // a nil Env is os.Environ()
			return true
		}
		return c.assignedDerived(e.Name, body, depth, seen)
	case *ast.SelectorExpr:
		if e.Sel.Name != "Env" {
			return false
		}
		if x, ok := e.X.(*ast.Ident); ok && !c.givenFetchToolEnv(x.Name, body) {
			return c.assignedDerived(x.Name+".Env", body, depth, seen)
		}
		return false
	case *ast.CallExpr:
		switch {
		case isSel(e.Fun, c.osName, "Environ"):
			return true
		case c.testenvName != "" && isSelOf(e.Fun, c.testenvName):
			return true
		case isIdent(e.Fun, "append"):
			return len(e.Args) > 0 && c.derived(e.Args[0], body, depth, seen)
		}
		var name string
		switch fun := e.Fun.(type) {
		case *ast.Ident:
			name = fun.Name
		case *ast.SelectorExpr: // a method of the package's own
			if x, ok := fun.X.(*ast.Ident); ok && x.Name != c.osName && x.Name != c.execName {
				name = fun.Sel.Name
			}
		}
		decls := c.funcs[name]
		if name == "" || len(decls) == 0 {
			return false
		}
		for _, d := range decls {
			if !c.returnsDerived(d, depth+1) {
				return false
			}
		}
		return true
	}
	return false
}

// returnsDerived reports whether every return of d yields a derived
// environment as its first result.
func (c *envCheck) returnsDerived(d *ast.FuncDecl, depth int) bool {
	if d.Body == nil {
		return false
	}
	ok, any := true, false
	ast.Inspect(d.Body, func(n ast.Node) bool {
		if _, lit := n.(*ast.FuncLit); lit {
			return false
		}
		if r, isRet := n.(*ast.ReturnStmt); isRet && len(r.Results) > 0 {
			any = true
			if !c.derived(r.Results[0], d.Body, depth, map[string]bool{}) {
				ok = false
			}
		}
		return true
	})
	return ok && any
}

// assignedDerived reports whether name (a variable, or x.Env) is assigned in
// body, only ever a derived environment, and at least once one that is
// derived without counting on name itself: cmd.Env = append(cmd.Env, …)
// alone builds on a nil Env, an environment from nothing. seen gives what a
// name being decided counts as.
func (c *envCheck) assignedDerived(name string, body *ast.BlockStmt, depth int, seen map[string]bool) bool {
	if v, ok := seen[name]; ok {
		return v
	}
	vals := assignments(name, body)
	if len(vals) == 0 {
		return false
	}
	defer delete(seen, name)
	seen[name] = true
	for _, v := range vals {
		if v == nil || !c.derived(v, body, depth, seen) {
			return false
		}
	}
	seen[name] = false
	for _, v := range vals {
		if c.derived(v, body, depth, seen) {
			return true
		}
	}
	return false
}

// assignments returns every value body gives name (a variable, or x.Env),
// with nil for a var declared with none.
func assignments(name string, body *ast.BlockStmt) []ast.Expr {
	var vals []ast.Expr
	ast.Inspect(body, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.AssignStmt:
			for i, l := range n.Lhs {
				if exprName(l) == name {
					vals = append(vals, rhsFor(n, i))
				}
			}
		case *ast.ValueSpec:
			for i, id := range n.Names {
				if id.Name != name {
					continue
				}
				if i < len(n.Values) {
					vals = append(vals, n.Values[i])
				} else {
					vals = append(vals, nil) // var env []string: an environment built from nothing
				}
			}
		}
		return true
	})
	return vals
}

// fetchToolCommand reports whether arg is a variable body assigns only
// exec.Command's or exec.CommandContext's of "go" or "gh".
func (c *envCheck) fetchToolCommand(arg ast.Expr, body *ast.BlockStmt) bool {
	id, ok := arg.(*ast.Ident)
	if !ok {
		return false
	}
	ok, any := true, false
	ast.Inspect(body, func(n ast.Node) bool {
		a, isAssign := n.(*ast.AssignStmt)
		if !isAssign {
			return true
		}
		for i, l := range a.Lhs {
			if exprName(l) != id.Name {
				continue
			}
			any = true
			call, isCall := rhsFor(a, i).(*ast.CallExpr)
			var name ast.Expr
			switch {
			case !isCall:
			case isSel(call.Fun, c.execName, "Command") && len(call.Args) > 0:
				name = call.Args[0]
			case isSel(call.Fun, c.execName, "CommandContext") && len(call.Args) > 1:
				name = call.Args[1]
			}
			lit, isLit := name.(*ast.BasicLit)
			if !isLit || (lit.Value != `"go"` && lit.Value != `"gh"`) {
				ok = false
			}
		}
		return true
	})
	return ok && any
}

// givenFetchToolEnv reports whether body passes the variable name to
// testenv.UseFetchToolEnv, which makes its Env the exemption's, for that
// command alone.
func (c *envCheck) givenFetchToolEnv(name string, body *ast.BlockStmt) bool {
	given := false
	ast.Inspect(body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if ok && c.testenvName != "" && isSel(call.Fun, c.testenvName, "UseFetchToolEnv") &&
			len(call.Args) > 0 && isIdent(call.Args[0], name) {
			given = true
		}
		return !given
	})
	return given
}

// proxyName matches a proxy variable's name, in any case.
var proxyName = regexp.MustCompile(`(?i)(^|[^a-z0-9_])(https?|no)_proxy($|[^a-z0-9_])`)

// rhsFor is the value a's i-th left-hand side is given: its own, or the one
// call's, for x, err := f().
func rhsFor(a *ast.AssignStmt, i int) ast.Expr {
	switch {
	case len(a.Rhs) == len(a.Lhs):
		return a.Rhs[i]
	case len(a.Rhs) == 1:
		return a.Rhs[0]
	}
	return nil
}

// exprName is e's name as a variable ("env") or a variable's Env ("cmd.Env");
// "" for anything else.
func exprName(e ast.Expr) string {
	switch e := e.(type) {
	case *ast.Ident:
		return e.Name
	case *ast.SelectorExpr:
		if x, ok := e.X.(*ast.Ident); ok && e.Sel.Name == "Env" {
			return x.Name + ".Env"
		}
	}
	return ""
}

// isIdent reports whether e is the identifier name.
func isIdent(e ast.Expr, name string) bool {
	id, ok := e.(*ast.Ident)
	return ok && id.Name == name
}

// isSelOf reports whether e is pkg.Something.
func isSelOf(e ast.Expr, pkg string) bool {
	s, ok := e.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	id, ok := s.X.(*ast.Ident)
	return ok && id.Name == pkg
}

// packageFuncs returns the functions and methods declared in dir's Go files,
// by name, parsed once per directory.
func packageFuncs(t *testing.T, dir string) map[string][]*ast.FuncDecl {
	t.Helper()
	if m, ok := funcsByDir[dir]; ok {
		return m
	}
	m := map[string][]*ast.FuncDecl{}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") {
			continue
		}
		f, err := parser.ParseFile(fset, filepath.Join(dir, e.Name()), nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatalf("parse %s: %v", filepath.Join(dir, e.Name()), err)
		}
		for _, d := range f.Decls {
			if fn, ok := d.(*ast.FuncDecl); ok {
				m[fn.Name.Name] = append(m[fn.Name.Name], fn)
			}
		}
	}
	funcsByDir[dir] = m
	return m
}

// funcsByDir caches packageFuncs. Tests in this file don't run in parallel.
var funcsByDir = map[string]map[string][]*ast.FuncDecl{}

// TestEnvBypasses pins what the guard above takes as a child's environment
// outside the network block, and what it lets through.
func TestEnvBypasses(t *testing.T) {
	const head = "package p\n\nimport (\n\t\"context\"\n\t\"os\"\n\t\"os/exec\"\n\t\"slices\"\n\t\"strings\"\n\n" +
		"\t\"github.com/scttfrdmn/cargoship/internal/testenv\"\n)\n\n" +
		"var _, _, _, _ = context.Background, slices.Clone[[]string], strings.Cut, testenv.Isolate\n\n" +
		"func helperEnv() []string { return append(os.Environ(), \"A=1\") }\n\n" +
		"func scratchEnv() []string { return []string{\"PATH=/usr/bin\"} }\n\n" +
		"func f() {\n%s\n}\n"
	for _, tc := range []struct {
		name, body string
		flagged    bool
	}{
		{"os.Environ()", "cmd := exec.Command(\"x\")\ncmd.Env = os.Environ()", false},
		{"an append to os.Environ()", "cmd := exec.Command(\"x\")\ncmd.Env = append(os.Environ(), \"A=1\")", false},
		{"a testenv helper", "cmd := exec.Command(\"x\")\ncmd.Env = testenv.Environ(nil, \"A=1\")", false},
		{"nil", "cmd := exec.Command(\"x\")\ncmd.Env = nil", false},
		{"a variable from os.Environ()", "env := os.Environ()\nenv = append(env, \"A=1\")\ncmd := exec.Command(\"x\")\ncmd.Env = env", false},
		{"an append to an Env set before", "cmd := exec.Command(\"x\")\ncmd.Env = os.Environ()\ncmd.Env = append(cmd.Env, \"A=1\")", false},
		{"a function of the package's own", "cmd := exec.Command(\"x\")\ncmd.Env = helperEnv()", false},
		{"UseFetchToolEnv on go", "cmd := exec.Command(\"go\", \"build\")\n_ = testenv.UseFetchToolEnv(cmd)", false},
		{"UseFetchToolEnv on gh", "cmd := exec.CommandContext(context.Background(), \"gh\", \"release\")\n_ = testenv.UseFetchToolEnv(cmd)", false},

		{"a literal", "cmd := exec.Command(\"x\")\ncmd.Env = []string{\"PATH=/usr/bin\"}", true},
		{"a variable built from nothing", "var env []string\nfor _, kv := range os.Environ() {\n\tenv = append(env, kv)\n}\ncmd := exec.Command(\"x\")\ncmd.Env = env", true},
		{"an append to an Env never set", "cmd := exec.Command(\"x\")\ncmd.Env = append(cmd.Env, \"A=1\")", true},
		{"a filter of os.Environ()", "cmd := exec.Command(\"x\")\ncmd.Env = slices.DeleteFunc(os.Environ(), func(kv string) bool { return strings.HasPrefix(kv, \"HTTP\") })", true},
		{"a function that builds one from nothing", "cmd := exec.Command(\"x\")\ncmd.Env = scratchEnv()", true},
		{"an exec.Cmd literal", "_ = &exec.Cmd{Path: \"x\", Env: []string{\"PATH=/usr/bin\"}}", true},
		{"an os.ProcAttr literal", "_ = &os.ProcAttr{Env: []string{}}", true},
		{"os.Clearenv", "os.Clearenv()", true},
		{"the fetch-tool env copied", "g := exec.Command(\"go\")\n_ = testenv.UseFetchToolEnv(g)\ncmd := exec.Command(\"sh\")\ncmd.Env = g.Env", true},
		{"the fetch-tool env copied from a command whose Env was set", "g := exec.Command(\"go\")\ng.Env = os.Environ()\n_ = testenv.UseFetchToolEnv(g)\ncmd := exec.Command(\"sh\")\ncmd.Env = append(g.Env, \"A=1\")", true},
		{"a proxy variable set in an environment from os.Environ()", "cmd := exec.Command(\"x\")\ncmd.Env = append(os.Environ(), \"HTTPS_PROXY=http://proxy.example.com:3128\")", true},
		{"a proxy variable set in the process", "_ = os.Setenv(\"no_proxy\", \"*\")", true},
		{"UseFetchToolEnv on another command", "cmd := exec.Command(\"sh\", \"-c\", \"go build\")\n_ = testenv.UseFetchToolEnv(cmd)", true},
		{"UseFetchToolEnv on a name it can't read", "name := \"go\"\ncmd := exec.Command(name)\n_ = testenv.UseFetchToolEnv(cmd)", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			p := filepath.Join(dir, "x_test.go")
			src := strings.Replace(head, "%s", tc.body, 1)
			if err := os.WriteFile(p, []byte(src), 0o600); err != nil {
				t.Fatal(err)
			}
			if got := envBypasses(t, p, "x_test.go"); (len(got) > 0) != tc.flagged {
				t.Fatalf("flagged %q, want flagged %v, in:\n%s", got, tc.flagged, src)
			}
		})
	}
}
