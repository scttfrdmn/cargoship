package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strconv"
	"strings"
)

// key names one function declaration: its file, and its name after its
// receiver's type, "cmd/cargoship/cmd/upload.go:NewUploadCmd" or
// "pkg/fleet/guard.go:ManifestStorageGuard.sealedWalk". A file may hold
// several init and _ functions, which are numbered in the order they are
// declared: "pkg/config/locate.go:init#2". So two functions of a name in two
// files, one for each of two builds, are two entries, and a function that is
// renamed or moved to another file is a new key.
type key string

// metrics are a function's four numbers. In the baseline, and from over, a
// zero is a number within its threshold.
type metrics [4]int

// function is one function over a threshold: the line it is declared on, its
// numbers, and the nestif complexity of its deepest if chain. Its cognitive
// complexity is zero unless gocognit reported it, which it does only over the
// threshold.
type function struct {
	line    int
	m       metrics
	deepest int
}

// over keeps the numbers that are over their thresholds and zeroes the rest.
// The nestif total is over when the deepest chain is: the threshold is for
// one chain, and the total is what the baseline holds.
func (fn *function) over(t thresholds) metrics {
	var o metrics
	for i, n := range fn.m {
		judged := n
		if i == nesting {
			judged = fn.deepest
		}
		if t.isOver(i, judged) {
			o[i] = n
		}
	}
	return o
}

// decl is one function declaration the reports name, and what they say of
// it.
type decl struct {
	src     *source
	fd      *ast.FuncDecl
	m       metrics
	deepest int
}

// source is one parsed file and its functions.
type source struct {
	name   string // the report's name for it, with slashes
	fset   *token.FileSet
	cmap   ast.CommentMap
	funcs  []*ast.FuncDecl
	keys   map[*ast.FuncDecl]key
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
		return "", err
	}
	return src.keys[fd], nil
}

// measure finds each function the findings name in the checkout at root and
// counts it.
func measure(root string, findings []finding, t thresholds) (map[key]*function, error) {
	return newTree(root).measure(findings, t)
}

// measure finds each function the findings name and counts it, and keeps the
// ones over a threshold. nestif reports every if chain, so most functions
// with an if are named, and most are within every threshold.
func (tr *tree) measure(findings []finding, t thresholds) (map[key]*function, error) {
	out := map[key]*function{}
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
	for _, d := range order {
		fn := &function{line: d.src.fset.Position(d.fd.Pos()).Line, m: d.m, deepest: d.deepest}
		if fn.over(t) != (metrics{}) {
			out[d.src.keys[d.fd]] = fn
		}
	}
	return out, nil
}

// parseSource parses one file the reports name, and keys its functions.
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
		keys:   map[*ast.FuncDecl]key{},
		byLine: map[int]*ast.FuncDecl{},
	}
	ordinals := map[string]int{}
	for _, d := range file.Decls {
		fd, ok := d.(*ast.FuncDecl)
		if !ok || fd.Body == nil {
			continue
		}
		src.funcs = append(src.funcs, fd)
		// gocognit reports at the func keyword, funlen at the name.
		src.byLine[fset.Position(fd.Pos()).Line] = fd
		src.byLine[fset.Position(fd.Name.Pos()).Line] = fd
		fn := fd.Name.Name
		if r := receiver(fd); r != "" {
			fn = r + "." + fn
		}
		if fn == "init" || fn == "_" {
			ordinals[fn]++
			fn += "#" + strconv.Itoa(ordinals[fn])
		}
		src.keys[fd] = key(src.name + ":" + fn)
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
// declaration and the config: that it names this function, reports over the
// limit the config sets, and, for funlen, counts what this program counts.
// The ratchet's runs report every if chain with any nesting (nestif's
// min-complexity is nestifMin), so a function's nestif total is the sum over
// all its chains. So a chain that grows, or a new one, raises it, wherever it
// is in the function, even when another is flattened to under the threshold;
// an edit that grows nothing leaves it alone. Its deepest chain is what the
// threshold judges.
func (d *decl) apply(f finding, t thresholds) error {
	r, err := parseFinding(f)
	if err != nil {
		return err
	}
	name := d.fd.Name.Name
	def := metricDefs[r.metric]
	switch {
	case r.metric == nesting:
		if r.n < nestifMin {
			return fmt.Errorf("%s: nestif reports %d, under the ratchet's config's limit %d: was the config changed under the report?", f, r.n, nestifMin)
		}
		d.m[nesting] += r.n
		d.deepest = max(d.deepest, r.n)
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
