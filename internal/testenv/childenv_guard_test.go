package testenv

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/build/constraint"
	"go/constant"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// testenvPath is this package's import path: a call of any of its functions
// is a child environment that keeps the network block.
const testenvPath = "github.com/scttfrdmn/cargoship/internal/testenv"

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
// The guard type-checks that code (go/types, on export data from go list),
// so a name means what the compiler says it does: a local function that
// shares a name with a helper elsewhere isn't taken for it. It walks each
// whole file, function literals and package-level declarations included. A
// file that no build it tries type-checks is a failure, not a skip.
//
// There is no exemption: no child of a test gets the proxy variables the
// test binary was started with, or any but the block's (#3249 round 3).
//
// Flagged:
//   - an Env of an exec.Cmd, os.ProcAttr or syscall.ProcAttr (an assignment,
//     or a literal's Env field) that isn't os.Environ(), a testenv call, an
//     append to one, a function literal or a function of the same package
//     that only returns one, or a variable or field that is only ever given
//     one; nil counts for exec.Cmd and os.ProcAttr, whose nil Env is the
//     parent's, and not for syscall.ProcAttr, whose nil Env is empty, nor
//     as what is appended to; a variable or field whose elements are
//     changed in place (by clear, copy, slices.DeleteFunc, Delete, Compact
//     and their kind, or an assignment to an index), through itself or a
//     slice that shares its backing array, counts as none of those;
//   - a process's Env changed in place, so;
//   - the environment given syscall.Exec, and the attributes given
//     os.StartProcess, syscall.ForkExec and syscall.StartProcess, in a
//     literal or a variable, on the same terms; any of those, or
//     os.Clearenv, taken as a value;
//   - a call of os.Clearenv;
//   - exec.Command or exec.CommandContext of go, which test code runs with
//     testenv.RunGo (GOPROXY=off, and a cold module cache named as such),
//     or of gh, which runs before the tests, outside the test binary, as
//     scripts/ci/compat-fetch.sh does; the name is a string constant;
//   - a string that names a proxy variable, which an environment derived
//     from os.Environ() can still set, restore or clear.
//
// A child's environment that drops a variable takes it from testenv.Environ,
// which never drops the network block's. The proxy-name check in
// scripts/ci/check-test-home-isolation.sh covers each _test.go line; this
// one reaches the test-helper packages, which a grep can't find.
//
// The guard is the second line, against ACCIDENTAL forms; it is not a
// proof, and the guarantee comes from the OS (scripts/ci/without-network.sh:
// a network namespace on Linux, sandbox-exec on macOS). It reads
// assignments, the in-place changes listed above on a variable or a field
// of one, and the environment arguments of the process starters. It does
// not follow:
//   - a helper's parameters: an Env given to a function of the test's that
//     scrubs it (scrub(cmd.Env));
//   - nested selectors, index expressions or pointers: x.cmd.Env,
//     cmds[i].Env, (*p)[0] = …;
//   - writes through a backing array that another slice shares, other than
//     by the in-place forms above: append(env[:0], …), and sort.Sort or
//     sort.Stable over sort.StringSlice(env);
//   - go or gh named by a value computed at run time (a variable, a
//     function's result, a string built from one). A constant is read as
//     go/types evaluates it, from any file or package ("g"+"o", const
//     goBin = "go" elsewhere), since every file that imports os/exec is
//     type-checked (needsTypes); a name is read in lower case, as macOS
//     and Windows fold it.
//
// The first three were found in review (#3249 round 3); the last is what
// remains of round 4's and the delta review's. All are left to the OS.
func TestChildEnvsComeFromTheEnvironment(t *testing.T) {
	skipTypedGuardOnWindows(t)
	if testing.Short() {
		// go list -export builds every dependency of the packages it
		// type-checks, minutes on a cold cache. CI runs it once, in
		// scripts/ci/check-test-home-isolation.sh, without -short.
		t.Skip("the source guard runs without -short, as check-test-home-isolation.sh runs it")
	}
	root := moduleRoot(t)
	files := testCodeFiles(t, root)
	if len(files) < 100 {
		t.Fatalf("found only %d files of test code under %s; the walk is broken", len(files), root)
	}
	abs := make([]string, len(files))
	for i, rel := range files {
		abs[i] = filepath.Join(root, filepath.FromSlash(rel))
	}
	checked := typeCheck(t, root, abs)
	var found, unread []string
	for i, rel := range files {
		f := checked[abs[i]]
		if f == nil {
			unread = append(unread, rel)
			continue
		}
		if f.pkg != nil {
			found = append(found, f.pkg.bypasses(f.file, rel)...)
		}
	}
	if len(unread) > 0 {
		t.Errorf("no build the guard tries type-checks these files, so it can't read them (#3235); add their build to buildConfigs:\n  %s",
			strings.Join(unread, "\n  "))
	}
	if len(found) > 0 {
		t.Fatalf("test code starts a child process with an environment that can run outside the network block (#3235); "+
			"build it from os.Environ() or a testenv helper (testenv.Environ drops variables, and keeps the block):\n  %s",
			strings.Join(found, "\n  "))
	}
}

