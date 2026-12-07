package migration

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// TestPipelineConfig pins #1038 for migrate: the config starts from the shared
// upload defaults (per-file checksums, frames) and carries --compression-level,
// which used to be validated and then dropped.
func TestPipelineConfig(t *testing.T) {
	m := NewMigrator(&MigratorConfig{})
	want := pipeline.DefaultUploadConfig()
	tests := []struct {
		name       string
		level      int
		key        string
		wantPrefix string
		kmsKeyID   string
	}{
		{"content-aware default", 0, "dataset", "dataset", ""},
		{"pinned level", 19, "dataset/", "dataset", ""}, // #1012: one prefix form
		{"bucket root", 3, "", "", ""},
		{"kms key", 0, "dataset", "dataset", "alias/lab"}, // #1459
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := m.pipelineConfig(&MigrateRequest{CompressionLevel: tt.level, ShardCount: 4, StorageClass: "STANDARD_IA",
				KMSKeyID: tt.kmsKeyID},
				&S3Location{Bucket: "b", Key: tt.key}, "/src")
			assert.Equal(t, tt.level, cfg.CompressionLevel, "--compression-level must reach the archiver")
			assert.Equal(t, want.FileChecksums, cfg.FileChecksums)
			assert.Equal(t, want.FrameSize, cfg.FrameSize)
			assert.Equal(t, want.UseRealS3, cfg.UseRealS3)
			assert.Equal(t, want.EnableManifest, cfg.EnableManifest)
			assert.Equal(t, want.S3PartSize, cfg.S3PartSize)
			assert.Equal(t, tt.wantPrefix, cfg.S3Prefix)
			assert.Equal(t, 4, cfg.ShardCount)
			assert.Equal(t, "STANDARD_IA", cfg.S3StorageClass)
			assert.Equal(t, "/src", cfg.SourcePath)
			assert.Equal(t, tt.kmsKeyID, cfg.KMSKeyID, "#1459: --kms-key-id must reach the pipeline")
		})
	}
}

// TestPipelineConfig_PackChunks pins #1647: PackChunks turns automatic
// direct mode off, as pipeline.DisableAutoDirectUpload does, and without it
// the default stays.
func TestPipelineConfig_PackChunks(t *testing.T) {
	m := NewMigrator(&MigratorConfig{})
	dest := &S3Location{Bucket: "b", Key: "dataset"}
	packed := m.pipelineConfig(&MigrateRequest{ShardCount: 4, PackChunks: true}, dest, "/src")
	want := pipeline.DefaultUploadConfig()
	pipeline.DisableAutoDirectUpload(want)
	assert.Equal(t, want.DirectUploadMaxFiles, packed.DirectUploadMaxFiles)

	auto := m.pipelineConfig(&MigrateRequest{ShardCount: 4}, dest, "/src")
	assert.Equal(t, pipeline.DefaultUploadConfig().DirectUploadMaxFiles, auto.DirectUploadMaxFiles)
}
