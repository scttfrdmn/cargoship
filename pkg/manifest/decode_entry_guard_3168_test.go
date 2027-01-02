package manifest_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// manifestPkg is the import path of the package that defines Manifest.
const manifestPkg = "github.com/scttfrdmn/cargoship/pkg/manifest"

// viewReaders are the packages allowed to read a manifest through the
// entry points that don't judge all it records (restrictedReads): the
// manifest cache, which saves a view with its state.
var viewReaders = map[string]bool{"github.com/scttfrdmn/cargoship/pkg/manifestcache": true}

// restrictedReads are the entry points only viewReaders call:
// FromViewJSON, which reads a view with its state, and FromIdentityJSON,
// which reads one without it, for its identity alone, and so without the
// check of its keys (#3251 review, finding 2).
var restrictedReads = map[string]bool{"FromViewJSON": true, "FromIdentityJSON": true}

// decodeBodies are the functions of pkg/manifest allowed to decode into a
// Manifest's fields, through rawManifest, the type without its
// UnmarshalJSON, each in one call alone (rawDecode), the rest of its body
// judged as any code is (#3251 delta review, 4(d)): decodeManifest, the
// body of every entry point, and parseListedJSON, which does so only after
// FromJSON refused the data as below the floor, to say why, and returns no
// manifest of it.
var decodeBodies = map[string]bool{"decodeManifest": true, "parseListedJSON": true}

// guardGOOS are the systems of CI's matrix, whose builds the guard
// type-checks: a file of one system's build alone is judged by its types
// too (#3251 delta review, 4(c)).
var guardGOOS = []string{"linux", "darwin", "windows"}

// TestManifestsAreDecodedOnlyThroughTheEntryPoints pins the #3168 review,
// as the #3251 review, findings 3 and 4, rebuilt it. FromJSON is where a
// manifest's format, its floor, and the forms of the prefix, the upload IDs
// and the keys it records are checked, once, for every reader. Manifest's
// UnmarshalJSON runs it, so a JSON decode of any value that holds a
// Manifest checks what it reads; this is the second line, for what that
// method can't see, in the production code of every module of the
// repository:
//
//   - a decode (a call of a function or method whose name holds unmarshal
//     or decode, in any case: encoding/json, gob and xml, YAML,
//     mapstructure, and any helper so named) of a value whose type is, or
//     holds, a Manifest or rawManifest, as a field, an element, a map's key
//     or value, or through a pointer, or of a type of Manifest's own
//     struct, which has none of its methods: a non-JSON decoder never calls
//     UnmarshalJSON. A value converted to an interface type in the call,
//     any(&m), is judged by its own type;
//   - a generic function so named instantiated with such a type;
//   - rawManifest named outside the one decode of each of decodeBodies;
//   - a struct that embeds a Manifest or rawManifest, or a struct that
//     does: the embedding promotes UnmarshalJSON, and a JSON decode of the
//     struct is then a decode of the manifest alone, the struct's other
//     fields left as they were;
//   - a type defined as Manifest's struct (type T manifest.Manifest),
//     which drops UnmarshalJSON;
//   - FromViewJSON or FromIdentityJSON used outside pkg/manifestcache.
//
// The guard type-checks the code (go/types, on export data from go list
// -export -deps), under the build of each system of CI's matrix
// (guardGOOS), each with the build tags the module's files name, so a type
// is what the compiler says it is, whatever expression names it and
// whichever file or package declares it: a field (&env.Manifest), an index
// (ms[0]), a range variable, a call's result, and a holder or an alias
// declared in another file, of every build or of one system's, or in
// another package, are all seen by their types. A file none of those builds
// reads, a fallback for another system, can't be type-checked, and is read
// for the names a flagged form in it must spell (decodeTriggers): a
// decoder's, Manifest's, rawManifest's, a restricted entry point's, and
// that of each alias of a type that holds a Manifest the checked code
// declares. One that spells any fails the guard; one that spells none can
// reach a Manifest only through a type the checked code defines, whose
// definition is judged where it is, and calls no decoder.
//
// Its limits: a value decoded through a variable or parameter of an
// interface type (any), as reflect, a generic type parameter or a helper
// that takes any decodes one, has no static type that holds a Manifest, so
// it isn't seen; neither is a write through unsafe. UnmarshalJSON catches
// a JSON decode of those at run time. A decoder named neither unmarshal nor
// decode, or called through a function value so named, isn't seen either.
func TestManifestsAreDecodedOnlyThroughTheEntryPoints(t *testing.T) {
	skipDecodeGuardOnWindows(t)
	root := moduleRoot3168(t)
	start := time.Now()
	found, unread, files := guardModules(t, root, productionFiles(t, root))
	t.Logf("read %d production files in %s", files, time.Since(start).Round(time.Millisecond))
	require.Greater(t, files, 500, "the walk is broken: too few production files")
	assert.Empty(t, unread, "no build the guard type-checks reads these files, and each spells a name a flagged "+
		"form spells (decodeTriggers), so the guard can't judge them: add their system to guardGOOS")
	assert.Empty(t, found, "these decode a manifest without its checks, or read one through an entry point "+
		"outside pkg/manifestcache (#3168, #3251): read a manifest with manifest.FromJSON (or FromJSONAuto, "+
		"ReadManifest), or decode JSON into a Manifest, whose UnmarshalJSON runs FromJSON, and a cached view "+
		"only through pkg/manifestcache")
}

