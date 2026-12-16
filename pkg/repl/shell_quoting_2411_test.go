package repl

import (
	"io"
	"log/slog"
	"runtime"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// echoShell is a Shell over a root command whose echo subcommand records
// each run's arguments in runs.
func echoShell(t *testing.T) (*Shell, *[][]string) {
	t.Helper()
	var runs [][]string
	root := &cobra.Command{Use: "cargoship", SilenceUsage: true, SilenceErrors: true}
	root.AddCommand(&cobra.Command{Use: "echo", Args: cobra.ArbitraryArgs, RunE: func(_ *cobra.Command, args []string) error {
		runs = append(runs, args)
		return nil
	}})
	return NewShell(root, slog.New(slog.NewTextHandler(io.Discard, nil))), &runs
}

// TestShell_QuotedArguments pins the #2411 review's item 6: the archive
// shell splits a line as a POSIX shell does (#2366), but this REPL, the
// shell with no URL, split on white space alone, so `upload "my data" …`
// ran with the arguments `"my` and `data"`. It splits as the archive shell
// does now, and a line it can't split runs nothing.
func TestShell_QuotedArguments(t *testing.T) {
	s, runs := echoShell(t)
	s.executeCommand(`echo "my data/a file.txt" 'b c' " lead.txt" "trail.txt "`)
	require.Len(t, *runs, 1)
	assert.Equal(t, []string{"my data/a file.txt", "b c", " lead.txt", "trail.txt "}, (*runs)[0])

	// Round 2: a backslash as this OS reads it. On Windows it is a path
	// separator, kept as written.
	*runs = nil
	if runtime.GOOS == "windows" {
		s.executeCommand(`echo C:\restore \\nas\share`)
		require.Len(t, *runs, 1)
		assert.Equal(t, []string{`C:\restore`, `\\nas\share`}, (*runs)[0])
	} else {
		s.executeCommand(`echo d\ e`)
		require.Len(t, *runs, 1)
		assert.Equal(t, []string{"d e"}, (*runs)[0])
	}

	lines := []string{`echo "my data`, `echo 'my data`}
	if runtime.GOOS != "windows" {
		lines = append(lines, `echo my\`)
	}
	for _, line := range lines {
		*runs = nil
		s.executeCommand(line)
		assert.Empty(t, *runs, "%s runs nothing", line)
	}

	// A special command is split the same way.
	s.running = true
	assert.True(t, s.handleSpecialCommands(`"exit"`))
	assert.False(t, s.running, `"exit" is exit`)
}

// TestShell_ReadLoopKeepsAnEscapedSpace pins the #2411 review's round 2,
// nit 3: the REPL's read loop trimmed each line before splitting it, which
// took an escaped space off the end of the last word. It skips a blank line
// only, and the splitter drops the white space around a line.
func TestShell_ReadLoopKeepsAnEscapedSpace(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("on Windows a backslash outside quotes is kept as written, so a trim of the line changes nothing")
	}
	s, runs := echoShell(t)
	s.running = true
	require.NoError(t, s.readLoop(strings.NewReader("echo trail.txt\\ \n   \n  echo  a.txt \u00a0\nexit\necho after\n")))
	assert.Equal(t, [][]string{{"trail.txt "}, {"a.txt"}}, *runs, "a blank line runs nothing, and exit ends the loop")
	assert.False(t, s.running)
}