// skipTypedGuardOnWindows skips t on Windows. The guard reads the source,
// which is the same on every platform, and its type-checking of the unix
// files there would cross-compile their dependencies; the Linux lanes, the
// macOS smoke lane and the check script run it.
func skipTypedGuardOnWindows(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the source guard runs on Linux and macOS")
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

// checkedFile is a file of test code and the type-checked package it is in.
type checkedFile struct {
	pkg  *pkgInfo
	file *ast.File
}

// listed is a package as go list -json reports it.
type listed struct {
	ImportPath string
	Dir        string
	GoFiles    []string
	CgoFiles   []string
	Export     string
	ForTest    string
	Standard   bool
	ImportMap  map[string]string
	Module     *struct{ Path, Dir string }
	Error      *struct{ Err string }
}

// buildConfig is a build the guard type-checks test code under.
type buildConfig struct {
	goos string
	tags bool // every custom tag test code uses, or none
}

// buildConfigs are the builds the guard tries, in order, each only on the
// packages whose files no build before it type-checked: this machine's
// GOOS with every tag test code uses and with none (for !integration and
// the like), then Linux, macOS and Windows.
func buildConfigs() []buildConfig {
	configs := []buildConfig{{runtime.GOOS, true}, {runtime.GOOS, false}}
	for _, goos := range []string{"linux", "darwin", "windows"} {
		if goos != runtime.GOOS {
			configs = append(configs, buildConfig{goos, true}, buildConfig{goos, false})
		}
	}
	return configs
}

// typeCheck type-checks the packages that hold files, under the builds of
// buildConfigs, and returns each file it type-checked. A file is in the
// module of the nearest go.mod above it, up to root.
func typeCheck(t *testing.T, root string, files []string) map[string]*checkedFile {
	t.Helper()
	tags := customTags(t, files)
	names := triggerNames(t, root)
	// go list reports paths with symbolic links resolved, so files are
	// matched by theirs.
	real := func(p string) string {
		if r, err := filepath.EvalSymlinks(p); err == nil {
			return r
		}
		return p
	}
	root = real(root)
	given := map[string]string{}
	byModule := map[string]map[string]bool{}
	found := map[string]*checkedFile{}
	for _, f := range files {
		r := real(f)
		given[r] = f
		if !needsTypes(t, r, names) {
			found[r] = nil // nothing in it that the guard reads
			continue
		}
		dir := filepath.Dir(r)
		for dir != root && !isModule(dir) {
			dir = filepath.Dir(dir)
		}
		if byModule[dir] == nil {
			byModule[dir] = map[string]bool{}
		}
		byModule[dir][r] = true
	}
	for mod, pending := range byModule {
		for _, cfg := range buildConfigs() {
			if len(pending) == 0 {
				break
			}
			var cfgTags []string
			if cfg.tags {
				cfgTags = tags
			}
			typeCheckModule(t, mod, cfg.goos, cfgTags, pending, found)
		}
	}
	checked := map[string]*checkedFile{}
	for r, f := range found {
		if f == nil {
			f = &checkedFile{}
		}
		checked[given[r]] = f
	}
	return checked
}

// triggers are the names every form the guard flags has to spell, but for
// go and gh run directly (needsTypes): an Env field, a process type (for a
// literal without field names), and a function that starts a process on an
// environment or empties it.
var triggers = []string{"Env", "Cmd", "ProcAttr", "Clearenv", "StartProcess", "ForkExec", "Exec"}

// triggerNames returns triggers and the name of each type declared under
// root whose declaration names one of them, or such a type, in turn: an
// alias of os.ProcAttr, or a struct that embeds one, is spelt by its own
// name in a literal without field names.
func triggerNames(t *testing.T, root string) map[string]bool {
	t.Helper()
	names := map[string]bool{}
	for _, n := range triggers {
		names[n] = true
	}
	type spec struct {
		name string
		uses []string
	}
	var specs []spec
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if n := d.Name(); p != root && (strings.HasPrefix(n, ".") || n == "vendor" || n == "testdata" || n == "node_modules") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(p, ".go") {
			return nil
		}
		f, err := parser.ParseFile(token.NewFileSet(), p, nil, parser.SkipObjectResolution)
		if err != nil {
			return fmt.Errorf("parse %s: %w", p, err)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			ts, ok := n.(*ast.TypeSpec)
			if !ok {
				return true
			}
			s := spec{name: ts.Name.Name}
			ast.Inspect(ts.Type, func(m ast.Node) bool {
				if id, ok := m.(*ast.Ident); ok {
					s.uses = append(s.uses, id.Name)
				}
				return true
			})
			specs = append(specs, s)
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for grown := true; grown; {
		grown = false
		for _, s := range specs {
			if !names[s.name] && slices.ContainsFunc(s.uses, func(u string) bool { return names[u] }) {
				names[s.name], grown = true, true
			}
		}
	}
	return names
}

// needsTypes reports whether the file at p imports os/exec, has a name of
// names (syscall.Exec and os.StartProcess among them), or has a string that
// names a proxy variable. A file that starts a process is type-checked
// whatever it spells, so a command's name is read as go/types evaluates it:
// a constant from another file or package, or "g"+"o", is go (#3249). One
// with none of them has nothing the guard flags, so it isn't type-checked:
// that spares the builds for other platforms all but the files they are
// needed for.
func needsTypes(t *testing.T, p string, names map[string]bool) bool {
	t.Helper()
	f, err := parser.ParseFile(token.NewFileSet(), p, nil, parser.SkipObjectResolution)
	if err != nil {
		t.Fatalf("parse %s: %v", p, err)
	}
	for _, imp := range f.Imports {
		if path, err := strconv.Unquote(imp.Path.Value); err == nil && path == "os/exec" {
			return true
		}
	}
	needs := false
	ast.Inspect(f, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.Ident:
			needs = needs || names[n.Name]
		case *ast.BasicLit:
			if v, err := strconv.Unquote(n.Value); n.Kind == token.STRING && err == nil && proxyName.MatchString(v) {
				needs = true
			}
		}
		return !needs
	})
	return needs
}

// typeCheckModule type-checks, under GOOS goos and tags, each package of the
// module at mod that holds a pending file, and moves each file it
// type-checks from pending to checked. A package's test build, which has
// its files and its tests', is taken before its own.
func typeCheckModule(t *testing.T, mod, goos string, tags []string, pending map[string]bool, checked map[string]*checkedFile) {
	t.Helper()
	dirs := map[string]bool{}
	for f := range pending {
		dirs[filepath.Dir(f)] = true
	}
	var patterns []string
	for dir := range dirs {
		rel, err := filepath.Rel(mod, dir)
		if err != nil {
			t.Fatal(err)
		}
		patterns = append(patterns, "./"+filepath.ToSlash(rel))
	}
	slices.Sort(patterns)
	start := time.Now()
	pkgs := goList(t, mod, goos, tags, patterns)
	t.Logf("go list in %s, GOOS=%s, tags %v: %d patterns, %d packages, %s", mod, goos, tags, len(patterns), len(pkgs), time.Since(start).Round(time.Millisecond))
	byPath := map[string]*listed{}
	for _, p := range pkgs {
		byPath[p.ImportPath] = p
	}
	slices.SortStableFunc(pkgs, func(a, b *listed) int {
		return boolOrder(a.ForTest == "") - boolOrder(b.ForTest == "")
	})
	for _, p := range pkgs {
		if p.Standard || p.Module == nil || filepath.Clean(p.Module.Dir) != filepath.Clean(mod) || strings.HasSuffix(p.ImportPath, ".test") {
			continue
		}
		var files []string
		for _, name := range slices.Concat(p.GoFiles, p.CgoFiles) {
			files = append(files, filepath.Join(p.Dir, name))
		}
		if !slices.ContainsFunc(files, func(f string) bool { return pending[f] }) {
			continue
		}
		if p.Error != nil {
			t.Errorf("go list %s (GOOS=%s, tags %v): %s", p.ImportPath, goos, tags, p.Error.Err)
			continue
		}
		info, err := checkPackage(p, byPath, files)
		if err != nil {
			t.Errorf("type-check %s (GOOS=%s, tags %v): %v", p.ImportPath, goos, tags, err)
			continue
		}
		for i, f := range files {
			if pending[f] {
				checked[f] = &checkedFile{info, info.files[i]}
				delete(pending, f)
			}
		}
	}
}

// boolOrder is 1 for true and 0 for false, to sort by.
func boolOrder(b bool) int {
	if b {
		return 1
	}
	return 0
}

