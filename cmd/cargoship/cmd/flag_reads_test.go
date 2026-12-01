package cmd

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// unreadFlagAllowlist names flags known to be registered and never read, keyed
// "<file> --<flag>", each with the reason it isn't fixed yet. An entry is a flag
// that silently does nothing, so keep the list short and tracked.
var unreadFlagAllowlist = map[string]string{}

// flagConstructors are the pflag methods that register a flag by name and return
// its value pointer (Bool("x", ...)), as opposed to binding a variable (BoolVar).
var flagConstructors = map[string]bool{
	"Bool": true, "BoolP": true, "String": true, "StringP": true, "Int": true, "IntP": true,
	"Int64": true, "Int64P": true, "Float64": true, "Float64P": true, "Duration": true, "DurationP": true,
	"StringSlice": true, "StringSliceP": true, "StringArray": true, "StringArrayP": true,
	"IntSlice": true, "IntSliceP": true, "Uint": true, "UintP": true, "Uint64": true, "Uint64P": true,
	"Count": true, "CountP": true, "StringToString": true, "StringToStringP": true,
}

// declObj identifies a declared identifier. The parser's syntactic object
// resolution is deprecated in favour of go/types, but type-checking this package
// would mean type-checking its dependencies from source in a unit test; for a
// variable bound with &v in the same package, the syntactic resolution is exact.
//
//lint:ignore SA1019 see above
type declObj = *ast.Object //nolint:staticcheck // see above

// flagReg is one flag registration found in the sources.
type flagReg struct {
	obj        declObj // the bound variable, for a *Var registration
	flag       string
	persistent bool
	file       string
	pos        token.Position
}

// TestEveryBoundFlagIsRead fails when a flag is registered and never read (#1044),
// the "accepted, validated, then silently ignored" shape: upload's --bucket was
// shadowed by the destination's bucket, and --interactive and --disable-staging
// were accepted and did nothing.
//
// It parses this package's sources. A flag bound to a variable (BoolVar(&v, ...))
// counts as read when v is used anywhere besides its declaration and the binding
// call, or when its name is read as below. A flag registered by name
// (Bool("x", ...)) counts as read when its file passes "x" to a Get*, Changed or
// Lookup call; a persistent flag may be read in any file. A deprecated flag
// (MarkDeprecated) counts too: cobra tells whoever passes it that it does nothing.
func TestEveryBoundFlagIsRead(t *testing.T) {
	fset := token.NewFileSet()
	paths, err := filepath.Glob("*.go")
	require.NoError(t, err)

	var regs []flagReg
	uses := map[declObj]int{}
	readsInFile := map[string]map[string]bool{} // file -> flag names read there
	readAnywhere := map[string]bool{}
	for _, p := range paths {
		if strings.HasSuffix(p, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, p, nil, 0)
		require.NoError(t, err)
		file := strings.TrimSuffix(filepath.Base(p), ".go")
		readsInFile[file] = map[string]bool{}
		ast.Inspect(f, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.Ident:
				if x.Obj != nil {
					uses[x.Obj]++
				}
			case *ast.CallExpr:
				sel, ok := x.Fun.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				method := sel.Sel.Name
				if strings.HasPrefix(method, "Get") || method == "Changed" || method == "Lookup" || method == "MarkDeprecated" {
					if s := stringArg(x, 0); s != "" {
						readsInFile[file][s] = true
						readAnywhere[s] = true
					}
				}
				persistent, ok := flagSet(sel.X)
				if !ok {
					return true
				}
				switch {
				case strings.HasSuffix(method, "Var") || strings.HasSuffix(method, "VarP"):
					if u, ok := x.Args[0].(*ast.UnaryExpr); ok && u.Op == token.AND {
						if id, ok := u.X.(*ast.Ident); ok && id.Obj != nil {
							regs = append(regs, flagReg{id.Obj, stringArg(x, 1), persistent, file, fset.Position(x.Pos())})
						}
					}
				case flagConstructors[method]:
					regs = append(regs, flagReg{nil, stringArg(x, 0), persistent, file, fset.Position(x.Pos())})
				}
			}
			return true
		})
	}

	var bound, named int
	var unread []string
	stillUnread := map[string]bool{}
	for _, r := range regs {
		if r.obj != nil {
			bound++
		} else {
			named++
		}
		// For a bound variable, one use is its declaration and one the &v.
		if r.obj != nil && uses[r.obj] > 2 {
			continue
		}
		if readsInFile[r.file][r.flag] || (r.persistent && readAnywhere[r.flag]) {
			continue
		}
		if _, ok := unreadFlagAllowlist[r.file+" --"+r.flag]; ok {
			stillUnread[r.file+" --"+r.flag] = true
			continue
		}
		unread = append(unread, r.pos.String()+": --"+r.flag)
	}
	sort.Strings(unread)
	for _, u := range unread {
		t.Errorf("flag is registered but never read: %s", u)
	}
	// #1173: an entry for a flag that is now read hides nothing but would hide
	// a regression; drop it.
	for entry := range unreadFlagAllowlist {
		if !stillUnread[entry] {
			t.Errorf("unreadFlagAllowlist names %q, which is read (or gone): remove the entry", entry)
		}
	}
	require.Positive(t, bound, "the scan found no bound flags; its rules no longer match the sources")
	require.Positive(t, named, "the scan found no named flags; its rules no longer match the sources")
}

// stringArg returns call's i'th argument when it is a string literal.
func stringArg(call *ast.CallExpr, i int) string {
	if len(call.Args) <= i {
		return ""
	}
	if bl, ok := call.Args[i].(*ast.BasicLit); ok && bl.Kind == token.STRING {
		s, _ := strconv.Unquote(bl.Value)
		return s
	}
	return ""
}

// flagSet reports whether e is a cobra flag-set expression (x.Flags(),
// x.PersistentFlags() or x.LocalFlags()) and whether it is the persistent one.
func flagSet(e ast.Expr) (persistent, ok bool) {
	call, isCall := e.(*ast.CallExpr)
	if !isCall {
		return false, false
	}
	sel, isSel := call.Fun.(*ast.SelectorExpr)
	if !isSel {
		return false, false
	}
	switch sel.Sel.Name {
	case "PersistentFlags":
		return true, true
	case "Flags", "LocalFlags":
		return false, true
	}
	return false, false
}