// TestTheDecodeGuardFlagsEachForm pins the #3251 review, findings 3 and 4,
// and its delta review's fourth: the guard flags each form a decode that
// skips the checks can take, in the packages under testdata/decodeguard,
// where each line it must flag says so (// want: what), and no other.
// decodeguard/plant decodes into a field, an index, a range variable, a
// call's result, a holder declared in another file and one declared in
// another package (decodeguard/holder), with gob and xml, through a generic
// helper, through a conversion to any, and with decoders whose names start
// in lower case; it embeds a Manifest, defines a type of its struct, and
// reads through FromViewJSON and FromIdentityJSON. plant_windows.go, of
// GOOS=windows's build alone, defines and embeds an alias of Manifest
// another file declares, and plant_plan9.go, of a build the guard doesn't
// type-check, spells it, and is reported unread. rawplant.go.txt,
// type-checked as a file of pkg/manifest itself, names rawManifest outside
// decodeBodies, and rawbodies.go.txt, checked alone as pkg/manifest, names
// it in them outside their one decode.
func TestTheDecodeGuardFlagsEachForm(t *testing.T) {
	skipDecodeGuardOnWindows(t)
	root := moduleRoot3168(t)
	fixtures := filepath.Join(root, "pkg", "manifest", "testdata", "decodeguard")
	var wantFiles []string
	for _, dir := range []string{"holder", "plant"} {
		all, err := filepath.Glob(filepath.Join(fixtures, dir, "*.go"))
		require.NoError(t, err)
		wantFiles = append(wantFiles, all...)
	}
	found, unread, _ := guardModules(t, root, map[string][]string{root: wantFiles})
	assert.Equal(t, []string{"pkg/manifest/testdata/decodeguard/plant/plant_plan9.go (spells alias)"}, unread,
		"a file no build the guard type-checks reads is judged by the names it spells")
	pkgs := goListExport(t, root, runtime.GOOS, nil, []string{"./pkg/manifest"})
	// decodeBodies' own: its plant is checked alone, as pkg/manifest.
	bodies := filepath.Join(fixtures, "rawbodies.go.txt")
	cb, err := checkFiles(manifestPkg, nil, []string{bodies}, pkgs)
	require.NoError(t, err, "type-check rawbodies.go.txt")
	found = append(found, cb.bypasses(root)...)
	wantFiles = append(wantFiles, bodies)
	// rawManifest is pkg/manifest's own: its plant is checked as one of its files.
	m := pkgs[manifestPkg]
	require.NotNil(t, m)
	plant := filepath.Join(fixtures, "rawplant.go.txt")
	c, err := checkFiles(manifestPkg, goFilesOf(m), []string{plant}, pkgs)
	require.NoError(t, err, "type-check pkg/manifest with rawplant.go.txt")
	for _, f := range c.bypasses(root) {
		if strings.HasPrefix(f, "pkg/manifest/testdata/") {
			found = append(found, f)
		}
	}
	wantFiles = append(wantFiles, plant)

	want := wantedFindings(t, root, wantFiles)
	require.GreaterOrEqual(t, len(want), 12, "the fixtures lost their want lines")
	got := map[string][]string{}
	for _, f := range found {
		at, what, _ := strings.Cut(f, ": ")
		got[at] = append(got[at], what)
	}
	for at, what := range want {
		if assert.Contains(t, got, at, "the guard doesn't flag %s (%s)", at, what) {
			assert.True(t, slices.ContainsFunc(got[at], func(s string) bool { return strings.Contains(s, what) }),
				"%s is flagged as %q, not %q", at, got[at], what)
		}
	}
	for at, what := range got {
		assert.Contains(t, want, at, "the guard flags %s, which no want line marks: %q", at, what)
	}
}

