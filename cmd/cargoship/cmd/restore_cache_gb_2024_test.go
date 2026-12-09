package cmd

import (
	"go/ast"
	"go/parser"
	"go/token"
	"math"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestCacheGB_RefusedWhereItHasNoEffectSaysSo pins #2024's first note from
// the #2021 review. Where --cache-gb is deprecated (#2008), its refusal of a
// bad value said "--cache-gb must be 0 (the default, 10 GB) or more": a size
// for a cache the command no longer keeps. It now says the flag has no effect
// there, and to omit it. A bad value is still a usage error before any S3
// request, as v0.51.1 made it. Shell, whose cache the flag sizes, keeps its
// message.
func TestCacheGB_RefusedWhereItHasNoEffectSaysSo(t *testing.T) {
	over := strconv.FormatInt(math.MaxInt64>>30+1, 10)
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"restore -1", []string{"restore", restoreFlagUpload, "SRC", "--all", "--cache-gb", "-1"},
			"--cache-gb has no effect on cargoship restore, which keeps no chunk cache (#2008); omit the flag (got -1, and a value given must still be 0 or more)"},
		{"browse -1", []string{"browse", restoreFlagUpload, "SRC", "--cache-gb", "-1"},
			"--cache-gb has no effect on cargoship browse, which keeps no chunk cache (#2008); omit the flag (got -1, and a value given must still be 0 or more)"},
		{"restore jobs download -1", []string{"restore", "jobs", "download", "job1", "--cache-gb", "-1"},
			"--cache-gb has no effect on cargoship restore jobs download, which keeps no chunk cache (#2008); omit the flag (got -1, and a value given must still be 0 or more)"},
		{"restore past the maximum", []string{"restore", restoreFlagUpload, "SRC", "--all", "--cache-gb", over},
			"--cache-gb has no effect on cargoship restore, which keeps no chunk cache (#2008); omit the flag (got " + over + ", and a value given must still be 8589934591 or less)"},
		{"shell -1", []string{"shell", restoreFlagUpload, "--cache-gb", "-1"},
			"--cache-gb must be 0 (the default, 10 GB) or more, got -1"},
		{"shell past the maximum", []string{"shell", restoreFlagUpload, "--cache-gb", over},
			"--cache-gb must be 8589934591 or less (the most GB whose bytes fit in 64 bits), got " + over},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reqs, err := runRestoreFlagCmd(t, tc.args...)
			require.Error(t, err, "%v was accepted", tc.args)
			assert.Equal(t, ExitUsage, ExitCode(err), "%v: %v", tc.args, err)
			assert.Contains(t, err.Error(), tc.want)
			assert.Empty(t, reqs, "refused before any S3 request")
		})
	}
}

// TestExtractorsAreMadeOnlyByTheirHelpers pins #2024's second note, the
// #2021 review's surviving mutant M14. A command whose restore is one call
// keeps no chunk cache (#2008), and that rests on one line at each of its
// four call sites. No behaviour test sees it, because within one call a
// cache changes memory, not the number of GETs. So this test reads the
// package's sources:
//   - only oneCallExtractor and shellExtractor name
//     manifest.NewSelectiveExtractor;
//   - only shell.go names shellExtractor, which keeps a cache;
//   - restore, browse, download and restore jobs download each name
//     oneCallExtractor.
//
// A one-call command that makes its own extractor, or takes shell's, fails
// here.
func TestExtractorsAreMadeOnlyByTheirHelpers(t *testing.T) {
	const manifestPkg = "github.com/scttfrdmn/cargoship/pkg/manifest"
	fset := token.NewFileSet()
	paths, err := filepath.Glob("*.go")
	require.NoError(t, err)
	var makers, shellTakers []string
	oneCallTakers := map[string]bool{}
	for _, p := range paths {
		if strings.HasSuffix(p, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, p, nil, 0)
		require.NoError(t, err)
		pkg := "" // pkg/manifest's name in f, if f imports it
		for _, im := range f.Imports {
			if path, _ := strconv.Unquote(im.Path.Value); path == manifestPkg {
				pkg = "manifest"
				if im.Name != nil {
					pkg = im.Name.Name
				}
			}
		}
		require.NotEqual(t, ".", pkg, "%s dot-imports pkg/manifest, which this test can't read through", p)
		for _, d := range f.Decls {
			in, decl := "", (*ast.Ident)(nil)
			if fn, ok := d.(*ast.FuncDecl); ok {
				in, decl = fn.Name.Name, fn.Name
			}
			ast.Inspect(d, func(n ast.Node) bool {
				switch x := n.(type) {
				case *ast.SelectorExpr:
					if id, ok := x.X.(*ast.Ident); ok && pkg != "" && id.Name == pkg && x.Sel.Name == "NewSelectiveExtractor" {
						makers = append(makers, p+": "+in)
					}
				case *ast.Ident:
					if x == decl {
						break
					}
					switch {
					case x.Name == "shellExtractor" && p != "shell.go":
						shellTakers = append(shellTakers, fset.Position(x.Pos()).String())
					case x.Name == "oneCallExtractor":
						oneCallTakers[p] = true
					}
				}
				return true
			})
		}
	}
	sort.Strings(makers)
	assert.Equal(t, []string{"restore.go: oneCallExtractor", "shell.go: shellExtractor"}, makers,
		"only the two helpers make an extractor")
	assert.Empty(t, shellTakers, "only shell takes shell's cached extractor")
	for _, p := range []string{"restore.go", "browse.go", "download.go", "restore_jobs.go"} {
		assert.True(t, oneCallTakers[p], "%s doesn't take oneCallExtractor", p)
	}
}
