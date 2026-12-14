//go:build integration

package cmd

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/access"
)

// TestAccessCheck_NoSuchBucketExits1 pins #2209: access-check of a bucket
// that doesn't exist marked every check unknown, printed "Overall: UNKNOWN"
// and exited 0, alone or after a bucket that does exist. Its help says exit 1
// means it couldn't reach a bucket, and its JSON doc says a bucket it can't
// reach has no report.
func TestAccessCheck_NoSuchBucketExits1(t *testing.T) {
	e := newUploadEmulator(t)
	good := "s3://" + e.bucket + "/p"
	bad := "s3://" + e.bucket + "-nosuch-2209/p"

	t.Run("one missing bucket, table", func(t *testing.T) {
		out, errOut, err := runAccessCheck(t, bad)
		require.Error(t, err, out)
		assert.Equal(t, ExitError, ExitCode(err), "%v", err)
		assert.Contains(t, err.Error(), "NoSuchBucket")
		assert.NotContains(t, out, "Overall:", "no report for a bucket it can't reach: %s", errOut)
	})
	t.Run("one missing bucket, json", func(t *testing.T) {
		out, _, err := runAccessCheck(t, bad, "--format", "json")
		require.Error(t, err, out)
		assert.Equal(t, ExitError, ExitCode(err), "%v", err)
		assert.Empty(t, strings.TrimSpace(out), "no report for a bucket it can't reach")
	})
	t.Run("a good and a missing bucket, json", func(t *testing.T) {
		logs := captureSlog(t)
		out, _, err := runAccessCheck(t, good, bad, "--format", "json")
		require.Error(t, err, out)
		assert.Equal(t, ExitError, ExitCode(err), "%v", err)
		var reports []access.Report
		require.NoError(t, json.Unmarshal([]byte(out), &reports), "stdout is one JSON array:\n%s", out)
		require.Len(t, reports, 1, "only the bucket it reached has a report")
		assert.Equal(t, e.bucket, reports[0].Bucket)
		assert.Contains(t, logs.String(), "1 of 2 access checks failed")
		assert.Contains(t, logs.String(), bad)
	})
	t.Run("a missing and a good bucket, table", func(t *testing.T) {
		logs := captureSlog(t)
		out, _, err := runAccessCheck(t, bad, good)
		require.Error(t, err, out)
		assert.Equal(t, ExitError, ExitCode(err), "%v", err)
		assert.Equal(t, 1, strings.Count(out, "Overall:"), out)
		assert.Contains(t, out, "Access-control posture — "+good+"\n")
		assert.NotContains(t, out, "Access-control posture — "+bad+"\n")
		assert.Contains(t, logs.String(), "1 of 2 access checks failed")
	})
	t.Run("a good bucket still exits 0", func(t *testing.T) {
		out, errOut, err := runAccessCheck(t, good)
		require.NoError(t, err, errOut)
		assert.Contains(t, out, "Overall:")
	})
}
