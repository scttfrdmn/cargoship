package shellarg

import (
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/scttfrdmn/cargoship/internal/testutil"
)

func init() { testutil.ServeShellWords() }

// trickyArgs are the values a printed command quotes that a shell acts on:
// spaces, quotes (typographic ones too), the characters cmd.exe acts on
// (%, ^, &), those POSIX shells and PowerShell act on, non-ASCII, a
// leading "=" (zsh) or "-", and Windows paths. A value a shell would run
// as a command runs a harmless one, which ShellWords reports: it makes a
// file in the shell's directory.
var trickyArgs = []string{
	"genomics-2026", "s3://bucket/my prefix/", "two words", "it's", "it’s", "‘a’ ‚b‛", "100%", "%PATH%",
	"a^b", "a&b", "café/日本", "$HOME", "$(touch injected)", "`touch injected`", "a;touch injected", "a|b", "<x>",
	"a,b", "@x", "#x", "(x)", "x[1]", "{x}", "~", "~/x", "*", "?", "!x", "=ls", "-x", "--cost-alert", "-a.b", "-a:b", "–x",
	`C:\Users\me\data`, `C:\Program Files\x`, `C:\Users\O'Brien\cache [1]\ab12.lastscan`, `D:\`, `C:\x\`,
}

// TestQuote_ReadsBackThroughTheShell (#2046): each value, quoted for each
// shell a command CargoShip prints is pasted into, reaches the command
// through that shell as one argument, as it was: sh, bash and zsh with
// POSIX's quoting, and PowerShell 7 and Windows PowerShell with
// PowerShell's, on any platform it is on (pwsh runs on Unix too). Before,
// Quote wrote POSIX quoting on Windows too, which PowerShell reads as other
// words, or as a quote left open, for a value with an apostrophe or a
// typographic quote in it.
func TestQuote_ReadsBackThroughTheShell(t *testing.T) {
	shells := testutil.Shells(t)
	if runtime.GOOS != "windows" {
		shells = append(shells, testutil.PowerShells()...)
	}
	for _, sh := range shells {
		t.Run(filepath.Base(sh), func(t *testing.T) {
			quote := POSIX
			if testutil.IsPowerShell(sh) {
				quote = PowerShell
			}
			readsBack(t, sh, quote, argsFor(sh))
		})
	}
}

// TestPowerShell_AShareRootReadsBack (#2046 review): a path with a space
// that ends in a backslash, as a share root does, reaches the program
// Windows PowerShell 5.1 runs as it was, where 5.1 took the backslash for
// an escape of the closing double quote it wraps the word in. PowerShell 7
// passes the word as it is written, with each trailing backslash twice:
// the same directory.
func TestPowerShell_AShareRootReadsBack(t *testing.T) {
	shells := testutil.PowerShells()
	if len(shells) == 0 {
		t.Skip("no PowerShell on PATH")
	}
	for _, sh := range shells {
		t.Run(filepath.Base(sh), func(t *testing.T) {
			args := []string{`\\host\my share\`, `C:\a b\`, "a\tb\\\\"}
			words := testutil.ShellWords(t, sh, PowerShell(args[0])+" "+PowerShell(args[1])+" "+PowerShell(args[2]))
			if len(words) != len(args) {
				t.Fatalf("%s read %d words, not %d: %q", sh, len(words), len(args), words)
			}
			for i, a := range args {
				want := a
				if !testutil.IsWindowsPowerShell(sh) {
					want += a[len(strings.TrimRight(a, `\`)):]
				}
				if words[i] != want {
					t.Errorf("%s read %s as %q, not %q", sh, PowerShell(a), words[i], want)
				}
			}
		})
	}
}

// argsFor is trickyArgs, with those shell reads back as they were but
// Windows PowerShell 5.1 doesn't, for shell. 5.1 passes a program the
// command line it builds by wrapping an argument with a space in double
// quotes, without escaping those inside it, and leaves out an empty
// argument. A Windows path can't hold a double quote, no remedy names an
// empty value, and one with a space that ends in a backslash is
// TestPowerShell_AShareRootReadsBack's.
func argsFor(shell string) []string {
	args := trickyArgs
	if !testutil.IsWindowsPowerShell(shell) {
		args = append(args[:len(args):len(args)], "", `a"b`)
	}
	if !testutil.IsPowerShell(shell) {
		args = append(args[:len(args):len(args)], `C:\a b\`)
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