// wantedFindings returns, by file:line relative to root, what each line of
// files marked "// want: what" must be flagged as.
func wantedFindings(t *testing.T, root string, files []string) map[string]string {
	t.Helper()
	want := map[string]string{}
	for _, path := range files {
		data, err := os.ReadFile(path) // #nosec G304 -- a fixture of this test
		require.NoError(t, err)
		rel, err := filepath.Rel(root, path)
		require.NoError(t, err)
		for i, line := range strings.Split(string(data), "\n") {
			if _, what, ok := strings.Cut(line, "// want: "); ok {
				want[filepath.ToSlash(rel)+":"+strconv.Itoa(i+1)] = strings.TrimSpace(what)
			}
		}
	}
	return want
}

// skipDecodeGuardOnWindows skips t on Windows: the guard reads the source,
// which is the same on every platform, and the Linux lanes and the macOS
// smoke lane run it.
func skipDecodeGuardOnWindows(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the decode guard runs on Linux and macOS")
	}
}

// guardModules returns what the guard flags in files, by the directory of
// the module each is in, as rel:line: what, rel relative to root; the files
// it can't judge; and how many files it read. It type-checks every package
// of the files' directories under the build of each system of guardGOOS,
// with the build tags the module's files name, and then, without them, the
// packages of the files those tags leave out: a file of every build may
// name what a file of one system's declares, so each build is checked
// whole. A file none of those builds reads is read for the names a flagged
// form spells (decodeTriggers).
func guardModules(t *testing.T, root string, byModule map[string][]string) (found, unread []string, files int) {
	t.Helper()
	aliases := map[string]bool{}
	var left []string
	for _, mod := range slices.Sorted(mapKeys(byModule)) {
		pending := map[string]bool{}
		for _, f := range byModule[mod] {
			pending[f] = true
		}
		files += len(pending)
		tags := customTags(t, byModule[mod])
		for _, goos := range guardGOOS {
			found = append(found, moduleBypasses(t, root, mod, goos, tags, byModule[mod], pending, aliases)...)
		}
		for _, goos := range guardGOOS {
			if len(tags) > 0 && len(pending) > 0 {
				found = append(found, moduleBypasses(t, root, mod, goos, nil, slices.Collect(mapKeys(pending)), pending,
					aliases)...)
			}
		}
		left = append(left, slices.Collect(mapKeys(pending))...)
	}
	slices.Sort(left)
	for _, f := range left {
		if names := decodeTriggers(t, f, aliases); len(names) > 0 {
			rel, _ := filepath.Rel(root, f)
			unread = append(unread, filepath.ToSlash(rel)+" (spells "+strings.Join(names, ", ")+")")
		}
	}
	slices.Sort(found)
	return slices.Compact(found), unread, files
}

