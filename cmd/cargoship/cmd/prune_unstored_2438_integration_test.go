//go:build integration

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestPrune_WritesNothingWhileAKeptVersionNamesAMissingObject pins #2438.
// A kept version that names a data object that isn't stored, before prune
// runs, as a delete by hand, a lifecycle rule or an interrupted delete
// leaves one, was compacted all the same: prune wrote the compaction and
// its .pre-compact.bak, and only then refused the deletes, saying another
// command had deleted the object while prune ran. Now it refuses before it
// writes anything, in a dry run too, and says the object was missing before
// prune changed anything: a chunk the compaction of v2 takes from v1, which
// is pruned, or one of v3's own, which is kept as it is.
func TestPrune_WritesNothingWhileAKeptVersionNamesAMissingObject(t *testing.T) {
	for _, tc := range []struct {
		name  string
		owner int // the version whose chunks are removed
		kept  int // the kept versions that name one: v3 reads v1's through v2
	}{
		{"a chunk the compaction takes from a pruned version", 0, 2},
		{"a chunk of a kept version that isn't compacted", 2, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			prefix := "prune-unstored-2438-" + map[int]string{0: "inherited", 2: "own"}[tc.owner]
			_, ids, dataset := compactionRaceChain(t, e, prefix, 3)
			var gone []string
			for _, k := range e.keysUnder(t, prefix, ids[tc.owner]) {
				if strings.Contains(k, "/chunk-") {
					gone = append(gone, k)
				}
			}
			require.NotEmpty(t, gone, "the version stores chunks")
			for _, k := range gone {
				_, err := e.s3.DeleteObject(context.Background(), &s3.DeleteObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(k)})
				require.NoError(t, err)
			}
			before := objectsUnder2090(t, e.s3, e.bucket, prefix)

			for _, dry := range []bool{false, true} {
				args := []string{"prune", "s3://" + e.bucket + "/" + prefix, "--dataset-id", dataset, "--keep-last", "2",
					"--force", "--region", testRegion}
				if dry {
					args = append(args, "--dry-run")
				}
				out, err := runOut(t, NewDatasetCmd(), args...)
				require.Error(t, err, "dry run %v:\n%s", dry, out)
				assert.Equal(t, ExitError, ExitCode(err), "%v", err)
				assert.Contains(t, err.Error(), fmt.Sprintf("refusing to prune: %d kept version(s) name data objects that aren't stored, so nothing was changed", tc.kept))
				assert.Contains(t, err.Error(), "were missing before prune changed anything")
				assert.Contains(t, err.Error(), "s3://"+e.bucket+"/"+gone[0])
				assert.NotContains(t, strings.ToLower(err.Error()), "another command deleted them", "not blamed on a command beside it")
				assert.Equal(t, before, objectsUnder2090(t, e.s3, e.bucket, prefix), "dry run %v: nothing written or deleted", dry)
				assert.Empty(t, e.backups(t, prefix), "no compaction, so no backup")
				assert.Equal(t, ids[0], e.manifestOf(t, prefix, ids[1]).PreviousManifestID, "v2 still builds on v1")
			}
		})
	}
}

// TestPrune_WritesNothingForACompactionThatCantNameItsObjects pins #2438's
// other cause: a chain whose versions read every object they name, but
// whose compaction, which records one bucket for all of its entries, names
// some at keys that aren't stored. Here the released v0.14.0 chunked
// fixture (#322), whose chunk keys are path-style URLs that name the bucket
// it uploaded to, is copied to another bucket and a version written on it:
// the compaction of that version named the chunk under the copy's bucket,
// where it isn't, and prune wrote it and its backup before refusing the
// deletes, blaming another command. It is refused before anything is
// written (here, or by #2154's earlier refusal of such a copy).
func TestPrune_WritesNothingForACompactionThatCantNameItsObjects(t *testing.T) {
	dir := filepath.Join("..", "..", "..", "tests", "e2e", "testdata", "archives", "v0.14.0", "chunked")
	var f struct {
		UploadID string `json:"upload_id"`
		Prefix   string `json:"prefix"`
	}
	data, err := os.ReadFile(filepath.Join(dir, "fixture.json"))
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(data, &f))
	var manifestKey string
	e := newUploadEmulator(t) // another bucket than the one the fixture's keys name
	root := filepath.Join(dir, "objects")
	require.NoError(t, filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		if strings.HasSuffix(rel, "manifest.json.gz") {
			manifestKey = filepath.ToSlash(rel)
		}
		body, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		_, err = e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(e.bucket),
			Key: aws.String(filepath.ToSlash(rel)), Body: bytes.NewReader(body)})
		return err
	}))
	require.NotEmpty(t, manifestKey)
	src := writeSourceTree(t, map[string]string{"added.txt": strings.Repeat("cargoship-test 2438\n", 6<<20/20)})
	out, err := e.upload(t, src, f.Prefix, "--incremental", "--prev-manifest", filepath.Join(root, filepath.FromSlash(manifestKey)),
		"--allow-mixed-roots", "--direct-upload=false")
	require.NoError(t, err, out)
	v2 := e.newUploadID(t, f.Prefix, f.UploadID)
	before := objectsUnder2090(t, e.s3, e.bucket, f.Prefix)

	out, err = runOut(t, NewDatasetCmd(), "prune", "s3://"+e.bucket+"/"+f.Prefix, "--dataset-id", f.UploadID,
		"--keep-last", "1", "--force", "--allow-mixed-roots", "--region", testRegion)
	require.Error(t, err, out)
	assert.Equal(t, ExitError, ExitCode(err), "%v", err)
	assert.NotContains(t, strings.ToLower(err.Error()), "another command deleted them", "not blamed on a command beside it")
	assert.Equal(t, before, objectsUnder2090(t, e.s3, e.bucket, f.Prefix), "nothing written or deleted")
	assert.Equal(t, f.UploadID, e.manifest2151(t, f.Prefix, v2).PreviousManifestID, "v2 still builds on v1")
}

