//go:build integration

package cmd

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestDelete_AnUploadWithNothingStoredSaysSo pins #2331 item 1: a delete of
// an upload ID nothing is stored under failed with "failed to download
// manifest from S3: failed to download manifest from S3: … NoSuchKey", the
// wrap doubled, and never said that nothing is stored under that ID.
func TestDelete_AnUploadWithNothingStoredSaysSo(t *testing.T) {
	e := newUploadEmulator(t)
	const id = "20261214-0000000000000000"
	for _, args := range [][]string{{"--dry-run"}, {"--yes"}} {
		out, err := runRootCaptured(t, "", append([]string{"delete", "s3://" + e.bucket + "/x/uploads/" + id, "--region", testRegion}, args...)...)
		require.Error(t, err, "%v: %s", args, out)
		assert.Equal(t, ExitError, ExitCode(err), "%v", err)
		assert.Contains(t, err.Error(), "no manifest is stored for upload "+id)
		assert.LessOrEqual(t, strings.Count(err.Error(), "failed to download manifest from S3"), 1, "wrapped once: %v", err)
	}
}
