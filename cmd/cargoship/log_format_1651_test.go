package main

import (
	"bytes"
	"context"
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
	}{
		{"an unknown flag", []string{"info", "--no-such-flag-1651"}},
		{"an Args error", []string{"estimate"}},
		{"an unknown --context", []string{"--context", "agent-1651", "context"}},
		{"a command's own error, after the pre-run", []string{"info", "--bucket", "b", "--upload-id", "a/b"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			// As a process starts: slog's default handler, writing through
			// the log package, here to out.
			flags, w := log.Flags(), log.Writer()
			slog.SetDefault(processSlog)
			log.SetOutput(&out)
			log.SetFlags(log.LstdFlags)
			t.Cleanup(func() {
				slog.SetDefault(processSlog)
				log.SetOutput(w)
				log.SetFlags(flags)
			})

			root := cmd.NewRootCmd(&out)
			root.SetArgs(tc.args)
			root.SetOut(&out)
			root.SetErr(&out)
			err := root.ExecuteContext(context.Background())
			require.Error(t, err)
			require.NotEqual(t, cmd.ExitOK, reportAndCode(err))

			var line string
			for _, l := range strings.Split(out.String(), "\n") {
				if strings.Contains(l, "error executing command, quitting") {
					line = l
				}
			}
			require.NotEmpty(t, line, "the error was never logged to the root's err writer:\n%s", out.String())
			assert.Regexp(t, charmErrorLine, line, "logged as every other error is")
		})
	}
}
