//go:build integration

package cmd

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// keptCopy1742 stores a copy of m's manifest under prefix as a later
// version of its dataset, as a compacted version is (#1022): it builds on
// nothing, and names m's objects. It returns the copy's URL.
func (e *uploadEmulator) keptCopy1742(t *testing.T, m *manifest.Manifest, prefix string) string {
	t.Helper()
	ctx := context.Background()
	v, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, m.UploadID)
	require.NoError(t, err)
	v.UploadID = m.UploadID + "-kept"
	v.VersionOrdinal = m.VersionOrdinal + 1
	v.CreatedAt = m.CreatedAt.Add(time.Minute)
	v.PreviousManifestID, v.ReplacesManifestID = "", ""
	require.NoError(t, v.UploadToS3(ctx, e.s3, true))
	return "s3://" + e.bucket + "/" + prefix + "/uploads/" + v.UploadID
}

// TestDelete_AKeptVersionLosesAFileOnlyWithItsObject pins #1742's lows from
// the #1988 review. delete plans which files it takes out of a dataset by the
// objects it removes: a kept version's entry that names one keeps no file
// (#1891 review round 2). It was given every key the upload may have, before
// it listed which exist and which of the objects at an earlier release's keys
// (#1637) are another upload's. v1's chunk, made by a balance before #1637, is
// at its prior key, the key the bucket root's copy of v1 stores it at; v2, a
// version that names v1's chunk, reads it there. delete keeps that object, so
// v2 keeps the file, but it said the delete took a.bin out of the backup, and
// refused: a.bin is a file the dataset promises to keep.
//
// Given the objects it removes, delete names a.bin when the object at the
// prior key is v1's, and v2 reads it only there: through its Alternates.
// #2781: in a bucket named "uploads", where that key is in no upload root;
// under the prefix "uploads" it is in the bucket root's uploads/<id>/, an
// upload root, which delete never deletes from.
func TestDelete_AKeptVersionLosesAFileOnlyWithItsObject(t *testing.T) {
	for _, c := range []struct {
		name string
		// bucket and prefix are the dataset's: a fresh bucket when "".
		bucket, prefix string
		// at stores v1's first chunk where a balance before #1637 left it.
		at func(e *uploadEmulator, t *testing.T, v1 *manifest.Manifest)
		// drops is whether the delete takes a.bin out of the backup.
		drops bool
	}{
		{"kept at its prior key, the bucket root's copy's", "", prior1637,
			func(e *uploadEmulator, t *testing.T, v1 *manifest.Manifest) {
				e.rebalancedAtKey(t, v1)
				e.copyToRoot(t, v1.UploadID)
				// A delete that failed partway removed the chunk at its key.
				e.deleteKeys(t, chunkKeysOf(e.keys(t, prior1637+"/uploads/"+v1.UploadID))...)
			}, false},
		{"removed at its prior key, where v2 reads it", "uploads", "p1742",
			func(e *uploadEmulator, t *testing.T, v1 *manifest.Manifest) {
				e.rebalancedAtPrior(t, v1, "p1742")
			}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := emulatorFor(t, c.bucket)
			prefix := c.prefix
			const line = "cargoship-test 1742 a kept version's file ......................\n"
			want := map[string]string{"a.bin": bigFile(line, 6)}
			require.NoError(t, e.sync(t, writeSourceTree(t, want), prefix))
			vs := deletionTestVersions(t, e, prefix)
			require.Len(t, vs, 1)
			v1 := vs[0]
			require.NotEmpty(t, v1.Chunks, "v1 must be chunked")
			require.NotNil(t, v1.TrackDeletes)
			require.False(t, *v1.TrackDeletes, "the dataset promises to keep a file deleted from the source")
			c.at(e, t, v1)
			v2 := e.keptCopy1742(t, v1, prefix)
			restoresAll(t, v2, want)

			// #2663 review round 4, finding 5: the prior key is outside every
			// root of the prefix, so deleting the object there takes consent.
			out, err := runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/"+prefix+"/uploads/"+v1.UploadID,
				"--yes", "--allow-dependents", "--allow-outside-objects", "--region", testRegion)
			if !c.drops {
				require.NoError(t, err, "v2 still reads a.bin, so the delete drops nothing:\n%s", out)
				assert.NotContains(t, out, "takes them out of the backup")
				assert.Len(t, deletionTestVersions(t, e, prefix), 1, "v1 is deleted")
				restoresAll(t, v2, want)
				return
			}
			require.Error(t, err, "v2 reads a.bin only at the object the delete removes:\n%s", out)
			assert.Contains(t, err.Error(), "refusing to delete "+v1.UploadID)
			assert.Contains(t, err.Error(), "a.bin")
			assert.Contains(t, out, "takes them out of the backup")
			assert.Len(t, deletionTestVersions(t, e, prefix), 2, "nothing was deleted")
			restoresAll(t, v2, want)
		})
	}
}
