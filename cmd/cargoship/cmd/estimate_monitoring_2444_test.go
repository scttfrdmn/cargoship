package cmd

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
)

// TestEstimate_ComparisonChargesTheMonitoringFeeOnEachLargeFile pins #2444.
// --show-comparison charged INTELLIGENT_TIERING's monitoring fee on all of a
// naive upload's files or none, by their average size, where S3 charges it on
// each object of 128 KB or more. 1,001 files of 1 KiB beside 2 of 256 KiB
// average about 1.5 KiB, so the fee was charged on none; S3 charges it on the
// 2. The scan knows each file's size, so the fee is charged on those.
func TestEstimate_ComparisonChargesTheMonitoringFeeOnEachLargeFile(t *testing.T) {
	dir := t.TempDir()
	small := []byte(strings.Repeat("s", 1024))
	for i := range 1001 {
		require.NoError(t, os.WriteFile(filepath.Join(dir, fmt.Sprintf("f%04d.txt", i)), small, 0o600))
	}
	large := []byte(strings.Repeat("L", 256*1024))
	for i := range 2 {
		require.NoError(t, os.WriteFile(filepath.Join(dir, fmt.Sprintf("large%d.bin", i)), large, 0o600))
	}
	var err error
	out := drainStdout(t, func() {
		c := NewEstimateCmd()
		c.SetArgs([]string{dir, "--show-comparison", "--show-parallel=false", "--show-upload-optimization=false",
			"--format", "json", "--storage-class", "INTELLIGENT_TIERING", "--offline-pricing", "--region", "us-east-1"})
		c.SetOut(os.Stderr)
		c.SetErr(os.Stderr)
		c.SilenceUsage = true
		err = c.Execute()
	})
	require.NoError(t, err, out)

	var got struct {
		UploadMode string `json:"upload_mode"`
		Estimate   struct {
			Storage struct {
				IntelligentTiering float64 `json:"intelligent_tiering"`
			} `json:"storage_costs"`
		} `json:"cost_estimate"`
		Comparison struct {
			Naive struct {
				Monthly float64 `json:"total_monthly_cost"`
			} `json:"naive_upload_cost"`
			Chunked struct {
				Monthly float64 `json:"total_monthly_cost"`
			} `json:"chunked_upload_cost"`
			FileStats struct {
				Chunks int `json:"estimated_chunks"`
			} `json:"file_stats"`
		} `json:"cost_comparison"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &got), out)
	require.Equal(t, "chunked", got.UploadMode, "over the direct-mode file limit")
	// INTELLIGENT_TIERING bills no minimum size, so each side's storage is
	// the headline's, and the rest of its month is the fee.
	monitoring := got.Comparison.Naive.Monthly - got.Estimate.Storage.IntelligentTiering
	assert.InDelta(t, 2*pricingfallback.IntelligentTieringMonitoringFee/1000, monitoring, 1e-12,
		"the fee on the 2 files of 128 KB or more")
	// The review of #2467: the chunks pay the fee too. The tree's 1.5 MiB
	// packs into 2 chunks, each of 128 KB or more.
	require.Equal(t, 2, got.Comparison.FileStats.Chunks, out)
	monitoring = got.Comparison.Chunked.Monthly - got.Estimate.Storage.IntelligentTiering
	assert.InDelta(t, 2*pricingfallback.IntelligentTieringMonitoringFee/1000, monitoring, 1e-12,
		"the fee on the 2 chunks")
}

// TestEstimate_SaysIntelligentTieringIsAnUpperBound pins #2444: the table
// prices INTELLIGENT_TIERING at its Frequent Access tier, which is the most
// it costs, and leaves its monitoring fee out; it says so.
func TestEstimate_SaysIntelligentTieringIsAnUpperBound(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "a.txt"), []byte("cargoship-test 2444\n"), 0o600))
	var err error
	out := drainStdout(t, func() {
		c := NewEstimateCmd()
		c.SetArgs([]string{dir, "--show-parallel=false", "--show-upload-optimization=false", "--offline-pricing",
			"--region", "us-east-1"})
		c.SetOut(os.Stderr)
		c.SetErr(os.Stderr)
		c.SilenceUsage = true
		err = c.Execute()
	})
	require.NoError(t, err, out)
	assert.Contains(t, out, "INTELLIGENT_TIERING is priced at its Frequent Access tier, STANDARD's price, the most it "+
		"costs: objects S3 moves\nto its colder tiers cost less. Its monitoring fee isn't in this table; "+
		"--show-comparison counts it.\n")
}
