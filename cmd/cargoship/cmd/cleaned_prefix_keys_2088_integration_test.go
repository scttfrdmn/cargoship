//go:build integration

package cmd

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/floor"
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
// pins #2088 as #3168 leaves it. A direct file's key under the prefix as
// path.Join cleans it was read as already scoped, so a manifest planted
// under top//y, or top/atk/../y, that names the chunks, files and manifests
// of the uploads at top/y, had delete remove every one of them. A manifest
// that records a prefix that isn't its canonical spelling is refused now, as
// the format floor refuses what a release before v0.58.0 wrote, so delete
// refuses it, flag or not, and nothing of top/y's is deleted.
func TestDelete_AManifestUnderAnInnerDoubleSlashLeavesAnotherDatasetsObjects(t *testing.T) {
	for _, tc := range attackers2088 {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			top := fmt.Sprintf("crafted-2088-delete-%d", time.Now().UnixNano())
			_, stored := e.victims2088(t, top)
			id := fmt.Sprintf("20261208-%016x", time.Now().UnixNano())
			e.crafted2088(t, top+tc.under, id, id, 1, stored)

			for _, args := range [][]string{nil, {"--allow-outside-objects"}} {
				out, err := runOut(t, NewDeleteCmd(), append([]string{"s3://" + e.bucket + "/" + top + tc.under + "/uploads/" +
					id, "--region", testRegion, "--yes"}, args...)...)
				require.Error(t, err, "%v:\n%s", args, out)
				assert.True(t, floor.Refused(err), "%v: refused as the floor refuses: %v", args, err)
				assert.ErrorContains(t, err, fmt.Sprintf("prefix %q is not its canonical spelling %q", top+tc.under, top+"/y"))
				assert.ElementsMatch(t, stored, e.keys(t, top+"/y"), "%v: delete removed another dataset's objects:\n%s",
					args, out)
			}
		})
	}
}

// TestDelete_AManifestClaimingAnotherUploadsIDLeavesItsFiles pins #2088
// review H1, fix 2, as #3168 leaves it. A manifest planted at
// top//y/uploads/<id>/, with the upload ID, source and paths of the direct
// upload <id> at top/y, named that upload's files exactly as a direct upload
// before #2052 recorded its own, so they were read there, and delete kept
// them only because that root holds a manifest of its own. A manifest that
// records a prefix that isn't its canonical spelling is refused now, as the
// format floor refuses what a release before v0.58.0 wrote, so delete
// refuses it, and nothing of top/y's is deleted. It is planted as
// manifest.json, beside the upload's manifest.json.gz, since the emulator
// stored top//y/k and top/y/k at one path before v0.136.0 (#2142).
func TestDelete_AManifestClaimingAnotherUploadsIDLeavesItsFiles(t *testing.T) {
	e := newUploadEmulator(t)
	top := fmt.Sprintf("crafted-2088-claim-%d", time.Now().UnixNano())
	direct, stored := e.victims2088(t, top)
	m, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, top+"/y", direct)
	require.NoError(t, err)
	m.Prefix = top + "//y"
	require.NoError(t, m.UploadToS3(context.Background(), e.s3, false))

	out, err := runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/"+top+"//y/uploads/"+direct, "--region", testRegion, "--yes")
	require.Error(t, err, out)
	assert.True(t, floor.Refused(err), "refused as the floor refuses: %v", err)
	assert.ErrorContains(t, err, fmt.Sprintf("prefix %q is not its canonical spelling %q", top+"//y", top+"/y"))
	assert.ElementsMatch(t, stored, e.keys(t, top+"/y"), "delete removed another upload's files:\n%s", out)
}

// TestPrune_AVersionUnderAnInnerDoubleSlashLeavesAnotherDatasetsObjects is
// the delete pin's for dataset prune: the older version of a dataset planted
// under top//y, or top/atk/../y, names the objects of the uploads at top/y.
// Pruning it removed them. Since #3167 a prune of a prefix that isn't
// canonical is refused before it reads anything, so it deletes nothing:
// neither those objects nor the planted versions.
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

			before := e.keys(t, top)
			out, err := runOut(t, NewDatasetCmd(), "prune", "s3://"+e.bucket+"/"+prefix, "--dataset-id", v1, "--keep-last", "1",
				"--force", "--region", testRegion)
			require.Error(t, err, out)
			assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
			assert.ErrorContains(t, err, "is not a canonical prefix")
			assert.ElementsMatch(t, stored, e.keys(t, top+"/y"), "prune removed another dataset's objects:\n%s", out)
			assert.Equal(t, before, e.keys(t, top), "the prune deleted nothing:\n%s", out)
		})
	}
}