// goList runs go list -export -deps -test on patterns in the module at mod,
// with the environment's GOOS set to goos, and returns what it lists. It
// runs go with RunGo, as the tests do, so a cold module cache fails it with
// what to run first. Packages that the build's constraints leave without
// files are dropped.
func goList(t *testing.T, mod, goos string, tags, patterns []string) []*listed {
	t.Helper()
	args := []string{"list", "-e", "-export", "-deps", "-test",
		"-json=ImportPath,Dir,GoFiles,CgoFiles,Export,ForTest,Standard,ImportMap,Module,Error"}
	if len(tags) > 0 {
		args = append(args, "-tags="+strings.Join(tags, ","))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	out, err := RunGo(ctx, mod, []string{"GOOS=" + goos}, append(args, patterns...)...)
	if err != nil {
		t.Fatalf("go list in %s (GOOS=%s): %v", mod, goos, err)
	}
	var pkgs []*listed
	for dec := json.NewDecoder(bytes.NewReader(out)); ; {
		p := new(listed)
		if err := dec.Decode(p); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			t.Fatalf("go list in %s: %v", mod, err)
		}
		if p.Error != nil && strings.Contains(p.Error.Err, "build constraints exclude all Go files") {
			continue
		}
		pkgs = append(pkgs, p)
	}
	return pkgs
}

// checkPackage parses and type-checks p's files, importing its dependencies
// from the export data go list built.
func checkPackage(p *listed, byPath map[string]*listed, files []string) (*pkgInfo, error) {
	fset := token.NewFileSet()
	var parsed []*ast.File
	for _, f := range files {
		af, err := parser.ParseFile(fset, f, nil, parser.SkipObjectResolution)
		if err != nil {
			return nil, err
		}
		parsed = append(parsed, af)
	}
	// A test build's dependencies that are rebuilt for it are listed as
	// "path [pkg.test]"; a reference to one, in p's own imports or in a
	// dependency's export data, is to that build.
	suffix := ""
	if i := strings.Index(p.ImportPath, " ["); i >= 0 {
		suffix = p.ImportPath[i:]
	}
	lookup := func(importPath string) (io.ReadCloser, error) {
		id := importPath
		if m, ok := p.ImportMap[importPath]; ok {
			id = m
		} else if _, ok := byPath[importPath+suffix]; ok && suffix != "" {
			id = importPath + suffix
		}
		dep := byPath[id]
		if dep == nil || dep.Export == "" {
			return nil, fmt.Errorf("no export data for %s", id)
		}
		return os.Open(dep.Export)
	}
	var errs []error
	conf := types.Config{
		Importer:    importer.ForCompiler(fset, "gc", lookup),
		FakeImportC: true,
		Error:       func(err error) { errs = append(errs, err) },
	}
	info := &types.Info{
		Types:      map[ast.Expr]types.TypeAndValue{},
		Defs:       map[*ast.Ident]types.Object{},
		Uses:       map[*ast.Ident]types.Object{},
		Selections: map[*ast.SelectorExpr]*types.Selection{},
	}
	name := p.ImportPath
	if i := strings.Index(name, " ["); i >= 0 {
		name = name[:i]
	}
	pkg, _ := conf.Check(name, fset, parsed, info)
	if len(errs) > 0 {
		return nil, errors.Join(errs[:min(len(errs), 5)]...)
	}
	return newPkgInfo(fset, parsed, info, pkg), nil
}

// customTags returns the build tags the //go:build lines of files name,
// other than a GOOS, a GOARCH and the tags the toolchain sets itself.
func customTags(t *testing.T, files []string) []string {
	t.Helper()
	out, err := exec.Command("go", "tool", "dist", "list").Output()
	if err != nil {
		t.Fatalf("go tool dist list: %v", err)
	}
	platform := map[string]bool{"unix": true, "cgo": true, "gc": true, "gccgo": true, "ignore": true}
	for _, line := range strings.Fields(string(out)) {
		goos, goarch, _ := strings.Cut(line, "/")
		platform[goos], platform[goarch] = true, true
	}
	seen := map[string]bool{}
	for _, f := range files {
		expr := buildExpr(t, f)
		if expr == nil {
			continue
		}
		expr.Eval(func(tag string) bool {
			if !platform[tag] && !strings.HasPrefix(tag, "go1.") && !strings.HasPrefix(tag, "goexperiment.") {
				seen[tag] = true
			}
			return true
		})
	}
	tags := make([]string, 0, len(seen))
	for tag := range seen {
		tags = append(tags, tag)
	}
	slices.Sort(tags)
	return tags
}

// buildExpr is the //go:build constraint of the file at p, nil if it has
// none.
func buildExpr(t *testing.T, p string) constraint.Expr {
	t.Helper()
	f, err := os.Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	s := bufio.NewScanner(f)
	for s.Scan() {
		line := strings.TrimSpace(s.Text())
		if strings.HasPrefix(line, "package ") {
			return nil
		}
		if constraint.IsGoBuild(line) {
			expr, err := constraint.Parse(line)
			if err != nil {
				t.Fatalf("%s: %v", p, err)
			}
			return expr
		}
	}
	return nil
}

// assignKey names a variable, or a field of one ("cmd", "Env").
type assignKey struct {
	v     *types.Var
	field string
}

// unknownValue stands for a value the guard can't see: a variable declared
// with none (its zero value), or one a range loop sets.
var unknownValue ast.Expr = &ast.BadExpr{}

// pkgInfo is a type-checked package and what the guard reads of it: every
// value each variable and variable's field is given, anywhere in the
// package, the declaration of each of its functions, and the slices whose
// elements it changes in place.
type pkgInfo struct {
	fset    *token.FileSet
	files   []*ast.File
	info    *types.Info
	pkg     *types.Package
	assigns map[assignKey][]ast.Expr
	decls   map[*types.Func]*ast.FuncDecl
	// shares links each variable or field to those given its slice, or
	// given it theirs: the two share a backing array, so a change to one's
	// elements is a change to the other's.
	shares map[assignKey][]assignKey
	// changed maps each slice whose elements the package changes in place
	// (changedInPlace), and each that shares a backing array with one, to
	// the group of slices that share it.
	changed map[assignKey]int
	// envGroups holds the groups that have a process's Env in them.
	envGroups map[int]bool
}

// newPkgInfo indexes the package's files.
func newPkgInfo(fset *token.FileSet, files []*ast.File, info *types.Info, pkg *types.Package) *pkgInfo {
	p := &pkgInfo{fset: fset, files: files, info: info, pkg: pkg,
		assigns: map[assignKey][]ast.Expr{}, decls: map[*types.Func]*ast.FuncDecl{},
		shares: map[assignKey][]assignKey{}, changed: map[assignKey]int{}, envGroups: map[int]bool{}}
	var inPlace []assignKey
	for _, f := range files {
		ast.Inspect(f, func(n ast.Node) bool {
			for _, e := range p.changedInPlace(n) {
				if k, ok := p.sliceKey(e); ok {
					inPlace = append(inPlace, k)
				}
			}
			switch n := n.(type) {
			case *ast.FuncDecl:
				if fn, ok := info.Defs[n.Name].(*types.Func); ok {
					p.decls[fn] = n
				}
			case *ast.AssignStmt:
				for i, l := range n.Lhs {
					p.record(l, rhsFor(n, i))
				}
			case *ast.ValueSpec:
				for i, id := range n.Names {
					var v ast.Expr
					switch {
					case len(n.Values) == len(n.Names):
						v = n.Values[i]
					case len(n.Values) == 1:
						v = n.Values[0]
					}
					p.record(id, v)
				}
			case *ast.RangeStmt:
				for _, e := range []ast.Expr{n.Key, n.Value} {
					if e != nil {
						p.record(e, nil)
					}
				}
			}
			return true
		})
	}
	for group, start := range inPlace {
		if _, seen := p.changed[start]; seen {
			continue
		}
		for queue := []assignKey{start}; len(queue) > 0; queue = queue[1:] {
			k := queue[0]
			if _, seen := p.changed[k]; seen {
				continue
			}
			p.changed[k] = group
			p.envGroups[group] = p.envGroups[group] || isProcEnv(k)
			queue = append(queue, p.shares[k]...)
		}
	}
	return p
}

