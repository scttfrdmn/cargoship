//go:build integration

package cmd

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestUpload_ADirectUploadPrintsNoShardPlan pins #1632 item 1: an upload that
// stores each file as its own object printed the chunked path's shard
// analysis, "Shard Count: N (auto-selected)" and a compression level, though
// it makes no chunk to shard or compress.
func TestUpload_ADirectUploadPrintsNoShardPlan(t *testing.T) {
	e := newUploadEmulator(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1632 a\n", "d/b.txt": "cargoship-test 1632 b\n"})
	tests := []struct {
		name   string
		flags  []string
		direct bool
	}{
		{"automatic", nil, true},
		{"--direct-upload", []string{"--direct-upload"}, true},
		{"--force-direct-upload", []string{"--force-direct-upload"}, true},
		{"--direct-upload=false", []string{"--direct-upload=false"}, false},
		{"--direct-upload-threshold-mb 0", []string{"--direct-upload-threshold-mb", "0"}, false},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			args := append([]string{src, fmt.Sprintf("s3://%s/p%d", e.bucket, i), "--region", testRegion, "--ignore-budget"}, tt.flags...)
			out, err := runOut(t, NewUploadCmd(), args...)
			require.NoError(t, err, out)
			if tt.direct {
				require.Contains(t, out, "Using direct upload mode", "the case must store direct")
				assert.Contains(t, out, "   Storage:           "+manifest.DirectStorageLabel+"\n")
				assert.Contains(t, out, "   Compression:       none (each file is stored as it is)\n")
				for _, chunked := range []string{"Auto-selected shard count", "Shard Count:", "Shard Strategy:", "Compression Level:"} {
					assert.NotContains(t, out, chunked)
				}
				return
			}
			require.NotContains(t, out, "Using direct upload mode", "the case must pack chunks")
			for _, chunked := range []string{"Auto-selected shard count", "Shard Count:", "Shard Strategy:", "Compression Level:"} {
				assert.Contains(t, out, chunked)
			}
			assert.NotContains(t, out, "Storage:  ")
		})
	}
}
