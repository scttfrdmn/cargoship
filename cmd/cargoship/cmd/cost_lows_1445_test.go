package cmd

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestEstimate_EmptyDirectory pins #1445: estimate always built one mock
// archive, so "No files found to archive" was unreachable. An empty directory
// was estimated at 0 GB, and --show-comparison --format json failed with
// "json: unsupported value: NaN" (the average file size, 0/0).
func TestEstimate_EmptyDirectory(t *testing.T) {
	tests := []struct {
		name string
		args []string
		// notice is where "No files found to archive" goes: stderr for JSON,
		// so stdout stays parseable.
		jsonOut bool
	}{
		{"table", nil, false},
		{"table with comparison", []string{"--show-comparison"}, false},
		{"json", []string{"--format", "json"}, true},
		{"json with comparison", []string{"--show-comparison", "--format", "json"}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			var err error
			var stdout string
			stderr := captureStderr(t, func() {
				stdout = captureStdout(t, func() {
					c := NewEstimateCmd()
					c.SetArgs(append([]string{dir, "--offline-pricing", "--region", "us-east-1"}, tt.args...))
					c.SetOut(os.Stderr)
					c.SetErr(os.Stderr)
					c.SilenceUsage = true
					err = c.Execute()
				})
			})
			require.NoError(t, err, "stdout:\n%s\nstderr:\n%s", stdout, stderr)
			if tt.jsonOut {
				// #2320: a document of zeros, not an empty stdout a JSON
				// reader fails on.
				var got struct {
					Estimate struct {
						TotalUploadCost  *float64 `json:"total_upload_cost"`
						TotalMonthlyCost *float64 `json:"total_monthly_cost"`
						ArchiveCount     *int     `json:"archive_count"`
						Region           string   `json:"region"`
						StorageClass     string   `json:"storage_class"`
					} `json:"cost_estimate"`
					SizeBasis string `json:"size_basis"`
				}
				require.NoError(t, json.Unmarshal([]byte(stdout), &got), "stdout is not one JSON document:\n%s\nstderr:\n%s", stdout, stderr)
				require.NotNil(t, got.Estimate.TotalUploadCost)
				require.NotNil(t, got.Estimate.TotalMonthlyCost)
				require.NotNil(t, got.Estimate.ArchiveCount)
				assert.Zero(t, *got.Estimate.TotalUploadCost)
				assert.Zero(t, *got.Estimate.TotalMonthlyCost)
				assert.Zero(t, *got.Estimate.ArchiveCount)
				assert.Equal(t, "us-east-1", got.Estimate.Region)
				assert.Equal(t, "STANDARD", got.Estimate.StorageClass)
				assert.Equal(t, "uncompressed", got.SizeBasis)
				assert.Contains(t, stderr, "No files found to archive")
			} else {
				assert.Contains(t, stdout, "No files found to archive")
				assert.NotContains(t, stdout, "Cost Estimate for")
			}
		})
	}
}

// TestEstimate_OnlyEmptyFiles: files of 0 bytes are files to archive, and
// their estimate is $0, not a NaN that JSON can't encode (the prefix
// optimization's size variation was 0/0).
func TestEstimate_OnlyEmptyFiles(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "empty.dat"), nil, 0o600))
	var err error
	stdout := captureStdout(t, func() {
		c := NewEstimateCmd()
		c.SetArgs([]string{dir, "--offline-pricing", "--region", "us-east-1", "--format", "json", "--show-comparison"})
		c.SetOut(os.Stderr)
		c.SetErr(os.Stderr)
		c.SilenceUsage = true
		err = c.Execute()
	})
	require.NoError(t, err)
	var got map[string]any
	require.NoError(t, json.Unmarshal([]byte(stdout), &got), stdout)
	assert.Contains(t, got, "cost_estimate")
	assert.Contains(t, got, "cost_comparison")
}
