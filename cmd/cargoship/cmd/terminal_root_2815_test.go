package cmd

import (
	"bytes"
	"fmt"
	"strings"
	"testing"

	"github.com/charmbracelet/lipgloss"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/termsafe"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// runTerminalRoot runs the root main runs (NewTerminalRootCmd) with args,
// stdout a terminal or not, and returns what it wrote to each.
func runTerminalRoot(t *testing.T, terminal bool, setup func(*cobra.Command), args ...string) (stdout, stderr string) {
	t.Helper()
	var out, errOut bytes.Buffer
	root := NewTerminalRootCmd(&out, &errOut, terminal, "test")
	if setup != nil {
		setup(root)
	}
	root.SetArgs(args)
	require.NoError(t, root.Execute(), "%v", args)
	return out.String(), errOut.String()
}

// TestNewTerminalRootCmd_FiltersStderrAlwaysAndStdoutOnATerminal pins
// #2815's writers: stderr, where the logger, warnings and errors go, is
// always made terminal-safe, and stdout only when it is a terminal, since
// piped its bytes are data.
func TestNewTerminalRootCmd_FiltersStderrAlwaysAndStdoutOnATerminal(t *testing.T) {
	const evil = "id\x1b[2J\u009b2J\u202e"
	const safe = `id\x1b[2J\u009b2J\u202e`
	for _, terminal := range []bool{true, false} {
		t.Run(fmt.Sprint("terminal ", terminal), func(t *testing.T) {
			var out, errOut bytes.Buffer
			root := NewTerminalRootCmd(&out, &errOut, terminal, "test")
			_, _ = fmt.Fprint(root.OutOrStdout(), evil)
			_, _ = fmt.Fprint(root.ErrOrStderr(), evil)
			assert.Equal(t, safe, errOut.String(), "stderr is always filtered")
			if terminal {
				assert.Equal(t, safe, out.String(), "stdout on a terminal is filtered")
			} else {
				assert.Equal(t, evil, out.String(), "piped stdout is data, written as it is")
			}

			// A subcommand writes where the root's writers are.
			out.Reset()
			sub := &cobra.Command{Use: "sub2815", Run: func(c *cobra.Command, _ []string) {
				_, _ = fmt.Fprint(c.OutOrStdout(), evil)
			}}
			root.AddCommand(sub)
			root.SetArgs([]string{"sub2815"})
			require.NoError(t, root.Execute())
			if terminal {
				assert.Equal(t, safe, out.String())
			} else {
				assert.Equal(t, evil, out.String())
			}
		})
	}
}

// TestNewTerminalRootCmd_WritesTheCLIsOwnOutputAsItIs checks what the
// filter mustn't alter: the root's help, whose gradient is the CLI's own
// style (written to its writer's termsafe.Raw), every shell's completion
// script, and the man page, byte for byte, on a terminal and piped. A
// subcommand's help is filtered, as any other output.
func TestNewTerminalRootCmd_WritesTheCLIsOwnOutputAsItIs(t *testing.T) {
	styledLong := func(root *cobra.Command) { root.Long = "the root's \x1b[1mstyled\x1b[0m help" }
	out, _ := runTerminalRoot(t, true, styledLong, "--help")
	assert.Contains(t, out, "\x1b[1mstyled\x1b[0m", "the root's help is written as it is")
	piped, _ := runTerminalRoot(t, false, styledLong, "--help")
	assert.Equal(t, piped, out)

	subLong := func(root *cobra.Command) {
		c, _, err := root.Find([]string{"lifecycle"})
		require.NoError(t, err)
		c.Long = "a \x1b[2J help"
	}
	out, _ = runTerminalRoot(t, true, subLong, "lifecycle", "--help")
	assert.Contains(t, out, `a \x1b[2J help`, "a subcommand's help is filtered")
	assert.NotContains(t, out, "\x1b")

	for _, args := range [][]string{
		{"completion", "bash"}, {"completion", "zsh"}, {"completion", "fish"}, {"completion", "powershell"},
		{"man"},
	} {
		onTerminal, _ := runTerminalRoot(t, true, nil, args...)
		asData, _ := runTerminalRoot(t, false, nil, args...)
		require.NotEmpty(t, asData, "%v", args)
		assert.Equal(t, asData, onTerminal, "%v is altered on a terminal", args)
	}
}

// TestStyled_MakesTheTextSafeBeforeItIsStyled checks the styled-output
// helper (#2815): a value's escape is written as text, inside the style.
func TestStyled_MakesTheTextSafeBeforeItIsStyled(t *testing.T) {
	style := lipgloss.NewStyle().Bold(true)
	assert.Equal(t, style.Render(`s3://b\x1b[2J`), styled(style, "s3://b\x1b[2J"))
	assert.NotContains(t, makeGradientText(style, "x\x1b[2Jy"), "\x1b[2J")
	assert.Equal(t, termsafe.String("ab"), makeGradientText(style, "ab"))
}

// TestCreateUploadProgress_RedrawsItsLineOnAFilteredTerminal checks that
// the progress line's own clear-line sequence (#2815) reaches the terminal
// stdout main filters, so the line is redrawn, not printed as text.
func TestCreateUploadProgress_RedrawsItsLineOnAFilteredTerminal(t *testing.T) {
	var out bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(termsafe.Writer(&out))
	createUploadProgress(cmd)(pipeline.Progress{FilesProcessed: 3})
	assert.True(t, strings.HasPrefix(out.String(), "\r\x1b[K"), "%q", out.String())
	assert.Contains(t, out.String(), "Uploading: 3 files")
}

// TestFlushTerminal_WritesWhatTheWritersHold checks what main writes at the
// end (#2815's review): the bytes of a character the output ended partway
// through, which the terminal-safe writers hold for a next write that
// doesn't come, as \xNN. Piped, stdout holds nothing.
func TestFlushTerminal_WritesWhatTheWritersHold(t *testing.T) {
	for _, terminal := range []bool{true, false} {
		var out, errOut bytes.Buffer
		root := NewTerminalRootCmd(&out, &errOut, terminal, "test")
		_, err := fmt.Fprint(root.OutOrStdout(), "a\xe2\x82")
		require.NoError(t, err)
		_, err = fmt.Fprint(root.ErrOrStderr(), "b\xe2")
		require.NoError(t, err)
		assert.Equal(t, "b", errOut.String(), "stderr holds the start of a character")
		require.NoError(t, FlushTerminal(root))
		assert.Equal(t, `b\xe2`, errOut.String())
		if terminal {
			assert.Equal(t, `a\xe2\x82`, out.String())
		} else {
			assert.Equal(t, "a\xe2\x82", out.String())
		}
		require.NoError(t, FlushTerminal(root))
		assert.Equal(t, `b\xe2`, errOut.String(), "a second flush writes nothing")
	}
}
