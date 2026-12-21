//go:build integration

package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// cleanedCompacted2689 is the v0.51.1 fixture of a direct dataset synced three
// times to s3://b/archives//dataset and then pruned by that release, which
// compacted the second version and merged the first's data.bin into it, at
// the key the first stored it at under archives/dataset (#2689).
const cleanedCompacted2689 = "../../../tests/e2e/testdata/archives/v0.51.1/cleaned-direct-compacted"

// replayCleanedCompacted2689 stores the fixture's objects in the emulator
// bucket as v0.51.1 stored them, and returns its prefix and its versions'
// upload IDs, oldest first.
func (e *uploadEmulator) replayCleanedCompacted2689(t *testing.T) (prefix string, ids []string) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(cleanedCompacted2689, "fixture.json"))
	require.NoError(t, err)
	var fx struct {
		Prefix           string   `json:"prefix"`
		KeyPrefix        string   `json:"key_prefix"`
		CleanedKeyPrefix string   `json:"cleaned_key_prefix"`
		UploadIDs        []string `json:"upload_ids"`
	}
	require.NoError(t, json.Unmarshal(raw, &fx))
	for dir, keyPrefix := range map[string]string{"objects": fx.KeyPrefix, "objects-cleaned": fx.CleanedKeyPrefix} {
		root := filepath.Join(cleanedCompacted2689, dir)
		require.NoError(t, filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
			if err != nil || info.IsDir() {
				return err
			}
			rel, err := filepath.Rel(root, p)
			if err != nil {
				return err
			}
			body, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			e.putObject(t, keyPrefix+filepath.ToSlash(rel), string(body))
			return nil
		}))
	}
	return fx.Prefix, fx.UploadIDs
}

// TestRestore_AVersionAnOldPruneCompactedUnderACleanedPrefix pins #2689
// through the commands: the head of the fixture's chain, built on the
// version v0.51.1's prune compacted, restores every file, the root's data.bin
// among them, which only the compacted version names, at the root's key
// under archives/dataset. It failed the pre-flight HEAD of
// archives//dataset/archives/dataset/uploads/<root>/files/data.bin.
func TestRestore_AVersionAnOldPruneCompactedUnderACleanedPrefix(t *testing.T) {
	e := newUploadEmulator(t)
	prefix, ids := e.replayCleanedCompacted2689(t)
	for _, id := range ids[1:] {
		got := restoredTree(t, e, prefix, id)
		require.Contains(t, got, "data.bin", "version %s restores the root's file", id)
		assert.Len(t, got["data.bin"], 4096)
	}
}

// TestCompactedCleanedPrefix_APlantedManifestCantTakeAPrunedVersionsFiles pins
// the binding #2689 reads a compacted version's root's files by. The dataset
// at top/y prunes its root d1, which compacts d2 and leaves d1's f0.txt named
// by d2 alone, in a root that holds no manifest. A manifest planted under
// top//y, which path.Join cleans to top/y, claims to be a compacted version
// of a dataset whose root is d1, and names d1's file at its key. The dataset
// at top/y owns that key, so the planted manifest reads it under top//y, as
// every other key it records: restore finds nothing there, and delete takes
// nothing of top/y's.
func TestCompactedCleanedPrefix_APlantedManifestCantTakeAPrunedVersionsFiles(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	top := fmt.Sprintf("planted-2689-%d", time.Now().UnixNano())
	src := writeSourceTree(t, map[string]string{"f0.txt": "cargoship-test 2689 f0\n", "f1.txt": "cargoship-test 2689 f1\n"})
	d1 := e.uploadedIDWith(t, src, top+"/y", "--force-direct-upload")
	touchFile(t, src, "f1.txt", "cargoship-test 2689 f1, v2\n", time.Now().Add(time.Minute))
	out, err := e.upload(t, src, top+"/y", "--force-direct-upload", "--incremental", "--prev-manifest",
		e.prevManifestFile(t, top+"/y", d1))
	require.NoError(t, err, out)
	d2 := e.newUploadID(t, top+"/y", d1)
	out, err = runOut(t, NewDatasetCmd(), "prune", "s3://"+e.bucket+"/"+top+"/y", "--dataset-id", d1, "--keep-last", "1",
		"--force", "--region", testRegion)
	require.NoError(t, err, out)
	victim := manifest.UploadKey(top+"/y", d1, "files/f0.txt")
	stored := e.keys(t, top+"/y")
	require.Contains(t, stored, victim, "d2 names d1's f0.txt:\n%s", out)
	require.NotContains(t, stored, manifest.UploadKey(top+"/y", d1, manifest.ManifestFileNameGZ), "d1 is pruned")

	planted := fmt.Sprintf("20261208-%016x", time.Now().UnixNano())
	e.crafted2088(t, top+"//y", planted, d1, 2, []string{victim})
	url := "s3://" + e.bucket + "/" + top + "//y/uploads/" + planted

	dest := t.TempDir()
	out, err = runOut(t, NewRestoreCmd(), url, dest, "--all", "--region", testRegion)
	require.Error(t, err, "the planted manifest restored the file of the dataset at top/y:\n%s", out)
	entries, readErr := os.ReadDir(dest)
	require.NoError(t, readErr)
	assert.Empty(t, entries, "the restore wrote a file")

	out, err = runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--yes")
	t.Logf("delete of the planted manifest: %v\n%s", err, out)
	assert.ElementsMatch(t, stored, e.keys(t, top+"/y"), "delete removed the dataset at top/y's objects:\n%s", out)
	assert.Equal(t, snapshotTree(t, src), restoredTree(t, e, top+"/y", d2), "d2 still restores the source")
	_, err = manifest.DownloadFromS3(ctx, e.s3, e.bucket, top+"/y", d2)
	require.NoError(t, err)
}

// TestDelete_TheVersionsAnOldPruneCompactedUnderACleanedPrefix pins what
// delete takes of the fixture's dataset, its head and then the version the
// prune compacted (#2689): the root's data.bin, which only the compacted
// version names, is taken with it, as no manifest is stored in the root's
// root. It was left billed, read under archives//dataset, where nothing is.
// The root's notes.txt, which the second sync replaced, no manifest names:
// v0.51.1's prune read it under archives//dataset too, and left it there.
func TestDelete_TheVersionsAnOldPruneCompactedUnderACleanedPrefix(t *testing.T) {
	e := newUploadEmulator(t)
	prefix, ids := e.replayCleanedCompacted2689(t)
	for _, id := range []string{ids[2], ids[1]} {
		out, err := runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/"+prefix+"/uploads/"+id, "--region", testRegion, "--yes")
		require.NoError(t, err, out)
		t.Logf("delete of %s:\n%s", id, out)
	}
	left := e.keys(t, "archives")
	t.Logf("left: %v", left)
	assert.False(t, slices.Contains(left, "archives/dataset/uploads/"+ids[0]+"/files/data.bin"),
		"the root's data.bin is left billed, though the version that named it is deleted: %v", left)
}
