//go:build integration

package cmd

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// rawManifest returns upload id's stored manifest as JSON, read without the
// manifest package, so a test can see a field this build may not know.
func rawManifest(t *testing.T, e *uploadEmulator, prefix, id string) map[string]any {
	t.Helper()
	out, err := e.s3.GetObject(context.Background(), &s3.GetObjectInput{Bucket: aws.String(e.bucket),
		Key: aws.String(prefix + "/uploads/" + id + "/" + manifest.ManifestFileNameGZ)})
	require.NoError(t, err)
	defer func() { _ = out.Body.Close() }()
	zr, err := gzip.NewReader(out.Body)
	require.NoError(t, err)
	var doc map[string]any
	require.NoError(t, json.NewDecoder(zr).Decode(&doc))
	return doc
}

// assertTrackDeletes asserts that every version under prefix records want
// as track_deletes (#1757).
func assertTrackDeletes(t *testing.T, e *uploadEmulator, prefix string, want bool) {
	t.Helper()
	for _, v := range deletionTestVersions(t, e, prefix) {
		got, ok := rawManifest(t, e, prefix, v.UploadID)["track_deletes"]
		if assert.True(t, ok, "version %d records whether its sync tracks deletes", v.VersionOrdinal) {
			assert.Equal(t, want, got, "version %d", v.VersionOrdinal)
		}
	}
}

// keptDeletedFileDataset syncs a.txt, b.txt and c.txt without
// --track-deletes, deletes b.txt locally, and syncs a full version (sync
// --force), which leaves b.txt out: the shape a ghostship writer's expiry
// left before v0.52.0, every 30 days (#1757).
func keptDeletedFileDataset(t *testing.T, e *uploadEmulator, prefix string) (string, []*manifest.Manifest) {
	t.Helper()
	src := writeSourceTree(t, map[string]string{"a.txt": "keep a\n", "b.txt": "keep b\n", "c.txt": "keep c\n"})
	require.NoError(t, e.sync(t, src, prefix))
	require.NoError(t, os.Remove(filepath.Join(src, "b.txt")))
	require.NoError(t, e.sync(t, src, prefix, "--force"))
	vs := deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 2)
	require.Empty(t, vs[1].PreviousManifestID, "the test needs a full v2")
	id, err := manifest.DatasetIDOf(t.Context(), vs[0], nil)
	require.NoError(t, err)
	return id, vs
}

// TestPrune_RefusesToDropAFileADatasetKeeps pins #1757's prune part. A sync
// without --track-deletes keeps a file deleted locally in the backup, but a
// full version leaves it out, and pruning the versions before it removed the
// file from the backup with no word. The manifests now record that their
// syncs don't track deletes, and prune refuses to drop a file every kept
// version promises to keep, in a dry run too, unless --allow-dropping-files.
func TestPrune_RefusesToDropAFileADatasetKeeps(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "prune-dropped"
	id, vs := keptDeletedFileDataset(t, e, prefix)
	assertTrackDeletes(t, e, prefix, false)

	url := "s3://" + e.bucket + "/" + prefix
	for _, args := range [][]string{{"--dry-run"}, {"--force"}} {
		out, err := runOut(t, NewDatasetCmd(), append([]string{"prune", url, "--dataset-id", id, "--keep-last", "1",
			"--region", testRegion}, args...)...)
		require.Error(t, err, "%v: the prune drops b.txt, which the dataset keeps:\n%s", args, out)
		assert.Contains(t, err.Error(), "refusing to prune")
		assert.Contains(t, err.Error(), "b.txt")
		assert.Contains(t, err.Error(), "don't track deletes")
		assert.Contains(t, err.Error(), "--allow-dropping-files")
		assert.NotContains(t, err.Error(), "a.txt", "a.txt is in the kept version")
	}
	require.Len(t, deletionTestVersions(t, e, prefix), 2, "nothing was pruned")
	dir := t.TempDir()
	out, err := runOut(t, NewRestoreCmd(), url+"/uploads/"+vs[0].UploadID, dir, "--region", testRegion, "--all")
	require.NoError(t, err, out)
	got, err := os.ReadFile(findRestored(t, dir, "b.txt"))
	require.NoError(t, err)
	assert.Equal(t, "keep b\n", string(got), "v1 still holds b.txt")

	out, err = runOut(t, NewDatasetCmd(), "prune", url, "--dataset-id", id, "--keep-last", "1", "--force",
		"--allow-dropping-files", "--region", testRegion)
	require.NoError(t, err, out)
	assert.Contains(t, out, "Drop: 1 file(s)")
	assert.Contains(t, out, "b.txt")
	assert.Contains(t, out, "Pruned 1 version(s)")
}

