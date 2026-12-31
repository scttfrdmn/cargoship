//go:build unix

package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// argsEditor writes a stand-in editor that records the arguments it is run
// with, one per line, in log, and saves a change to the last, the file, so
// the edit isn't taken for an editor that returned at once. Its path has a
// space when the temporary directory's has.
func argsEditor(t *testing.T, log string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "record args.sh")
	script := "#!/bin/sh\nfor a in \"$@\"; do printf '%s\\n' \"$a\" >> '" + log + "'; done\n" +
		"for a in \"$@\"; do f=$a; done\nprintf '# edited\\n' >> \"$f\"\n"
	require.NoError(t, os.WriteFile(p, []byte(script), 0o700))
	return p
}

// shellQuote quotes s for sh, in single quotes.
func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// TestConfigEdit_RunsAnEditorWithArguments pins #2892: config --edit ran
// EDITOR or VISUAL as one program's name, so the common forms that carry
// arguments, such as code --wait, subl -w and emacsclient -t, failed with
// "editor failed: fork/exec code --wait: no such file or directory", exit 1.
// It runs the value as git does now, through the shell, with the file as
// "$1", which the shell passes as it is, whatever its name holds. And it
// read EDITOR before VISUAL, the reverse of git, crontab and sudoedit.
func TestConfigEdit_RunsAnEditorWithArguments(t *testing.T) {
	isolatedHome(t)
	// A file name the shell would split, expand and unquote, as an
	// argument of the command line, were it not "$1".
	path := filepath.Join(t.TempDir(), "my $HOME 'cfg' `x`.yaml")
	require.NoError(t, os.WriteFile(path, []byte(floored("aws:\n  region: eu-west-1\n")), 0o600))

	for _, tc := range []struct {
		name, visual, editor string
		want                 []string // the arguments the editor that runs is given, the file last
		ran                  string   // which editor ran: "visual" or "editor"
	}{
		{name: "EDITOR with arguments", editor: "{e} --wait -n", want: []string{"--wait", "-n", path}, ran: "editor"},
		{name: "VISUAL with arguments", visual: "{v} -w", want: []string{"-w", path}, ran: "visual"},
		{name: "VISUAL before EDITOR", visual: "{v}", editor: "{e} -x", want: []string{path}, ran: "visual"},
		{name: "a quoted argument", editor: "{e} --title 'two words'", want: []string{"--title", "two words", path}, ran: "editor"},
		{name: "an unquoted path with a space, as v0.55.0 ran it", editor: "{E}", want: []string{path}, ran: "editor"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := map[string]string{"visual": filepath.Join(t.TempDir(), "visual.log"), "editor": filepath.Join(t.TempDir(), "editor.log")}
			v, e := argsEditor(t, logs["visual"]), argsEditor(t, logs["editor"])
			fill := strings.NewReplacer("{v}", shellQuote(v), "{e}", shellQuote(e), "{E}", e)
			t.Setenv("VISUAL", fill.Replace(tc.visual))
			t.Setenv("EDITOR", fill.Replace(tc.editor))

			out, err := runRootAll(t, "config", "--edit", "--file", path)
			require.NoError(t, err, out)
			got, err := os.ReadFile(logs[tc.ran])
			require.NoError(t, err, "the %s editor didn't run:\n%s", tc.ran, out)
			assert.Equal(t, tc.want, strings.Split(strings.TrimSuffix(string(got), "\n"), "\n"))
			for which, log := range logs {
				if which != tc.ran {
					assert.NoFileExists(t, log, "the %s editor ran too", which)
				}
			}
		})
	}
}
