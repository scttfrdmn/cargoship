package cmd

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/manifestcache"
)

// caseVariant1973 is a cycle of dir/data, on a dataset of dir/Data, for
// caseVariantWarning: its params, with a manifest cache that holds an entry
// of dir/Data under the same bucket, prefix and writer, and the manifests a
// cycle that reads them lists, whose head is v2.
func caseVariant1973(t *testing.T, dir string) (p syncRunParams, listed []*manifest.Manifest, recorded string) {
	t.Helper()
	recorded = filepath.Join(dir, "Data")
	store, err := manifestcache.NewStore(t.TempDir())
	require.NoError(t, err)
	p = syncRunParams{bucket: "b", prefix: "writers/w1", writerID: "w1", sourcePath: filepath.Join(dir, "data"),
		manifestCache: store}
	at := time.Date(2026, 12, 8, 1, 0, 0, 0, time.UTC)
	v1 := &manifest.Manifest{UploadID: "v1", DatasetID: "v1", VersionOrdinal: 1, SourcePath: recordedRoot(recorded),
		CreatedAt: at}
	v2 := &manifest.Manifest{UploadID: "v2", DatasetID: "v1", VersionOrdinal: 2, PreviousManifestID: "v1",
		SourcePath: recordedRoot(recorded), CreatedAt: at.Add(time.Hour)}
	other := &manifest.Manifest{UploadID: "o1", DatasetID: "o1", VersionOrdinal: 1, SourcePath: "/elsewhere",
		CreatedAt: at.Add(2 * time.Hour)}
	k := cacheKeyFor(p)
	k.SourcePath = recorded
	require.NoError(t, store.Save(k, v2, "0.52.0"))
	return p, []*manifest.Manifest{v1, v2, other}, recorded
}

// TestCaseVariantWarning_OneDirectoryOnACaseInsensitiveVolume pins #1973.
// A cycle of dir/data, on a dataset of dir/Data, on a volume that compares
// names without case, starts a new dataset of the same directory: a sync
// matches a dataset by its root as recorded, and a write-only writer its
// cache entry by the root it keys. Its heartbeat now says so, and names the
// spelling to give, from the manifests it listed or, for a writer that
// can't read them, from its manifest cache. One that continues a dataset,
// and --force, say nothing.
func TestCaseVariantWarning_OneDirectoryOnACaseInsensitiveVolume(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a Windows root's case names no other directory (#1826)")
	}
	dir := t.TempDir()
	if !caseFolded(t, dir) {
		t.Skip("this volume compares names with case; TestCaseVariantWarning_TwoDirectoriesOfOneNameButCase covers it")
	}
	p, listed, recorded := caseVariant1973(t, dir)
	give := "Give the source as " + recordedRoot(recorded) + " (the SOURCE_DIR of `sync` or `ghostship run`, or a " +
		"watch_paths path in the ghostship config) to continue that dataset"

	w := caseVariantWarning(p, previousManifestResolution{source: deltaSourceNone}, listed)
	t.Log(w)
	assert.Contains(t, w, "upload v2, the newest version of a dataset under s3://b/writers/w1, records its source root as "+
		recordedRoot(recorded)+", and this cycle backs up "+p.sourcePath)
	assert.Contains(t, w, "On this machine the two are one directory, on a volume that compares names without case")
	assert.Contains(t, w, "So this cycle uploads every file again as a new dataset of "+p.sourcePath)
	assert.Contains(t, w, give)

	w = caseVariantWarning(p, previousManifestResolution{source: deltaSourceNone,
		newDataset: "its manifest cache has no entry for this watch path"}, nil)
	t.Log(w)
	assert.Contains(t, w, "this writer's manifest cache holds an entry of the dataset of "+recorded+", under the same "+
		"bucket, prefix and writer, and this cycle backs up "+p.sourcePath)
	assert.Contains(t, w, give)

	for name, prev := range map[string]previousManifestResolution{
		"a dataset continued":   {manifest: listed[1], source: deltaSourceS3},
		"a full version of one": {identity: listed[1], source: deltaSourceNone},
	} {
		assert.Empty(t, caseVariantWarning(p, prev, listed), name)
	}
	forced := p
	forced.force = true
	assert.Empty(t, caseVariantWarning(forced, previousManifestResolution{source: deltaSourceNone}, listed), "--force")
	otherWriter := p
	otherWriter.writerID = "w2"
	assert.Empty(t, caseVariantWarning(otherWriter, previousManifestResolution{source: deltaSourceNone,
		newDataset: "its manifest cache has no entry for this watch path"}, nil), "another writer's entry")

	// #2034 review L1: beside an older entry of dir/DATA, which sorts before
	// dir/Data, the note names dir/Data's, the dataset written last.
	older := cacheKeyFor(p)
	older.SourcePath = filepath.Join(dir, "DATA")
	require.NoError(t, p.manifestCache.Save(older, &manifest.Manifest{UploadID: "d0", DatasetID: "d0", VersionOrdinal: 1,
		SourcePath: recordedRoot(older.SourcePath), CreatedAt: listed[0].CreatedAt.Add(-time.Hour)}, "0.52.0"))
	w = caseVariantWarning(p, previousManifestResolution{source: deltaSourceNone,
		newDataset: "its manifest cache has no entry for this watch path"}, nil)
	assert.Contains(t, w, "holds an entry of the dataset of "+recorded+", under the same bucket")
	assert.Contains(t, w, "Give the source as "+recordedRoot(recorded)+" (")
}

