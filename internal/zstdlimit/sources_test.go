package zstdlimit

import (
	"fmt"
	"go/ast"
	"go/constant"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// zstdPath is the zstd package whose decoders and encoders the guard checks.
const zstdPath = "github.com/klauspost/compress/zstd"

// decoderMakers are the zstd package's functions that make a decoder.
var decoderMakers = map[string]bool{"NewReader": true, "ZipDecompressor": true}

// repoRoot is the root of the repository, two directories up from here.
func repoRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Fatalf("no go.mod at %s: %v", root, err)
	}
	return root
}

// sourceFiles calls fn with the path, relative to the root, of each non-test
// Go file of the repository, the nested example modules included, but this
// package's own. Directories whose name starts with "." (.git, .claude and
// the worktrees under it), vendor and testdata are not read.
func sourceFiles(t *testing.T, fn func(path, rel string)) {
	t.Helper()
	root := repoRoot(t)
	self, err := filepath.Abs(".")
	if err != nil {
		t.Fatal(err)
	}
	err = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			name := d.Name()
			if p != root && (strings.HasPrefix(name, ".") || name == "vendor" || name == "testdata" || name == "node_modules") {
				return filepath.SkipDir
			}
			if p == self {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasSuffix(p, ".go") && !strings.HasSuffix(p, "_test.go") {
			rel, _ := filepath.Rel(root, p)
			fn(p, filepath.ToSlash(rel))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// zstdName is the name file imports the zstd package under: "zstd", an
// alias, "." or "_", or "" when it doesn't import it.
func zstdName(file *ast.File) string {
	for _, imp := range file.Imports {
		if p, err := strconv.Unquote(imp.Path.Value); err != nil || p != zstdPath {
			continue
		}
		if imp.Name != nil {
			return imp.Name.Name
		}
		return "zstd"
	}
	return ""
}

// atMostChunkWindow reports whether e is a constant expression, of literals
// alone, of at most ChunkWindow. A named constant isn't followed, so it
// isn't one.
func atMostChunkWindow(fset *token.FileSet, e ast.Expr) bool {
	tv, err := types.Eval(fset, nil, token.NoPos, types.ExprString(e))
	if err != nil || tv.Value == nil || tv.Value.Kind() != constant.Int {
		return false
	}
	return constant.Compare(tv.Value, token.LEQ, constant.MakeInt64(ChunkWindow))
}

// zstdFindings are the uses in file of the zstd package that the guard
// refuses, each with its position (#2303):
//   - a decoder made outside this package (NewReader, ZipDecompressor,
//     called or taken as a value) that isn't given WithDecoderMaxWindow in
//     its own argument list, with a constant of at most ChunkWindow. A bound
//     in an options slice, or a variable, isn't seen, so it is refused;
//   - WithDecoderMaxWindow with anything but such a constant, anywhere: it
//     would raise the bound zstdlimit sets, given to NewReader as an option;
//   - WithWindowSize, an encoder's window, with anything but such a
//     constant: a writer that declared more would write chunks that the
//     restore refuses;
//   - a dot import of the package, whose names the guard can't tell apart.
//
// It reads the syntax of each file, so the package's import name, an alias
// included, and calls split over lines are followed. It can't see a decoder
// made through reflection, through another zstd package, or in generated
// code that isn't in the tree.
func zstdFindings(fset *token.FileSet, file *ast.File) []string {
	name := zstdName(file)
	switch name {
	case "", "_":
		return nil
	case ".":
		return []string{fmt.Sprintf("%s: dot-imports %s, which the guard can't follow", fset.Position(file.Pos()), zstdPath)}
	}
	var found []string
	note := func(n ast.Node, format string, a ...any) {
		found = append(found, fmt.Sprintf("%s: %s", fset.Position(n.Pos()), fmt.Sprintf(format, a...)))
	}
	// of returns the zstd function e names, or "".
	of := func(e ast.Expr) string {
		sel, ok := e.(*ast.SelectorExpr)
		if !ok {
			return ""
		}
		if id, ok := sel.X.(*ast.Ident); ok && id.Name == name {
			return sel.Sel.Name
		}
		return ""
	}
	bounded := map[ast.Expr]bool{} // decoder makers called with a bound
	ast.Inspect(file, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.CallExpr:
			switch fn := of(n.Fun); {
			case decoderMakers[fn]:
				for _, arg := range n.Args {
					if call, ok := arg.(*ast.CallExpr); ok && of(call.Fun) == "WithDecoderMaxWindow" && len(call.Args) == 1 {
						bounded[n.Fun] = true
					}
				}
			case fn == "WithDecoderMaxWindow" || fn == "WithWindowSize":
				if len(n.Args) != 1 || !atMostChunkWindow(fset, n.Args[0]) {
					note(n, "%s.%s with a window that isn't a constant of at most %d bytes; use zstdlimit", name, fn, ChunkWindow)
				}
			}
		case *ast.SelectorExpr:
			if fn := of(n); decoderMakers[fn] && !bounded[n] {
				note(n, "%s.%s makes a zstd decoder with no window bound in its own call; use zstdlimit.NewReader", name, fn)
			}
		}
		return true
	})
	return found
}

// TestSources_EveryZstdDecoderIsBounded pins #2303: klauspost/compress's
// decoder accepts a 512 MiB window by default and sizes its buffer to the
// window a frame declares, so a crafted or corrupt frame of 10 bytes made a
// decoder allocate 512 MiB. Every decoder is opened through this package
// (NewReader, NewForeignReader), which bounds it; the example modules,
// which can't import an internal package, give the bound in the call. No
// code raises the bound, and no writer declares a window above ChunkWindow
// (zstdFindings).
func TestSources_EveryZstdDecoderIsBounded(t *testing.T) {
	fset := token.NewFileSet()
	sourceFiles(t, func(path, rel string) {
		file, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Errorf("%s: %v", rel, err)
			return
		}
		for _, f := range zstdFindings(fset, file) {
			t.Errorf("%s", strings.Replace(f, path, rel, 1))
		}
	})
}

