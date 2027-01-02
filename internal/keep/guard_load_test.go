package keep_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/build"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

// modulePath is the import path of the module the guard reads.
const modulePath = "github.com/scttfrdmn/cargoship"

// ciPlatforms are the platforms CI runs the guard on: Linux (test.yml),
// and macOS and Windows (cross-platform-smoke.yml). The guard type-checks
// the files the platform it runs on builds, so each file one of these
// builds is checked on that platform's lane.
var ciPlatforms = []string{"linux", "darwin", "windows"}

// listedPackage is what `go list -json` says of a package.
type listedPackage struct {
	ImportPath     string
	Dir            string
	GoFiles        []string
	CgoFiles       []string
	IgnoredGoFiles []string
	Export         string
	Module         *struct {
		Path string
		Main bool
	}
	Error *struct{ Err string }
}

// checkedFile is a Go file of a package the guard type-checked.
type checkedFile struct {
	path string
	file *ast.File
}

// checked is a package the guard type-checked from its source.
type checked struct {
	dir   string // from the module root, slash-separated
	pkg   *types.Package
	info  *types.Info
	files []checkedFile
}

// module is what the guard reads (#3170 review, round 7, finding 3): each
// package of the module under cmd, pkg and internal, type-checked from the
// non-test files this platform builds, its imports read from the export
// data `go list -export` gives, and unbuilt, the module's non-test files no
// platform of ciPlatforms builds, which the guard only parses.
type module struct {
	fset    *token.FileSet
	imp     types.Importer // one for every package, so an imported type is one object
	pkgs    []*checked
	unbuilt []checkedFile
	root    string
}

// loadModule loads the module once for the tests of the guard.
var loadModule = sync.OnceValues(load)

// moduleOf returns the module, loaded.
func moduleOf(t *testing.T) *module {
	t.Helper()
	m, err := loadModule()
	require.NoError(t, err)
	return m
}

// load lists the module's packages and their dependencies with their
// export data, and type-checks each of the module's from its source.
func load() (*module, error) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		return nil, fmt.Errorf("module root: %w", err)
	}
	cmd := exec.Command("go", "list", "-e", "-export", "-deps",
		"-json=ImportPath,Dir,GoFiles,CgoFiles,IgnoredGoFiles,Export,Module,Error", "./cmd/...", "./pkg/...",
		"./internal/...")
	cmd.Dir = root
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("go list: %w: %s", err, stderr.String())
	}
	exports := map[string]string{}
	var mine []listedPackage
	for dec := json.NewDecoder(bytes.NewReader(out)); ; {
		var p listedPackage
		if err := dec.Decode(&p); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return nil, fmt.Errorf("go list: %w", err)
		}
		if p.Error != nil {
			return nil, fmt.Errorf("go list %s: %s", p.ImportPath, p.Error.Err)
		}
		if p.Export != "" {
			exports[p.ImportPath] = p.Export
		}
		if p.Module != nil && p.Module.Main {
			mine = append(mine, p)
		}
	}
	m := &module{fset: token.NewFileSet(), root: root}
	m.imp = importer.ForCompiler(m.fset, "gc", func(path string) (io.ReadCloser, error) {
		file, ok := exports[path]
		if !ok {
			return nil, fmt.Errorf("no export data for %s", path)
		}
		return os.Open(file) // #nosec G304 -- the build cache's file go list names
	})
	for _, p := range mine {
		if len(p.CgoFiles) > 0 {
			return nil, fmt.Errorf("%s has cgo files, which the guard can't type-check", p.ImportPath)
		}
		var paths []string
		for _, name := range p.GoFiles {
			paths = append(paths, filepath.Join(p.Dir, name))
		}
		c, err := m.check(p.ImportPath, paths, nil)
		if err != nil {
			return nil, err
		}
		m.pkgs = append(m.pkgs, c)
		unbuilt, err := m.unbuiltFiles(p)
		if err != nil {
			return nil, err
		}
		m.unbuilt = append(m.unbuilt, unbuilt...)
	}
	if len(m.pkgs) == 0 {
		return nil, errors.New("go list found no package of the module")
	}
	return m, nil
}

// check parses the files at paths, or src, the source of each path, when
// it is given, and type-checks them as the package at importPath.
func (m *module) check(importPath string, paths []string, src map[string]string) (*checked, error) {
	dir, _ := strings.CutPrefix(importPath, modulePath+"/")
	c := &checked{dir: dir, info: &types.Info{
		Types:      map[ast.Expr]types.TypeAndValue{},
		Defs:       map[*ast.Ident]types.Object{},
		Uses:       map[*ast.Ident]types.Object{},
		Selections: map[*ast.SelectorExpr]*types.Selection{},
	}}
	var files []*ast.File
	for _, path := range paths {
		var text any
		if s, ok := src[path]; ok {
			text = s
		}
		f, err := parser.ParseFile(m.fset, path, text, parser.SkipObjectResolution)
		if err != nil {
			return nil, fmt.Errorf("parse %s: %w", path, err)
		}
		files = append(files, f)
		c.files = append(c.files, checkedFile{path: path, file: f})
	}
	conf := types.Config{Importer: m.imp}
	pkg, err := conf.Check(importPath, m.fset, files, c.info)
	if err != nil {
		return nil, fmt.Errorf("type-check %s: %w", importPath, err)
	}
	c.pkg = pkg
	return c, nil
}

// plant type-checks src, a planted source, as the file name of the package
// at dir, from the module root, against the module's export data.
func (m *module) plant(t *testing.T, dir, name, src string) *checked {
	t.Helper()
	path := filepath.Join(m.root, filepath.FromSlash(dir), name)
	c, err := m.check(modulePath+"/"+dir, []string{path}, map[string]string{path: src})
	require.NoError(t, err)
	return c
}

// parse parses src as the file at path, which no lane builds, for a test
// of unbuiltWrites.
func (m *module) parse(t *testing.T, path, src string) checkedFile {
	t.Helper()
	f, err := parser.ParseFile(m.fset, path, src, parser.SkipObjectResolution)
	require.NoError(t, err)
	return checkedFile{path: path, file: f}
}

// unbuiltFiles parses p's non-test files that no platform of ciPlatforms
// builds, which no lane type-checks.
func (m *module) unbuiltFiles(p listedPackage) ([]checkedFile, error) {
	var out []checkedFile
	for _, name := range p.IgnoredGoFiles {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		built := false
		for _, goos := range ciPlatforms {
			ctxt := build.Default
			ctxt.GOOS, ctxt.GOARCH, ctxt.CgoEnabled = goos, "amd64", true
			ok, err := ctxt.MatchFile(p.Dir, name)
			if err != nil {
				return nil, fmt.Errorf("match %s: %w", name, err)
			}
			built = built || ok
		}
		if built {
			continue
		}
		path := filepath.Join(p.Dir, name)
		f, err := parser.ParseFile(m.fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			return nil, fmt.Errorf("parse %s: %w", path, err)
		}
		out = append(out, checkedFile{path: path, file: f})
	}
	return out, nil
}

// dirOf is the directory, from the module root, of f, a file of the module.
func (m *module) dirOf(f checkedFile) string {
	rel, err := filepath.Rel(m.root, filepath.Dir(f.path))
	if err != nil {
		return ""
	}
	return filepath.ToSlash(rel)
}
