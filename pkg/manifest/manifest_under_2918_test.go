package manifest

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestDownloadManifestUnder pins that DownloadManifestUnder reads the
// manifest at base only, whatever other spelling of its prefix holds one (the
// #2918 review, round 3, finding 2), and takes the upload ID it records as
// DownloadFromS3WithOptions does.
func TestDownloadManifestUnder(t *testing.T) {
	ctx := context.Background()
	manifestAt := func(id, file string) []byte {
		return gzipManifest(t, &Manifest{Version: ManifestVersion, UploadID: id, Bucket: "b", Prefix: "p/x",
			Files: []FileEntry{{Path: file, Size: 1, S3Key: "uploads/" + id + "/files/" + file}}})
	}
	client := newObjectStore(t, objectStore{
		"p/x/uploads/B/" + ManifestFileNameGZ:  manifestAt("B", "normal.txt"),
		"p/x//uploads/B/" + ManifestFileNameGZ: manifestAt("B", "legacy.txt"),
		"/p/x/uploads/B/" + ManifestFileNameGZ: manifestAt("B", "rooted.txt"),
		"p/x/uploads/C/" + ManifestFileNameGZ:  manifestAt("B", "copied.txt"),
	})
	for base, want := range map[string]string{"p/x/uploads/": "normal.txt", "p/x//uploads/": "legacy.txt",
		"/p/x/uploads/": "rooted.txt"} {
		m, src, err := DownloadManifestUnder(ctx, client, nil, "b", "p/x", base, "B", DownloadOptions{})
		require.NoError(t, err, base)
		require.Len(t, m.Files, 1, base)
		assert.Equal(t, want, m.Files[0].Path, "the manifest under %s", base)
		assert.Equal(t, base+"B/"+ManifestFileNameGZ, src.Key)
		assert.Equal(t, base[0] == '/', src.Rooted, base)
	}

	_, _, err := DownloadManifestUnder(ctx, client, nil, "b", "p/x", "p/y/uploads/", "B", DownloadOptions{})
	assert.True(t, IsNotFound(err), "none under that base: %v", err)

	_, _, err = DownloadManifestUnder(ctx, client, nil, "b", "p/x", "p/x/uploads/", "C", DownloadOptions{})
	var mismatch *UploadIDMismatchError
	require.True(t, errors.As(err, &mismatch), "a copy records another ID: %v", err)
	assert.Equal(t, "B", mismatch.Recorded)

	m, src, err := DownloadManifestUnder(ctx, client, nil, "b", "p/x", "p/x/uploads/", "C",
		DownloadOptions{AllowRelocated: true})
	require.NoError(t, err)
	assert.Equal(t, "C", m.UploadID, "re-rooted at the upload it is read as")
	assert.Equal(t, "B", src.RelocatedFrom)
}
