package cmd

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoshipconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/launch"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// writeFiles writes n small files under a new directory and returns it.
func writeFiles(t *testing.T, n int) string {
	t.Helper()
	dir := t.TempDir()
	for i := range n {
		require.NoError(t, os.WriteFile(filepath.Join(dir, fmt.Sprintf("f%04d.txt", i)),
			[]byte(fmt.Sprintf("cargoship-test #1798 %d\n", i)), 0o600))
	}
	return dir
}

// TestNewSyncPipelineConfig_KeepsTheParentsMode pins the #1798 review's I1:
// an incremental keeps the transfer mode of the dataset it builds on, so a
// chunk-only flag on an incremental of a direct dataset doesn't mix it, and
// one with no flag on a chunked dataset doesn't either. A full version
// chooses afresh, and a chunk-only flag packs it.
func TestNewSyncPipelineConfig_KeepsTheParentsMode(t *testing.T) {
	small := writeFiles(t, 3)
	many := writeFiles(t, 1001) // over the 1,000-file direct-mode limit
	flags := []string{"--shard-count"}
	tests := []struct {
		name       string
		src        string
		parentMode string
		chunkFlags []string
		encrypt    bool
		wantDirect bool
	}{
		{"a full version of a small tree goes direct", small, "", nil, false, true},
		{"a full version with a chunk flag packs", small, "", flags, false, false},
		{"an incremental of a direct dataset with a chunk flag stays direct", small, resume.TransferModeDirect, flags, false, true},
		{"an incremental of a direct dataset stays direct past the thresholds", many, resume.TransferModeDirect, nil, false, true},
		{"an incremental of a chunked dataset stays chunked", small, resume.TransferModeChunked, nil, false, false},
		{"an encrypted manifest packs, whatever the dataset", small, resume.TransferModeDirect, nil, true, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := syncPipelineParams{bucket: "b", prefix: "p", shardCount: 10, sourcePath: tt.src,
				parentMode: tt.parentMode, chunkFlags: tt.chunkFlags}
			if tt.encrypt {
				p.enc = syncEncryption{kmsKeyID: "arn:aws:kms:us-east-1:111122223333:key/k", encryptManifest: true}
			}
			cfg := newSyncPipelineConfig(p)
			direct, err := pipeline.PlanDirectUpload(context.Background(), cfg, tt.src)
			require.NoError(t, err)
			assert.Equal(t, tt.wantDirect, direct)
		})
	}
}

// TestParentTransferMode: the merged dataset an incremental builds on is
// direct when it records files and no chunks, chunked when it has chunks, as a
// mixed one does, and neither when it stores nothing.
func TestParentTransferMode(t *testing.T) {
	direct := &manifest.Manifest{Files: []manifest.FileEntry{{Path: "a", S3Key: "uploads/u/files/a"}}}
	chunked := &manifest.Manifest{Files: []manifest.FileEntry{{Path: "a"}}, Chunks: []manifest.ChunkEntry{{ID: 0}}, TotalChunks: 1}
	mixed := &manifest.Manifest{Files: []manifest.FileEntry{{Path: "a", S3Key: "uploads/u/files/a"}, {Path: "b"}},
		Chunks: []manifest.ChunkEntry{{ID: 0}}}
	assert.Empty(t, parentTransferMode(nil))
	assert.Empty(t, parentTransferMode(&manifest.Manifest{DeletedPaths: []string{"a"}}), "deletions only")
	assert.Equal(t, resume.TransferModeDirect, parentTransferMode(direct))
	assert.Equal(t, resume.TransferModeChunked, parentTransferMode(chunked))
	assert.Equal(t, resume.TransferModeChunked, parentTransferMode(mixed))
}

// TestBuildRunPlan_CarriesChunkFlags pins the #1798 review's d2: a
// config-mode ghostship run (--config-url or --config) builds its sources in
// buildRunPlan, which dropped the chunk-only flags set on the command line
// with no test to see it.
func TestBuildRunPlan_CarriesChunkFlags(t *testing.T) {
	cfg := &launch.GhostShipConfig{
		ID: "box-id", WriterID: "lab-nas-1", S3Config: cargoshipconfig.S3Config{Bucket: "b"},
		WatchPaths: []launch.WatchPath{{Path: "/data/a"}, {Path: "/data/b"}},
	}
	d := runDefaults{region: "us-west-2", storageClass: "STANDARD", shardCount: 4, shardStrategy: "round-robin",
		chunkFlags: []string{"--shard-count"}}
	_, sources, _, err := buildRunPlan(cfg, "", false, d)
	require.NoError(t, err)
	require.Len(t, sources, 2)
	for _, s := range sources {
		assert.Equal(t, []string{"--shard-count"}, s.chunkFlags, "source %s", s.sourcePath)
		pp := ghostshipPipelineParams(s, nil, manifest.SyncTypeFull, "", nil, "", 1)
		assert.Equal(t, []string{"--shard-count"}, pp.chunkFlags, "source %s", s.sourcePath)
	}
}

// TestChunkFlagsSet pins the #1798 review's N4: --compression-level 0 is the
// default, content-aware selection, so it isn't a chunk-only flag. Upload
// packed a small tree into chunks for it, and refused it with --direct-upload.
func TestChunkFlagsSet(t *testing.T) {
	tests := []struct {
		args []string
		want []string
	}{
		{nil, nil},
		{[]string{"--compression-level", "0"}, nil},
		{[]string{"--compression-level=0", "--shard-count", "4"}, []string{"--shard-count"}},
		{[]string{"--compression-level", "9"}, []string{"--compression-level"}},
	}
	for _, tt := range tests {
		for name, newCmd := range map[string]func() *cobra.Command{"upload": NewUploadCmd, "sync": NewSyncCmd} {
			c := newCmd()
			require.NoError(t, c.ParseFlags(tt.args))
			assert.Equal(t, tt.want, chunkFlagsSet(c), "%s %v", name, tt.args)
		}
	}
}
