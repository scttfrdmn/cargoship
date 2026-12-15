package testutil

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func init() { ServeShellWords() }

// TestShellWords: a command line run through each shell a printed command
// is pasted into here, and through any PowerShell on PATH, gives the test
// binary the words the shell reads, quoted or not; with no words, none.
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
		})
	}
}

// TestRunShell: a script run through each shell runs, here one that makes
// a directory.
func TestRunShell(t *testing.T) {
	shells := append(Shells(t), PowerShells()...)
	slices.Sort(shells)
	for i, sh := range slices.Compact(shells) {
		t.Run(sh, func(t *testing.T) {
			dir := t.TempDir()
			script := "cd '" + dir + "' && mkdir made"
			if IsPowerShell(sh) {
				script = "New-Item -ItemType Directory -Path '" + filepath.Join(dir, "made") + "' | Out-Null"
			}
			RunShell(t, sh, script)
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
