//go:build integration

package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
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

// TestDelete_KeepsTheRootsFilesOfAVersionAnOldPruneCompacted pins what
// delete does with the fixture's dataset, its head and then the version the
// prune compacted (#2689 review, 3): the root's data.bin, which only the
// compacted version names, is kept, and the delete says so. A manifest
// planted under archives//dataset can claim that root and name the file
// (TestDelete_APlantedManifestLeavesTheFilesOfTheRootItClaims), so delete,
// prune and lifecycle never act on it; #2663's --allow-outside-objects is
// what takes it. The root's notes.txt, which the second sync replaced, no
// manifest names: v0.51.1's prune read it under archives//dataset, and left
// it there.
func TestDelete_KeepsTheRootsFilesOfAVersionAnOldPruneCompacted(t *testing.T) {
	e := newUploadEmulator(t)
	prefix, ids := e.replayCleanedCompacted2689(t)
	root := "archives/dataset/uploads/" + ids[0] + "/files/data.bin"
	var out string
	for _, id := range []string{ids[2], ids[1]} {
		var err error
		out, err = runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/"+prefix+"/uploads/"+id, "--region", testRegion, "--yes")
		require.NoError(t, err, out)
		t.Logf("delete of %s:\n%s", id, out)
	}
	assert.Contains(t, e.keys(t, "archives"), root, "the root's data.bin was deleted")
	assert.Contains(t, out, "Kept:")
	assert.Contains(t, out, root, "the delete says it keeps it")
}

// planted2689 stores, under prefix, the manifest of a direct upload id that
// claims to be a compacted version of the dataset whose root is ds: a full
// version with no parent, whose files, at the paths of files under /src,
// are at the keys they map to.
func (e *uploadEmulator) planted2689(t *testing.T, prefix, id, ds string, files map[string]string) {
	t.Helper()
	b, err := manifest.NewBuilder(id, "/src", e.bucket, prefix, testRegion)
	require.NoError(t, err)
	now := time.Now()
	for rel, key := range files {
		p := "/src/" + rel
		b.AddFile(manifest.FileEntry{Path: p, Size: 4096, ModTime: now})
		b.RecordDirect(p, manifest.DirectFileRecord{S3Key: key, Size: 4096, ModTime: now, Mode: 0o600})
	}
	m := b.Finalize()
	m.DatasetID, m.VersionOrdinal, m.SyncType = ds, 2, manifest.SyncTypeFull
	require.NoError(t, m.UploadToS3(context.Background(), e.s3, true))
}

// TestDelete_APlantedManifestLeavesTheFilesOfTheRootItClaims pins #2689
// review, 3. No dataset is stored at archives/dataset, where the fixture's
// root stored its files, so the binding reads a compacted version's files
// of its root there. A manifest planted under archives//dataset, by a
// writer that may write nowhere else, claims that root, as a compacted
// version would, and names its data.bin. Delete refuses it, as the real
// version references the file too, but --allow-dependents took the file,
// which the real compacted version still reads. It keeps it now, and says
// so; the real version still restores it.
func TestDelete_APlantedManifestLeavesTheFilesOfTheRootItClaims(t *testing.T) {
	e := newUploadEmulator(t)
	prefix, ids := e.replayCleanedCompacted2689(t)
	root := "archives/dataset/uploads/" + ids[0] + "/files/data.bin"
	planted := fmt.Sprintf("20261221-%016x", time.Now().UnixNano())
	e.planted2689(t, prefix, planted, ids[0], map[string]string{"data.bin": root})

	out, err := runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/"+prefix+"/uploads/"+planted, "--region", testRegion, "--yes",
		"--allow-dependents")
	require.NoError(t, err, out)
	assert.Contains(t, e.keys(t, "archives"), root, "the planted manifest's delete took the root's file:\n%s", out)
	assert.Contains(t, out, "Kept:")
	got := restoredTree(t, e, prefix, ids[2])
	assert.Len(t, got["data.bin"], 4096, "the real version still restores it")
}

