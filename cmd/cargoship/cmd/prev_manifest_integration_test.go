//go:build integration

package cmd

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestUpload_PrevManifestMustBeInTheDestination pins #1087. upload
// --incremental --prev-manifest took a previous manifest from anywhere, and the
// new version chained to an upload its own bucket and prefix don't hold, so
// restore later failed on a missing ancestor. A parent the destination can't
// fetch is a usage error (exit 2), and nothing is uploaded.
func TestUpload_PrevManifestMustBeInTheDestination(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test a\n"})
	_, err := e.upload(t, src, "first")
	require.NoError(t, err)
	id := uploadIDFromKeys(t, "first", e.keys(t, "first"))
	prev, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, "first", id)
	require.NoError(t, err)
	data, err := prev.ToJSON()
	require.NoError(t, err)
	prevPath := filepath.Join(t.TempDir(), "prev.json")
	require.NoError(t, os.WriteFile(prevPath, data, 0o600))

	require.NoError(t, os.WriteFile(filepath.Join(src, "b.txt"), []byte("cargoship-test b\n"), 0o600))

	// Another prefix in the same bucket.
	_, err = e.upload(t, src, "elsewhere", "--incremental", "--prev-manifest", prevPath)
	require.Error(t, err, "an incremental upload must not chain to a parent its destination can't fetch")
	assert.True(t, errors.Is(err, ErrUsage), "want a usage error (exit 2), got %v", err)
	assert.Empty(t, e.keys(t, "elsewhere"), "nothing may be uploaded")

	// The same prefix in another bucket.
	other := newUploadEmulator(t)
	_, err = other.upload(t, src, "first", "--incremental", "--prev-manifest", prevPath)
	require.Error(t, err, "an incremental upload must not chain to a parent in another bucket")
	assert.True(t, errors.Is(err, ErrUsage), "want a usage error (exit 2), got %v", err)
	assert.Empty(t, other.keys(t, "first"), "nothing may be uploaded")

	// The destination holds the parent: the incremental upload runs.
	_, err = e.upload(t, src, "first", "--incremental", "--prev-manifest", prevPath)
	require.NoError(t, err)
}