// TestPrune_WritesNothingForAnInPlaceCompactionThatCantNameItsObjects pins
// #2438's other cause where the dataset was written (the #2443 review, N3),
// which #2154's refusal of a copy doesn't reach. At the root of a bucket
// called uploads, an uploader before v0.16.0 recorded each chunk's key
// qualified by the bucket, "uploads/uploads/<id>/shard-0/chunk-0.tar.zst",
// in a manifest of format 2.0, and stored the chunk at
// "uploads/<id>/shard-0/chunk-0.tar.zst": the version is read there, at the
// key the resolution before #1637 named. The compaction of a version built
// on it is of the current format, so it names the recorded key only, which
// isn't stored: prune wrote it and its backup, and only then refused the
// deletes, blaming another command. It refuses before it writes anything, in
// a dry run too, and the dataset stays restorable.
func TestPrune_WritesNothingForAnInPlaceCompactionThatCantNameItsObjects(t *testing.T) {
	e := emulatorFor(t, "uploads")
	files := map[string]string{"old.txt": "cargoship-test 2438 old\n"}
	src := writeSourceTree(t, files)
	out, err := e.upload(t, src, "", "--direct-upload=false")
	require.NoError(t, err, out)
	keys := finalManifestKeys(t, e)
	require.Len(t, keys, 1)
	v1 := uploadIDOfManifestKey(keys[0])
	m1 := e.manifestOf(t, "", v1)
	require.NotEmpty(t, m1.Chunks, "v1 is chunked")
	stored := m1.Chunks[0].S3Key
	require.Contains(t, allBucketKeys(t, e), stored, "a chunk at the bucket root is stored at the key recorded")
	e.qualifiedChunkKeys2151(t, m1, func(rel string) string { return e.bucket + "/" + rel })
	recorded := e.bucket + "/" + stored
	require.NotContains(t, allBucketKeys(t, e), recorded, "the key v1 now records isn't stored")

	files["new.txt"] = "cargoship-test 2438 new\n"
	require.NoError(t, os.WriteFile(filepath.Join(src, "new.txt"), []byte(files["new.txt"]), 0o600))
	out, err = e.upload(t, src, "", "--incremental", "--prev-manifest", e.prevManifestFile(t, "", v1), "--direct-upload=false")
	require.NoError(t, err, out)
	v2 := ""
	for _, k := range finalManifestKeys(t, e) {
		if id := uploadIDOfManifestKey(k); id != v1 {
			v2 = id
		}
	}
	require.NotEmpty(t, v2)
	require.Equal(t, v1, e.manifestOf(t, "", v2).PreviousManifestID, "v2 builds on v1")
	url := "s3://" + e.bucket + "/uploads/" + v2
	restoresAll(t, url, files)
	out, err = runOut(t, NewVerifyCmd(), url, "--deep", "--region", testRegion)
	require.NoError(t, err, "v2 reads every object it names:\n%s", out)
	// At a bucket root everything prune writes, a compaction or its backup,
	// is under uploads/.
	before := objectsUnder2090(t, e.s3, e.bucket, "uploads")

	for _, dry := range []bool{false, true} {
		args := []string{"prune", "s3://" + e.bucket, "--dataset-id", v1, "--keep-last", "1", "--force", "--region", testRegion}
		if dry {
			args = append(args, "--dry-run")
		}
		out, err := runOut(t, NewDatasetCmd(), args...)
		require.Error(t, err, "dry run %v:\n%s", dry, out)
		assert.Equal(t, ExitError, ExitCode(err), "%v", err)
		assert.Contains(t, err.Error(), "refusing to prune: compacting 1 kept version(s) would name data objects at keys that aren't stored, so nothing was changed")
		assert.Contains(t, err.Error(), "s3://"+e.bucket+"/"+recorded)
		assert.Contains(t, err.Error(), "one a release before format 2.1 recorded at a bucket root")
		assert.NotContains(t, strings.ToLower(err.Error()), "another command deleted them", "not blamed on a command beside it")
		assert.Equal(t, before, objectsUnder2090(t, e.s3, e.bucket, "uploads"), "dry run %v: nothing written or deleted", dry)
		assert.Empty(t, e.backups(t, "uploads"), "no compaction, so no backup")
		assert.Equal(t, v1, e.manifestOf(t, "", v2).PreviousManifestID, "v2 still builds on v1")
	}
	restoresAll(t, url, files)
}
