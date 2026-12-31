package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

// key names a function: its package directory, and its name after its
// receiver's type ("ManifestStorageGuard.sealedWalk"). A package may hold
// several init and _ functions, so those are named with their file too
// ("init@locate_unix.go"). Two builds may each have their own function of a
// name (stat in stat_unix.go and in stat_windows.go): they share the key.
type key struct {
	pkg, fn string
}

// metrics are a function's four numbers. In the baseline, and from over, a
// zero is a number within its threshold.
type metrics [4]int

// over keeps the numbers that are over their thresholds and zeroes the rest.
func (m metrics) over(t thresholds) metrics {
	var o metrics
	for i := range m {
		if t.isOver(i, m[i]) {
			o[i] = m[i]
		}
	}
	return o
}

// maxMetrics is each number's higher of a and b.
func maxMetrics(a, b metrics) metrics {
	var m metrics
	for i := range m {
		m[i] = max(a[i], b[i])
	}
	return m
}

// function is one function the reports name: where it is declared, and its
// numbers, the highest of its declarations'. Its cognitive and nestif
// complexity are zero unless a linter reported them, which they do only at
// or over the threshold.
type function struct {
	at []string // file:line of each declaration
	m  metrics
}

// decl is one declaration of a function, in one file.
type decl struct {
	src *source
	fd  *ast.FuncDecl
	m   metrics
}

// source is one parsed file and its functions.
type source struct {
	name   string // the report's name for it, with slashes
	fset   *token.FileSet
	cmap   ast.CommentMap
	funcs  []*ast.FuncDecl
	byLine map[int]*ast.FuncDecl // by the func keyword's and the name's lines
}

// tree is the checkout the reports are about. It parses each file they name
// once.
type tree struct {
	root  string
	files map[string]*source
}

// newTree is the checkout at root.
func newTree(root string) *tree {
	return &tree{root: root, files: map[string]*source{}}
}

// funcFor finds the function a finding is about, and the file it is in.
func (tr *tree) funcFor(f finding) (*source, *ast.FuncDecl, error) {
	src := tr.files[f.file]
	if src == nil {
		var err error
		if src, err = parseSource(tr.root, f.file); err != nil {
			return nil, nil, err
		}
		tr.files[f.file] = src
	}
	fd, err := src.funcFor(f)
	return src, fd, err
}

// keyOf names the function a finding is about.
func (tr *tree) keyOf(f finding) (key, error) {
	src, fd, err := tr.funcFor(f)
	if err != nil {
		return key{}, err
	}
	return src.keyOf(fd), nil
}

// measure finds each function the findings name in the checkout at root and
// counts it.
func measure(root string, findings []finding, t thresholds) (map[key]*function, error) {
	return newTree(root).measure(findings, t)
}

// measure finds each function the findings name and counts it.
func (tr *tree) measure(findings []finding, t thresholds) (map[key]*function, error) {
	decls := map[*ast.FuncDecl]*decl{}
	var order []*decl
	for _, f := range findings {
		src, fd, err := tr.funcFor(f)
		if err != nil {
			return nil, err
		}
		d := decls[fd]
		if d == nil {
			d = &decl{src: src, fd: fd, m: metrics{lines: src.lines(fd), statements: countStatements(fd.Body.List)}}
			decls[fd] = d
			order = append(order, d)
		}
		if err := d.apply(f, t); err != nil {
			return nil, err
		}
	}
	return byKey(order), nil
}

// byKey merges the declarations that share a key, each number the highest.
func byKey(decls []*decl) map[key]*function {
	out := map[key]*function{}
	for _, d := range decls {
		k := d.src.keyOf(d.fd)
		fn := out[k]
		if fn == nil {
			fn = &function{}
			out[k] = fn
		}
		fn.at = append(fn.at, fmt.Sprintf("%s:%d", d.src.name, d.src.fset.Position(d.fd.Pos()).Line))
		fn.m = maxMetrics(fn.m, d.m)
	}
	for _, fn := range out {
		slices.Sort(fn.at)
	}
	return out
}

// parseSource parses one file the reports name.
func parseSource(root, name string) (*source, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, filepath.Join(root, filepath.FromSlash(name)), nil, parser.ParseComments|parser.SkipObjectResolution)
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", name, err)
	}
	src := &source{
		name:   filepath.ToSlash(name),
		fset:   fset,
		cmap:   ast.NewCommentMap(fset, file, file.Comments),
		byLine: map[int]*ast.FuncDecl{},
	}
	for _, d := range file.Decls {
		if fd, ok := d.(*ast.FuncDecl); ok && fd.Body != nil {
			src.funcs = append(src.funcs, fd)
			// gocognit reports at the func keyword, funlen at the name.
			src.byLine[fset.Position(fd.Pos()).Line] = fd
			src.byLine[fset.Position(fd.Name.Pos()).Line] = fd
		}
	}
	return src, nil
}