// moduleBypasses type-checks the packages of the module at mod in the
// directories of files, under goos and tags, and returns what the guard
// flags in them. Each file it reads is removed from pending, and the name of
// each alias of a type that holds a Manifest they declare is added to
// aliases. A package that doesn't depend on pkg/manifest, and isn't it, can
// name none of its types, so its files are read without being type-checked.
func moduleBypasses(t *testing.T, root, mod, goos string, tags, files []string, pending,
	aliases map[string]bool) []string {
	t.Helper()
	dirs := map[string]bool{}
	for _, f := range files {
		dirs[filepath.Dir(f)] = true
	}
	var patterns []string
	for dir := range dirs {
		rel, err := filepath.Rel(mod, dir)
		require.NoError(t, err)
		patterns = append(patterns, "./"+filepath.ToSlash(rel))
	}
	slices.Sort(patterns)
	pkgs := goListExport(t, mod, goos, tags, patterns)
	var found []string
	for _, path := range slices.Sorted(mapKeys(pkgs)) {
		p := pkgs[path]
		if p.Standard || p.Module == nil || filepath.Clean(p.Module.Dir) != filepath.Clean(mod) ||
			!dirs[filepath.Clean(p.Dir)] {
			continue
		}
		if p.Error != nil {
			t.Errorf("go list %s (GOOS %s, tags %v): %s", p.ImportPath, goos, tags, p.Error.Err)
			continue
		}
		pfiles := goFilesOf(p)
		if p.ImportPath == manifestPkg || slices.Contains(p.Deps, manifestPkg) {
			c, err := checkFiles(p.ImportPath, pfiles, nil, pkgs)
			if err != nil {
				t.Errorf("type-check %s (GOOS %s, tags %v): %v", p.ImportPath, goos, tags, err)
				continue
			}
			found = append(found, c.bypasses(root)...)
			c.addAliases(aliases)
		}
		for _, f := range pfiles {
			delete(pending, f)
		}
	}
	return found
}

// productionFiles returns, by the directory of the module each is in, the
// absolute path of every production Go file under root: not a test, not
// under testdata, vendor, node_modules or a directory whose name starts
// with ".". root's symbolic links are resolved (moduleRoot3168), as go
// list resolves them.
func productionFiles(t *testing.T, root string) map[string][]string {
	t.Helper()
	out := map[string][]string{}
	modOf := map[string]string{root: root}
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
			if _, err := os.Stat(filepath.Join(path, "go.mod")); err == nil {
				modOf[path] = path
			} else if path != root {
				modOf[path] = modOf[filepath.Dir(path)]
			}
			return nil
		}
		if strings.HasSuffix(path, ".go") && !strings.HasSuffix(path, "_test.go") {
			mod := modOf[filepath.Dir(path)]
			out[mod] = append(out[mod], path)
		}
		return nil
	})
	require.NoError(t, err)
	return out
}

// triggerName matches the identifiers a form the guard flags spells but for
// an alias of Manifest's: a decoder's name (isDecoderName), Manifest,
// rawManifest and the restricted entry points.
var triggerName = regexp.MustCompile(`(?i:unmarshal|decode)|^Manifest$|^rawManifest$|^FromViewJSON$|^FromIdentityJSON$`)

// decodeTriggers returns, sorted, the identifiers of the file at path that
// a form the guard flags spells: those triggerName matches, and the names
// of aliases, those of the aliases of a type that holds a Manifest the
// checked code declares. A decode into a holder declared elsewhere calls a
// decoder, and an embedding or a definition of Manifest names it, or an
// alias of it, or a type the checked code defines, whose own definition is
// judged.
func decodeTriggers(t *testing.T, path string, aliases map[string]bool) []string {
	t.Helper()
	f, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.SkipObjectResolution)
	require.NoError(t, err)
	seen := map[string]bool{}
	ast.Inspect(f, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok && (triggerName.MatchString(id.Name) || aliases[id.Name]) {
			seen[id.Name] = true
		}
		return true
	})
	return slices.Sorted(mapKeys(seen))
}

// customTags returns the build tags the //go:build lines of files name
// that aren't a platform's, a release's or the toolchain's own.
func customTags(t *testing.T, files []string) []string {
	t.Helper()
	platform := map[string]bool{"unix": true, "cgo": true, "gc": true, "gccgo": true, "ignore": true}
	for _, s := range []string{"aix", "android", "darwin", "dragonfly", "freebsd", "hurd", "illumos", "ios", "js",
		"linux", "nacl", "netbsd", "openbsd", "plan9", "solaris", "wasip1", "windows", "zos", "386", "amd64", "arm",
		"arm64", "loong64", "mips", "mipsle", "mips64", "mips64le", "ppc64", "ppc64le", "riscv64", "s390x", "wasm"} {
		platform[s] = true
	}
	tag := regexp.MustCompile(`[A-Za-z0-9_.]+`)
	seen := map[string]bool{}
	for _, path := range files {
		f, err := os.Open(path) // #nosec G304 -- a file of the repository
		require.NoError(t, err)
		s := bufio.NewScanner(f)
		for s.Scan() {
			line := strings.TrimSpace(s.Text())
			if strings.HasPrefix(line, "package ") {
				break
			}
			if expr, ok := strings.CutPrefix(line, "//go:build "); ok {
				for _, name := range tag.FindAllString(expr, -1) {
					if !platform[name] && !strings.HasPrefix(name, "go1.") && !strings.HasPrefix(name, "goexperiment.") {
						seen[name] = true
					}
				}
			}
		}
		require.NoError(t, f.Close())
	}
	return slices.Sorted(mapKeys(seen))
}

