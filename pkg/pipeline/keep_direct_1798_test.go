package pipeline

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestKeepDirectUpload pins the #1798 review's I1 in the pipeline: an
// incremental of a direct dataset stays direct whatever the thresholds say of
// the tree now, but never with an encrypted manifest (#1037), and
// RequireChunkedUpload and DisableAutoDirectUpload still win.
func TestKeepDirectUpload(t *testing.T) {
	dir := t.TempDir()
	for i := range 1001 { // over the 1,000-file limit of the automatic choice
		require.NoError(t, os.WriteFile(filepath.Join(dir, fmt.Sprintf("f%04d.txt", i)), []byte("cargoship-test #1798"), 0o600))
	}
	tests := []struct {
		name       string
		set        func(*PipelineConfig)
		wantDirect bool
	}{
		{"the automatic choice packs this many files", func(*PipelineConfig) {}, false},
		{"kept direct, it stays direct", KeepDirectUpload, true},
		{"kept direct with an encrypted manifest, it packs", func(c *PipelineConfig) {
			KeepDirectUpload(c)
			c.EncryptManifest = true
		}, false},
		{"RequireChunkedUpload wins", func(c *PipelineConfig) {
			KeepDirectUpload(c)
			RequireChunkedUpload(c)
		}, false},
		{"DisableAutoDirectUpload wins, in either order", func(c *PipelineConfig) {
			DisableAutoDirectUpload(c)
			KeepDirectUpload(c)
		}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := DefaultUploadConfig()
			tt.set(cfg)
			direct, err := PlanDirectUpload(context.Background(), cfg, dir)
			require.NoError(t, err)
			assert.Equal(t, tt.wantDirect, direct)
		})
	}
}
