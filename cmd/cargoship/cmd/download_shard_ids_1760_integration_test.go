//go:build integration

package cmd

import (
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestDownload_RefusesAShardTheUploadDoesNotHave pins #1760 review round 2:
// download --shard-ids 0,999 downloaded shard 0 and dropped 999 without a
// word. A shard the upload doesn't have is a usage error, and nothing is
// downloaded.
func TestDownload_RefusesAShardTheUploadDoesNotHave(t *testing.T) {
	e := newUploadEmulator(t)
	url := e.uploadedURL(t, "dl-1760", "--direct-upload=false")
	out := t.TempDir()
	res, err := runOut(t, NewDownloadCmd(), url, out, "--region", testRegion, "--shard-ids", "0,999")
	require.Error(t, err, res)
	assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
	assert.Contains(t, err.Error(), "--shard-ids 999")
	entries, rerr := os.ReadDir(out)
	require.NoError(t, rerr)
	assert.Empty(t, entries, "nothing may be downloaded")

	// Shard 0 alone still downloads.
	res, err = runOut(t, NewDownloadCmd(), url, t.TempDir(), "--region", testRegion, "--shard-ids", "0")
	require.NoError(t, err, res)
}
