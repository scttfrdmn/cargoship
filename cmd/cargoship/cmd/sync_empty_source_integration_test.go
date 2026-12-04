//go:build integration

package cmd

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// emptySourceSync runs `cargoship sync src s3://bucket/prefix --track-deletes`
// with extra flags and returns its error and output.
func emptySourceSync(t *testing.T, e *uploadEmulator, src, prefix string, extra ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	c := NewSyncCmd()
	c.SetArgs(append([]string{src, "s3://" + e.bucket + "/" + prefix, "--region", testRegion, "--quiet", "--track-deletes"}, extra...))
	c.SetOut(&out)
	c.SetErr(&out)
	c.SilenceUsage = true
	err := c.Execute()
	return out.String(), err
}

// emptyDir removes everything under dir, leaving dir itself: what an
// unmounted share's mount point, or the directory Docker creates for a missing
// bind-mount source, looks like.
func emptyDir(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	for _, en := range entries {
		require.NoError(t, os.RemoveAll(filepath.Join(dir, en.Name())))
	}
}

// TestSync_EmptySourceAfterFilesIsRefused pins #1450: a source that is empty
// while the previous version holds files was synced as "every file deleted",
// and a later prune then deleted all of the data.
func TestSync_EmptySourceAfterFilesIsRefused(t *testing.T) {
	e := newUploadEmulator(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test a\n", "sub/b.txt": "cargoship-test b\n"})
	const prefix = "empty-source"

	out, err := emptySourceSync(t, e, src, prefix)
	require.NoError(t, err, out)
	require.Len(t, deletionTestVersions(t, e, prefix), 1)

	emptyDir(t, src)
	out, err = emptySourceSync(t, e, src, prefix)
	require.Error(t, err, "an empty source after a version with files must be refused: %s", out)
	assert.Contains(t, err.Error(), "holds no files")
	assert.Contains(t, err.Error(), "--allow-empty-source")
	assert.Len(t, deletionTestVersions(t, e, prefix), 1, "a refused sync must record nothing")

	// Without --track-deletes the empty scan used to report "up to date" for
	// ever, an agent backing up nothing while it said all was well.
	var o bytes.Buffer
	c := NewSyncCmd()
	c.SetArgs([]string{src, "s3://" + e.bucket + "/" + prefix, "--region", testRegion, "--quiet"})
	c.SetOut(&o)
	c.SetErr(&o)
	c.SilenceUsage = true
	require.Error(t, c.Execute(), "an empty source must be refused without --track-deletes too: %s", o.String())
}

// TestSync_EmptySourceAllowed: --allow-empty-source is the opt-in for a
// directory that really is empty now; the sync records every file deleted.
func TestSync_EmptySourceAllowed(t *testing.T) {
	e := newUploadEmulator(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test a\n", "sub/b.txt": "cargoship-test b\n"})
	const prefix = "empty-allowed"

	out, err := emptySourceSync(t, e, src, prefix)
	require.NoError(t, err, out)
	emptyDir(t, src)
	out, err = emptySourceSync(t, e, src, prefix, "--allow-empty-source")
	require.NoError(t, err, out)
	versions := deletionTestVersions(t, e, prefix)
	require.Len(t, versions, 2)
	assert.Len(t, versions[1].DeletedPaths, 2)
	assert.Empty(t, effectivePaths(t, e, prefix, versions[1]))
}

// TestSync_EmptyFirstSyncFails pins #1450's second half: the first sync of an
// empty directory printed "everything is up to date" and stored nothing.
func TestSync_EmptyFirstSyncFails(t *testing.T) {
	e := newUploadEmulator(t)
	src := t.TempDir()
	const prefix = "empty-first"

	out, err := emptySourceSync(t, e, src, prefix)
	require.Error(t, err, "an empty first sync must fail: %s", out)
	assert.Contains(t, err.Error(), "holds no files")
	assert.Empty(t, deletionTestVersions(t, e, prefix))

	// --force ignores the previous version, so it is a first sync too.
	_, err = emptySourceSync(t, e, src, prefix, "--force")
	require.Error(t, err)

	// The opt-in keeps the old outcome: nothing to store, exit 0.
	out, err = emptySourceSync(t, e, src, prefix, "--allow-empty-source")
	require.NoError(t, err, out)
	assert.Empty(t, deletionTestVersions(t, e, prefix))
}

// TestSync_DeletionCap: a version that would record more than
// --max-delete-percent of the previous version's files deleted is refused, as
// rsync's --max-delete refuses; a partly mounted source looks like this.
func TestSync_DeletionCap(t *testing.T) {
	e := newUploadEmulator(t)
	src := writeSourceTree(t, map[string]string{
		"a.txt": "cargoship-test a\n", "b.txt": "cargoship-test b\n",
		"c.txt": "cargoship-test c\n", "d.txt": "cargoship-test d\n",
	})
	const prefix = "delete-cap"

	out, err := emptySourceSync(t, e, src, prefix)
	require.NoError(t, err, out)
	for _, f := range []string{"b.txt", "c.txt", "d.txt"} {
		require.NoError(t, os.Remove(filepath.Join(src, f)))
	}

	out, err = emptySourceSync(t, e, src, prefix)
	require.Error(t, err, "3 of 4 files deleted (75%%) is over the default cap: %s", out)
	assert.Contains(t, err.Error(), "3 of the 4 files")
	assert.Contains(t, err.Error(), "--max-delete-percent")
	require.Len(t, deletionTestVersions(t, e, prefix), 1, "a refused sync must record nothing")

	// A dry run says so too: it is the preview of the sync.
	_, err = emptySourceSync(t, e, src, prefix, "--dry-run")
	require.Error(t, err)

	out, err = emptySourceSync(t, e, src, prefix, "--max-delete-percent", "75")
	require.NoError(t, err, out)
	versions := deletionTestVersions(t, e, prefix)
	require.Len(t, versions, 2)
	assert.Equal(t, []string{"a.txt"}, effectivePaths(t, e, prefix, versions[1]))
}

// TestSync_DeletionCapUsage: the cap is a percentage of the previous files.
func TestSync_DeletionCapUsage(t *testing.T) {
	for _, v := range []string{"0", "-1", "101"} {
		t.Run(v, func(t *testing.T) {
			c := NewSyncCmd()
			c.SetArgs([]string{t.TempDir(), "s3://b/p", "--max-delete-percent", v})
			c.SetOut(&bytes.Buffer{})
			c.SetErr(&bytes.Buffer{})
			c.SilenceUsage = true
			err := c.Execute()
			require.Error(t, err)
			assert.ErrorIs(t, err, ErrUsage)
		})
	}
}

// TestRunOneSync_EmptySourceRefused: the ghostship cycle has the same guard,
// with allow_empty_source and max_delete_percent on the watch path as the
// opt-ins.
func TestRunOneSync_EmptySourceRefused(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test a\n", "sub/b.txt": "cargoship-test b\n"})
	abs, err := filepath.Abs(src)
	require.NoError(t, err)
	p := syncRunParams{s3Client: e.s3, bucket: e.bucket, prefix: "fleet/writers/w1", sourcePath: abs, region: testRegion,
		writerID: "w1", storageClass: "STANDARD", shardCount: 2, shardStrategy: "round-robin", trackDeletes: true}

	_, err = runOneSync(ctx, p)
	require.NoError(t, err)

	emptyDir(t, src)
	_, err = runOneSync(ctx, p)
	require.Error(t, err, "an agent cycle over an empty source must fail, not record every file deleted")
	assert.Contains(t, err.Error(), "allow_empty_source")
	require.Len(t, deletionTestVersions(t, e, p.prefix), 1)
}
