//go:build integration

package cmd

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// plantedOwn2738 stores, under prefix as typed, the manifest of a direct
// version that claims upload id, with each file of files recorded at its
// key and no checksum, as a planted manifest, or an upload made with
// --no-file-checksums, records it.
func (e *uploadEmulator) plantedOwn2738(t *testing.T, prefix, id string, files map[string]string) {
	t.Helper()
	b, err := manifest.NewBuilder(id, "/src", e.bucket, prefix, testRegion)
	require.NoError(t, err)
	b.SetShardCount(1)
	now := time.Now()
	for rel, key := range files {
		p := "/src/" + rel
		b.AddFile(manifest.FileEntry{Path: p, Size: int64(len(e.object(t, key))), ModTime: now})
		b.RecordDirect(p, manifest.DirectFileRecord{S3Key: key, Size: int64(len(e.object(t, key))), ModTime: now, Mode: 0o600})
	}
	m := b.Finalize()
	m.DatasetID, m.VersionOrdinal, m.SyncType = id, 1, manifest.SyncTypeFull
	require.NoError(t, m.UploadToS3(context.Background(), e.s3, true))
}

// TestRestore_APlantCantReadTheFilesOfAnUploadStoredAtTheCleanedPrefix pins
// #2738. An upload stored at top/y keeps its files in its root,
// top/y/uploads/<id>/files/. A manifest planted under top//y, which
// path.Join cleans to top/y, by someone who may write there and nowhere
// else, claims that upload's ID and names its file at its key, with no
// checksum. Since #2052 a version's own files are read where a direct upload
// before it stored them, under the prefix cleaned, by its upload ID alone:
// restore of the planted manifest restored the upload's file. That root
// holds the upload's manifest, so the files are its: restore and verify
// --deep refuse the planted version's, naming that manifest, before they
// read anything, and delete of the planted version leaves them.
func TestRestore_APlantCantReadTheFilesOfAnUploadStoredAtTheCleanedPrefix(t *testing.T) {
	e := newUploadEmulator(t)
	top := fmt.Sprintf("planted-2738-%d", time.Now().UnixNano())
	src := writeSourceTree(t, map[string]string{"secret.txt": "cargoship-test 2738 secret\n"})
	id := e.uploadedIDWith(t, src, top+"/y", "--force-direct-upload")
	victim := manifest.UploadKey(top+"/y", id, "files/secret.txt")
	require.Contains(t, e.keys(t, top+"/y"), victim)
	e.plantedOwn2738(t, top+"//y", id, map[string]string{"secret.txt": victim})
	url := "s3://" + e.bucket + "/" + top + "//y/uploads/" + id
	held := "an upload's manifest is stored at s3://" + e.bucket + "/" + manifest.UploadKey(top+"/y", id, manifest.ManifestFileNameGZ)

	dest := t.TempDir()
	out, err := runOut(t, NewRestoreCmd(), url, dest, "--all", "--region", testRegion)
	require.Error(t, err, "the planted manifest restored the file of the upload at %s/y:\n%s", top, out)
	assert.Contains(t, err.Error(), held)
	assert.Contains(t, err.Error(), "No flag makes cargoship read them from this version")
	entries, readErr := os.ReadDir(dest)
	require.NoError(t, readErr)
	assert.Empty(t, entries, "nothing is restored")

	out, err = runOut(t, NewVerifyCmd(), url, "--deep", "--region", testRegion)
	require.Error(t, err, out)
	assert.Contains(t, out+err.Error(), held)

	out, err = runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--yes")
	require.NoError(t, err, out)
	assert.Contains(t, e.keys(t, top+"/y"), victim, "the planted version's delete took the upload's file:\n%s", out)
	assert.NotContains(t, out, "Already gone", "the file is stored, where the read refuses it")
	assert.Contains(t, out, "Not read:         1 file(s) the manifest names that a read refuses, left where they are stored: ")
	assert.Contains(t, out, held)
	got := restoredTree(t, e, top+"/y", id)
	assert.Equal(t, "cargoship-test 2738 secret\n", got["secret.txt"], "the upload at %s/y still restores it", top)
}