// funcFor finds the function a finding is about: the one declared on its
// line for gocognit and funlen, and the one around its if for nestif.
func (s *source) funcFor(f finding) (*ast.FuncDecl, error) {
	if f.linter != "nestif" {
		if fd := s.byLine[f.line]; fd != nil {
			return fd, nil
		}
		return nil, fmt.Errorf("%s: %s reports a function, and there is no func there", f, f.linter)
	}
	for _, fd := range s.funcs {
		if s.fset.Position(fd.Pos()).Line <= f.line && f.line <= s.fset.Position(fd.End()).Line {
			return fd, nil
		}
	}
	return nil, fmt.Errorf("%s: nestif reports an if outside every func (in a package-level function literal?), "+
		"and the baseline keys by func", f)
}

// keyOf names a function for the baseline.
func (s *source) keyOf(fd *ast.FuncDecl) key {
	name := fd.Name.Name
	if r := receiver(fd); r != "" {
		name = r + "." + name
	}
	if name == "init" || name == "_" {
		name += "@" + path.Base(s.name)
	}
	return key{pkg: path.Dir(s.name), fn: name}
}

// receiver is the name of a method's receiver type, without its pointer or
// type parameters.
func receiver(fd *ast.FuncDecl) string {
	if fd.Recv == nil || len(fd.Recv.List) == 0 {
		return ""
	}
	t := fd.Recv.List[0].Type
	for {
		switch x := t.(type) {
		case *ast.StarExpr:
			t = x.X
		case *ast.ParenExpr:
			t = x.X
		case *ast.IndexExpr:
			t = x.X
		case *ast.IndexListExpr:
			t = x.X
		case *ast.Ident:
			return x.Name
		default:
			return "?"
		}
	}
}

// apply records what a finding reports, after checking it against this
// declaration and .golangci.yml: that it names this function, reports over
// the limit the config sets, and, for funlen, counts what this program
// counts. A function's nestif complexity is its most nested if's.
func (d *decl) apply(f finding, t thresholds) error {
	r, err := parseFinding(f)
	if err != nil {
		return err
	}
	name := d.fd.Name.Name
	def := metricDefs[r.metric]
	switch {
	case r.metric == nesting:
		if !t.isOver(nesting, r.n) {
			return fmt.Errorf("%s: nestif reports %d, within .golangci.yml's limit %d: was the config changed under the report?", f, r.n, t[nesting])
		}
		d.m[nesting] = max(d.m[nesting], r.n)
		return nil
	case r.name != name && !strings.HasSuffix(r.name, "."+name):
		return fmt.Errorf("%s: %s reports %s, and the func there is %s", f, f.linter, r.name, name)
	case r.of != t[r.metric]:
		return fmt.Errorf("%s: %s's limit for %s is %d and .golangci.yml's is %d: was the config changed under the report?",
			f, f.linter, def.name, r.of, t[r.metric])
	case r.metric != cognitive && r.n != d.m[r.metric]:
		return fmt.Errorf("%s: funlen counts %d %s in %s, and the ratchet counts %d: its counting no longer matches funlen's",
			f, r.n, def.name, name, d.m[r.metric])
	}
	d.m[r.metric] = r.n
	return nil
}

// lines counts a function's lines as funlen does with ignore-comments, its
// default: the lines between the func line and the closing brace, less one
// for each comment inside.
func (s *source) lines(fd *ast.FuncDecl) int {
	start := s.fset.Position(fd.Pos()).Line
	end := s.fset.Position(fd.End()).Line
	n := end - start - 1
	for _, g := range s.cmap.Filter(fd).Comments() {
		if s.fset.Position(g.Pos()).Line > start && s.fset.Position(g.End()).Line < end {
			n -= len(g.List)
		}
	}
	return n
}

// countStatements counts statements as funlen does. It counts into the
// bodies of blocks, loops, ifs (not their else branches), switches and their
// cases, and of a function literal that is assigned, deferred or run as a
// goroutine. It doesn't count into a select's cases, or a function literal
// anywhere else: a cobra command's RunE, say.
func countStatements(list []ast.Stmt) int {
	n := 0
	for _, s := range list {
		n++
		switch s := s.(type) {
		case *ast.BlockStmt:
			n += countStatements(s.List) - 1
		case *ast.ForStmt:
			n += countStatements(s.Body.List)
		case *ast.RangeStmt:
			n += countStatements(s.Body.List)
		case *ast.IfStmt:
			n += countStatements(s.Body.List)
		case *ast.SwitchStmt:
			n += countStatements(s.Body.List)
		case *ast.TypeSwitchStmt:
			n += countStatements(s.Body.List)
		case *ast.SelectStmt:
			n += countStatements(s.Body.List)
		case *ast.CaseClause:
			n += countStatements(s.Body)
		case *ast.AssignStmt:
			n += literalStatements(s.Rhs[0])
		case *ast.GoStmt:
			n += literalStatements(s.Call.Fun)
		case *ast.DeferStmt:
			n += literalStatements(s.Call.Fun)
		}
	}
	return n
}

// literalStatements counts the statements of a function literal, and is 0 for
// any other expression.
func literalStatements(e ast.Expr) int {
	if lit, ok := e.(*ast.FuncLit); ok {
		return countStatements(lit.Body.List)
	}
	return 0
}