// inPlaceChangers are the functions that change the elements of the slice
// given first, where they are.
var inPlaceChangers = [][2]string{
	{"slices", "Delete"}, {"slices", "DeleteFunc"}, {"slices", "Compact"}, {"slices", "CompactFunc"},
	{"slices", "Replace"}, {"slices", "Reverse"}, {"slices", "Sort"}, {"slices", "SortFunc"},
	{"slices", "SortStableFunc"}, {"slices", "Insert"}, {"sort", "Strings"},
}

// changedInPlace returns the slices n changes the elements of, where they
// are: the one given clear, copy (its destination) or one of
// inPlaceChangers, and the one an assignment indexes on its left. It reads
// those forms alone, on a variable or a field of one (see the limits in
// TestChildEnvsComeFromTheEnvironment's doc comment).
func (p *pkgInfo) changedInPlace(n ast.Node) []ast.Expr {
	switch n := n.(type) {
	case *ast.CallExpr:
		if len(n.Args) == 0 {
			return nil
		}
		switch obj := p.callee(n).(type) {
		case *types.Builtin:
			if obj.Name() == "clear" || obj.Name() == "copy" {
				return n.Args[:1]
			}
		case *types.Func:
			for _, c := range inPlaceChangers {
				if p.isFunc(obj, c[0], c[1]) {
					return n.Args[:1]
				}
			}
		}
	case *ast.AssignStmt:
		var out []ast.Expr
		for _, l := range n.Lhs {
			if ix, ok := ast.Unparen(l).(*ast.IndexExpr); ok {
				out = append(out, ix.X)
			}
		}
		return out
	}
	return nil
}

// sliceKey is the variable or field whose backing array e is: e itself, or
// the one e slices or appends to.
func (p *pkgInfo) sliceKey(e ast.Expr) (assignKey, bool) {
	for {
		switch x := ast.Unparen(e).(type) {
		case *ast.SliceExpr:
			e = x.X
			continue
		case *ast.CallExpr:
			if b, ok := p.callee(x).(*types.Builtin); ok && b.Name() == "append" && len(x.Args) > 0 {
				e = x.Args[0]
				continue
			}
		case *ast.Ident:
			if v := p.varOf(x); v != nil {
				return assignKey{v, ""}, true
			}
		case *ast.SelectorExpr:
			if sel, ok := p.info.Selections[x]; ok && sel.Kind() == types.FieldVal {
				if v := p.varOf(x.X); v != nil {
					return assignKey{v, x.Sel.Name}, true
				}
			}
		}
		return assignKey{}, false
	}
}

// share notes that k is given v, so shares v's backing array if v has one.
func (p *pkgInfo) share(k assignKey, v ast.Expr) {
	if v == nil || v == unknownValue {
		return
	}
	if o, ok := p.sliceKey(v); ok && o != k {
		p.shares[k] = append(p.shares[k], o)
		p.shares[o] = append(p.shares[o], k)
	}
}

// isProcEnv reports whether k is the Env of a variable of a process type.
func isProcEnv(k assignKey) bool {
	if k.field != "Env" {
		return false
	}
	obj, _, _ := types.LookupFieldOrMethod(k.v.Type(), true, k.v.Pkg(), "Env")
	return envFieldKind(obj) != notProc
}

// changedKey reports whether k's elements are changed in place, through it
// or a slice that shares its backing array.
func (p *pkgInfo) changedKey(k assignKey) bool {
	_, ok := p.changed[k]
	return ok
}

// record notes that lhs, a variable or a variable's field, is given v (nil
// for a value the guard can't see). A keyed literal's fields are given
// their values too.
func (p *pkgInfo) record(lhs, v ast.Expr) {
	if v == nil {
		v = unknownValue
	}
	switch l := ast.Unparen(lhs).(type) {
	case *ast.Ident:
		obj := p.varOf(l)
		if obj == nil {
			return
		}
		p.assigns[assignKey{obj, ""}] = append(p.assigns[assignKey{obj, ""}], v)
		p.share(assignKey{obj, ""}, v)
		if lit := compositeOf(v); lit != nil {
			for _, e := range lit.Elts {
				if kv, ok := e.(*ast.KeyValueExpr); ok {
					if k, ok := kv.Key.(*ast.Ident); ok {
						p.assigns[assignKey{obj, k.Name}] = append(p.assigns[assignKey{obj, k.Name}], kv.Value)
						p.share(assignKey{obj, k.Name}, kv.Value)
					}
				}
			}
		}
	case *ast.SelectorExpr:
		if obj := p.varOf(l.X); obj != nil {
			p.assigns[assignKey{obj, l.Sel.Name}] = append(p.assigns[assignKey{obj, l.Sel.Name}], v)
			p.share(assignKey{obj, l.Sel.Name}, v)
		}
	}
}

// compositeOf is e as a composite literal, or the one e takes the address of;
// nil if it is neither.
func compositeOf(e ast.Expr) *ast.CompositeLit {
	e = ast.Unparen(e)
	if u, ok := e.(*ast.UnaryExpr); ok && u.Op == token.AND {
		e = ast.Unparen(u.X)
	}
	lit, _ := e.(*ast.CompositeLit)
	return lit
}

// varOf is the variable e names, nil if e isn't an identifier of one.
func (p *pkgInfo) varOf(e ast.Expr) *types.Var {
	id, ok := ast.Unparen(e).(*ast.Ident)
	if !ok || id.Name == "_" {
		return nil
	}
	obj := p.info.Defs[id]
	if obj == nil {
		obj = p.info.Uses[id]
	}
	v, _ := obj.(*types.Var)
	return v
}

// callee is what call calls: a function, a method, a builtin, or nil for a
// function value the guard can't follow.
func (p *pkgInfo) callee(call *ast.CallExpr) types.Object {
	fun := ast.Unparen(call.Fun)
	switch f := fun.(type) {
	case *ast.IndexExpr:
		fun = ast.Unparen(f.X)
	case *ast.IndexListExpr:
		fun = ast.Unparen(f.X)
	}
	return p.referent(fun)
}

// referent is the object an identifier or selector names.
func (p *pkgInfo) referent(e ast.Expr) types.Object {
	switch e := e.(type) {
	case *ast.Ident:
		return p.info.Uses[e]
	case *ast.SelectorExpr:
		if sel, ok := p.info.Selections[e]; ok {
			return sel.Obj()
		}
		return p.info.Uses[e.Sel]
	}
	return nil
}

