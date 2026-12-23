//go:build integration

package cmd

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// victims2088 uploads a direct and a chunked upload of files2052 to the
// dataset at top/y, and returns the keys of every object it stored: their
// files, chunks and manifests.
func (e *uploadEmulator) victims2088(t *testing.T, top string) (direct string, stored []string) {
	t.Helper()
	src := writeSourceTree(t, files2052)
	direct = e.uploadedIDWith(t, src, top+"/y", "--force-direct-upload")
	e.uploadedIDWith(t, src, top+"/y", "--direct-upload=false")
	stored = e.keys(t, top+"/y")
	require.NotEmpty(t, stored)
	return direct, stored
}

// crafted2088 stores, under prefix, the manifest of a direct upload id of
// version ordinal n in dataset ds, of one file per key of keys, recorded at
// that key, and returns it.
func (e *uploadEmulator) crafted2088(t *testing.T, prefix, id, ds string, n int, keys []string) *manifest.Manifest {
	t.Helper()
	b, err := manifest.NewBuilder(id, "/src", e.bucket, prefix, testRegion)
	require.NoError(t, err)
	now := time.Now()
	for i, k := range keys {
		p := fmt.Sprintf("/src/f%d.txt", i)
		b.AddFile(manifest.FileEntry{Path: p, Size: 1, ModTime: now})
		b.RecordDirect(p, manifest.DirectFileRecord{S3Key: k, Size: 1, ModTime: now, Mode: 0o600})
	}
	m := b.Finalize()
	m.DatasetID, m.VersionOrdinal, m.SyncType = ds, n, manifest.SyncTypeFull
	m.CreatedAt = now.Add(time.Duration(n) * time.Second)
	require.NoError(t, m.UploadToS3(context.Background(), e.s3, true))
	return m
}

// attackers2088 are the prefixes a manifest that names the objects of the
// dataset at top/y is planted under: one that path.Join cleans to top/y, and
// one that reaches it with "..".
var attackers2088 = []struct{ name, under string }{
	{"an inner //", "//y"},
	{"a .. segment", "/atk/../y"},
}

// TestDelete_AManifestUnderAnInnerDoubleSlashLeavesAnotherDatasetsObjects
// pins #2088 review H1. The first fix read any key under the uploads/ tree of
// the prefix as path.Join cleans it as already scoped, so a manifest planted
// under top//y, or top/atk/../y, that names the chunks, files and manifests
// of the uploads at top/y, had delete remove every one of them. Only a direct
// file of the manifest's own upload is read there now, so each key names an
// object under the prefix as typed, which doesn't exist, and nothing of
// top/y's is deleted. The #2781 review, round 1: each such key is in an
// upload root, uploads/<id>/, which holds no manifest, so delete keeps it,
// flag or not, and refuses nothing over it: the plant goes, and nothing of
// top/y's.
func TestDelete_AManifestUnderAnInnerDoubleSlashLeavesAnotherDatasetsObjects(t *testing.T) {
	for _, tc := range attackers2088 {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			top := fmt.Sprintf("crafted-2088-delete-%d", time.Now().UnixNano())
			_, stored := e.victims2088(t, top)
			id := fmt.Sprintf("20261208-%016x", time.Now().UnixNano())
			e.crafted2088(t, top+tc.under, id, id, 1, stored)

			// #2653: they are outside every root of the upload's. The
			// #2781 review, round 1: each is in an upload root as well,
			// which delete never takes from, flag or not.
			for _, args := range [][]string{nil, {"--allow-outside-objects"}} {
				out, err := runOut(t, NewDeleteCmd(), append([]string{"s3://" + e.bucket + "/" + top + tc.under + "/uploads/" +
					id, "--region", testRegion, "--yes"}, args...)...)
				require.NoError(t, err, "%v:\n%s", args, out)
				assert.ElementsMatch(t, stored, e.keys(t, top+"/y"), "%v: delete removed another dataset's objects:\n%s",
					args, out)
				if args == nil {
					// The plant is gone; the next run deletes nothing more.
					_, err = manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, top+tc.under, id)
					assert.True(t, manifest.IsNotFound(err), "the plant is deleted: %v", err)
					e.crafted2088(t, top+tc.under, id, id, 1, stored)
				}
			}
		})
	}
}

