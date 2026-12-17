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

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
)

// TestEstimate_ComparisonBillsTheMinimumOnEachSmallFile pins #2469's third
// item. --show-comparison billed STANDARD_IA's 128 KB minimum on the
// average file size: 1,001 files of 1 KiB beside 2 of 256 KiB average about
// 1.5 KiB, so all 1,003 were billed at 128 KiB, the 2 large ones included.
// S3 bills each object at the larger of its size and 128 KiB, and the scan
// knows each file's size.
func TestEstimate_ComparisonBillsTheMinimumOnEachSmallFile(t *testing.T) {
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
			"--format", "json", "--storage-class", "STANDARD_IA", "--offline-pricing", "--region", "us-east-1"})
		c.SetOut(os.Stderr)
		c.SetErr(os.Stderr)
		c.SilenceUsage = true
		err = c.Execute()
	})
	require.NoError(t, err, out)

	var got struct {
		UploadMode string `json:"upload_mode"`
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
	price := pricingfallback.StoragePrice(config.StorageClassStandardIA)
	const gib = 1 << 30
	billed := float64(1001*128*1024+2*256*1024) / gib
	assert.InDelta(t, billed*price, got.Comparison.Naive.Monthly, 1e-12,
		"the 1,001 small files at 128 KiB each and the 2 large ones at their size")
	// The tree's 1.5 MiB packs into 2 chunks, each of 128 KiB or more: billed at their size.
	require.Equal(t, 2, got.Comparison.FileStats.Chunks, out)
	assert.InDelta(t, float64(1001*1024+2*256*1024)/gib*price, got.Comparison.Chunked.Monthly, 1e-12,
		"the chunks at their size")
}