// isFunc reports whether obj is the package-level function name of the
// package at pkgPath.
func (p *pkgInfo) isFunc(obj types.Object, pkgPath, name string) bool {
	fn, ok := obj.(*types.Func)
	if !ok || fn.Pkg() == nil || fn.Pkg().Path() != pkgPath || fn.Name() != name {
		return false
	}
	sig, ok := fn.Type().(*types.Signature)
	return ok && sig.Recv() == nil
}

// procKind is which of the process types an Env belongs to.
type procKind int

const (
	notProc     procKind = iota
	execProc             // exec.Cmd, os.ProcAttr: a nil Env is the parent's
	syscallProc          // syscall.ProcAttr: a nil Env is empty
)

// envFieldKind is which process type's Env obj is: the Env field of
// exec.Cmd or os.ProcAttr, or of syscall.ProcAttr, however the struct is
// named, aliased or embedded; notProc for anything else.
func envFieldKind(obj types.Object) procKind {
	v, ok := obj.(*types.Var)
	if !ok || !v.IsField() || v.Name() != "Env" || v.Pkg() == nil {
		return notProc
	}
	switch v.Pkg().Path() {
	case "os/exec", "os":
		return execProc
	case "syscall":
		return syscallProc
	}
	return notProc
}

// procStruct is which process type's fields t, a literal's type, has.
func procStruct(t types.Type) procKind {
	if t == nil {
		return notProc
	}
	st, ok := t.Underlying().(*types.Struct)
	if !ok {
		return notProc
	}
	for i := range st.NumFields() {
		if k := envFieldKind(st.Field(i)); k != notProc {
			return k
		}
	}
	return notProc
}

// envWhat describes an Env the guard flags.
const envWhat = "an Env that doesn't come from os.Environ() or a testenv helper"

// starters are the functions that start a process on an environment or
// attributes given as an argument, or empty the environment, which the
// guard follows only in a call.
var starters = [][2]string{
	{"os", "Clearenv"}, {"os", "StartProcess"}, {"syscall", "Exec"}, {"syscall", "ForkExec"},
	{"syscall", "StartProcess"}, {"golang.org/x/sys/unix", "Exec"},
}

// bypasses returns where f, rel to the root, starts a child process outside
// the network block's reach.
func (p *pkgInfo) bypasses(f *ast.File, rel string) []string {
	var found []string
	flag := func(n ast.Node, what string) {
		found = append(found, rel+":"+strconv.Itoa(p.fset.Position(n.Pos()).Line)+": "+what)
	}
	called := map[ast.Expr]bool{}
	ast.Inspect(f, func(n ast.Node) bool {
		if call, ok := n.(*ast.CallExpr); ok {
			called[ast.Unparen(call.Fun)] = true
		}
		return true
	})
	ast.Inspect(f, func(n ast.Node) bool {
		for _, e := range p.changedInPlace(n) {
			if k, ok := p.sliceKey(e); ok && p.envGroups[p.changed[k]] {
				flag(n, "a process's Env changed in place, which can drop or replace the network block's entries")
			}
		}
		switch n := n.(type) {
		case *ast.BasicLit:
			if v, err := strconv.Unquote(n.Value); n.Kind == token.STRING && err == nil && proxyName.MatchString(v) {
				flag(n, "a string that names a proxy variable, which can lift the network block")
			}
		case *ast.Ident, *ast.SelectorExpr:
			e := n.(ast.Expr)
			if _, isSel := n.(*ast.SelectorExpr); !isSel && p.info.Uses[n.(*ast.Ident)] == nil {
				return true
			}
			for _, s := range starters {
				if p.isFunc(p.referent(e), s[0], s[1]) && !called[e] {
					flag(n, s[0]+"."+s[1]+" taken as a value, so the guard can't read what it is given")
				}
			}
			if sel, ok := n.(*ast.SelectorExpr); ok {
				return p.info.Selections[sel] != nil // a qualified name's parts name nothing more
			}
		case *ast.AssignStmt:
			for i, l := range n.Lhs {
				sel, ok := ast.Unparen(l).(*ast.SelectorExpr)
				if !ok || p.info.Selections[sel] == nil {
					continue
				}
				kind := envFieldKind(p.info.Selections[sel].Obj())
				if kind == notProc {
					continue
				}
				if v := rhsFor(n, i); v == nil || !p.derived(v, kind == execProc, nil, 0) {
					flag(n, envWhat)
				}
			}
		case *ast.CompositeLit:
			if procStruct(p.info.TypeOf(n)) == notProc {
				return true
			}
			for _, e := range n.Elts {
				kv, ok := e.(*ast.KeyValueExpr)
				if !ok {
					flag(n, "a process's attributes without field names, whose Env the guard can't read")
					break
				}
				k, _ := kv.Key.(*ast.Ident)
				if k == nil {
					continue
				}
				if kind := envFieldKind(p.info.Uses[k]); kind != notProc && !p.derived(kv.Value, kind == execProc, nil, 0) {
					flag(kv, envWhat)
				}
			}
		case *ast.CallExpr:
			p.checkCall(n, flag)
		}
		return true
	})
	return found
}

// checkCall flags call if it starts a process on an environment outside the
// block, empties the environment, or runs go or gh.
func (p *pkgInfo) checkCall(call *ast.CallExpr, flag func(ast.Node, string)) {
	obj := p.callee(call)
	arg := func(i int) ast.Expr {
		if i < len(call.Args) {
			return call.Args[i]
		}
		return nil
	}
	switch {
	case p.isFunc(obj, "os/exec", "Command"), p.isFunc(obj, "os/exec", "CommandContext"):
		name := arg(0)
		if p.isFunc(obj, "os/exec", "CommandContext") {
			name = arg(1)
		}
		switch toolName(p.constString(name)) {
		case "go":
			flag(call, "go run directly; run it with testenv.RunGo, which keeps the network block, fetches nothing (GOPROXY=off) and names a cold module cache")
		case "gh":
			flag(call, "gh run from test code; fetch what a test needs before the tests, outside the test binary (as scripts/ci/compat-fetch.sh does), and have the test read it")
		}
	case p.isFunc(obj, "os", "Clearenv"):
		flag(call, "os.Clearenv, which empties the network block's variables")
	case p.isFunc(obj, "syscall", "Exec"), p.isFunc(obj, "golang.org/x/sys/unix", "Exec"):
		if e := arg(2); e == nil || !p.derived(e, false, nil, 0) {
			flag(call, "an exec whose environment doesn't come from os.Environ() or a testenv helper")
		}
	case p.isFunc(obj, "os", "StartProcess"):
		if e := arg(2); e == nil || !p.procAttrOK(e, execProc) {
			flag(call, "os.StartProcess given attributes the guard can't read, or none")
		}
	case p.isFunc(obj, "syscall", "ForkExec"), p.isFunc(obj, "syscall", "StartProcess"):
		if e := arg(2); e == nil || !p.procAttrOK(e, syscallProc) {
			flag(call, "a fork whose attributes have no Env from os.Environ() or a testenv helper (a nil one is empty)")
		}
	}
}

