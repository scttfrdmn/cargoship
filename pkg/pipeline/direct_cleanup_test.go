package pipeline

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/chunking"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestDirectUploader_SentKeys: the stage lists the key of every file it sent a
// PUT for, stored or not, so a failed upload's cleanup can delete them
// (#1338). A file a resumed run skipped as stored is not listed.
func TestDirectUploader_SentKeys(t *testing.T) {
	src := t.TempDir()
	for _, name := range []string{"a.txt", "b.txt", "c.txt"} {
		require.NoError(t, os.WriteFile(filepath.Join(src, name), []byte("cargoship-test "+name), 0o600))
	}
	client := &mockS3Client{}
	stage, err := NewDirectUploaderStage(&DirectUploaderConfig{
		S3Client: client, Bucket: "bkt", Prefix: "pfx", UploadID: "u", SourcePath: src,
		MaxRetries: 1,
		Stored: func(_ context.Context, f chunking.File, _ string) (bool, error) {
			return filepath.Base(f.Path) == "c.txt", nil
		},
	}, nil, nil)
	require.NoError(t, err)
	stage.pool = NewAdaptiveWorkerPool(context.Background(), &AdaptiveWorkerPoolConfig{MaxWorkers: 1})
	defer stage.pool.Stop()

	ctx := context.Background()
	require.NoError(t, stage.uploadFile(ctx, chunking.File{Path: filepath.Join(src, "a.txt"), Size: 18}, ""))
	client.failAfter = client.GetPutObjectCalls() + 1 // the next PUT fails
	require.Error(t, stage.uploadFile(ctx, chunking.File{Path: filepath.Join(src, "b.txt"), Size: 18}, ""))
	require.NoError(t, stage.uploadFile(ctx, chunking.File{Path: filepath.Join(src, "c.txt"), Size: 18}, ""))

	assert.Equal(t, []string{"pfx/uploads/u/files/a.txt", "pfx/uploads/u/files/b.txt"}, stage.SentKeys(),
		"the stored file and the failed one are listed, the skipped one isn't")
}

// TestKeepStoredTransferMode: a resume keeps the mode its partial manifest's
// objects were stored in, whatever the automatic choice would be (#1338).
func TestKeepStoredTransferMode(t *testing.T) {
	chunked := &manifest.Manifest{
		Chunks: []manifest.ChunkEntry{{S3Key: "uploads/u/shard-0/chunk-1.tar.zst"}},
		Files:  []manifest.FileEntry{{Path: "/src/a", S3Key: "uploads/u/shard-0/chunk-1.tar.zst"}},
	}
	direct := &manifest.Manifest{Files: []manifest.FileEntry{
		{Path: "/src/a", S3Key: "pfx/uploads/u/files/a"},
		{Path: "/src/b"}, // scanned, not stored
	}}
	scannedOnly := &manifest.Manifest{Files: []manifest.FileEntry{{Path: "/src/a"}}}

	t.Run("chunks keep the upload chunked", func(t *testing.T) {
		cfg := &PipelineConfig{ForceDirectUpload: true, EnableDirectUpload: true}
		keepStoredTransferMode(cfg, chunked)
		assert.False(t, cfg.ForceDirectUpload)
		assert.False(t, cfg.EnableDirectUpload)
		assert.Negative(t, cfg.DirectUploadMaxFiles, "the automatic choice can't pick direct mode")
	})
	t.Run("stored files keep the upload direct", func(t *testing.T) {
		cfg := &PipelineConfig{DirectUploadMaxFiles: -1}
		keepStoredTransferMode(cfg, direct)
		assert.True(t, cfg.EnableDirectUpload)
	})
	t.Run("an encrypted manifest stays chunked", func(t *testing.T) {
		cfg := &PipelineConfig{EncryptManifest: true, DirectUploadMaxFiles: -1}
		keepStoredTransferMode(cfg, direct)
		assert.False(t, cfg.EnableDirectUpload, "#1037: an --encrypt-manifest upload never uses direct mode")
	})
	for name, m := range map[string]*manifest.Manifest{"nothing stored": scannedOnly, "no manifest": nil} {
		t.Run(name+" changes nothing", func(t *testing.T) {
			cfg := &PipelineConfig{DirectUploadMaxFiles: 1000}
			keepStoredTransferMode(cfg, m)
			assert.Equal(t, PipelineConfig{DirectUploadMaxFiles: 1000}, *cfg)
		})
	}
}
