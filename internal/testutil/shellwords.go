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
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("the test binary: %v", err)
	}
	script := `"$` + shellWordsExeEnv + `" ` + args
	if IsPowerShell(shell) {
		script = "& $env:" + shellWordsExeEnv + " " + args + "\nexit $LASTEXITCODE"
	}
	c := scriptCommand(shell, script)
	c.Env = append(os.Environ(), shellWordsEnv+"=1", shellWordsExeEnv+"="+exe)
	var stderr bytes.Buffer
	c.Stderr = &stderr
	out, err := c.Output()
	if err != nil {
		t.Fatalf("%s didn't run the command with %s: %v\n%s%s", shell, args, err, out, stderr.Bytes())
	}
	text := strings.TrimRight(strings.ReplaceAll(string(out), "\r\n", "\n"), "\n")
	words := []string{}
	if text == "" {
		return words
	}
	for _, line := range strings.Split(text, "\n") {
		w, err := strconv.Unquote(line)
		if err != nil {
			t.Fatalf("%s ran the command with %s, which printed %q: %v", shell, args, out, err)
		}
		words = append(words, w)
	}
	return words
}

// RunShell runs script, a command line as a user pastes it, through shell,
// and fails the test unless it succeeds. In PowerShell, a command that
// reports an error without stopping the script fails it too.
func RunShell(t *testing.T, shell, script string) {
	t.Helper()
	if IsPowerShell(shell) {
		script += "\nif (-not $?) { exit 1 }"
	}
	if out, err := scriptCommand(shell, script).CombinedOutput(); err != nil {
		t.Fatalf("%s didn't run %s: %v\n%s", shell, script, err, out)
	}
}

// scriptCommand runs script through shell. PowerShell gets it as
// -EncodedCommand, UTF-16LE in base64, so no quoting of the command line
// that starts it stands between the script and what it reads.
func scriptCommand(shell, script string) *exec.Cmd {
	if !IsPowerShell(shell) {
		return exec.Command(shell, "-c", script)
	}
	units := utf16.Encode([]rune(script))
	b := make([]byte, 2*len(units))
	for i, u := range units {
		b[2*i], b[2*i+1] = byte(u), byte(u>>8)
	}
	return exec.Command(shell, "-NoProfile", "-NonInteractive", "-EncodedCommand", base64.StdEncoding.EncodeToString(b))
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

// IsPowerShell reports whether shell, a name or a path, is PowerShell:
// pwsh, or Windows PowerShell's powershell.
func IsPowerShell(shell string) bool {
	name := strings.TrimSuffix(strings.ToLower(filepath.Base(shell)), ".exe")
	return name == "pwsh" || name == "powershell"
}

// Shells is the shells a command CargoShip prints on this platform is
// pasted into, those of them on PATH, each a path: sh, bash and zsh on
// Unix, and PowerShell (pwsh, powershell) on Windows. It fails the test
// when none is on PATH.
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
	return found
}

// PowerShells is the PowerShells on PATH, on any platform, each a path:
// pwsh, which runs on Unix too, and powershell.
func PowerShells() []string {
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
