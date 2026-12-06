//go:build integration

package cmd

import (
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestCommands_PrintNoSDKChecksumLines pins #1631 against the emulator: each
// GET whose response carries no checksum (a ranged GET, or a chunk, which an
// upload stores without one) printed "SDK … DEBUG Response has no supported
// checksum. Not validating response payload." on stderr, without --verbose.
func TestCommands_PrintNoSDKChecksumLines(t *testing.T) {
	e := newUploadEmulator(t)
	src := writeSourceTree(t, map[string]string{
		"a.txt":   "cargoship-test 1631 a\n",
		"d/b.txt": "cargoship-test 1631 b\n",
	})
	// Chunked, so restore and verify --deep read chunks.
	out, err := runOut(t, NewUploadCmd(), src, "s3://"+e.bucket+"/sdklog", "--region", testRegion, "--ignore-budget", "--direct-upload=false")
	require.NoError(t, err, out)
	url := "s3://" + e.bucket + "/sdklog/uploads/" + uploadIDFromKeys(t, "sdklog", e.keys(t, "sdklog"))

	for _, tt := range []struct {
		name string
		cmd  func() *cobra.Command
		args []string
	}{
		{"restore --all", NewRestoreCmd, []string{url, t.TempDir(), "--all"}},
		{"verify --deep", NewVerifyCmd, []string{url, "--deep"}},
		{"info", NewInfoCmd, []string{url}},
		{"delete --dry-run", NewDeleteCmd, []string{url, "--dry-run"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			out, err := runOut(t, tt.cmd(), append(tt.args, "--region", testRegion)...)
			require.NoError(t, err, out)
			assert.NotContains(t, out, "no supported checksum", "the SDK logged a GET it didn't checksum:\n%s", out)
			assert.NotRegexp(t, `(?m)^SDK \d{4}/`, out, "an SDK log line was printed:\n%s", out)
		})
	}
}