// listedPkg is a package as go list -json reports it.
type listedPkg struct {
	ImportPath string
	Dir        string
	GoFiles    []string
	CgoFiles   []string
	Export     string
	Standard   bool
	Deps       []string
	Module     *struct{ Path, Dir string }
	Error      *struct{ Err string }
}

// goFilesOf is the absolute path of each Go file p's build compiles.
func goFilesOf(p *listedPkg) []string {
	var files []string
	for _, name := range slices.Concat(p.GoFiles, p.CgoFiles) {
		files = append(files, filepath.Join(p.Dir, name))
	}
	return files
}

// goListExport runs go list -e -export -deps on patterns in the module at
// mod, under goos and tags, and returns what it lists by import path.
// Packages the build's constraints leave without files are dropped.
func goListExport(t *testing.T, mod, goos string, tags, patterns []string) map[string]*listedPkg {
	t.Helper()
	args := []string{"list", "-e", "-export", "-deps", "-json=ImportPath,Dir,GoFiles,CgoFiles,Export,Standard,Deps,Module,Error"}
	if len(tags) > 0 {
		args = append(args, "-tags="+strings.Join(tags, ","))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "go", append(args, patterns...)...) // #nosec G204 -- fixed args, the repository's patterns
	cmd.Dir = mod
	cmd.Env = append(os.Environ(), "GOOS="+goos)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	require.NoError(t, err, "go list in %s: %s", mod, stderr.String())
	pkgs := map[string]*listedPkg{}
	for dec := json.NewDecoder(bytes.NewReader(out)); ; {
		p := new(listedPkg)
		if err := dec.Decode(p); errors.Is(err, io.EOF) {
			break
		} else {
			require.NoError(t, err, "go list in %s", mod)
		}
		if p.Error != nil && strings.Contains(p.Error.Err, "build constraints exclude all Go files") {
			continue
		}
		pkgs[p.ImportPath] = p
	}
	return pkgs
}

// checkedPkg is a type-checked package.
type checkedPkg struct {
	path     string
	fset     *token.FileSet
	files    []*ast.File
	info     *types.Info
	manifest *types.Struct // Manifest's struct, nil when the package can't name it
}

// checkFiles parses files, and extra as files of the same package, and
// type-checks them as the package at path, importing its dependencies from
// the export data go list built, in pkgs.
func checkFiles(path string, files, extra []string, pkgs map[string]*listedPkg) (*checkedPkg, error) {
	fset := token.NewFileSet()
	var parsed []*ast.File
	for _, f := range slices.Concat(files, extra) {
		af, err := parser.ParseFile(fset, f, nil, parser.SkipObjectResolution)
		if err != nil {
			return nil, err
		}
		parsed = append(parsed, af)
	}
	imp := importer.ForCompiler(fset, "gc", func(importPath string) (io.ReadCloser, error) {
		dep := pkgs[importPath]
		if dep == nil || dep.Export == "" {
			return nil, fmt.Errorf("no export data for %s", importPath)
		}
		return os.Open(dep.Export)
	})
	var errs []error
	conf := types.Config{Importer: imp, FakeImportC: true, Error: func(err error) { errs = append(errs, err) }}
	info := &types.Info{
		Types:     map[ast.Expr]types.TypeAndValue{},
		Defs:      map[*ast.Ident]types.Object{},
		Uses:      map[*ast.Ident]types.Object{},
		Instances: map[*ast.Ident]types.Instance{},
	}
	pkg, _ := conf.Check(path, fset, parsed, info)
	if len(errs) > 0 {
		return nil, errors.Join(errs[:min(len(errs), 5)]...)
	}
	c := &checkedPkg{path: path, fset: fset, files: parsed, info: info}
	m := pkg
	if path != manifestPkg {
		m, _ = imp.Import(manifestPkg) // the one the package's own imports resolve to
	}
	if m != nil {
		if tn, ok := m.Scope().Lookup("Manifest").(*types.TypeName); ok {
			c.manifest, _ = tn.Type().Underlying().(*types.Struct)
		}
	}
	return c, nil
}

