//go:build integration

package cmd

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestBalance_AVersionWithNoShardsHasNothingToBalance pins #2630 (C). A
// deletion-only version (#1018) records only the paths it deletes, so it
// holds no chunks and has no shards to balance. balance failed, exit 1,
// "failed to analyze balance: manifest has no shards", as if the version
// were broken, and so did --dry-run and --execute ("rebalancing failed").
// It says there is nothing to balance, exit 0, in the table and in a
// balanced --format json report with no shards, and a --dry-run or
// --execute changes nothing.
func TestBalance_AVersionWithNoShardsHasNothingToBalance(t *testing.T) {
	e := newUploadEmulator(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2630 a\n", "b.txt": "cargoship-test 2630 b\n"})
	const prefix = "balance-no-shards-2630"
	require.NoError(t, e.sync(t, src, prefix, "--track-deletes"))
	require.NoError(t, os.Remove(filepath.Join(src, "b.txt")))
	require.NoError(t, e.sync(t, src, prefix, "--track-deletes"))
	versions := deletionTestVersions(t, e, prefix)
	require.Len(t, versions, 2)
	head := versions[1]
	require.Empty(t, head.Files, "the head is deletion-only")
	require.Empty(t, head.Shards, "the head is deletion-only")
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + head.UploadID
	before := e.keys(t, prefix)
	const want = "nothing to balance: version "

	for name, args := range map[string][]string{
		"analysis":        nil,
		"--format json":   {"--format", "json"},
		"--dry-run":       {"--dry-run"},
		"--execute --yes": {"--execute", "--yes"},
	} {
		t.Run(name, func(t *testing.T) {
			out, err := runOut(t, NewBalanceCmd(), append([]string{url, "--region", testRegion}, args...)...)
			require.NoError(t, err, out)
			assert.NotContains(t, out, "manifest has no shards")
			assert.Contains(t, out, want+head.UploadID+" holds no chunks, only the 1 path(s) it deletes")
			assert.Equal(t, before, e.keys(t, prefix), "nothing written or deleted")
		})
	}

	// The JSON report is a balanced analysis with no shards, alone on
	// stdout (#894).
	var stdout string
	captureStderr(t, func() {
		stdout = captureStdout(t, func() {
			c := NewBalanceCmd()
			c.SetArgs([]string{url, "--region", testRegion, "--format", "json"})
			c.SilenceUsage = true
			require.NoError(t, c.Execute())
		})
	})
	var report struct {
		IsBalanced     bool
		ShardStats     []json.RawMessage
		Recommendation string
	}
	require.NoError(t, json.Unmarshal([]byte(stdout), &report), stdout)
	assert.True(t, report.IsBalanced)
	assert.NotNil(t, report.ShardStats, "an empty list, not null")
	assert.Empty(t, report.ShardStats)
	assert.True(t, strings.HasPrefix(report.Recommendation, want), report.Recommendation)
}

// TestBalance_AVersionRecordingChunksButNoFilesIsntNothingToBalance pins
// the #2698 review: a damaged manifest that records chunks but no files
// and no shards holds chunks, so it isn't a version with nothing to
// balance. It still fails, exit 1, as it did before #2630, and doesn't say
// it "holds no chunks", exit 0.
func TestBalance_AVersionRecordingChunksButNoFilesIsntNothingToBalance(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "balance-damaged-2698"
	damaged, url := e.uploadChunked(t, prefix)
	require.NotEmpty(t, damaged.Chunks)
	damaged.Files, damaged.Shards = nil, nil
	data, err := damaged.ToJSONCompressed()
	require.NoError(t, err)
	e.putObject(t, manifest.UploadKey(prefix, damaged.UploadID, manifest.ManifestFileNameGZ), string(data))

	for name, args := range map[string][]string{
		"analysis":      nil,
		"--format json": {"--format", "json"},
	} {
		t.Run(name, func(t *testing.T) {
			out, err := runOut(t, NewBalanceCmd(), append([]string{url, "--region", testRegion}, args...)...)
			t.Log(out)
			require.Error(t, err, out)
			assert.Contains(t, out, "manifest has no shards", "the failure of before #2630")
			assert.NotContains(t, out, "holds no chunks")
		})
	}
}
