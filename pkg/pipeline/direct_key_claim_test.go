package pipeline

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/chunking"
)

// TestDirectUploaderStage_BuildS3Key_DotDotNames pins #1335: a relative path
// that only starts with two dots ("..data/x.txt", a Kubernetes ConfigMap
// mount's layout) lies inside the source root and keeps its own key. Only ".."
// itself, or a leading ".." segment, leaves the root and falls back to the
// basename.
func TestDirectUploaderStage_BuildS3Key_DotDotNames(t *testing.T) {
	root := filepath.Join(string(filepath.Separator)+"src", "root")
	up := &DirectUploaderStage{config: &DirectUploaderConfig{Prefix: "p", UploadID: "u", SourcePath: root}}
	tests := []struct {
		name string
		path string
		want string
	}{
		{"root file", filepath.Join(root, "x.txt"), "p/uploads/u/files/x.txt"},
		{"..data dir", filepath.Join(root, "..data", "x.txt"), "p/uploads/u/files/..data/x.txt"},
		{"..timestamp dir", filepath.Join(root, "..2026_01", "y"), "p/uploads/u/files/..2026_01/y"},
		{"..name file", filepath.Join(root, "..x.txt"), "p/uploads/u/files/..x.txt"},
		{"... dir", filepath.Join(root, "...", "z"), "p/uploads/u/files/.../z"},
		{"outside the root", filepath.Join(string(filepath.Separator)+"src", "other", "x.txt"), "p/uploads/u/files/x.txt"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, up.buildS3Key(tc.path))
		})
	}
}

// TestDirectUploader_RefusesDuplicateKey pins #1335's defence in depth: a file
// whose key another file of the same upload already holds is refused before
// its PUT, rather than overwriting the first file's object while both are
// reported stored. Without a source root, keys are basenames, so a/x.txt and
// b/x.txt share one.
func TestDirectUploader_RefusesDuplicateKey(t *testing.T) {
	src := t.TempDir()
	a := filepath.Join(src, "a", "x.txt")
	b := filepath.Join(src, "b", "x.txt")
	for _, p := range []string{a, b} {
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o750))
		require.NoError(t, os.WriteFile(p, []byte("same size "+filepath.Base(filepath.Dir(p))), 0o600))
	}
	client := &mockS3Client{}
	builder := &captureBuilder{}
	stage, err := NewDirectUploaderStage(&DirectUploaderConfig{
		S3Client: client, Bucket: "bkt", Prefix: "pfx", UploadID: "u", ManifestBuilder: builder,
	}, nil, nil)
	require.NoError(t, err)
	stage.pool = NewAdaptiveWorkerPool(context.Background(), &AdaptiveWorkerPoolConfig{MaxWorkers: 1})
	defer stage.pool.Stop()

	ctx := context.Background()
	require.NoError(t, stage.uploadFile(ctx, chunking.File{Path: a, Size: 11}, ""))
	require.Equal(t, 1, client.GetPutObjectCalls())

	err = stage.uploadFile(ctx, chunking.File{Path: b, Size: 11}, "")
	require.Error(t, err, "a second file on the same key must be refused")
	assert.Contains(t, err.Error(), a)
	assert.Contains(t, err.Error(), "pfx/uploads/u/files/x.txt")
	assert.Equal(t, 1, client.GetPutObjectCalls(), "the refused file is never sent")
	assert.Equal(t, a, builder.path, "the refused file is not recorded")

	// The same file again (a retry of it) is not a collision.
	require.NoError(t, stage.uploadFile(ctx, chunking.File{Path: a, Size: 11}, ""))
	assert.Equal(t, 2, client.GetPutObjectCalls())
}