// TestCaseVariantHead_TheDatasetWrittenLast pins #1973's choice between two
// datasets of the directory under other spellings: the head of the one
// written last, as manifest.LatestForRoot picks among a root's datasets,
// whatever order they are listed in.
func TestCaseVariantHead_TheDatasetWrittenLast(t *testing.T) {
	at := time.Date(2026, 12, 8, 1, 0, 0, 0, time.UTC)
	v1 := &manifest.Manifest{UploadID: "v1", DatasetID: "v1", VersionOrdinal: 1, SourcePath: "/a/Data", CreatedAt: at}
	v2 := &manifest.Manifest{UploadID: "v2", DatasetID: "v1", VersionOrdinal: 2, PreviousManifestID: "v1",
		SourcePath: "/a/Data", CreatedAt: at.Add(2 * time.Hour)}
	d1 := &manifest.Manifest{UploadID: "d1", DatasetID: "d1", VersionOrdinal: 1, SourcePath: "/a/DATA",
		CreatedAt: at.Add(time.Hour)}
	o1 := &manifest.Manifest{UploadID: "o1", DatasetID: "o1", VersionOrdinal: 1, SourcePath: "/a/other",
		CreatedAt: at.Add(3 * time.Hour)}
	same := func(root string) bool { return strings.EqualFold(root, "/a/data") }
	for name, listed := range map[string][]*manifest.Manifest{
		"Data listed first": {v1, v2, d1, o1},
		"DATA listed first": {d1, o1, v2, v1},
	} {
		head := caseVariantHead(listed, same)
		require.NotNil(t, head, name)
		assert.Equal(t, "v2", head.UploadID, name)
	}
	assert.Nil(t, caseVariantHead([]*manifest.Manifest{o1}, same), "no other spelling")
}

// TestCaseVariantWarning_TwoDirectoriesOfOneNameButCase is #1973's control:
// on a volume that compares names with case, Data and data are two
// directories, and neither path has the note.
func TestCaseVariantWarning_TwoDirectoriesOfOneNameButCase(t *testing.T) {
	dir := t.TempDir()
	if caseFolded(t, dir) {
		t.Skip("this volume compares names without case; TestCaseVariantWarning_OneDirectoryOnACaseInsensitiveVolume covers it")
	}
	p, listed, _ := caseVariant1973(t, dir)
	require.NoError(t, os.Mkdir(p.sourcePath, 0o700))
	assert.Empty(t, caseVariantWarning(p, previousManifestResolution{source: deltaSourceNone}, listed))
	assert.Empty(t, caseVariantWarning(p, previousManifestResolution{source: deltaSourceNone,
		newDataset: "its manifest cache has no entry for this watch path"}, nil))
}

// TestCaseVariantWarning_ALinkOfAnotherCaseIsNoCaseInsensitiveVolume pins
// #1973's use of #1943 review round 2 (L2): on a volume that compares names
// with case, a recorded Data renamed to data, with a link Data -> data left
// behind, names one directory with data by the link, and gets no note.
func TestCaseVariantWarning_ALinkOfAnotherCaseIsNoCaseInsensitiveVolume(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a Windows root's case names no other directory (#1826)")
	}
	dir := t.TempDir()
	if caseFolded(t, dir) {
		t.Skip("this volume compares names without case, so Data and data can't be a link and its target")
	}
	p, listed, recorded := caseVariant1973(t, dir)
	require.NoError(t, os.Remove(recorded))
	require.NoError(t, os.Mkdir(p.sourcePath, 0o700))
	require.NoError(t, os.Symlink("data", recorded))
	assert.Empty(t, caseVariantWarning(p, previousManifestResolution{source: deltaSourceNone}, listed))
	assert.Empty(t, caseVariantWarning(p, previousManifestResolution{source: deltaSourceNone,
		newDataset: "its manifest cache has no entry for this watch path"}, nil))
}