// TestZstdFindings shows what the guard refuses and what it lets through.
func TestZstdFindings(t *testing.T) {
	for _, tc := range []struct {
		name string
		src  string
		want int
	}{
		{"the default decoder", `d, _ := zstd.NewReader(r)`, 1},
		{"an aliased import", `d, _ := kz.NewReader(r)`, 1},
		{"a call over lines", "d, _ := zstd.NewReader(\n\t\tr,\n\t\tzstd.WithDecoderConcurrency(1),\n\t)", 1},
		{"a bound in an options slice", `d, _ := zstd.NewReader(r, opts...)`, 1},
		{"a huge bound", `d, _ := zstd.NewReader(r, zstd.WithDecoderMaxWindow(1<<30))`, 1},
		{"a bound in a variable", `d, _ := zstd.NewReader(r, zstd.WithDecoderMaxWindow(n))`, 1},
		{"the decoder maker as a value", `f := zstd.NewReader; _ = f`, 1},
		{"a zip decompressor", `_ = zstd.ZipDecompressor()`, 1},
		{"zstdlimit's bound raised", `d, _ := zstdlimit.NewReader(r, zstd.WithDecoderMaxWindow(64<<20))`, 1},
		{"a writer's window raised", `e, _ := zstd.NewWriter(w, zstd.WithWindowSize(32<<20))`, 1},
		{"a bound in the call", "d, _ := zstd.NewReader(\n\t\tr,\n\t\tzstd.WithDecoderMaxWindow(8<<20),\n\t)", 0},
		{"a smaller writer window", `e, _ := zstd.NewWriter(w, zstd.WithWindowSize(1<<20))`, 0},
		{"through zstdlimit", `d, _ := zstdlimit.NewReader(r, zstd.WithDecoderConcurrency(1))`, 0},
		{"another package's NewReader", `d := bytes.NewReader(b); _ = d`, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			imp := `zstd "github.com/klauspost/compress/zstd"`
			if strings.Contains(tc.src, "kz.") {
				imp = `kz "github.com/klauspost/compress/zstd"`
			}
			src := "package p\n\nimport (\n\t\"bytes\"\n\t" + imp + "\n)\n\nfunc f() {\n\t" + tc.src + "\n}\n"
			fset := token.NewFileSet()
			file, err := parser.ParseFile(fset, "p.go", src, parser.SkipObjectResolution)
			if err != nil {
				t.Fatalf("%v\n%s", err, src)
			}
			got := zstdFindings(fset, file)
			if len(got) != tc.want {
				t.Errorf("%d finding(s), want %d: %q\n%s", len(got), tc.want, got, src)
			}
		})
	}
	t.Run("a dot import", func(t *testing.T) {
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, "p.go", "package p\n\nimport . \"github.com/klauspost/compress/zstd\"\n\nvar _ = NewReader\n", 0)
		if err != nil {
			t.Fatal(err)
		}
		if got := zstdFindings(fset, file); len(got) != 1 {
			t.Errorf("%q, want one finding", got)
		}
	})
}
