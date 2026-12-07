//go:build integration

package cmd

import (
	"context"
	"path"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// dropUploadData deletes every object under upload uploadID's own
// uploads/<id>/ except its manifest, as a `cargoship delete` interrupted
// after its data batches leaves it (#1638), and returns the keys deleted. With
// only, it deletes just the objects whose key ends in one of them, as a delete
// killed between its batches leaves it.
func dropUploadData(t *testing.T, e *uploadEmulator, prefix, uploadID string, only ...string) []string {
	t.Helper()
	var dropped []string
	for _, k := range e.keysUnder(t, prefix, uploadID) {
		named := slices.ContainsFunc(only, func(s string) bool { return strings.HasSuffix(k, s) })
		if isFinalManifestName(path.Base(k)) || (len(only) > 0 && !named) {
			continue
		}
		_, err := e.s3.DeleteObject(context.Background(), &s3.DeleteObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(k)})
		require.NoError(t, err)
		dropped = append(dropped, k)
	}
	require.NotEmpty(t, dropped, "upload %s stored no data objects to drop", uploadID)
	return dropped
}

// TestSync_ParentWithLostDataIsRefused pins #1638. A `cargoship delete` of
// HEAD removes the data objects before the manifest, so one interrupted
// between them leaves a manifest whose files are gone. The next sync built
// on it and exited 0: its unchanged files were recorded as stored, at the
// deleted objects, and every sync after reported no changes, so they were
// never uploaded again. The sync now lists the version it builds on (as
// #1506 already did) and refuses one missing its own data, saying how to
// finish the delete.
func TestSync_ParentWithLostDataIsRefused(t *testing.T) {
	e := newUploadEmulator(t)
	prefix := "lost-parent-data-1638"
	want := map[string]string{"a.txt": "cargoship-test a\n", "b.txt": "cargoship-test b\n"}
	src := writeSourceTree(t, want)
	require.NoError(t, runSyncCmd(t, e, src, prefix))
	ids := syncUploadIDs(t, e, prefix)
	require.Len(t, ids, 1)
	v1 := ids[0]
	dropped := dropUploadData(t, e, prefix, v1)
	t.Logf("dropped %v", dropped)

	want["a.txt"] = "cargoship-test a, version two\n"
	touchFile(t, src, "a.txt", want["a.txt"], time.Now().Add(-time.Hour))
	url := "s3://" + e.bucket + "/" + prefix
	out, err := runOut(t, NewSyncCmd(), src, url, "--region", testRegion)
	if assert.Error(t, err, "a sync must not build on a version whose data is gone:\n%s", out) {
		t.Log(err)
		assert.Contains(t, err.Error(), v1)
		assert.Contains(t, err.Error(), "cargoship delete "+url+"/uploads/"+v1, "it says how to finish the delete")
		assert.Contains(t, err.Error(), lostDataBareForce, "a plain sync names its own --force")
		assert.NotContains(t, err.Error(), composeExec, "a plain sync isn't an agent's cycle (#1828 review)")
		assert.Equal(t, ExitError, ExitCode(err))
	}
	assert.Equal(t, []string{v1}, syncUploadIDs(t, e, prefix), "nothing is recorded on it")
	out, err = runOut(t, NewSyncCmd(), src, url, "--region", testRegion)
	assert.Error(t, err, "the next sync must not report the dataset up to date:\n%s", out)
	if t.Failed() {
		t.FailNow()
	}

	// Finishing the delete leaves nothing to build on, so the next sync
	// uploads every file, and the dataset restores.
	out, err = runOut(t, NewDeleteCmd(), url+"/uploads/"+v1, "--yes", "--region", testRegion)
	require.NoError(t, err, out)
	require.Empty(t, syncUploadIDs(t, e, prefix))
	require.NoError(t, runSyncCmd(t, e, src, prefix))
	vs := deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 1)
	assert.Len(t, vs[0].Files, 2)
	assertDatasetRestores(t, e, prefix, want)
	out, err = runOut(t, NewSyncCmd(), src, url, "--region", testRegion)
	require.NoError(t, err, out)
	assert.Contains(t, out, "No changes detected")
}

// lostDataBareForce is the way to a full version a plain sync's #1638
// refusal names: a `cargoship sync --force` of its own source and flags.
const lostDataBareForce = "Or run `cargoship sync --force` to upload every file as a full version of the dataset"