// isManifestNamed reports whether n is Manifest or rawManifest.
func isManifestNamed(n *types.Named) bool {
	o := n.Obj()
	return o.Pkg() != nil && o.Pkg().Path() == manifestPkg && (o.Name() == "Manifest" || o.Name() == "rawManifest")
}

// holdsManifest reports whether a value of type t is or holds a Manifest: it
// is Manifest, rawManifest or a type of Manifest's struct, or a pointer to,
// a slice, array or map of, or a struct with a field of, a type that holds
// one.
func (c *checkedPkg) holdsManifest(t types.Type, seen map[types.Type]bool) bool {
	switch t := types.Unalias(t).(type) {
	case *types.Named:
		if isManifestNamed(t) {
			return true
		}
		if seen[t] {
			return false
		}
		seen[t] = true
		return c.holdsManifest(t.Underlying(), seen)
	case *types.Pointer:
		return c.holdsManifest(t.Elem(), seen)
	case *types.Slice:
		return c.holdsManifest(t.Elem(), seen)
	case *types.Array:
		return c.holdsManifest(t.Elem(), seen)
	case *types.Map:
		return c.holdsManifest(t.Key(), seen) || c.holdsManifest(t.Elem(), seen)
	case *types.Struct:
		if c.manifest != nil && types.Identical(t, c.manifest) {
			return true
		}
		for i := range t.NumFields() {
			if c.holdsManifest(t.Field(i).Type(), seen) {
				return true
			}
		}
	}
	return false
}

// embedsManifest reports whether t, or what it points to, is Manifest or
// rawManifest, or a struct that embeds a type that embeds one.
func embedsManifest(t types.Type, seen map[types.Type]bool) bool {
	t = types.Unalias(t)
	if p, ok := t.(*types.Pointer); ok {
		t = types.Unalias(p.Elem())
	}
	if n, ok := t.(*types.Named); ok {
		if isManifestNamed(n) {
			return true
		}
		if seen[n] {
			return false
		}
		seen[n] = true
	}
	st, ok := t.Underlying().(*types.Struct)
	if !ok {
		return false
	}
	for i := range st.NumFields() {
		if f := st.Field(i); f.Embedded() && embedsManifest(f.Type(), seen) {
			return true
		}
	}
	return false
}

// isDecoderName reports whether name is a decoder's, as the guard takes
// one: it holds unmarshal or decode, in any case (#3251 delta review,
// 4(b): decodeGob was none).
func isDecoderName(name string) bool {
	lower := strings.ToLower(name)
	return strings.Contains(lower, "unmarshal") || strings.Contains(lower, "decode")
}

// callee is the function or method call calls, nil for a conversion, a
// builtin or a function value the guard can't name.
func (c *checkedPkg) callee(call *ast.CallExpr) types.Object {
	fun := ast.Unparen(call.Fun)
	switch f := fun.(type) {
	case *ast.IndexExpr:
		fun = f.X
	case *ast.IndexListExpr:
		fun = f.X
	}
	var obj types.Object
	switch f := ast.Unparen(fun).(type) {
	case *ast.Ident:
		obj = c.info.Uses[f]
	case *ast.SelectorExpr:
		obj = c.info.Uses[f.Sel]
	}
	switch obj.(type) {
	case *types.Func, *types.Var:
		return obj
	}
	return nil
}