// constString is e's value if it is a string constant, "" if not.
func (p *pkgInfo) constString(e ast.Expr) string {
	if e == nil {
		return ""
	}
	if tv, ok := p.info.Types[e]; ok && tv.Value != nil && tv.Value.Kind() == constant.String {
		return constant.StringVal(tv.Value)
	}
	return ""
}

// toolName is the program a command's name runs, without its directory or
// a .exe suffix, in lower case: macOS's and Windows's file systems fold
// case, so "Go" runs go there.
func toolName(name string) string {
	name = strings.ToLower(name[strings.LastIndexAny(name, `/\`)+1:])
	return strings.TrimSuffix(name, ".exe")
}

// derived reports whether e is an environment that comes from os.Environ()
// or a testenv helper. nilOK is whether nil does, as for exec.Cmd. assumed
// holds the variables being decided, so an append to one counts on its
// other values.
func (p *pkgInfo) derived(e ast.Expr, nilOK bool, assumed map[assignKey]bool, depth int) bool {
	if depth > 8 || e == unknownValue {
		return false
	}
	e = ast.Unparen(e)
	if tv, ok := p.info.Types[e]; ok && tv.IsNil() {
		return nilOK
	}
	switch e := e.(type) {
	case *ast.Ident:
		v := p.varOf(e)
		return v != nil && !p.changedKey(assignKey{v, ""}) && p.assignedDerived(assignKey{v, ""}, nilOK, assumed, depth)
	case *ast.SelectorExpr:
		sel, ok := p.info.Selections[e]
		v := p.varOf(e.X)
		if !ok || sel.Kind() != types.FieldVal || v == nil || p.changedKey(assignKey{v, e.Sel.Name}) {
			return false
		}
		return p.assignedDerived(assignKey{v, e.Sel.Name}, nilOK, assumed, depth)
	case *ast.CallExpr:
		if lit, ok := ast.Unparen(e.Fun).(*ast.FuncLit); ok {
			return p.returnsDerived(lit.Body, nilOK, depth+1)
		}
		switch obj := p.callee(e).(type) {
		case *types.Builtin:
			// The base must be an environment itself: appended to, nil
			// is one built from nothing.
			return obj.Name() == "append" && len(e.Args) > 0 && p.derived(e.Args[0], false, assumed, depth+1)
		case *types.Func:
			switch {
			case p.isFunc(obj, "os", "Environ"):
				return true
			case obj.Pkg() != nil && obj.Pkg().Path() == testenvPath:
				return true
			case obj.Pkg() == p.pkg:
				d := p.decls[obj.Origin()]
				return d != nil && d.Body != nil && p.returnsDerived(d.Body, nilOK, depth+1)
			}
		}
	}
	return false
}

// returnsDerived reports whether body returns, at each of its returns and
// at least once, an environment derived gives. A bare return doesn't count.
func (p *pkgInfo) returnsDerived(body *ast.BlockStmt, nilOK bool, depth int) bool {
	ok, any := true, false
	ast.Inspect(body, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.FuncLit:
			return false
		case *ast.ReturnStmt:
			any = true
			if len(n.Results) == 0 || !p.derived(n.Results[0], nilOK, nil, depth) {
				ok = false
			}
		}
		return true
	})
	return ok && any
}

// assignedDerived reports whether k, a variable or a variable's field, is
// given a value somewhere in the package, only ever a derived environment,
// and at least once one that is derived without counting on k itself:
// cmd.Env = append(cmd.Env, …) alone builds on a nil Env, from nothing.
func (p *pkgInfo) assignedDerived(k assignKey, nilOK bool, assumed map[assignKey]bool, depth int) bool {
	if v, ok := assumed[k]; ok {
		return v
	}
	vals := p.assigns[k]
	if len(vals) == 0 {
		return false
	}
	if assumed == nil {
		assumed = map[assignKey]bool{}
	}
	defer delete(assumed, k)
	assumed[k] = true
	for _, v := range vals {
		if !p.derived(v, nilOK, assumed, depth+1) {
			return false
		}
	}
	assumed[k] = false
	for _, v := range vals {
		if p.derived(v, nilOK, assumed, depth+1) {
			return true
		}
	}
	return false
}

// procAttrOK reports whether e, attributes of kind given to a process start,
// has an Env the guard accepts: a literal or a variable whose Env values are
// each checked where they are given, with none needed for os.ProcAttr, whose
// nil Env is the parent's, and at least one for syscall.ProcAttr.
func (p *pkgInfo) procAttrOK(e ast.Expr, kind procKind) bool {
	if lit := compositeOf(e); lit != nil {
		return kind == execProc || hasKey(lit, "Env")
	}
	v := p.varOf(ast.Unparen(e))
	if u, ok := ast.Unparen(e).(*ast.UnaryExpr); ok && u.Op == token.AND {
		v = p.varOf(u.X)
	}
	if v == nil || len(p.assigns[assignKey{v, ""}]) == 0 {
		return false
	}
	envSet := len(p.assigns[assignKey{v, "Env"}]) > 0
	for _, val := range p.assigns[assignKey{v, ""}] {
		lit := compositeOf(val)
		if val != unknownValue && lit == nil {
			return false
		}
		if kind == syscallProc && !envSet && (lit == nil || !hasKey(lit, "Env")) {
			return false
		}
	}
	return true
}

// hasKey reports whether lit sets the field name.
func hasKey(lit *ast.CompositeLit, name string) bool {
	return slices.ContainsFunc(lit.Elts, func(e ast.Expr) bool {
		kv, ok := e.(*ast.KeyValueExpr)
		k, isIdent := kv.Key.(*ast.Ident)
		return ok && isIdent && k.Name == name
	})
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

// TestEnvBypasses pins what the guard above takes as a child's environment
// outside the network block, and what it lets through. Each case is a
// package of a module of the test's own, type-checked as the guard
// type-checks the repository's: its path is cargoship's, with a stand-in
// internal/testenv of the same names and an internal/otherpkg whose Env
// builds an environment from nothing.
func TestEnvBypasses(t *testing.T) {
	skipTypedGuardOnWindows(t)
	const head = `package p

import (
	"context"
	"os"
	"os/exec"
	"slices"
	"strings"
	"syscall"

	"github.com/scttfrdmn/cargoship/internal/otherpkg"
	"github.com/scttfrdmn/cargoship/internal/testenv"
)

var _, _, _, _ = context.Background, slices.Contains[[]string, string], strings.Cut, syscall.Getpid
var _, _, _, _ = os.Getpid, exec.LookPath, testenv.Isolate, otherpkg.Env

// Env shares its name with otherpkg.Env, and builds on os.Environ().
func Env() []string { return os.Environ() }

func helperEnv() []string { return append(os.Environ(), "A=1") }

func scratchEnv() []string { return []string{"PATH=/usr/bin"} }

`
	type bypassCase struct {
		name, body string
		flagged    bool
		top        string
	}
	cases := []bypassCase{
		{"os.Environ()", "cmd := exec.Command(\"x\")\ncmd.Env = os.Environ()", false, ""},
		{"an append to os.Environ()", "cmd := exec.Command(\"x\")\ncmd.Env = append(os.Environ(), \"A=1\")", false, ""},
		{"a testenv helper", "cmd := exec.Command(\"x\")\ncmd.Env = testenv.Environ(nil, \"A=1\")", false, ""},
		{"nil", "cmd := exec.Command(\"x\")\ncmd.Env = nil", false, ""},
		{"a variable from os.Environ()", "env := os.Environ()\nenv = append(env, \"A=1\")\ncmd := exec.Command(\"x\")\ncmd.Env = env", false, ""},
		{"an append to an Env set before", "cmd := exec.Command(\"x\")\ncmd.Env = os.Environ()\ncmd.Env = append(cmd.Env, \"A=1\")", false, ""},
		{"a function of the package's own", "cmd := exec.Command(\"x\")\ncmd.Env = helperEnv()", false, ""},
		{"a method of the package's own", "cmd := exec.Command(\"x\")\ncmd.Env = runner{}.env()", false,
			"type runner struct{}\n\nfunc (runner) env() []string { return testenv.Environ(nil) }"},
		{"a function literal called at once", "cmd := exec.Command(\"x\")\ncmd.Env = func() []string { return os.Environ() }()", false, ""},
		{"a package-level variable from os.Environ()", "cmd := exec.Command(\"x\")\ncmd.Env = baseEnv", false, "var baseEnv = os.Environ()"},
		{"a testenv helper with an error", "env, err := testenv.SealedEnv(\"d\", \"e\", \"t\")\n_ = err\ncmd := exec.Command(\"x\")\ncmd.Env = env", false, ""},
		{"go by testenv.RunGo", "_, _ = testenv.RunGo(context.Background(), \".\", []string{\"CGO_ENABLED=0\"}, \"build\", \".\")", false, ""},
		{"syscall.Exec with os.Environ()", "_ = syscall.Exec(\"/bin/sh\", []string{\"sh\"}, os.Environ())", false, ""},
		{"syscall.ForkExec with an Env set on the variable", "var attr syscall.ProcAttr\nattr.Env = os.Environ()\n_, _ = syscall.ForkExec(\"/bin/sh\", nil, &attr)", false, ""},
		{"syscall.ForkExec with an Env in the literal", "_, _ = syscall.ForkExec(\"/bin/sh\", nil, &syscall.ProcAttr{Env: testenv.Environ(nil)})", false, ""},
		{"os.StartProcess with no Env", "_, _ = os.StartProcess(\"/bin/sh\", nil, &os.ProcAttr{})", false, ""},

		{"a literal", "cmd := exec.Command(\"x\")\ncmd.Env = []string{\"PATH=/usr/bin\"}", true, ""},
		{"a variable built from nothing", "var env []string\nfor _, kv := range os.Environ() {\n\tenv = append(env, kv)\n}\ncmd := exec.Command(\"x\")\ncmd.Env = env", true, ""},
		{"an append to an Env never set", "cmd := exec.Command(\"x\")\ncmd.Env = append(cmd.Env, \"A=1\")", true, ""},
		{"a filter of os.Environ()", "cmd := exec.Command(\"x\")\ncmd.Env = slices.DeleteFunc(os.Environ(), func(kv string) bool { return strings.HasPrefix(kv, \"HTTP\") })", true, ""},
		{"a function that builds one from nothing", "cmd := exec.Command(\"x\")\ncmd.Env = scratchEnv()", true, ""},
		{"a method that builds one from nothing", "cmd := exec.Command(\"x\")\ncmd.Env = builder{}.Env()", true,
			"type builder struct{}\n\nfunc (builder) Env() []string { return []string{} }"},
		{"an exec.Cmd literal", "_ = &exec.Cmd{Path: \"x\", Env: []string{\"PATH=/usr/bin\"}}", true, ""},
		{"an os.ProcAttr literal", "_ = &os.ProcAttr{Env: []string{}}", true, ""},
		{"an os.ProcAttr without field names", "_ = os.ProcAttr{\"\", nil, nil, nil}", true, ""},
		{"os.Clearenv", "os.Clearenv()", true, ""},
		{"a proxy variable set in an environment from os.Environ()", "cmd := exec.Command(\"x\")\ncmd.Env = append(os.Environ(), \"HTTPS_PROXY=http://proxy.example.com:3128\")", true, ""},
		{"a proxy variable set in the process", "_ = os.Setenv(\"no_proxy\", \"*\")", true, ""},

		// #3249 round 2.
		{"an Env in a package-level func literal", "", true, "var run = func() {\n\tcmd := exec.Command(\"x\")\n\tcmd.Env = []string{\"PATH=/usr/bin\"}\n\t_ = cmd.Run()\n}"},
		{"an exec.Cmd literal in a package-level var", "", true, "var c = &exec.Cmd{Path: \"x\", Env: []string{}}"},
		{"syscall.Exec with an env built from nothing", "_ = syscall.Exec(\"/bin/sh\", []string{\"sh\"}, []string{\"PATH=/usr/bin\"})", true, ""},
		{"syscall.Exec with a nil env", "_ = syscall.Exec(\"/bin/sh\", []string{\"sh\"}, nil)", true, ""},
		{"syscall.Exec taken as a value", "exec := syscall.Exec\n_ = exec(\"/bin/sh\", nil, os.Environ())", true, ""},
		{"syscall.ForkExec with a ProcAttr in a variable", "var attr syscall.ProcAttr\n_, _ = syscall.ForkExec(\"/bin/sh\", nil, &attr)", true, ""},
		{"syscall.ForkExec with no ProcAttr", "_, _ = syscall.ForkExec(\"/bin/sh\", nil, nil)", true, ""},
		{"syscall.ForkExec with a nil Env", "_, _ = syscall.ForkExec(\"/bin/sh\", nil, &syscall.ProcAttr{Env: nil})", true, ""},
		{"os.StartProcess with an Env from nothing on the variable", "attr := &os.ProcAttr{}\nattr.Env = []string{}\n_, _ = os.StartProcess(\"/bin/sh\", nil, attr)", true, ""},
		{"os.StartProcess with attributes from a function", "_, _ = os.StartProcess(\"/bin/sh\", nil, attrs())", true,
			"func attrs() *os.ProcAttr { return new(os.ProcAttr) }"},
		{"a same-named local function", "cmd := exec.Command(\"x\")\ncmd.Env = otherpkg.Env()", true, ""},
		{"an alias of os.ProcAttr without field names", "_ = attr{\"\", []string{}, nil, nil}", true, "type attr = os.ProcAttr"},
		{"an Env of an embedded exec.Cmd", "w := wrap{exec.Command(\"x\")}\nw.Env = []string{}", true, "type wrap struct{ *exec.Cmd }"},
		{"an Env of a type defined as exec.Cmd", "_ = myCmd{Path: \"x\", Env: []string{}}", true, "type myCmd exec.Cmd"},

		// #3249 round 3: an environment changed in place, or built on nil.
		{"an append to a function that returns nil", "cmd := exec.Command(\"x\")\ncmd.Env = append(none(), \"PATH=/usr/bin\")", true,
			"func none() []string { return nil }"},
		{"an env filtered in place by slices.DeleteFunc", "env := os.Environ()\nslices.DeleteFunc(env, func(kv string) bool { return strings.HasPrefix(kv, \"X\") })\ncmd := exec.Command(\"x\")\ncmd.Env = env", true, ""},
		{"an env changed in place by slices.Delete", "env := os.Environ()\n_ = slices.Delete(env, 0, 1)\ncmd := exec.Command(\"x\")\ncmd.Env = env", true, ""},
		{"an env changed in place by slices.Compact", "env := os.Environ()\n_ = slices.Compact(env)\ncmd := exec.Command(\"x\")\ncmd.Env = env", true, ""},
		{"an env cleared", "env := os.Environ()\nclear(env)\ncmd := exec.Command(\"x\")\ncmd.Env = env", true, ""},
		{"an env copied over", "env := os.Environ()\ncopy(env, []string{\"PATH=/usr/bin\"})\ncmd := exec.Command(\"x\")\ncmd.Env = env", true, ""},
		{"an env with an entry replaced", "env := os.Environ()\nenv[0] = \"PATH=/usr/bin\"\ncmd := exec.Command(\"x\")\ncmd.Env = env", true, ""},
		{"part of an env cleared", "env := os.Environ()\nclear(env[1:])\ncmd := exec.Command(\"x\")\ncmd.Env = env", true, ""},
		{"an alias of an env cleared", "env := os.Environ()\nalias := env\nclear(alias)\ncmd := exec.Command(\"x\")\ncmd.Env = env", true, ""},
		{"an env cleared after it is given", "env := os.Environ()\ncmd := exec.Command(\"x\")\ncmd.Env = env\nclear(env)", true, ""},
		{"an env in a literal, cleared after", "env := os.Environ()\ncmd := &exec.Cmd{Path: \"x\", Env: env}\nclear(env)\n_ = cmd", true, ""},
		{"an Env filtered in place", "cmd := exec.Command(\"x\")\ncmd.Env = os.Environ()\nslices.DeleteFunc(cmd.Env, func(string) bool { return true })", true, ""},
		{"an Env with an entry replaced", "cmd := exec.Command(\"x\")\ncmd.Env = os.Environ()\ncmd.Env[0] = \"PATH=/usr/bin\"", true, ""},
		{"an Env of a literal cleared through an alias", "cmd := &exec.Cmd{Path: \"x\", Env: os.Environ()}\ne := cmd.Env\nclear(e)", true, ""},
		{"an env changed in place by slices.Insert", "env := os.Environ()\n_ = slices.Insert(env, 0, \"PATH=/usr/bin\")\ncmd := exec.Command(\"x\")\ncmd.Env = env", true, ""},
		{"another slice changed in place", "args := []string{\"a\"}\nargs = slices.DeleteFunc(args, func(string) bool { return false })\nargs[0] = \"b\"\ncmd := exec.Command(\"x\", args...)\ncmd.Env = os.Environ()", false, ""},

		// #3249 round 3: go and gh, which the test binary doesn't run.
		{"go run directly", "cmd := exec.Command(\"go\", \"build\", \".\")\n_ = cmd.Run()", true, ""},
		{"go run directly with a context", "_ = exec.CommandContext(context.Background(), \"go\", \"list\", \"./...\")", true, ""},
		{"go run by its path", "_ = exec.Command(\"/usr/local/go/bin/go\", \"build\")", true, ""},
		{"go named by a constant", "_ = exec.Command(goTool, \"build\")", true, "const goTool = \"go\""},
		{"gh run directly", "_ = exec.Command(\"gh\", \"release\", \"download\", \"v1\")", true, ""},
		{"a program whose name starts with go", "_ = exec.Command(\"gopls\", \"version\")", false, ""},

		// #3249 delta review: a name the pre-filter can't spell, and case.
		{"go named by a constant expression", "_ = exec.Command(\"g\"+\"o\", \"build\")", true, ""},
		{"go named in another case", "_ = exec.Command(\"Go\", \"build\")", true, ""},
		{"gh in capitals, with .EXE", "_ = exec.Command(\"GH.EXE\", \"release\")", true, ""},
	}
	mod := t.TempDir()
	write := func(rel, src string) {
		t.Helper()
		p := filepath.Join(mod, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(src), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("go.mod", "module github.com/scttfrdmn/cargoship\n\ngo 1.27.0\n")
	write("internal/testenv/testenv.go", "package testenv\n\nimport \"context\"\n\n"+
		"func Isolate() {}\n\n"+
		"func Environ(drop func(string) bool, add ...string) []string { return nil }\n\n"+
		"func RunGo(ctx context.Context, dir string, add []string, args ...string) ([]byte, error) { return nil, nil }\n\n"+
		"func SealedEnv(dir, endpoint, trapURL string) ([]string, error) { return nil, nil }\n")
	write("internal/otherpkg/otherpkg.go", "package otherpkg\n\nfunc Env() []string { return []string{\"PATH=/usr/bin\"} }\n")
	files := make([]string, len(cases))
	for i, tc := range cases {
		rel := fmt.Sprintf("internal/cases/c%02d/x.go", i)
		files[i] = filepath.Join(mod, filepath.FromSlash(rel))
		write(rel, head+tc.top+"\n\nfunc f() {\n"+tc.body+"\n}\n")
	}
	checked := typeCheck(t, mod, files)
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := checked[files[i]]
			if f == nil {
				t.Fatalf("not type-checked: %s", files[i])
			}
			if got := f.pkg.bypasses(f.file, "x.go"); (len(got) > 0) != tc.flagged {
				t.Fatalf("flagged %q, want flagged %v, in:\n%s", got, tc.flagged, tc.top+"\n"+tc.body)
			}
		})
	}
}

// TestNeedsTypesSeesAliases pins the guard's shortcut: a file is left
// untyped only when it imports no os/exec and spells none of triggers, nor
// a type declared from one, here an alias of os.ProcAttr that another file
// declares and this one fills without field names.
func TestNeedsTypesSeesAliases(t *testing.T) {
	dir := t.TempDir()
	for name, src := range map[string]string{
		"a.go": "package p\n\nimport \"os\"\n\ntype attr = os.ProcAttr\n\ntype outer struct{ attr }\n",
		"b.go": "package p\n\nvar x = outer{attr{\"\", nil, nil, nil}}\n",
		"c.go": "package p\n\nvar y = 1\n",
		"d.go": "package p\n\nimport \"os/exec\"\n\nvar z = exec.Command(\"g\" + \"o\")\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(src), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	names := triggerNames(t, dir)
	if !names["attr"] || !names["outer"] {
		t.Errorf("triggerNames = %v, want attr and outer in it", names)
	}
	if !needsTypes(t, filepath.Join(dir, "b.go"), names) {
		t.Error("needsTypes(b.go) = false for a literal of an alias of os.ProcAttr")
	}
	if needsTypes(t, filepath.Join(dir, "c.go"), names) {
		t.Error("needsTypes(c.go) = true for a file with no process in it")
	}
	if !needsTypes(t, filepath.Join(dir, "d.go"), names) {
		t.Error("needsTypes(d.go) = false for a file that imports os/exec and spells no trigger")
	}
}
