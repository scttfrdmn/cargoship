package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path"
	"path/filepath"
	"strings"
)

// key names a function: its package directory, and its name after its
// receiver's type ("ManifestStorageGuard.sealedWalk"). A package may hold
// several init and _ functions, so those are named with their file too
// ("init@locate_unix.go").
type key struct {
	pkg, fn string
}

// metrics are a function's three numbers. In the baseline, and from over, a
// zero is a number within its threshold.
type metrics [3]int

// over keeps the numbers that are over their thresholds and zeroes the rest.
func (m metrics) over(t thresholds) metrics {
	var o metrics
	for i := range m {
		if m[i] > t[i] {
			o[i] = m[i]
		}
	}
	return o
}

// function is one function the report names: where it is, and its numbers.
// Its cognitive complexity is zero unless gocognit reported it, which it does
// only above the threshold.
type function struct {
	at   string // file:line
	decl *ast.FuncDecl
	m    metrics
}

// source is one parsed file and its functions by line.
type source struct {
	name  string // the report's name for it, with slashes
	fset  *token.FileSet
	cmap  ast.CommentMap
	funcs map[int]*ast.FuncDecl
}

// measure finds each function the report names and counts it.
func measure(root string, findings []finding, t thresholds) (map[key]*function, error) {
	files := map[string]*source{}
	out := map[key]*function{}
	for _, f := range findings {
		src := files[f.file]
		if src == nil {
			var err error
			if src, err = parseSource(root, f.file); err != nil {
				return nil, err
			}
			files[f.file] = src
		}
		fn, err := src.function(f, out)
		if err != nil {
			return nil, err
		}
		if err := fn.apply(f, t); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// parseSource parses one file the report names.
func parseSource(root, name string) (*source, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, filepath.Join(root, filepath.FromSlash(name)), nil, parser.ParseComments|parser.SkipObjectResolution)
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", name, err)
	}
	src := &source{
		name:  filepath.ToSlash(name),
		fset:  fset,
		cmap:  ast.NewCommentMap(fset, file, file.Comments),
		funcs: map[int]*ast.FuncDecl{},
	}
	for _, d := range file.Decls {
		if fd, ok := d.(*ast.FuncDecl); ok && fd.Body != nil {
			// gocognit reports at the func keyword, funlen at the name.
			src.funcs[fset.Position(fd.Pos()).Line] = fd
			src.funcs[fset.Position(fd.Name.Pos()).Line] = fd
		}
	}
	return src, nil
}

// function returns the function a finding names, counting it the first time.
func (s *source) function(f finding, seen map[key]*function) (*function, error) {
	fd := s.funcs[f.line]
	if fd == nil {
		return nil, fmt.Errorf("%s:%d: %s reports a function, and there is no func there", f.file, f.line, f.linter)
	}
	k := s.keyOf(fd)
	if fn := seen[k]; fn != nil {
		if fn.decl != fd {
			return nil, fmt.Errorf("%s:%d and %s are both %s %s, and the baseline can't tell them apart", f.file, f.line, fn.at, k.pkg, k.fn)
		}
		return fn, nil
	}
	fn := &function{
		at:   fmt.Sprintf("%s:%d", s.name, s.fset.Position(fd.Pos()).Line),
		decl: fd,
		m:    metrics{lines: s.lines(fd), statements: countStatements(fd.Body.List)},
	}
	seen[k] = fn
	return fn, nil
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

// apply records what a finding reports, after checking that it names this
// function, sets the limit .golangci.yml does, and, for funlen, counts what
// this program counts.
func (fn *function) apply(f finding, t thresholds) error {
	r, err := parseFinding(f)
	if err != nil {
		return err
	}
	name := fn.decl.Name.Name
	switch {
	case (r.metric == cognitive) != (f.linter == "gocognit"):
		return fmt.Errorf("%s:%d: %s wrote a message of the other linter's: %q", f.file, f.line, f.linter, f.text)
	case r.name != name && !strings.HasSuffix(r.name, "."+name):
		return fmt.Errorf("%s:%d: %s reports %s, and the func there is %s", f.file, f.line, f.linter, r.name, name)
	case r.of != t[r.metric]:
		return fmt.Errorf("%s:%d: %s's limit for %s is %d and .golangci.yml's is %d: was the config changed under the report?",
			f.file, f.line, f.linter, metricNames[r.metric], r.of, t[r.metric])
	case r.metric != cognitive && r.n != fn.m[r.metric]:
		return fmt.Errorf("%s:%d: funlen counts %d %s in %s, and the ratchet counts %d: its counting no longer matches funlen's",
			f.file, f.line, r.n, metricNames[r.metric], name, fn.m[r.metric])
	}
	fn.m[r.metric] = r.n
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