// TestRunOneSync_ParentWithLostDataIsRefused: a fleet cycle that reads its
// manifests from S3 refuses the same parent, every cycle, until it is
// deleted or a --force sync starts a full version (#1638). #1828 review: the
// refusal named a bare `cargoship sync --force`, which scans with no
// excludes, so its full version backed up what the watch path's
// exclude_patterns keep out. It names the sync that keeps them (#1784), as
// the cycle's other refusals do, and that the next cycle, not a sync,
// builds on the version before it once the delete is finished.
func TestRunOneSync_ParentWithLostDataIsRefused(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test a\n", "b.txt": "cargoship-test b\n"})
	p := fleetCycleParams(t, e, src, e.s3)
	p.manifestCache = nil
	p.excludePatterns = []string{"*.tmp", "scratch/"} // as a watch path sets them
	first, err := runOneSync(ctx, p)
	require.NoError(t, err)
	v1 := first.Result.UploadID
	dropUploadData(t, e, p.prefix, v1, "/files/b.txt")

	for _, change := range []bool{false, true} {
		if change {
			touchFile(t, src, "a.txt", "cargoship-test a, v2\n", time.Now().Add(-time.Hour))
		}
		res, err := runOneSync(ctx, p)
		if assert.Error(t, err, "changed=%v: a cycle must not build on a version whose data is gone", change) {
			t.Log(err)
			assert.Contains(t, err.Error(), v1)
			assert.Contains(t, err.Error(), "missing 1 of the 2 data objects")
			assert.NotContains(t, err.Error(), lostDataBareForce,
				"the refusal names a bare sync --force, which ignores the watch path's excludes")
			assert.Contains(t, err.Error(), "--exclude '*.tmp' --exclude 'scratch/'")
			assert.Contains(t, err.Error(), "`"+composeExec+" "+fleetForceSyncCommand(p)+"`",
				"it names the sync that keeps the watch path's settings")
			assert.Contains(t, err.Error(), "the next cycle builds on the version before it")
		} else {
			t.Logf("changed=%v: NoChanges=%v DeltaSource=%s", change, res.NoChanges, res.DeltaSource)
		}
		assert.Equal(t, []string{v1}, syncUploadIDs(t, e, p.prefix), "changed=%v: nothing is recorded on it", change)
	}
}

// TestRunOneSync_CachedParentWithLostDataGivesAFullVersion: a write-only
// writer can't read its manifests, so it can't build on the version before
// the broken one, as a sync that reads them can once it is deleted. Its
// cycle uploads a full version in the same dataset instead, as for a parent
// that was deleted (#1561), and says which version is broken (#1638).
func TestRunOneSync_CachedParentWithLostDataGivesAFullVersion(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test a\n", "b.txt": "cargoship-test b\n"})
	p := fleetCycleParams(t, e, src, fleetRoleS3(e.s3, "writers/w1", nil))
	_, err := runOneSync(ctx, p)
	require.NoError(t, err)
	touchFile(t, src, "a.txt", "cargoship-test a, v2\n", time.Now().Add(-time.Hour))
	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	require.Equal(t, deltaSourceCache, res.DeltaSource)
	vs := deletionTestVersions(t, e, p.prefix)
	require.Len(t, vs, 2)
	ds, head := vs[0].DatasetID, vs[1]
	dropUploadData(t, e, p.prefix, head.UploadID)

	// Nothing changed locally, but a.txt v2 is gone with the head's data.
	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	require.False(t, res.NoChanges, "the cache says a.txt v2 is stored, but its object is gone")
	assert.Contains(t, res.ParentWarning, head.UploadID)
	assert.Contains(t, res.ParentWarning, "missing")
	vs = deletionTestVersions(t, e, p.prefix)
	require.Len(t, vs, 3)
	full := vs[2]
	assert.Empty(t, full.PreviousManifestID, "the new version must not chain to the broken one (%s)", head.UploadID)
	assert.Equal(t, manifest.SyncTypeFull, full.SyncType)
	assert.Equal(t, ds, full.DatasetID, "it stays in the dataset")
	assert.Equal(t, head.VersionOrdinal+1, full.VersionOrdinal)
	assert.Len(t, full.Files, 2, "every file is uploaded again")
	for _, f := range full.Files {
		assert.False(t, strings.Contains(f.S3Key, head.UploadID), "%s must not name the broken version's objects", f.Path)
	}

	// The cycle after builds on the full version.
	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	assert.True(t, res.NoChanges)
	assert.Equal(t, deltaSourceCache, res.DeltaSource)
	assert.Empty(t, res.ParentWarning)
}