// TestDelete_AManifestClaimingAnotherUploadsIDLeavesItsFiles pins #2088
// review H1, fix 2. A manifest planted at top//y/uploads/<id>/, with the
// upload ID, source and paths of the direct upload <id> at top/y, names that
// upload's files exactly as a direct upload before #2052 recorded its own, so
// they are read there. Its upload ID isn't bound to where it is read from,
// though, and that root holds a manifest of its own: the files are another
// upload's, and delete keeps them. It is planted as manifest.json, beside the
// upload's manifest.json.gz, since the emulator stored top//y/k and top/y/k
// at one path before v0.136.0 (#2142).
func TestDelete_AManifestClaimingAnotherUploadsIDLeavesItsFiles(t *testing.T) {
	e := newUploadEmulator(t)
	top := fmt.Sprintf("crafted-2088-claim-%d", time.Now().UnixNano())
	direct, stored := e.victims2088(t, top)
	m, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, top+"/y", direct)
	require.NoError(t, err)
	m.Prefix = top + "//y"
	require.NoError(t, m.UploadToS3(context.Background(), e.s3, false))
	k := manifest.NewObjectKeys(m, m.Prefix)
	for _, f := range m.Files {
		require.Equal(t, f.S3Key, k.Key(f.S3Key), "%s is read where the upload at top/y stored it", f.Path)
	}

	out, err := runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/"+top+"//y/uploads/"+direct, "--region", testRegion, "--yes")
	require.NoError(t, err, out)
	assert.ElementsMatch(t, stored, e.keys(t, top+"/y"), "delete removed another upload's files:\n%s", out)
	assert.Contains(t, out, "may be another upload's", "delete says what it kept")
}

// TestPrune_AVersionUnderAnInnerDoubleSlashLeavesAnotherDatasetsObjects is
// the delete pin's for dataset prune: the older version of a dataset planted
// under top//y, or top/atk/../y, names the objects of the uploads at top/y.
// Pruning it removed them.
func TestPrune_AVersionUnderAnInnerDoubleSlashLeavesAnotherDatasetsObjects(t *testing.T) {
	for _, tc := range attackers2088 {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			top := fmt.Sprintf("crafted-2088-prune-%d", time.Now().UnixNano())
			_, stored := e.victims2088(t, top)
			prefix := top + tc.under
			v1 := fmt.Sprintf("20261208-%016x", time.Now().UnixNano())
			e.crafted2088(t, prefix, v1, v1, 1, stored)
			v2 := fmt.Sprintf("20261208-%016x", time.Now().UnixNano()+1)
			own := make([]string, len(stored))
			for i := range stored {
				own[i] = manifest.UploadKey(prefix, v2, fmt.Sprintf("files/f%d.txt", i))
				e.putObject(t, own[i], "cargoship-test 2088 v2")
			}
			e.crafted2088(t, prefix, v2, v1, 2, own)

			out, err := runOut(t, NewDatasetCmd(), "prune", "s3://"+e.bucket+"/"+prefix, "--dataset-id", v1, "--keep-last", "1",
				"--force", "--region", testRegion)
			require.NoError(t, err, out)
			assert.ElementsMatch(t, stored, e.keys(t, top+"/y"), "prune removed another dataset's objects:\n%s", out)
			_, err = manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, prefix, v1)
			assert.True(t, manifest.IsNotFound(err), "the version is pruned: %v\n%s", err, out)
		})
	}
}

// TestPrune_RefusesToCompactAFileAnOlderVersionStoredBeforeTheFix pins the
// #2088 compaction refusal end to end (review Q3). v1, a direct upload under
// top//y, stored its files as a direct upload before #2052 did, under top/y,
// and v2 builds on it, reading v1's b.txt through the chain. A prune that
// keeps v2 alone compacts it, and the compacted manifest would record b.txt
// at top/y/uploads/<v1>/files/b.txt, a key it reads only for v1's ID. Written
// so, v2 couldn't restore b.txt, and the prune deleted v1's manifest, which
// left b.txt named by nothing. The prune refuses before it rewrites or
// deletes anything, and v2 restores the source.
func TestPrune_RefusesToCompactAFileAnOlderVersionStoredBeforeTheFix(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	top := fmt.Sprintf("inner-2088-compact-%d", time.Now().UnixNano())
	prefix := top + "//y"
	src := writeSourceTree(t, files2052)
	v1 := e.uploadedIDWith(t, src, prefix, "--force-direct-upload")
	e.asBeforeTheFix2052(t, prefix, v1)
	touchFile(t, src, "a.txt", "cargoship-test 2088 a, v2\n", time.Now().Add(time.Minute))
	out, err := e.upload(t, src, prefix, "--force-direct-upload", "--incremental", "--prev-manifest",
		e.prevManifestFile(t, prefix, v1))
	require.NoError(t, err, out)
	v2 := e.newUploadID(t, prefix, v1)
	m1, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, v1)
	require.NoError(t, err)
	ds, err := manifest.DatasetIDOf(ctx, m1, nil)
	require.NoError(t, err)
	before := e.keys(t, top)
	require.Contains(t, before, manifest.UploadKey(top+"/y", v1, "files/b.txt"), "v1's b.txt is where v1 stored it")

	out, err = runOut(t, NewDatasetCmd(), "prune", "s3://"+e.bucket+"/"+prefix, "--dataset-id", ds, "--keep-last", "1",
		"--force", "--region", testRegion)
	require.Error(t, err, out)
	assert.Contains(t, err.Error(), "compaction of "+v2+" failed — nothing deleted")
	assert.Contains(t, err.Error(), "are at keys a compacted manifest can't name, so it isn't compacted")
	assert.ElementsMatch(t, before, e.keys(t, top), "the prune changed objects:\n%s", out)
	assert.Equal(t, snapshotTree(t, src), restoredTree(t, e, prefix, v2), "v2 restores the source")
}
