package pipeline

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/chunking"
)

// sparseFile creates path as a sparse file of size bytes, and skips the test
// where that would allocate the space for real.
func sparseFile(t *testing.T, path string, size int64) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("NTFS would allocate the file's space; the test needs a sparse file")
	}
	f, err := os.Create(path)
	require.NoError(t, err)
	require.NoError(t, f.Truncate(size))
	require.NoError(t, f.Close())
}

// TestChunkPartSize pins the multipart half of #1047. A chunk is streamed, so
// the upload can't size its parts from the object; 10,000 parts of 64 MiB capped
// it at 625 GiB, and a bigger chunk failed only after that much was sent. The
// part size is now chosen from the chunk, up front.
func TestChunkPartSize(t *testing.T) {
	const mib, gib, tib = int64(1 << 20), int64(1 << 30), int64(1 << 40)
	chunkOf := func(sizes ...int64) *chunking.Chunk {
		c := &chunking.Chunk{ID: 7}
		for _, s := range sizes {
			c.Files = append(c.Files, chunking.File{Size: s})
			c.TotalSize += s
		}
		return c
	}
	tests := []struct {
		name    string
		chunk   *chunking.Chunk
		wantErr bool
	}{
		{"small chunk keeps the configured size", chunkOf(10 * mib), false},
		{"just under the old 625 GiB cap", chunkOf(400 * gib), false},
		{"one 1 TiB file", chunkOf(tib), false},
		{"many files adding up to 2 TiB", chunkOf(tib, 512*gib, 512*gib), false},
		{"a split part counts its length", &chunking.Chunk{Files: []chunking.File{{Size: 4 * tib, Length: 100 * gib, TotalParts: 40}}}, false},
		{"beyond 10,000 parts of 5 GiB", chunkOf(60 * tib), true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := chunkPartSize(64*mib, tt.chunk)
			if tt.wantErr {
				assert.ErrorContains(t, err, "multipart limit")
				return
			}
			require.NoError(t, err)
			assert.GreaterOrEqual(t, got, 64*mib, "never below the configured size")
			assert.LessOrEqual(t, got, int64(maxPartSize))
			assert.Zero(t, got%mib, "whole MiB")
			parts := (archiveSizeBound(tt.chunk) + got - 1) / got
			assert.LessOrEqual(t, parts, int64(maxUploadParts), "the chunk's worst case must fit in 10,000 parts")
		})
	}
	small, err := chunkPartSize(64*mib, chunkOf(10*mib))
	require.NoError(t, err)
	assert.Equal(t, 64*mib, small, "a chunk that fits keeps the configured part size")
}

// TestArchiveSizeBound checks the bound covers what the archiver really writes
// for an incompressible chunk: the tar, padded, can't exceed it.
func TestArchiveSizeBound(t *testing.T) {
	dir := t.TempDir()
	var files []chunking.File
	for i, size := range []int{1, 511, 512, 513, 70_000} {
		p := filepath.Join(dir, "f"+string(rune('a'+i)))
		data := make([]byte, size)
		for j := range data {
			data[j] = byte(j*7 + i) // fixed pattern, no magic prefix
		}
		require.NoError(t, os.WriteFile(p, data, 0o600))
		files = append(files, chunking.File{Path: p, Size: int64(size)})
	}
	_, got := archiveFiles(t, dir, files)
	var tarBytes int64
	for _, data := range got {
		tarBytes += int64(len(data)) + 1024 // data plus header and block padding
	}
	assert.Less(t, tarBytes, archiveSizeBound(&chunking.Chunk{Files: files}))
}

// TestOversizeDirectFile pins the up-front check behind direct mode (#1047): it
// finds a file over the single-PUT limit unless the upload leaves it out.
func TestOversizeDirectFile(t *testing.T) {
	root := t.TempDir()
	big := filepath.Join(root, "sub", "big.dat")
	require.NoError(t, os.MkdirAll(filepath.Dir(big), 0o750))
	sparseFile(t, big, MaxSinglePutSize+1)
	require.NoError(t, os.WriteFile(filepath.Join(root, "small.txt"), []byte("cargoship-test small\n"), 0o600))

	tests := []struct {
		name string
		cfg  PipelineConfig
		want string
	}{
		{"found", PipelineConfig{}, big},
		{"excluded file", PipelineConfig{ExcludePatterns: []string{"*.dat"}}, ""},
		{"excluded directory", PipelineConfig{ExcludePatterns: []string{"sub"}}, ""},
		{"not in the include list", PipelineConfig{IncludeOnlyFiles: []string{"small.txt"}}, ""},
		{"in the include list", PipelineConfig{IncludeOnlyFiles: []string{filepath.Join("sub", "big.dat")}}, big},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, size, err := oversizeDirectFile(root, &tt.cfg)
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
			if tt.want != "" {
				assert.Equal(t, MaxSinglePutSize+1, size)
			}
		})
	}

	// The pipeline's choice: automatic direct mode falls back to chunks, an
	// explicit request fails before anything is sent.
	auto := &Pipeline{config: &PipelineConfig{}}
	fits, err := auto.directModeFits(root)
	require.NoError(t, err)
	assert.False(t, fits, "automatic direct mode must fall back to chunks")
	for _, cfg := range []*PipelineConfig{{EnableDirectUpload: true}, {ForceDirectUpload: true}} {
		_, err := (&Pipeline{config: cfg}).directModeFits(root)
		assert.ErrorContains(t, err, "5 GiB", "an explicit direct upload must refuse up front")
	}
	small := &Pipeline{config: &PipelineConfig{ForceDirectUpload: true, ExcludePatterns: []string{"*.dat"}}}
	fits, err = small.directModeFits(root)
	require.NoError(t, err)
	assert.True(t, fits)
}

// TestDirectUploader_RefusesFileOverSinglePutLimit pins the direct-mode half of
// #1047: one PutObject writes at most 5 GiB, and the direct uploader sent a
// larger file in full before S3 rejected it. It now fails that file before
// sending any of it.
func TestDirectUploader_RefusesFileOverSinglePutLimit(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "big.dat")
	const size = 5<<30 + 1
	sparseFile(t, path, size)

	ctx := context.Background()
	client := &mockS3Client{}
	input := make(chan *Job, 1)
	output := make(chan *Job, 1)
	up, err := NewDirectUploaderStage(&DirectUploaderConfig{
		S3Client: client, Bucket: "b", SourcePath: dir, UploadID: "u",
		Workers: 1, MaxRetries: 1, RetryDelay: time.Millisecond,
		WorkerPool: NewAdaptiveWorkerPool(ctx, &AdaptiveWorkerPoolConfig{InitialWorkers: 1, MaxWorkers: 1}),
	}, input, output)
	require.NoError(t, err)
	require.NoError(t, up.Start(ctx))
	input <- &Job{ID: 1, Chunk: chunking.Chunk{ID: 1, Files: []chunking.File{{Path: path, Size: size}}}}
	close(input)
	job := <-output
	require.NoError(t, up.Stop())

	require.Error(t, job.Error, "a file over 5 GiB was accepted for a single PUT")
	assert.ErrorContains(t, job.Error, "5 GiB")
	assert.Zero(t, client.GetPutObjectCalls(), "the file was sent before it was refused")
}
