//go:build integration

package cmd

import (
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestDownload_RefusesAnEmptySelector pins #2891: pflag reads `--files ""`
// as no paths, and download read an empty --files or --pattern as no
// selector, so `--files "$LIST"` with LIST empty downloaded every file of the
// upload, exit 0, and paid its egress. A selector that is given and selects
// by nothing is a usage error, and nothing is downloaded. Each runs through
// the root, as main runs it, so a flag-parse refusal is judged as one.
func TestDownload_RefusesAnEmptySelector(t *testing.T) {
	e := newUploadEmulator(t)
	url := e.uploadedURL(t, "dl-2891", "--direct-upload=false")
	tests := []struct {
		args []string
		want string
	}{
		{[]string{"--files", ""}, "--files is empty"},
		{[]string{"--files="}, "--files is empty"},
		{[]string{"--files", "a.txt,"}, "--files names an empty path"},
		{[]string{"--files", ","}, "--files names an empty path"},
		{[]string{"--pattern", ""}, "--pattern is empty"},
		{[]string{"--pattern="}, "--pattern is empty"},
		{[]string{"--files", "", "--pattern", "*.sh"}, "--files is empty"},
		{[]string{"--shard-ids", ""}, `invalid argument "" for "--shard-ids"`},
	}
	for _, tt := range tests {
		t.Run(strings.Join(tt.args, " "), func(t *testing.T) {
			out := t.TempDir()
			res, err := runRootAll(t, append([]string{"download", url, out, "--region", testRegion}, tt.args...)...)
			require.Error(t, err, res)
			assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
			assert.Contains(t, err.Error(), tt.want)
			entries, rerr := os.ReadDir(out)
			require.NoError(t, rerr)
			assert.Empty(t, entries, "nothing may be downloaded")
		})
	}

	// A selector with something in it still downloads.
	out := t.TempDir()
	res, err := runRootAll(t, "download", url, out, "--region", testRegion, "--files", "a.txt")
	require.NoError(t, err, res)
	assert.NotEmpty(t, fileUnder(t, out, "a.txt"), res)
	assert.Empty(t, fileUnder(t, out, "b.txt"), "only a.txt was selected:\n%s", res)
}
