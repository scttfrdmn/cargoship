//go:build integration

package cmd

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// twoRoots writes directory A (x.txt, y.txt) and directory B (the same x.txt,
// a changed y.txt), #1713's repro, and returns them.
func twoRoots(t *testing.T) (a, b string) {
	t.Helper()
	a, b = filepath.Join(t.TempDir(), "A"), filepath.Join(t.TempDir(), "B")
	for dir, y := range map[string]string{a: "cargoship-test 1713 y, v1\n", b: "cargoship-test 1713 y, v2\n"} {
		require.NoError(t, os.MkdirAll(dir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "x.txt"), []byte("cargoship-test 1713 x\n"), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "y.txt"), []byte(y), 0o600))
	}
	return a, b
}

// TestUpload_IncrementalFromAnotherRootIsRefused pins the upload half of
// #1713. `upload --incremental --prev-manifest` of a version uploaded from
// directory A, run on directory B, recorded a version of B on a version of A.
// The chain merges files by their whole path, so a restore brought A's y.txt,
// which B's replaced, back beside it, and wrote A's files under A's whole
// path. It exited 0. It is now a usage error that stores nothing, unless
// --allow-mixed-roots, the flag the read side takes, asks for that chain.
func TestUpload_IncrementalFromAnotherRootIsRefused(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	a, b := twoRoots(t)
	rootOf := func(dir string) string {
		t.Helper()
		r, err := manifest.ResolveSourceRoot(dir)
		require.NoError(t, err)
		return filepath.ToSlash(r.Resolved)
	}

	t.Run("refused", func(t *testing.T) {
		const prefix = "mixed-roots-upload-1713"
		_, err := e.upload(t, a, prefix)
		require.NoError(t, err)
		v1 := e.newUploadID(t, prefix)
		before := e.keys(t, prefix)

		out, err := e.upload(t, b, prefix, "--incremental", "--prev-manifest", e.prevManifestFile(t, prefix, v1))
		require.Error(t, err, "a version of B built on a version of A restores A's replaced files: %s", out)
		assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
		assert.ErrorContains(t, err, v1)
		assert.ErrorContains(t, err, rootOf(a), "the refusal names the root --prev-manifest was uploaded from")
		assert.ErrorContains(t, err, rootOf(b), "and the directory being uploaded")
		assert.ErrorContains(t, err, "--allow-mixed-roots")
		assert.ElementsMatch(t, before, e.keys(t, prefix), "a refused upload stores nothing")
	})

	t.Run("allowed with --allow-mixed-roots", func(t *testing.T) {
		const prefix = "mixed-roots-upload-1713-allowed"
		_, err := e.upload(t, a, prefix)
		require.NoError(t, err)
		v1 := e.newUploadID(t, prefix)

		out, err := e.upload(t, b, prefix, "--incremental", "--prev-manifest", e.prevManifestFile(t, prefix, v1),
			"--allow-mixed-roots")
		require.NoError(t, err, out)
		assert.Contains(t, out, "--allow-mixed-roots", "the upload says what it recorded:\n%s", out)
		v2 := e.newUploadID(t, prefix, v1)
		m2, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, v2)
		require.NoError(t, err)
		assert.Equal(t, v1, m2.PreviousManifestID)
		assert.Equal(t, rootOf(b), m2.SourcePath)
	})

	// Not every other spelling of a directory is another root: a link to it
	// is resolved, as the upload resolves its source.
	t.Run("the same directory through a link", func(t *testing.T) {
		const prefix = "mixed-roots-upload-1713-link"
		_, err := e.upload(t, a, prefix)
		require.NoError(t, err)
		v1 := e.newUploadID(t, prefix)
		link := filepath.Join(t.TempDir(), "A-link")
		require.NoError(t, os.Symlink(a, link))
		require.NoError(t, os.WriteFile(filepath.Join(a, "y.txt"), []byte("cargoship-test 1713 y, v2\n"), 0o600))

		out, err := e.upload(t, link, prefix, "--incremental", "--prev-manifest", e.prevManifestFile(t, prefix, v1))
		require.NoError(t, err, out)
		assert.Len(t, versionsUnder(t, e, prefix), 2)
	})

	t.Run("--allow-mixed-roots without --incremental", func(t *testing.T) {
		out, err := e.upload(t, a, "mixed-roots-upload-1713-flag", "--allow-mixed-roots")
		require.Error(t, err, out)
		assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
		assert.ErrorContains(t, err, "--incremental")
		assert.Empty(t, e.keys(t, "mixed-roots-upload-1713-flag"))
	})
}

// TestInfo_AChainOfTwoSourceRootsIsLoud pins #1713's comment: `info`
// resolves the dataset a version belongs to (resolveEffectiveManifest), as
// list and restore do, but printed no warning that its chain records two
// source roots. It names them as list does.
func TestInfo_AChainOfTwoSourceRootsIsLoud(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	const prefix = "mixed-roots-info-1713"
	a, b := twoRoots(t)
	_, err := e.upload(t, a, prefix)
	require.NoError(t, err)
	v1 := e.newUploadID(t, prefix)
	first, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, v1)
	require.NoError(t, err)
	const v2 = "20261206-1713000000000a02"
	e.incrementalUpload(t, b, prefix, v2, func(cfg *pipeline.PipelineConfig) {
		cfg.SyncType, cfg.PreviousUploadID = manifest.SyncTypeIncremental, v1
		cfg.IncludeOnlyFiles = []string{"y.txt"}
		cfg.DatasetID, cfg.VersionOrdinal = first.DatasetID, 2
	})
	m2, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, v2)
	require.NoError(t, err)

	out, err := runOut(t, NewInfoCmd(), "s3://"+e.bucket+"/"+prefix+"/uploads/"+v2, "--region", testRegion)
	require.NoError(t, err, out)
	assert.Contains(t, out, "source roots", "info says the chain has two roots:\n%s", out)
	assert.Contains(t, out, first.SourcePath+": "+v1, out)
	assert.Contains(t, out, m2.SourcePath+": "+v2, out)

	out, err = runOut(t, NewInfoCmd(), "s3://"+e.bucket+"/"+prefix+"/uploads/"+v1, "--region", testRegion)
	require.NoError(t, err, out)
	assert.NotContains(t, out, "source roots", "a chain of one root is quiet")
}
