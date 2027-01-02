package pipeline

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/chunking"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// storeOneDirect sends path, a file of src, through a direct uploader stage
// over client, recording to builder, and returns the stage and the job's
// error.
func storeOneDirect(t *testing.T, client *mockS3Client, builder *manifest.Builder, src, path string) (*DirectUploaderStage, error) {
	t.Helper()
	ctx := context.Background()
	info, err := os.Stat(path)
	require.NoError(t, err)
	input, output := make(chan *Job, 1), make(chan *Job, 1)
	up, err := NewDirectUploaderStage(&DirectUploaderConfig{
		S3Client: client, Bucket: "b", SourcePath: src, UploadID: "u",
		FileChecksums: true, ManifestBuilder: builder,
		Workers: 1, MaxRetries: 3, RetryDelay: time.Millisecond,
		WorkerPool: NewAdaptiveWorkerPool(ctx, &AdaptiveWorkerPoolConfig{
			InitialWorkers: 1, MaxWorkers: 1, EnableAdaptive: false,
		}),
	}, input, output)
	require.NoError(t, err)
	require.NoError(t, up.Start(ctx))
	input <- &Job{ID: 1, Chunk: chunking.Chunk{ID: 1, Files: []chunking.File{
		{Path: path, Size: info.Size(), ModTime: info.ModTime()},
	}}}
	close(input)
	job := <-output
	require.NoError(t, up.Stop())
	return up, job.Error
}

// TestDirectUploader_RefusesAPutThatGivesNoETag pins #3170: a direct file
// records the ETag S3 gave its PUT (#2700), which a resume compares the
// object with, and FromJSON refuses a direct file that records none. A PUT
// answered with no ETag was recorded as stored all the same, with none. S3
// gives one for every PUT, so one without it comes through an endpoint that
// drops the header: the upload fails, naming the object and the file, with
// nothing recorded as stored, and isn't sent again, which would get no ETag
// either. A resume sends the file again.
func TestDirectUploader_RefusesAPutThatGivesNoETag(t *testing.T) {
	src := t.TempDir()
	path := filepath.Join(src, "a.txt")
	require.NoError(t, os.WriteFile(path, []byte("direct bytes"), 0o600))
	info, err := os.Stat(path)
	require.NoError(t, err)
	builder, err := manifest.NewBuilder("u", src, "b", "", "r")
	require.NoError(t, err)
	builder.AddFile(manifest.FileEntry{Path: path, Size: info.Size(), ModTime: info.ModTime()})

	client := &mockS3Client{noETag: true}
	up, jobErr := storeOneDirect(t, client, builder, src, path)
	require.Error(t, jobErr)
	assert.Contains(t, jobErr.Error(), "S3 gave no ETag for the PUT of s3://b/"+up.buildS3Key(path)+", the object of "+path)
	assert.Contains(t, jobErr.Error(), "an endpoint in front of S3 that drops the ETag header")
	assert.Equal(t, 1, client.putObjectCalls, "a PUT that gives no ETag isn't sent again")

	snap, err := builder.SnapshotJSON()
	require.NoError(t, err)
	partial, err := manifest.FromJSON(snap.JSON)
	require.NoError(t, err, "the partial manifest a resume reads")
	require.Len(t, partial.Files, 1)
	assert.Empty(t, partial.Files[0].S3Key, "nothing is recorded as stored")
	assert.Empty(t, partial.Files[0].ObjectETag)

	// A resume, from the partial manifest, through a store that gives ETags:
	// it keeps what the partial manifest records as stored, none, and its
	// scan adds the file again.
	resumed, err := manifest.NewBuilderFromExisting(partial)
	require.NoError(t, err)
	resumed.AddFile(manifest.FileEntry{Path: path, Size: info.Size(), ModTime: info.ModTime()})
	_, jobErr = storeOneDirect(t, &mockS3Client{}, resumed, src, path)
	require.NoError(t, jobErr)
	data, err := resumed.Build().ToJSON()
	require.NoError(t, err)
	final, err := manifest.FromJSON(data)
	require.NoError(t, err, "the file is stored, and recorded with its ETag")
	require.Len(t, final.Files, 1)
	assert.NotEmpty(t, final.Files[0].S3Key)
	assert.Equal(t, `"e"`, final.Files[0].ObjectETag)
	assert.False(t, strings.Contains(string(data), `"object_etag": ""`))
}