// bypasses returns what the guard flags in c, as rel:line: what, rel
// relative to root.
func (c *checkedPkg) bypasses(root string) []string {
	if c.manifest == nil {
		return nil
	}
	self := c.path == manifestPkg
	var out []string
	flag := func(n ast.Node, format string, args ...any) {
		p := c.fset.Position(n.Pos())
		rel, err := filepath.Rel(root, p.Filename)
		if err != nil {
			rel = p.Filename
		}
		out = append(out, filepath.ToSlash(rel)+":"+strconv.Itoa(p.Line)+": "+fmt.Sprintf(format, args...))
	}
	for _, f := range c.files {
		for _, decl := range f.Decls {
			var allowed *ast.CallExpr // the one decode through rawManifest allowed in decl
			if fn, ok := decl.(*ast.FuncDecl); ok && self && fn.Recv == nil && decodeBodies[fn.Name.Name] {
				allowed = c.rawDecode(fn)
			}
			ast.Inspect(decl, func(n ast.Node) bool {
				if call, ok := n.(*ast.CallExpr); ok && allowed != nil && call == allowed {
					return false
				}
				switch n := n.(type) {
				case *ast.CallExpr:
					c.checkDecode(n, flag)
				case *ast.Ident:
					c.checkName(n, flag)
				case *ast.StructType:
					c.checkEmbedding(n, flag)
				case *ast.TypeSpec:
					c.checkDefinition(n, self, flag)
				}
				return true
			})
		}
	}
	return out
}

// rawDecode is the one call of fn, a function of decodeBodies, allowed to
// decode through rawManifest: its first json.Unmarshal(data,
// (*rawManifest)(&m)), of a variable into the conversion of a variable's
// address, nil when it makes none. Whatever else fn does is judged as any
// code is.
func (c *checkedPkg) rawDecode(fn *ast.FuncDecl) *ast.CallExpr {
	var found *ast.CallExpr
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if found != nil || !ok {
			return found == nil
		}
		if c.isRawDecode(call) {
			found = call
			return false
		}
		return true
	})
	return found
}

// isRawDecode reports whether call is json.Unmarshal(data,
// (*rawManifest)(&m)), data and m variables.
func (c *checkedPkg) isRawDecode(call *ast.CallExpr) bool {
	obj := c.callee(call)
	if obj == nil || obj.Pkg() == nil || obj.Pkg().Path() != "encoding/json" || obj.Name() != "Unmarshal" ||
		len(call.Args) != 2 {
		return false
	}
	if _, ok := ast.Unparen(call.Args[0]).(*ast.Ident); !ok {
		return false
	}
	conv, ok := ast.Unparen(call.Args[1]).(*ast.CallExpr)
	if !ok || len(conv.Args) != 1 {
		return false
	}
	addr, ok := ast.Unparen(conv.Args[0]).(*ast.UnaryExpr)
	if !ok || addr.Op != token.AND {
		return false
	}
	if _, ok := ast.Unparen(addr.X).(*ast.Ident); !ok {
		return false
	}
	tv := c.info.Types[conv.Fun]
	p, ok := types.Unalias(tv.Type).(*types.Pointer)
	if !tv.IsType() || !ok {
		return false
	}
	n, ok := types.Unalias(p.Elem()).(*types.Named)
	return ok && n.Obj().Name() == "rawManifest" && n.Obj().Pkg() != nil && n.Obj().Pkg().Path() == manifestPkg
}

// checkDecode flags call when it decodes into a value that holds a
// Manifest: it calls a decoder, and passes such a value as an argument of
// an interface type, the target a decoder fills by reflection, as
// json.Unmarshal's v any. A function that takes a *Manifest itself reads
// the manifest it is given, and a decode in it is judged where it is.
func (c *checkedPkg) checkDecode(call *ast.CallExpr, flag func(ast.Node, string, ...any)) {
	obj := c.callee(call)
	if obj == nil || !isDecoderName(obj.Name()) {
		return
	}
	sig, ok := types.Unalias(c.info.TypeOf(call.Fun)).Underlying().(*types.Signature)
	if !ok {
		return
	}
	for i, arg := range call.Args {
		if !types.IsInterface(paramType(sig, i)) {
			continue
		}
		if t := c.operandType(arg); t != nil && c.holdsManifest(t, map[types.Type]bool{}) {
			flag(call, "decodes into a %s, which holds a Manifest, with %s", types.TypeString(t, nil), obj.Name())
		}
	}
}

// operandType is the type of e, or, when e converts a value to an
// interface type, any(&m), of the value it converts (#3251 delta review,
// 4(a)): the interface has no static type that holds a Manifest.
func (c *checkedPkg) operandType(e ast.Expr) types.Type {
	for {
		call, ok := ast.Unparen(e).(*ast.CallExpr)
		if !ok || len(call.Args) != 1 {
			break
		}
		tv := c.info.Types[call.Fun]
		if !tv.IsType() || !types.IsInterface(tv.Type) {
			break
		}
		e = call.Args[0]
	}
	return c.info.TypeOf(e)
}

