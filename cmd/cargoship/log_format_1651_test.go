package main

import (
	"bytes"
	"context"
	"io"
	"log"
	"log/slog"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/cmd/cargoship/cmd"
)

// processSlog is slog's default logger as the process starts, before any
// command installs one: Go's default handler, which writes through the log
// package in its format, `2026/12/04 20:33:00 ERROR …`.
var processSlog = slog.Default()

// charmErrorLine is the error line main logs, as the charm logger every
// command installs writes it (root.go's newLoggerOpts): `8:33PM ERRO
// cargoship 🚢 : error executing command, quitting error=…`.
var charmErrorLine = regexp.MustCompile(`^\d{1,2}:\d{2}(AM|PM) ERRO cargoship 🚢 : error executing command, quitting error=`)

// TestReportAndCode_OneLogFormatBeforeAndAfterThePreRun pins #1651 item 10:
// an error raised before the root's PersistentPreRunE installs the logger,
// as a flag cobra can't parse, an Args validator's or an unknown --context,
// was logged by slog's default handler, in the stdlib log format, while
// every error after it, a command's own, is logged by the charm logger. Each
// is now logged by the charm logger, to the root's err writer.
func TestReportAndCode_OneLogFormatBeforeAndAfterThePreRun(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		// preRun is set for an error raised before the pre-run, whose
		// command writes nothing to stdout, so all of it is the logger's.
		preRun bool
	}{
		{"an unknown flag", []string{"info", "--no-such-flag-1651"}, true},
		{"an Args error", []string{"estimate"}, true},
		{"an unknown --context", []string{"--context", "agent-1651", "context"}, true},
		{"a command's own error, after the pre-run", []string{"info", "--bucket", "b", "--upload-id", "a/b"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out, errOut bytes.Buffer
			startAsAProcessDoes(t, &errOut)

			root := cmd.NewRootCmd(&errOut)
			root.SetArgs(tc.args)
			root.SetOut(&out)
			root.SetErr(&errOut)
			err := root.ExecuteContext(context.Background())
			require.Error(t, err)
			require.NotEqual(t, cmd.ExitOK, reportAndCode(err))

			line := lastLineWith(errOut.String(), "error executing command, quitting")
			require.NotEmpty(t, line, "the error was never logged to the root's err writer:\n%s\nstdout:\n%s",
				errOut.String(), out.String())
			assert.Regexp(t, charmErrorLine, line, "logged as every other error is")
			if tc.preRun {
				// #894: the error line goes to stderr, never into a
				// command's results or its --json output.
				assert.Empty(t, out.String(), "the root's out writer, stdout")
			}
		})
	}
}

// charmDebugCallerLine is a debug line as the charm logger writes it with
// --verbose (the level) and --trace (the caller): `8:33PM DEBU
// <cmd/context.go:42> cargoship 🚢 : …`.
var charmDebugCallerLine = regexp.MustCompile(`(?m)^\d{1,2}:\d{2}(AM|PM) DEBU <[^>]+:\d+> cargoship 🚢 : `)

// TestRootPreRun_InstallsTheLoggerForVerboseAndTrace pins the logger the
// root's pre-run installs again, after its flags are parsed (#1651 review):
// the one NewRootCmd installs is built before --verbose and --trace are
// read, so without the pre-run's a run with them logs no debug line and no
// caller.
func TestRootPreRun_InstallsTheLoggerForVerboseAndTrace(t *testing.T) {
	var out, errOut bytes.Buffer
	startAsAProcessDoes(t, &errOut)

	root := cmd.NewRootCmd(&errOut)
	root.SetArgs([]string{"--verbose", "--trace", "context"})
	root.SetOut(&out)
	root.SetErr(&errOut)
	require.NoError(t, root.ExecuteContext(context.Background()))

	assert.Regexp(t, charmDebugCallerLine, errOut.String(), "a debug line, with its caller, on stderr")
}

// startAsAProcessDoes puts slog and the log package as they are as a process
// starts, slog's default handler writing through the log package, here to
// w, and restores them when t ends.
func startAsAProcessDoes(t *testing.T, w io.Writer) {
	t.Helper()
	flags, prev := log.Flags(), log.Writer()
	slog.SetDefault(processSlog)
	log.SetOutput(w)
	log.SetFlags(log.LstdFlags)
	t.Cleanup(func() {
		slog.SetDefault(processSlog)
		log.SetOutput(prev)
		log.SetFlags(flags)
	})
}

// lastLineWith returns the last line of s that contains sub, or "".
func lastLineWith(s, sub string) string {
	var line string
	for _, l := range strings.Split(s, "\n") {
		if strings.Contains(l, sub) {
			line = l
		}
	}
	return line
}
