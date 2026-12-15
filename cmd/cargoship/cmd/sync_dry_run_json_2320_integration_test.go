//go:build integration

package cmd

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestSyncJSON_DryRunAndDirectAreTheDatasets pins #2320: sync --dry-run --json
// with no changes printed no "dry_run", though the help says a dry run sets
// it, and every dry run and no-change run said "direct": false, a dataset
// whose versions are one object a file included. direct is now how the
// dataset stores its files, or how the sync would.
func TestSyncJSON_DryRunAndDirectAreTheDatasets(t *testing.T) {
	e := newUploadEmulator(t)

	t.Run("direct dataset", func(t *testing.T) {
		src := writeSourceTree(t, map[string]string{"one.txt": "cargoship-test 2320 one\n"})
		dest := "s3://" + e.bucket + "/dry-direct-2320"
		v1, err := runJSONCmd(t, NewSyncCmd(), src, dest, "--ignore-budget")
		require.NoError(t, err)
		require.True(t, v1.Direct, "a one-file tree is stored direct")

		same, err := runJSONCmd(t, NewSyncCmd(), src, dest, "--dry-run")
		require.NoError(t, err)
		assert.True(t, same.DryRun, "a dry run with no changes is a dry run")
		assert.True(t, same.Unchanged)
		assert.True(t, same.Direct, "the dataset is stored direct")

		same, err = runJSONCmd(t, NewSyncCmd(), src, dest, "--ignore-budget")
		require.NoError(t, err)
		assert.False(t, same.DryRun)
		assert.True(t, same.Unchanged)
		assert.True(t, same.Direct, "the dataset is stored direct")

		require.NoError(t, os.WriteFile(filepath.Join(src, "two.txt"), []byte("cargoship-test 2320 two\n"), 0o600))
		dry, err := runJSONCmd(t, NewSyncCmd(), src, dest, "--dry-run")
		require.NoError(t, err)
		assert.True(t, dry.DryRun)
		assert.Equal(t, int64(1), dry.Files)
		assert.True(t, dry.Direct, "the next version keeps the dataset's direct objects")
	})

	t.Run("chunked dataset", func(t *testing.T) {
		src := writeSourceTree(t, map[string]string{"one.txt": "cargoship-test 2320 chunked one\n"})
		dest := "s3://" + e.bucket + "/dry-chunked-2320"
		v1, err := runJSONCmd(t, NewSyncCmd(), src, dest, "--ignore-budget", "--compression-level", "3")
		require.NoError(t, err)
		require.False(t, v1.Direct, "--compression-level packs the tree into chunks")

		require.NoError(t, os.WriteFile(filepath.Join(src, "two.txt"), []byte("cargoship-test 2320 chunked two\n"), 0o600))
		dry, err := runJSONCmd(t, NewSyncCmd(), src, dest, "--dry-run")
		require.NoError(t, err)
		assert.True(t, dry.DryRun)
		assert.False(t, dry.Direct, "the next version keeps the dataset's chunks")
	})

	t.Run("first version", func(t *testing.T) {
		src := writeSourceTree(t, map[string]string{"one.txt": "cargoship-test 2320 first\n"})
		dry, err := runJSONCmd(t, NewSyncCmd(), src, "s3://"+e.bucket+"/dry-first-2320", "--dry-run")
		require.NoError(t, err)
		assert.True(t, dry.DryRun)
		assert.True(t, dry.Direct, "a one-file tree would be stored direct")

		dry, err = runJSONCmd(t, NewSyncCmd(), src, "s3://"+e.bucket+"/dry-first-2320", "--dry-run", "--compression-level", "3")
		require.NoError(t, err)
		assert.False(t, dry.Direct, "--compression-level would pack it into chunks")
	})
}

// TestUploadJSON_UnchangedIsTheDatasetsMode pins #2320's sibling in upload:
// upload --incremental --json with no changes said "direct": false of a
// predecessor stored direct.
func TestUploadJSON_UnchangedIsTheDatasetsMode(t *testing.T) {
	e := newUploadEmulator(t)
	src := writeSourceTree(t, map[string]string{"one.txt": "cargoship-test 2320 upload one\n"})
	const prefix = "unchanged-2320"
	dest := "s3://" + e.bucket + "/" + prefix
	v1, err := runJSONCmd(t, NewUploadCmd(), src, dest, "--ignore-budget")
	require.NoError(t, err)
	require.True(t, v1.Direct)

	same, err := runJSONCmd(t, NewUploadCmd(), src, dest, "--ignore-budget", "--incremental",
		"--prev-manifest", e.prevManifestFile(t, prefix, v1.UploadID))
	require.NoError(t, err)
	assert.True(t, same.Unchanged)
	assert.True(t, same.Direct, "the upload it follows is stored direct")
}
