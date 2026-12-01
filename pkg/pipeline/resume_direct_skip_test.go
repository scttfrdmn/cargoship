package pipeline

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/chunking"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// directStoredState is a direct upload's partial manifest: a and b were stored
// as their own objects, c was scanned but not stored.
func directStoredState() *manifest.Manifest {
	return &manifest.Manifest{Files: []manifest.FileEntry{
		{Path: "/src/a", Size: 1, ModTime: t0, S3Key: "pfx/uploads/u/files/a"},
		{Path: "/src/b", Size: 2, ModTime: t0, S3Key: "pfx/uploads/u/files/b"},
		{Path: "/src/c", Size: 3, ModTime: t0},
	}}
}

// TestDirectFileStored pins #1318 at the unit level: a resumed direct upload
// may skip a file only when the interrupted run stored it, unchanged, at the
// key this run would use; with SkipExisting the object must also still be
// there at the recorded size.
func TestDirectFileStored(t *testing.T) {
	a := chunking.File{Path: "/src/a", Size: 1, ModTime: t0}
	notFound := &types.NotFound{}
	tests := []struct {
		name         string
		resume, skip bool
		file         chunking.File
		key          string
		head         *fakeHead
		want         bool
		wantErr      bool
	}{
		{name: "not resuming", file: a, key: "pfx/uploads/u/files/a", head: &fakeHead{}},
		{name: "stored, unchanged", resume: true, file: a, key: "pfx/uploads/u/files/a", head: &fakeHead{}, want: true},
		{name: "never stored", resume: true, file: chunking.File{Path: "/src/c", Size: 3, ModTime: t0}, key: "pfx/uploads/u/files/c", head: &fakeHead{}},
		{name: "unknown file", resume: true, file: chunking.File{Path: "/src/new", Size: 1, ModTime: t0}, key: "pfx/uploads/u/files/new", head: &fakeHead{}},
		{name: "modified size", resume: true, file: chunking.File{Path: "/src/a", Size: 9, ModTime: t0}, key: "pfx/uploads/u/files/a", head: &fakeHead{}},
		{name: "modified mtime", resume: true, file: chunking.File{Path: "/src/a", Size: 1, ModTime: t0.Add(time.Second)}, key: "pfx/uploads/u/files/a", head: &fakeHead{}},
		{name: "stored at another key", resume: true, file: a, key: "pfx/uploads/other/files/a", head: &fakeHead{}},
		{name: "skip-existing, object present", resume: true, skip: true, file: a, key: "pfx/uploads/u/files/a", head: &fakeHead{size: 1}, want: true},
		{name: "skip-existing, wrong size", resume: true, skip: true, file: a, key: "pfx/uploads/u/files/a", head: &fakeHead{size: 7}},
		{name: "skip-existing, object gone", resume: true, skip: true, file: a, key: "pfx/uploads/u/files/a", head: &fakeHead{err: notFound}},
		{name: "skip-existing, head fails", resume: true, skip: true, file: a, key: "pfx/uploads/u/files/a", head: &fakeHead{err: errors.New("boom")}, wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p := &Pipeline{config: &PipelineConfig{ResumeMode: tc.resume, SkipExisting: tc.skip}}
			if tc.resume {
				p.resumeIdx = newResumeIndex(directStoredState())
			}
			got, err := p.directFileStored(context.Background(), tc.file, tc.key, tc.head, "bkt")
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
			if tc.skip && len(tc.head.keys) > 0 {
				assert.Equal(t, tc.key, tc.head.keys[0], "the stored object is checked at its full key")
			}
		})
	}
}

// TestDirectUploader_SkipsStoredFile: the stage sends no PUT for a file its
// Stored check reports, and counts it as done (#1318).
func TestDirectUploader_SkipsStoredFile(t *testing.T) {
	src := t.TempDir()
	path := filepath.Join(src, "a.txt")
	require.NoError(t, os.WriteFile(path, []byte("stored already"), 0o600))
	client := &mockS3Client{}
	builder := &captureBuilder{}
	var asked []string
	stage, err := NewDirectUploaderStage(&DirectUploaderConfig{
		S3Client: client, Bucket: "bkt", Prefix: "pfx", UploadID: "u", SourcePath: src,
		ManifestBuilder: builder,
		Stored: func(_ context.Context, f chunking.File, key string) (bool, error) {
			asked = append(asked, key)
			return true, nil
		},
	}, nil, nil)
	require.NoError(t, err)
	stage.pool = NewAdaptiveWorkerPool(context.Background(), &AdaptiveWorkerPoolConfig{MaxWorkers: 1})
	defer stage.pool.Stop()

	require.NoError(t, stage.uploadFile(context.Background(), chunking.File{Path: path, Size: 14, ModTime: t0}, ""))
	assert.Equal(t, 0, client.GetPutObjectCalls(), "a stored file is not sent again")
	assert.Equal(t, []string{"pfx/uploads/u/files/a.txt"}, asked)
	assert.False(t, builder.updateCalled, "its manifest entry, from the partial manifest, is left as it is")
	assert.Equal(t, int64(1), stage.GetSkippedFiles())
	assert.Equal(t, int64(0), stage.GetUploadedFiles())

	stage.config.Stored = func(context.Context, chunking.File, string) (bool, error) { return false, errors.New("head: boom") }
	require.ErrorContains(t, stage.uploadFile(context.Background(), chunking.File{Path: path, Size: 14, ModTime: t0}, ""), "boom")
	assert.Equal(t, 0, client.GetPutObjectCalls(), "a failed check sends nothing")
}
