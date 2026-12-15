package repl

import (
	"io"
	"log/slog"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
)

// TestShell_QuotedArguments pins the #2411 review's item 6: the archive
// shell splits a line as a POSIX shell does (#2366), but this REPL, the
// shell with no URL, split on white space alone, so `upload "my data" …`
// ran with the arguments `"my` and `data"`. It splits as the archive shell
// does now, and a line it can't split runs nothing.
func TestShell_QuotedArguments(t *testing.T) {
	var got []string
	ran := false
	root := &cobra.Command{Use: "cargoship", SilenceUsage: true, SilenceErrors: true}
	root.AddCommand(&cobra.Command{Use: "echo", Args: cobra.ArbitraryArgs, RunE: func(_ *cobra.Command, args []string) error {
		got, ran = args, true
		return nil
	}})
	s := NewShell(root, slog.New(slog.NewTextHandler(io.Discard, nil)))

	s.executeCommand(`echo "my data/a file.txt" 'b c' d\ e " lead.txt" "trail.txt "`)
	assert.True(t, ran)
	assert.Equal(t, []string{"my data/a file.txt", "b c", "d e", " lead.txt", "trail.txt "}, got)

	for _, line := range []string{`echo "my data`, `echo 'my data`, `echo my\`} {
		got, ran = nil, false
		s.executeCommand(line)
		assert.False(t, ran, "%s runs nothing", line)
	}

	// A special command is split the same way.
	s.running = true
	assert.True(t, s.handleSpecialCommands(`"exit"`))
	assert.False(t, s.running, `"exit" is exit`)
}
