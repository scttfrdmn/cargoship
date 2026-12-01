package cmd

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// estimateComparison runs `estimate DIR --show-comparison ARGS...` on a tree
// of n small files and returns what it printed.
func estimateComparison(t *testing.T, n int, args ...string) string {
	t.Helper()
	dir := t.TempDir()
	for i := range n {
		require.NoError(t, os.WriteFile(filepath.Join(dir, fmt.Sprintf("f%04d.txt", i)), []byte("cargoship-test estimate comparison\n"), 0o600))
	}
	var err error
	out := drainStdout(t, func() {
		c := NewEstimateCmd()
		c.SetArgs(append([]string{dir, "--show-comparison", "--show-parallel=false", "--show-upload-optimization=false"}, args...))
		c.SetOut(os.Stderr)
		c.SetErr(os.Stderr)
		c.SilenceUsage = true
		err = c.Execute()
	})
	require.NoError(t, err, out)
	return out
}

// drainStdout is captureStdout that reads the pipe while fn runs. The
// comparison report is longer than a Windows pipe buffer, so a capture that
// reads only after fn returns blocks fn's writes for good.
func drainStdout(t *testing.T, fn func()) string {
	t.Helper()
	orig := os.Stdout
	rd, wr, err := os.Pipe()
	require.NoError(t, err)
	done := make(chan string)
	go func() {
		var buf bytes.Buffer
		_, _ = io.Copy(&buf, rd)
		done <- buf.String()
	}()
	os.Stdout = wr
	defer func() { os.Stdout = orig }()
	fn()
	_ = wr.Close()
	return <-done
}

// comparisonJSON is the part of `estimate --format json` these tests read.
type comparisonJSON struct {
	UploadMode string `json:"upload_mode"`
	Comparison struct {
		Naive struct {
			Monthly float64 `json:"total_monthly_cost"`
			Upload  float64 `json:"total_upload_cost"`
		} `json:"naive_upload_cost"`
		CargoShip struct {
			Monthly float64 `json:"total_monthly_cost"`
			Upload  float64 `json:"total_upload_cost"`
		} `json:"chunked_upload_cost"`
		Savings struct {
			Monthly    float64 `json:"total_monthly_savings"`
			Percentage float64 `json:"savings_percentage"`
			PutsSaved  int     `json:"put_requests_saved"`
		} `json:"savings_breakdown"`
		Stats struct {
			Chunks int `json:"estimated_chunks"`
		} `json:"file_stats"`
	} `json:"cost_comparison"`
}

// TestEstimate_ComparisonDirectMode pins #1310: --show-comparison promised the
// chunking savings ("80% reduction") for a tree that upload stores direct, one
// object per file, exactly as the naive upload it compares against. It now
// asks the pipeline's own direct-mode choice and prices such a tree as one
// object per file.
func TestEstimate_ComparisonDirectMode(t *testing.T) {
	t.Run("a small tree uploads direct", func(t *testing.T) {
		var got comparisonJSON
		out := estimateComparison(t, 3, "--format", "json", "--storage-class", "STANDARD_IA")
		require.NoError(t, json.Unmarshal([]byte(out), &got), out)
		assert.Equal(t, "direct", got.UploadMode)
		c := got.Comparison
		assert.Equal(t, c.Naive.Monthly, c.CargoShip.Monthly, "one object per file is the naive layout")
		assert.Equal(t, c.Naive.Upload, c.CargoShip.Upload)
		assert.Zero(t, c.Savings.Monthly)
		assert.Zero(t, c.Savings.Percentage)
		assert.Zero(t, c.Savings.PutsSaved)
		assert.Zero(t, c.Stats.Chunks)

		table := estimateComparison(t, 3, "--storage-class", "STANDARD_IA")
		assert.Contains(t, table, "Upload Mode:        direct (one object per file)")
		assert.Contains(t, table, "📦 CargoShip (direct upload, one object per file):")
		assert.Contains(t, table, "No savings: upload stores this tree direct")
		assert.Contains(t, table, "--direct-upload=false")
		assert.NotContains(t, table, "Chunked Archives")
		assert.NotContains(t, table, "Total Monthly Savings")
		assert.NotContains(t, table, "Estimated Chunks")
	})

	t.Run("a tree over the direct-mode file limit is chunked", func(t *testing.T) {
		var got comparisonJSON
		out := estimateComparison(t, 1001, "--format", "json", "--storage-class", "STANDARD_IA")
		require.NoError(t, json.Unmarshal([]byte(out), &got), out)
		assert.Equal(t, "chunked", got.UploadMode)
		assert.Positive(t, got.Comparison.Savings.Monthly, "unchanged: packing saves the minimum-size penalty")
		assert.Positive(t, got.Comparison.Stats.Chunks)

		table := estimateComparison(t, 1001, "--storage-class", "STANDARD_IA")
		assert.Contains(t, table, "📦 CargoShip (Chunked Archives):")
		assert.Contains(t, table, "Total Monthly Savings")
		assert.Contains(t, table, "Upload Mode:        chunked")
	})
}
