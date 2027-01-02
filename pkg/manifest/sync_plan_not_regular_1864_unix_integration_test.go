//go:build integration && unix

package manifest

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestPrepareSyncPlan_ATrackedFileThatIsNowALink is #1864 for the library's
// sync plan: it scanned with ScanLocalFiles, which reports no skipped entry,
// so with TrackDeletes a file the previous version holds that is now a
// symbolic link was planned as deleted, unlike in sync and ghostship run.
func TestPrepareSyncPlan_ATrackedFileThatIsNowALink(t *testing.T) {
	bucket, _, client := getTestConfig(t)
	ctx := context.Background()
	prefix := fmt.Sprintf("plan-link-1864-%d", time.Now().UnixNano())
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	for _, name := range []string{"a.txt", "b.txt"} {
		require.NoError(t, os.WriteFile(filepath.Join(root, name), []byte("cargoship-test 1864 "+name+"\n"), 0o600))
	}
	tree, err := ScanLocalTree(root, nil)
	require.NoError(t, err)
	prev := &Manifest{Version: ManifestVersion, UploadID: "u-1864", Bucket: bucket, Prefix: prefix, SourcePath: root,
		CreatedAt: time.Now().Add(-time.Hour)}
	for _, f := range tree.Files {
		prev.Files = append(prev.Files, FileEntry{Path: filepath.Join(root, f.Path), Size: f.Size, ModTime: f.ModTime,
			S3Key: prefix + "/uploads/u-1864/" + f.Path, ObjectETag: "e", Mode: new(uint32(0o644))})
	}
	require.NoError(t, prev.UploadToS3(ctx, client, true))
	t.Cleanup(func() { cleanupS3Object(t, client, bucket, prefix+"/uploads/u-1864/"+ManifestFileNameGZ) })

	require.NoError(t, os.Remove(filepath.Join(root, "b.txt")))
	require.NoError(t, os.Symlink("a.txt", filepath.Join(root, "b.txt")))
	opts := &SyncOptions{TrackDeletes: true}
	plan, err := PrepareSyncPlan(ctx, client, bucket, prefix, root, opts)
	require.NoError(t, err)
	require.NotNil(t, plan.PreviousManifest, "the plan builds on the uploaded version")
	assert.Empty(t, plan.Delta.Deleted, "a link in place of a tracked file is no deletion")
	require.Len(t, plan.Delta.NotRegular, 1)
	assert.Equal(t, NotRegularPath{At: "b.txt", Type: fs.ModeSymlink, Files: 1}, plan.Delta.NotRegular[0])
	assert.Nil(t, opts.SkippedPaths, "the caller's options are left as they were")
}
