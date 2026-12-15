package shellarg

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/scttfrdmn/cargoship/internal/testutil"
)

func init() { testutil.ServeShellWords() }

// trickyArgs are the values a printed command quotes that a shell acts on:
// spaces, quotes (typographic ones too), the characters cmd.exe acts on
// (%, ^, &), those POSIX shells and PowerShell act on, non-ASCII, a
// leading "=" (zsh) or "-", and Windows paths.
var trickyArgs = []string{
	"genomics-2026", "s3://bucket/my prefix/", "two words", "it's", "it’s", "‘a’ ‚b‛", "100%", "%PATH%",
	"a^b", "a&b", "café/日本", "$HOME", "$(id)", "`id`", "a;rm -rf /", "a|b", "<x>", "a,b", "@x", "#x", "(x)",
	"x[1]", "{x}", "~", "*", "?", "!x", "=ls", "-x", "-a.b", "–x", `C:\Users\me\data`, `C:\Program Files\x`,
	`C:\Users\O'Brien\cache [1]\ab12.lastscan`,
}

// TestQuote_ReadsBackThroughTheShell (#2046): each value, quoted by Quote
// and passed through each shell a command CargoShip prints on this
// platform is pasted into, reaches the command as one argument, as it was:
// sh, bash and zsh on Unix, and PowerShell 7 and Windows PowerShell on
// Windows. Before, Quote wrote POSIX quoting on Windows too, which
// PowerShell reads as other words, or as a quote left open, for a value
// with an apostrophe or a typographic quote in it.
func TestQuote_ReadsBackThroughTheShell(t *testing.T) {
	for _, sh := range testutil.Shells(t) {
		t.Run(filepath.Base(sh), func(t *testing.T) {
			readsBack(t, sh, Quote, argsFor(sh))
		})
	}
}

// argsFor is trickyArgs, with those shell reads back as they were but
// Windows PowerShell 5.1 doesn't, for shell. 5.1 passes a program the
// command line it builds by wrapping an argument with a space in double
// quotes, without escaping those inside it or a backslash before the
// closing one, and leaves out an empty argument. A Windows path can't hold
// a double quote, and none Quote is given is empty or ends with a
// backslash.
func argsFor(shell string) []string {
	args := trickyArgs
	if strings.TrimSuffix(strings.ToLower(filepath.Base(shell)), ".exe") != "powershell" {
		args = append(args[:len(args):len(args)], "", `a"b`, `C:\a b\`)
	}
	return args
}

// readsBack checks that args, each quoted by quote and all on one command
// line, reach the command through shell as they were.
func readsBack(t *testing.T, shell string, quote func(string) string, args []string) {
	t.Helper()
	quoted := make([]string, len(args))
	for i, a := range args {
		quoted[i] = quote(a)
	}
	got := testutil.ShellWords(t, shell, strings.Join(quoted, " "))
	if len(got) != len(args) {
		t.Fatalf("%s read %d words, not %d: %q from %s", shell, len(got), len(args), got, strings.Join(quoted, " "))
	}
	for i, a := range args {
		if got[i] != a {
			t.Errorf("%s read %s as %q, not %q", shell, quoted[i], got[i], a)
		}
	}
}