// TestRestoreAndVerify_NameTheListingS3Denies pins #2689 review, 2. A role
// whose s3:ListBucket has an s3:prefix condition on archives//dataset is
// denied the listing of archives/dataset/uploads/ that tells whether a
// dataset is stored there, which could own the root's files. The read
// dropped the error, and read the file under archives//dataset: restore and
// verify got a 404. They refuse now, naming the listing, S3's refusal and
// the permission, before they read anything. Delete refuses too, as it
// can't list the files root of the version there, and nothing is deleted.
func TestRestoreAndVerify_NameTheListingS3Denies(t *testing.T) {
	e := newUploadEmulator(t)
	prefix, ids := e.replayCleanedCompacted2689(t)
	listingProxy2126(t, "archives/dataset/uploads/")
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + ids[2]
	wants := []string{"list s3://" + e.bucket + "/archives/dataset/uploads/", "AccessDenied",
		"s3:ListBucket on s3://" + e.bucket + " for the prefixes archives/dataset/uploads/ and archives/dataset//uploads/"}

	dest := t.TempDir()
	out, err := runOut(t, NewRestoreCmd(), url, dest, "--all", "--region", testRegion)
	require.Error(t, err, out)
	for _, want := range wants {
		assert.Contains(t, err.Error(), want)
	}
	assert.NotContains(t, err.Error(), "404", "a 404 in place of S3's refusal")
	entries, rerr := os.ReadDir(dest)
	require.NoError(t, rerr)
	assert.Empty(t, entries, "the restore wrote a file")

	for _, args := range [][]string{{url}, {url, "--deep"}} {
		out, err = runOut(t, NewVerifyCmd(), append(args, "--region", testRegion)...)
		require.Error(t, err, out)
		for _, want := range wants {
			assert.Contains(t, err.Error(), want, "verify %v", args[1:])
		}
	}

	before := e.keys(t, "archives")
	out, err = runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/"+prefix+"/uploads/"+ids[2], "--region", testRegion, "--yes")
	require.Error(t, err, out)
	assert.Contains(t, err.Error(), "nothing was deleted")
	assert.Contains(t, err.Error(), "AccessDenied")
	assert.ElementsMatch(t, before, e.keys(t, "archives"), "the delete deleted something")
}

// TestCommands_ListTheCleanedUploadsTreeNotEachRoot pins #2689 review, 1,
// through the commands: a restore, verify, verify --deep and delete
// --dry-run of the fixture's head, with the files of 60 more roots under
// archives/dataset/uploads/, list that tree, and the one before #1012, a
// page at a time, once for each read of the compacted version, not each
// root in it. They listed each root, on each read.
func TestCommands_ListTheCleanedUploadsTreeNotEachRoot(t *testing.T) {
	e := newUploadEmulator(t)
	prefix, ids := e.replayCleanedCompacted2689(t)
	for i := range 60 {
		e.putObject(t, fmt.Sprintf("archives/dataset/uploads/20261101-%016x/files/x.txt", i), "cargoship-test 2689\n")
	}
	l := listingProxy2126(t, "")
	lists := func(what string) int {
		t.Helper()
		l.mu.Lock()
		defer l.mu.Unlock()
		n := 0
		for p, c := range l.full {
			if strings.HasPrefix(p, "archives/dataset/") {
				n += c
				t.Logf("%s: %d LIST(s) of %s", what, c, p)
				delete(l.full, p)
			}
		}
		return n
	}
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + ids[2]
	got := restoredTree(t, e, prefix, ids[2])
	assert.Len(t, got["data.bin"], 4096)
	assert.Equal(t, 2, lists("restore"), "a LIST of each of 63 roots")
	for _, args := range [][]string{{url}, {url, "--deep"}} {
		out, err := runOut(t, NewVerifyCmd(), append(args, "--region", testRegion)...)
		require.NoError(t, err, out)
		assert.LessOrEqual(t, lists(fmt.Sprintf("verify %v", args[1:])), 4, "a LIST of each of 63 roots")
	}
	out, err := runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--dry-run")
	require.NoError(t, err, out)
	assert.LessOrEqual(t, lists("delete --dry-run"), 6, "a LIST of each of 63 roots")
}