// TestPrune_NamesTheFilesADatasetThatTracksDeletesDrops pins the other half
// of #1757's prune part: a dataset whose syncs track deletes drops a file it
// recorded deleted once prune removes the versions that hold it, which is
// the policy, so prune goes ahead, and says so, in a dry run too.
func TestPrune_NamesTheFilesADatasetThatTracksDeletesDrops(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "prune-dropped-tracked"
	src := writeSourceTree(t, map[string]string{"a.txt": "track a\n", "b.txt": "track b\n", "c.txt": "track c\n"})
	require.NoError(t, e.sync(t, src, prefix, "--track-deletes"))
	require.NoError(t, os.Remove(filepath.Join(src, "b.txt")))
	require.NoError(t, e.sync(t, src, prefix, "--track-deletes")) // a deletion-only version
	mt := time.Now().Add(5 * time.Minute)
	require.NoError(t, os.WriteFile(filepath.Join(src, "a.txt"), []byte("track a, v3\n"), 0o600))
	require.NoError(t, os.Chtimes(filepath.Join(src, "a.txt"), mt, mt))
	require.NoError(t, e.sync(t, src, prefix, "--track-deletes"))
	vs := deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 3)
	require.Empty(t, vs[1].Files, "the test needs a deletion-only v2")
	assertTrackDeletes(t, e, prefix, true)
	id, err := manifest.DatasetIDOf(t.Context(), vs[0], nil)
	require.NoError(t, err)

	url := "s3://" + e.bucket + "/" + prefix
	for _, args := range [][]string{{"--dry-run"}, {"--force"}} {
		out, err := runOut(t, NewDatasetCmd(), append([]string{"prune", url, "--dataset-id", id, "--keep-last", "1",
			"--region", testRegion}, args...)...)
		require.NoError(t, err, "%v: the dataset tracks deletes:\n%s", args, out)
		assert.Contains(t, out, "Drop: 1 file(s)", args)
		assert.Contains(t, out, "b.txt", args)
	}
	require.Len(t, deletionTestVersions(t, e, prefix), 1)
}

// TestPrune_WarnsOfAFileItDropsWhenNoKeptVersionRecordsItsPolicy: a version
// written before v0.52.0 records no track_deletes, so prune can't tell what
// the dataset promises. It goes ahead, and names the file it drops (#1757).
func TestPrune_WarnsOfAFileItDropsWhenNoKeptVersionRecordsItsPolicy(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "prune-dropped-unknown"
	id, vs := keptDeletedFileDataset(t, e, prefix)
	for _, v := range vs {
		stripManifestField(t, e, prefix, v.UploadID, "track_deletes")
	}

	url := "s3://" + e.bucket + "/" + prefix
	out, err := runOut(t, NewDatasetCmd(), "prune", url, "--dataset-id", id, "--keep-last", "1", "--dry-run",
		"--region", testRegion)
	require.NoError(t, err, "no kept version says the dataset keeps deleted files:\n%s", out)
	assert.Contains(t, out, "Drop: 1 file(s)")
	assert.Contains(t, out, "b.txt")
}

// stripManifestField rewrites upload id's manifest without field, as a
// version written before the field existed is.
func stripManifestField(t *testing.T, e *uploadEmulator, prefix, id, field string) {
	t.Helper()
	doc := rawManifest(t, e, prefix, id)
	delete(doc, field)
	raw, err := json.Marshal(doc)
	require.NoError(t, err)
	m, err := manifest.FromJSONAuto(raw)
	require.NoError(t, err)
	require.NoError(t, m.UploadToS3(context.Background(), e.s3, true))
	_, ok := rawManifest(t, e, prefix, id)[field]
	require.False(t, ok, "the rewritten manifest has no %s", field)
}

// TestRunOneSync_RecordsWhetherItTracksDeletes: a ghostship cycle's version
// records its watch path's track_deletes, as a sync's does (#1757).
func TestRunOneSync_RecordsWhetherItTracksDeletes(t *testing.T) {
	for _, track := range []bool{false, true} {
		e := newUploadEmulator(t)
		src := writeSourceTree(t, map[string]string{"a.txt": "cycle a\n", "b.txt": "cycle b\n"})
		p := fleetCycleParams(t, e, src, e.s3)
		p.trackDeletes = track
		_, err := runOneSync(context.Background(), p)
		require.NoError(t, err)
		touchFile(t, src, "a.txt", "cycle a, v2\n", time.Now().Add(-time.Hour))
		_, err = runOneSync(context.Background(), p)
		require.NoError(t, err)
		require.Len(t, deletionTestVersions(t, e, p.prefix), 2)
		assertTrackDeletes(t, e, p.prefix, track)
	}
}