// paramType is the type of the parameter of sig the argument at i is
// passed to, a variadic one's element type.
func paramType(sig *types.Signature, i int) types.Type {
	params := sig.Params()
	switch n := params.Len(); {
	case n == 0:
		return nil
	case sig.Variadic() && i >= n-1:
		return params.At(n - 1).Type().(*types.Slice).Elem()
	case i < n:
		return params.At(i).Type()
	}
	return nil
}

// checkName flags id when it names rawManifest outside the one decode of
// each of decodeBodies (rawDecode), a restricted entry point outside
// viewReaders, or a decoder instantiated with a type that holds a Manifest.
func (c *checkedPkg) checkName(id *ast.Ident, flag func(ast.Node, string, ...any)) {
	obj := c.info.Uses[id]
	if obj == nil || obj.Pkg() == nil {
		return
	}
	if inst, ok := c.info.Instances[id]; ok && isDecoderName(obj.Name()) {
		for i := range inst.TypeArgs.Len() {
			if ta := inst.TypeArgs.At(i); c.holdsManifest(ta, map[types.Type]bool{}) {
				flag(id, "instantiates %s with %s, which holds a Manifest", obj.Name(), types.TypeString(ta, nil))
			}
		}
	}
	if obj.Pkg().Path() != manifestPkg {
		return
	}
	switch o := obj.(type) {
	case *types.TypeName:
		if o.Name() == "rawManifest" {
			flag(id, "names rawManifest, which decodes a manifest without its checks, outside the one decode of %s",
				strings.Join(slices.Sorted(mapKeys(decodeBodies)), " and "))
		}
	case *types.Func:
		if restrictedReads[o.Name()] && o.Parent() == o.Pkg().Scope() && !viewReaders[c.path] {
			flag(id, "uses manifest.%s outside pkg/manifestcache", o.Name())
		}
	}
}

// checkEmbedding flags each field of st that embeds a Manifest.
func (c *checkedPkg) checkEmbedding(st *ast.StructType, flag func(ast.Node, string, ...any)) {
	for _, field := range st.Fields.List {
		if len(field.Names) > 0 {
			continue
		}
		if t := c.info.TypeOf(field.Type); t != nil && embedsManifest(t, map[types.Type]bool{}) {
			flag(field, "embeds %s, which promotes Manifest's UnmarshalJSON over the struct's own fields",
				types.TypeString(t, nil))
		}
	}
}

// checkDefinition flags ts when it defines a type of Manifest's struct,
// which has none of Manifest's methods, UnmarshalJSON among them; in
// pkg/manifest (self), Manifest and rawManifest are.
func (c *checkedPkg) checkDefinition(ts *ast.TypeSpec, self bool, flag func(ast.Node, string, ...any)) {
	if ts.Assign.IsValid() || (self && (ts.Name.Name == "Manifest" || ts.Name.Name == "rawManifest")) {
		return
	}
	obj := c.info.Defs[ts.Name]
	if obj == nil {
		return
	}
	if st, ok := obj.Type().Underlying().(*types.Struct); ok && types.Identical(st, c.manifest) {
		flag(ts, "defines %s as Manifest's struct, which drops its UnmarshalJSON", ts.Name.Name)
	}
}

// addAliases adds to aliases the name of each alias c declares of a type
// that holds a Manifest: a file no checked build reads that spells one may
// define or embed it (decodeTriggers).
func (c *checkedPkg) addAliases(aliases map[string]bool) {
	for _, obj := range c.info.Defs {
		if tn, ok := obj.(*types.TypeName); ok && tn.IsAlias() && c.holdsManifest(tn.Type(), map[types.Type]bool{}) {
			aliases[tn.Name()] = true
		}
	}
}

// mapKeys is the keys of m.
func mapKeys[K comparable, V any](m map[K]V) func(yield func(K) bool) {
	return func(yield func(K) bool) {
		for k := range m {
			if !yield(k) {
				return
			}
		}
	}
}

// moduleRoot3168 is the directory of the go.mod above the test's, with
// symbolic links resolved, as go list reports paths.
func moduleRoot3168(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	require.NoError(t, err)
	dir, err = filepath.EvalSymlinks(dir)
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
