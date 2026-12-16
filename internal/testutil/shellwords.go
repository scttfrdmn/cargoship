package testutil

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"unicode/utf16"
)

// The environment ShellWords runs a shell in: shellWordsEnv has the test
// binary print its arguments (ServeShellWords), and shellWordsExeEnv names
// the binary, so the command line names it without quoting it.
const (
	shellWordsEnv    = "CARGOSHIP_TEST_SHELL_WORDS"
	shellWordsExeEnv = "CARGOSHIP_TEST_SHELL_WORDS_EXE"
)

// shellWordsEnd is the line ShellWordsEach has a shell print after each
// command it runs. ServeShellWords prints no line that doesn't start with a
// double quote.
const shellWordsEnd = "--cargoship-test-shell-words-end--"

// ServeShellWords, called from an init function in a package's tests, has
// the test binary print its arguments, one a line, each Go-quoted in ASCII
// so no console encoding stands between them and ShellWords, and exit, when
// ShellWords runs it through a shell. Otherwise it does nothing.
func ServeShellWords() {
	if os.Getenv(shellWordsEnv) != "1" {
		return
	}
	for _, a := range os.Args[1:] {
		if _, err := fmt.Fprintln(os.Stdout, strconv.QuoteToASCII(a)); err != nil {
			os.Exit(1)
		}
	}
	os.Exit(0)
}

// ShellWords is the arguments shell (a POSIX shell, or PowerShell: pwsh or
// powershell) passes to a command whose arguments are written as args, the
// text of a command line after the command's name: what a user who pastes
// the command gets. The command is the test binary, whose package's tests
// must serve the request (ServeShellWords).
func ShellWords(t *testing.T, shell, args string) []string {
	t.Helper()
	return ShellWordsEach(t, shell, []string{args})[0]
}

// ShellWordsEach is ShellWords of each of lines, through one start of
// shell, which costs PowerShell a second or more on Windows. It fails the
// test when the shell made a file in its directory: the commands only
// print, so a value of theirs ran as a command.
func ShellWordsEach(t *testing.T, shell string, lines []string) [][]string {
	t.Helper()
	all, err := shellWordsIn(t.TempDir(), shell, lines)
	if err != nil {
		t.Fatal(err)
	}
	return all
}

// shellWordsIn is ShellWordsEach, with the shell run in dir, an empty
// directory.
func shellWordsIn(dir, shell string, lines []string) ([][]string, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("the test binary: %w", err)
	}
	var script strings.Builder
	for _, args := range lines {
		if IsPowerShell(shell) {
			fmt.Fprintf(&script, "& $env:%s %s\nif ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }\n'%s'\n",
				shellWordsExeEnv, args, shellWordsEnd)
		} else {
			fmt.Fprintf(&script, "\"$%s\" %s || exit\necho '%s'\n", shellWordsExeEnv, args, shellWordsEnd)
		}
	}
	c := scriptCommand(dir, shell, script.String(), shellWordsEnv+"=1", shellWordsExeEnv+"="+exe)
	var stderr bytes.Buffer
	c.Stderr = &stderr
	out, err := c.Output()
	if err != nil {
		return nil, fmt.Errorf("%s didn't run the commands %q: %w\n%s%s", shell, lines, err, out, stderr.Bytes())
	}
	// The commands only print: a file in the shell's directory is one a
	// value they name ran as a command made (a test's sentinel: touch).
	if made, err := os.ReadDir(dir); err != nil || len(made) > 0 {
		return nil, fmt.Errorf("%s ran something in its directory, as a value of the commands %q ran as a "+
			"command: %v %v", shell, lines, made, err)
	}
	all := make([][]string, 0, len(lines))
	words := []string{}
	for _, line := range strings.Split(strings.ReplaceAll(string(out), "\r\n", "\n"), "\n") {
		switch line {
		case shellWordsEnd:
			all, words = append(all, words), []string{}
		case "":
		default:
			w, err := strconv.Unquote(line)
			if err != nil {
				return nil, fmt.Errorf("%s ran the commands %q, which printed %q: %w", shell, lines, out, err)
			}
			words = append(words, w)
		}
	}
	if len(all) != len(lines) {
		return nil, fmt.Errorf("%s ran %d of the %d commands %q: %q", shell, len(all), len(lines), lines, out)
	}
	return all, nil
}

