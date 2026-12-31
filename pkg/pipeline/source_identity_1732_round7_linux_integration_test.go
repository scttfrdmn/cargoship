//go:build integration && linux

package pipeline

import (
	"context"
	"fmt"
	"io"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/chunking"
)

// TestPipeline_ReadsEachSMBMountOncePerRun pins every place the #1732
// security review's round 6 hands a run's smbMounts to, which round 7 found
// unpinned: a stage given none, or its own, or a read passed none, reads the
// mount table again, once for each identity it takes on an SMB mount. Over a
// whole Pipeline.Run, chunked and direct, the table is read once for the
// source's device. Each source takes one of the archiver's reads: the probe
// of an extensionless-type file (".dat") and the read of a chunk of fewer
// than three files, or the parallel read of a chunk of more. A split file's
// part is read by the mapped read, which a run doesn't reach (the chunker
// gives each part a chunk of its own), so that one is pinned at the stage.
func TestPipeline_ReadsEachSMBMountOncePerRun(t *testing.T) {
	run := func(t *testing.T, cfg *PipelineConfig, src string) {
		t.Helper()
		cfg.ScannerWorkers, cfg.ArchiverWorkers, cfg.UploaderWorkers, cfg.SourcePath = 2, 2, 1, src
		p, err := NewPipeline(cfg)
		require.NoError(t, err)
		r, err := runClosed(context.Background(), p, src)
		require.NoError(t, err)
		require.True(t, r.Success, "errors: %v", r.Errors)
	}
	for _, tc := range []struct {
		name  string
		files int
	}{
		{"chunked, two files to a chunk", 2},
		{"chunked, five files to a chunk", 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := t.TempDir()
			writeFiles1732(t, src, tc.files, 4096)
			opens := onSMB1732(t, src)
			run(t, &PipelineConfig{S3Bucket: "test-bucket"}, src)
			assert.Equal(t, int32(1), opens.Load(), "the mount table is read once in a run")
		})
	}

	t.Run("direct", func(t *testing.T) {
		client, bucket, region := directNamespaceClient(t)
		src := t.TempDir()
		writeFiles1732(t, src, 5, 4096)
		opens := onSMB1732(t, src)
		run(t, &PipelineConfig{
			S3Bucket: bucket, S3Prefix: fmt.Sprintf("smb-once-1732-%d", time.Now().UnixNano()), S3Region: region,
			UseRealS3: true, S3Client: client, S3PartSize: 5 * 1024 * 1024,
			UploadID: fmt.Sprintf("u-%d", time.Now().UnixNano()), EnableManifest: true, ForceDirectUpload: true,
		}, src)
		assert.Equal(t, int32(1), opens.Load(), "the mount table is read once in a run")
	})

	t.Run("a split file's part, read beside two other files", func(t *testing.T) {
		src := t.TempDir()
		writeFiles1732(t, src, 3, 4096)
		opens := onSMB1732(t, src)
		m := newSMBMounts()
		out := make(chan *Job, 10)
		s, err := NewScannerStage(&ScannerConfig{RootPath: src, Workers: 1, mounts: m}, out, nil)
		require.NoError(t, err)
		require.NoError(t, s.Start(context.Background()))
		var files []chunking.File
		for job := range out {
			files = append(files, job.Chunk.Files...)
		}
		require.NoError(t, s.Stop())
		require.Len(t, files, 3)
		require.Equal(t, int32(1), opens.Load(), "the scan reads the mount table once")

		// The first file's first half, as the chunker splits a file.
		files[0].Offset, files[0].Length, files[0].Size, files[0].PartIndex, files[0].TotalParts = 0, 2048, 2048, 0, 2
		stage, err := NewArchiverStage(&ArchiverConfig{Workers: 1, CompressionType: "zstd", SourcePath: src, mounts: m},
			make(chan *Job, 1), make(chan *Job, 1))
		require.NoError(t, err)
		defer func() { _ = stage.Stop() }()
		job := &Job{Chunk: chunking.Chunk{Files: files, FileCount: len(files), TotalSize: 2048 + 2*4096}}
		require.NoError(t, stage.Process(context.Background(), job))
		require.NoError(t, job.Error)
		require.NotNil(t, job.Archive)
		_, err = io.Copy(io.Discard, job.Archive)
		require.NoError(t, err)
		_ = job.Archive.Close()
		assert.Equal(t, int32(1), opens.Load(), "the archiver's reads use the scan's record")
	})
}