// TestRestore_AnUploadBefore2052StillReadsItsOwnFiles pins what #2738 keeps
// of #2052: the head of the v0.51.1 fixture's chain under archives//dataset,
// a direct version that stored its own file under archives/dataset, in a
// root that holds no manifest, restores it there, and so it does when S3
// denies the listing that checks that root, as v0.54.0 did.
func TestRestore_AnUploadBefore2052StillReadsItsOwnFiles(t *testing.T) {
	for _, denied := range []bool{false, true} {
		t.Run(map[bool]string{false: "listed", true: "S3 denies the listing"}[denied], func(t *testing.T) {
			e := newUploadEmulator(t)
			prefix, ids := e.replayCleanedCompacted2689(t)
			head := ids[2]
			own := "archives/dataset/uploads/" + head + "/files/more.txt"
			require.Contains(t, e.keys(t, "archives"), own, "the head stored more.txt under the prefix cleaned")
			if denied {
				l := listingProxy2126(t, "archives/dataset/uploads/"+head+"/manifest")
				defer func() {
					l.mu.Lock()
					defer l.mu.Unlock()
					assert.NotEmpty(t, l.full, "the restore listed")
				}()
			}
			got := restoredTree(t, e, prefix, head)
			require.Contains(t, got, "more.txt")
			assert.Equal(t, string(e.object(t, own)), got["more.txt"])
		})
	}
}

// TestRestore_ACopyAtTheCleanedPrefixLeavesTheOriginalReadable pins #2778
// review, 1. A copy of a direct upload before #2052 from top//y to top/y, of
// its tree with an S3 client, keeps its upload ID, and stores its manifest
// at top/y/uploads/<id>/, the root where the original's own files are: the
// own-root check found it, and the original's restore refused, where v0.54.0
// restored. A manifest there that records the upload's ID and names each
// file the original reads there at its key, with its size and checksum, is
// that upload's own, and refuses nothing. One with that ID that names other
// files still refuses.
func TestRestore_ACopyAtTheCleanedPrefixLeavesTheOriginalReadable(t *testing.T) {
	e := newUploadEmulator(t)
	top := fmt.Sprintf("copied-2778-%d", time.Now().UnixNano())
	id := fmt.Sprintf("20261222-%016x", time.Now().UnixNano())
	file := manifest.UploadKey(top+"/y", id, "files/a.txt")
	e.putObject(t, file, "cargoship-test 2778 a\n")
	e.plantedOwn2738(t, top+"//y", id, map[string]string{"a.txt": file})
	original := manifest.UploadKey(top+"//y", id, manifest.ManifestFileNameGZ)
	copied := manifest.UploadKey(top+"/y", id, manifest.ManifestFileNameGZ)
	url := "s3://" + e.bucket + "/" + top + "//y/uploads/" + id

	e.putObject(t, copied, string(e.object(t, original)))
	dest := t.TempDir()
	out, err := runOut(t, NewRestoreCmd(), url, dest, "--all", "--region", testRegion)
	require.NoError(t, err, "the copy at top/y made the original unreadable:\n%s", out)
	got, err := os.ReadFile(dest + "/a.txt")
	require.NoError(t, err)
	assert.Equal(t, "cargoship-test 2778 a\n", string(got))

	other := manifest.UploadKey(top+"/y", id, "files/b.txt")
	e.putObject(t, other, "cargoship-test 2778 b\n")
	e.plantedOwn2738(t, top+"/y", id, map[string]string{"b.txt": other})
	out, err = runOut(t, NewRestoreCmd(), url, t.TempDir(), "--all", "--region", testRegion)
	require.Error(t, err, "a manifest of other files with the ID read:\n%s", out)
	assert.Contains(t, err.Error(), "an upload's manifest is stored at s3://"+e.bucket+"/"+copied)
}
