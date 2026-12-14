//go:build integration

package cmd

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestInfo_NoANSIEscapesOffATerminal pins #2217 item 1, the issue's repro:
// info's output redirected to a file held the bold escapes of its headers,
// NO_COLOR or not (8 ESC bytes with --verbose). Off a terminal it now holds
// none.
func TestInfo_NoANSIEscapesOffATerminal(t *testing.T) {
	e := newUploadEmulator(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2217 a\n"})
	const prefix = "info-ansi-2217"
	out, err := e.upload(t, src, prefix)
	require.NoError(t, err, out)
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + uploadIDFromKeys(t, prefix, e.keys(t, prefix))

	for _, noColor := range []string{"", "1"} {
		t.Run("NO_COLOR="+noColor, func(t *testing.T) {
			t.Setenv("NO_COLOR", noColor)
			c := NewInfoCmd()
			c.SetArgs([]string{url, "--region", testRegion, "--verbose"})
			c.SilenceUsage, c.SilenceErrors = true, true
			var runErr error
			stdout := captureStdout(t, func() { runErr = c.Execute() })
			require.NoError(t, runErr, stdout)
			assert.Contains(t, stdout, "Upload Information")
			assert.Zero(t, strings.Count(stdout, "\x1b"), "ESC bytes in info's output to a pipe:\n%q", stdout)
		})
	}
}
