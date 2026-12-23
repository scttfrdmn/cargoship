package repl

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"

	"github.com/scttfrdmn/cargoship/internal/termsafe"
)

// TestShell_ACommandWritesToTheRootsTerminalSafeWriters pins #2815's review
// in the shell: a command the shell runs writes its output, its log and its
// error to the root's writers, which main makes terminal-safe, every time.
// executeCommand set them to os.Stdout and os.Stderr, so from the shell's
// first command on, a key a planted version names reached the terminal as
// it is.
func TestShell_ACommandWritesToTheRootsTerminalSafeWriters(t *testing.T) {
	const key = "notes/x\x1b[2J\u009b2J\u202eabc\x7f\r.txt"
	const escaped = `notes/x\x1b[2J\u009b2J\u202eabc\u007f\r.txt`
	root := &cobra.Command{Use: "cargoship", SilenceErrors: true, SilenceUsage: true}
	root.AddCommand(&cobra.Command{
		Use: "planted",
		RunE: func(c *cobra.Command, _ []string) error {
			_, _ = fmt.Fprintln(c.OutOrStdout(), "kept "+key)
			slog.New(slog.NewTextHandler(c.ErrOrStderr(), nil)).Warn("kept", "key", key)
			return errors.New("refused " + key)
		},
	})
	var out, errOut bytes.Buffer
	root.SetOut(termsafe.Writer(&out))
	root.SetErr(termsafe.Writer(&errOut))
	sh := NewShell(root, slog.New(slog.NewTextHandler(io.Discard, nil)))

	for range 2 {
		sh.executeCommand("planted")
	}
	for _, s := range []string{out.String(), errOut.String()} {
		for _, c := range []string{"\x1b", "\u009b", "\u202e", "\x7f", "\r"} {
			assert.NotContains(t, s, c)
		}
	}
	assert.Equal(t, 2, bytes.Count(out.Bytes(), []byte("kept "+escaped+"\n")), "%q", out.String())
	assert.Equal(t, 2, bytes.Count(errOut.Bytes(), []byte("Error: refused "+escaped+"\n")), "%q", errOut.String())
	assert.Equal(t, 2, bytes.Count(errOut.Bytes(), []byte("level=WARN msg=kept")), "%q", errOut.String())
}
