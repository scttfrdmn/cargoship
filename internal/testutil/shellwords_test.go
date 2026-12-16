package testutil

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func init() { ServeShellWords() }

// TestShellWords: a command line run through each shell a printed command
// is pasted into here, and through any PowerShell on PATH, gives the test
// binary the words the shell reads, quoted or not; with no words, none.
// ShellWordsEach runs several through one start of the shell.
func TestShellWords(t *testing.T) {
	shells := append(Shells(t), PowerShells()...)
	slices.Sort(shells)
	for _, sh := range slices.Compact(shells) {
		t.Run(sh, func(t *testing.T) {
			if got, want := ShellWords(t, sh, `a 'b c' d/e`), []string{"a", "b c", "d/e"}; !slices.Equal(got, want) {
				t.Errorf("ShellWords(%s) = %q, want %q", sh, got, want)
			}
			if got := ShellWords(t, sh, ""); len(got) != 0 {
				t.Errorf("ShellWords(%s) of no words = %q", sh, got)
			}
			got := ShellWordsEach(t, sh, []string{"x", "", `'y z' w`})
			if want := [][]string{{"x"}, {}, {"y z", "w"}}; !slices.EqualFunc(got, want, slices.Equal[[]string]) {
				t.Errorf("ShellWordsEach(%s) = %q, want %q", sh, got, want)
			}
		})
	}
}

// TestShellWords_ACommandRunIsReported pins #2046's review: a value of a
// command that a shell runs as a command of its own, here one that makes a
// file, is an error, as the shell runs in a directory of its own.
func TestShellWords_ACommandRunIsReported(t *testing.T) {
	for _, sh := range Shells(t) {
		t.Run(sh, func(t *testing.T) {
			line := "a; touch injected"
			if IsPowerShell(sh) {
				line = "a; New-Item -ItemType File -Path injected | Out-Null"
			}
			dir := t.TempDir()
			_, err := shellWordsIn(dir, sh, []string{line})
			if err == nil || !strings.Contains(err.Error(), "ran something in its directory") {
				t.Errorf("shellWordsIn(%s, %q) = %v, want the command it ran reported", sh, line, err)
			}
			if _, err := os.Stat(filepath.Join(dir, "injected")); err != nil {
				t.Errorf("%s ran no command: %v", sh, err)
			}
		})
	}
}

// TestRunShell: a script run through each shell runs, here one that makes
// a directory, named through the environment.
func TestRunShell(t *testing.T) {
	shells := append(Shells(t), PowerShells()...)
	slices.Sort(shells)
	for i, sh := range slices.Compact(shells) {
		t.Run(sh, func(t *testing.T) {
			dir := t.TempDir()
			script := `cd "$DIR" && mkdir made`
			if IsPowerShell(sh) {
				script = `New-Item -ItemType Directory -Path (Join-Path $env:DIR made) | Out-Null`
			}
			RunShell(t, sh, script, "DIR="+dir)
			if _, err := os.Stat(filepath.Join(dir, "made")); err != nil {
				t.Errorf("shell %d, %s, didn't run %s: %v", i, sh, script, err)
			}
		})
	}
}

// TestBackticked: the spans in backticks that start with the prefix, in
// order; not the text between them, nor a span that starts otherwise.
func TestBackticked(t *testing.T) {
	msg := "run `cargoship resume a` or `rm x`, then cargoship b, and `cargoship delete 'c d'`; `cargoship open"
	got := Backticked(msg, "cargoship ")
	if want := []string{"cargoship resume a", "cargoship delete 'c d'"}; !slices.Equal(got, want) {
		t.Errorf("Backticked = %q, want %q", got, want)
	}
	if got := Backticked("no command", "cargoship "); len(got) != 0 {
		t.Errorf("Backticked of none = %q", got)
	}
}

// TestIsPowerShell: pwsh and powershell are PowerShell, by name or path,
// with or without .exe, in any case; a POSIX shell isn't.
func TestIsPowerShell(t *testing.T) {
	tests := []struct {
		shell string
		want  bool
	}{
		{"pwsh", true},
		{"/opt/homebrew/bin/pwsh", true},
		{"powershell", true},
		{"PowerShell.EXE", true},
		{"pwsh.exe", true},
		{"sh", false},
		{"/bin/zsh", false},
		{"bash.exe", false},
		{"pwshx", false},
	}
	for _, tt := range tests {
		if got := IsPowerShell(tt.shell); got != tt.want {
			t.Errorf("IsPowerShell(%q) = %v, want %v", tt.shell, got, tt.want)
		}
	}
}

// TestIsWindowsPowerShell: only Windows's powershell is Windows PowerShell
// 5.1. Off Windows a powershell is pwsh under another name, as on the macOS
// runners, which pass an argument as pwsh does (#2046 review).
func TestIsWindowsPowerShell(t *testing.T) {
	onWindows := runtime.GOOS == "windows"
	tests := []struct {
		shell string
		want  bool
	}{
		{"powershell", onWindows},
		{`C:\Windows\System32\WindowsPowerShell\v1.0\powershell.exe`, onWindows},
		{"/usr/local/bin/powershell", onWindows},
		{"pwsh", false},
		{"pwsh.exe", false},
		{"sh", false},
	}
	for _, tt := range tests {
		if got := IsWindowsPowerShell(tt.shell); got != tt.want {
			t.Errorf("IsWindowsPowerShell(%q) = %v, want %v", tt.shell, got, tt.want)
		}
	}
	for _, sh := range PowerShells() {
		if !onWindows && IsWindowsPowerShell(sh) {
			t.Errorf("PowerShells() has %s, taken for Windows PowerShell off Windows", sh)
		}
	}
}
