package cmd

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/termsafe"
	"github.com/scttfrdmn/cargoship/pkg/migration"
)

// TestOwnEscapes_AreWrittenRaw pins #2815's second change for the CLI's own
// escapes. A terminal-safe writer escapes every ESC and \r, the CLI's own
// too, so a print that holds a header's bold (makeHeader), a style's colors
// (styled, makeGradientText, a lipgloss Render) or a literal \r or ESC is
// written to rawStdout or another termsafe.Raw. Printed through the filter,
// it would show on a terminal as text, \x1b[1m, where it was bold. A test's
// stdout is no terminal, so makeHeader isn't bold here, and only the source
// can show it: each such print in this package is checked.
func TestOwnEscapes_AreWrittenRaw(t *testing.T) {
	files, err := filepath.Glob("*.go")
	require.NoError(t, err)
	checked := 0
	for _, path := range files {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, path, nil, 0)
		require.NoError(t, err, path)
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok || !isPrint(call) || !holdsOwnEscape(call) {
				return true
			}
			checked++
			assert.True(t, toRaw(call), "%s: a print that holds the CLI's own escapes isn't written raw", fset.Position(call.Pos()))
			return true
		})
	}
	assert.Greater(t, checked, 50, "the check found next to no prints that hold the CLI's own escapes")
}

// isPrint reports whether call is fmt.Fprint*, or termsafe.Print*.
func isPrint(call *ast.CallExpr) bool {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	pkg, ok := sel.X.(*ast.Ident)
	if !ok {
		return false
	}
	switch pkg.Name {
	case "fmt":
		return strings.HasPrefix(sel.Sel.Name, "Fprint")
	case "termsafe":
		return strings.HasPrefix(sel.Sel.Name, "Print")
	}
	return false
}

// holdsOwnEscape reports whether an argument of call holds the CLI's own
// escapes: a header, a style, or a literal \r or ESC.
func holdsOwnEscape(call *ast.CallExpr) bool {
	found := false
	for _, arg := range call.Args {
		ast.Inspect(arg, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.CallExpr:
				switch fun := n.Fun.(type) {
				case *ast.Ident:
					found = found || fun.Name == "makeHeader" || fun.Name == "styled" || fun.Name == "makeGradientText"
				case *ast.SelectorExpr:
					found = found || fun.Sel.Name == "Render" ||
						strings.HasSuffix(fun.Sel.Name, "Chart") // pkg/aws/cost's colored charts
				}
			case *ast.BasicLit:
				if n.Kind == token.STRING {
					s, err := strconv.Unquote(n.Value)
					found = found || err == nil && strings.ContainsAny(s, "\r\x1b")
				}
			}
			return !found
		})
	}
	return found
}

// toRaw reports whether call writes to rawStdout(), termsafe.Raw(...), or a
// writer named raw that one of those returned.
func toRaw(call *ast.CallExpr) bool {
	if len(call.Args) == 0 {
		return false
	}
	switch w := call.Args[0].(type) {
	case *ast.Ident:
		return w.Name == "raw"
	case *ast.CallExpr:
		switch fun := w.Fun.(type) {
		case *ast.Ident:
			return fun.Name == "rawStdout"
		case *ast.SelectorExpr:
			pkg, ok := fun.X.(*ast.Ident)
			return ok && pkg.Name == "termsafe" && fun.Sel.Name == "Raw"
		}
	}
	return false
}

// TestDisplayProgress_RedrawsItsLineOnAFilteredTerminal pins migrate's
// progress line: its \r reaches the terminal as it is, to redraw the line,
// and the migrator's message, which names the archive's files, is escaped.
func TestDisplayProgress_RedrawsItsLineOnAFilteredTerminal(t *testing.T) {
	r, w, err := os.Pipe()
	require.NoError(t, err)
	drained := drainPipe(r)
	orig := os.Stdout
	os.Stdout = w
	func() {
		defer func() { os.Stdout = orig }()
		defer termsafe.Filter(w)()
		displayProgress(migration.ProgressUpdate{Phase: migration.PhaseValidation, Message: "x\x1b[2Jy"})
	}()
	require.NoError(t, w.Close())
	got := <-drained
	assert.True(t, strings.HasPrefix(got, "\r\U0001F50D "), "the \\r is written as it is: %q", got)
	assert.Contains(t, got, `x\x1b[2Jy`, "the message is escaped")
	assert.NotContains(t, got, "\x1b", "no ESC of the message's reaches the terminal")
}