// RunShell runs script, a command line as a user pastes it, through shell,
// in a directory of its own, with env (NAME=value) added to its
// environment, and fails the test unless it succeeds. In PowerShell, a
// command that reports an error without stopping the script fails it too.
func RunShell(t *testing.T, shell, script string, env ...string) {
	t.Helper()
	if IsPowerShell(shell) {
		script += "\nif (-not $?) { exit 1 }"
	}
	if out, err := scriptCommand(t.TempDir(), shell, script, env...).CombinedOutput(); err != nil {
		t.Fatalf("%s didn't run %s: %v\n%s", shell, script, err, out)
	}
}

// scriptCommand runs script through shell, in dir, so a value a test
// passes that a shell runs as a command can't touch the package's sources,
// with env added to the environment. PowerShell gets it as
// -EncodedCommand, UTF-16LE in base64, so no quoting of the command line
// that starts it stands between the script and what it reads, and with no
// profile. zsh reads no startup file (-f), and bash and sh none named by
// BASH_ENV or ENV, so the test reads the shell, not the machine's setup.
func scriptCommand(dir, shell, script string, env ...string) *exec.Cmd {
	var c *exec.Cmd
	switch {
	case IsPowerShell(shell):
		units := utf16.Encode([]rune(script))
		b := make([]byte, 2*len(units))
		for i, u := range units {
			b[2*i], b[2*i+1] = byte(u), byte(u>>8)
		}
		encoded := base64.StdEncoding.EncodeToString(b)
		c = exec.Command(shell, "-NoProfile", "-NonInteractive", "-EncodedCommand", encoded) // nosemgrep: go.lang.security.audit.dangerous-exec-command.dangerous-exec-command -- test helper: runs a shell on a test's own script
	case shellName(shell) == "zsh":
		c = exec.Command(shell, "-f", "-c", script) // nosemgrep: go.lang.security.audit.dangerous-exec-command.dangerous-exec-command -- test helper: runs a shell on a test's own script
	default:
		c = exec.Command(shell, "-c", script) // nosemgrep: go.lang.security.audit.dangerous-exec-command.dangerous-exec-command -- test helper: runs a shell on a test's own script
	}
	c.Dir = dir
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "BASH_ENV=") && !strings.HasPrefix(kv, "ENV=") {
			c.Env = append(c.Env, kv)
		}
	}
	c.Env = append(c.Env, env...)
	return c
}

// Backticked is the text of each span of msg in backticks that starts with
// prefix, in order: the commands a message names, as `cargoship …`.
func Backticked(msg, prefix string) []string {
	var spans []string
	parts := strings.Split(msg, "`")
	// A backtick left open ends no span: the last part follows it.
	for i := 1; i < len(parts)-1; i += 2 {
		if strings.HasPrefix(parts[i], prefix) {
			spans = append(spans, parts[i])
		}
	}
	return spans
}

// shellName is shell's name, given as a name or a path, in lower case and
// without .exe.
func shellName(shell string) string {
	return strings.TrimSuffix(strings.ToLower(filepath.Base(shell)), ".exe")
}

// IsPowerShell reports whether shell, a name or a path, is PowerShell:
// pwsh, or Windows PowerShell's powershell.
func IsPowerShell(shell string) bool {
	name := shellName(shell)
	return name == "pwsh" || name == "powershell"
}

// IsWindowsPowerShell reports whether shell, a name or a path, is Windows
// PowerShell 5.1's powershell, not pwsh. Off Windows a powershell is pwsh
// under another name, as on the macOS runners.
func IsWindowsPowerShell(shell string) bool {
	return runtime.GOOS == "windows" && shellName(shell) == "powershell"
}

// Shells is the shells a command CargoShip prints on this platform is
// pasted into, those of them on PATH, each a path: sh, bash and zsh on
// Unix, and PowerShell (pwsh, powershell) on Windows. It logs which, and
// fails the test when none is on PATH.
func Shells(t *testing.T) []string {
	t.Helper()
	names := []string{"sh", "bash", "zsh"}
	if runtime.GOOS == "windows" {
		names = []string{"pwsh", "powershell"}
	}
	found := onPath(names)
	if len(found) == 0 {
		t.Fatalf("none of %v is on PATH", names)
	}
	t.Logf("shells: %v, of %v", found, names)
	return found
}

// PowerShells is the PowerShells on PATH, on any platform, each a path:
// pwsh, which runs on Unix too, and on Windows powershell. Off Windows a
// powershell is pwsh under another name, so it is left out.
func PowerShells() []string {
	if runtime.GOOS != "windows" {
		return onPath([]string{"pwsh"})
	}
	return onPath([]string{"pwsh", "powershell"})
}

// onPath is those of names on PATH, each a path.
func onPath(names []string) []string {
	var found []string
	for _, name := range names {
		if p, err := exec.LookPath(name); err == nil {
			found = append(found, p)
		}
	}
	return found
}
