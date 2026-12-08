package cmd

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestSplitByRoot_AUNCRootInSlashFormKeepsNoCase pins #1943 for sync's
// split of a dataset by its root. It related each path as RelativeToSource
// does, which kept the case of a UNC root in slash form, so a file the chain
// stores under //srv/share was another root's to a dataset of //SRV/share:
// the deletion guard didn't count it, and a full version named it as left
// out with another directory's files. It places each as the delta does.
func TestSplitByRoot_AUNCRootInSlashFormKeepsNoCase(t *testing.T) {
	chain := []*manifest.Manifest{
		{UploadID: "u2", PreviousManifestID: "u1", SourcePath: "//SRV/share",
			Files: []manifest.FileEntry{{Path: "//SRV/share/y.txt", S3Key: "uploads/u2/y"}}},
		{UploadID: "u1", SourcePath: "//srv/share",
			Files: []manifest.FileEntry{{Path: "//srv/share/x.txt", S3Key: "uploads/u1/x"}, {Path: "/elsewhere/z.txt", S3Key: "uploads/u1/z"}}},
	}
	s := splitByRoot(manifest.MergeChain(chain))
	assert.Len(t, s.own.Files, 2, "x.txt and y.txt are under the root")
	assert.Equal(t, []string{"/elsewhere/z.txt"}, s.other, "only z.txt is another root's")
}

// caseFolded makes dir/Data and reports whether dir/data names it, as on a
// volume that compares names without case, such as macOS's default.
func caseFolded(t *testing.T, dir string) bool {
	t.Helper()
	require.NoError(t, os.Mkdir(filepath.Join(dir, "Data"), 0o700))
	_, err := os.Stat(filepath.Join(dir, "data"))
	return err == nil
}

// TestRefuseMixedRoot_OneDirectoryOnACaseInsensitiveVolume pins #1943 (1).
// macOS's default volume compares names without case, so /Users/a/data and
// /Users/a/Data are one directory, but a POSIX root is compared with its
// case (#1826), and `upload --incremental` of one on a version of the other
// was refused as "a version of one directory built on a version of
// another". The chain would still record two roots, which a restore refuses,
// so the upload is still refused, but it says the two are one directory and
// names the spelling to give.
func TestRefuseMixedRoot_OneDirectoryOnACaseInsensitiveVolume(t *testing.T) {
	dir := t.TempDir()
	if !caseFolded(t, dir) {
		t.Skip("this volume compares names with case; TestRefuseMixedRoot_TwoDirectoriesOfOneNameButCase covers it")
	}
	recorded, given := filepath.Join(dir, "Data"), filepath.Join(dir, "data")
	prev := &manifest.Manifest{UploadID: "u1", SourcePath: recorded,
		Files: []manifest.FileEntry{{Path: filepath.Join(recorded, "x.txt"), S3Key: "uploads/u1/x"}}}
	for _, way := range []incrementalWay{{}, {resumed: "u2"}} {
		err := refuseMixedRoot(io.Discard, prev, given, mixedRootsRuleOf(false), way)
		if runtime.GOOS == "windows" {
			assert.NoError(t, err, "a Windows root's case names no other directory (#1826)")
			continue
		}
		require.True(t, errors.Is(err, ErrUsage), "the chain would record two roots: %v", err)
		t.Log(err)
		assert.Contains(t, err.Error(), "On this machine the two are one directory, on a volume that compares names "+
			"without case, as macOS's default does")
		assert.NotContains(t, err.Error(), "a version of one directory built on a version of another")
		if way.resumed == "" {
			assert.Contains(t, err.Error(), "Give the source as "+recorded+", as upload u1 records it, to build on it")
		}
	}
}

// TestRefuseMixedRoot_TwoDirectoriesOfOneNameButCase is #1943's control: on
// a volume that compares names with case, Data and data are two
// directories, and the refusal says so, as before.
func TestRefuseMixedRoot_TwoDirectoriesOfOneNameButCase(t *testing.T) {
	dir := t.TempDir()
	if caseFolded(t, dir) {
		t.Skip("this volume compares names without case; TestRefuseMixedRoot_OneDirectoryOnACaseInsensitiveVolume covers it")
	}
	recorded, given := filepath.Join(dir, "Data"), filepath.Join(dir, "data")
	require.NoError(t, os.Mkdir(given, 0o700))
	prev := &manifest.Manifest{UploadID: "u1", SourcePath: recorded,
		Files: []manifest.FileEntry{{Path: filepath.Join(recorded, "x.txt"), S3Key: "uploads/u1/x"}}}
	err := refuseMixedRoot(io.Discard, prev, given, mixedRootsRuleOf(false), incrementalWay{})
	require.True(t, errors.Is(err, ErrUsage), "%v", err)
	assert.Contains(t, err.Error(), "a version of one directory built on a version of another")
	assert.NotContains(t, err.Error(), "one directory, on a volume")
}

// TestRefuseMixedRoot_ALinkOfAnotherCaseIsNoCaseInsensitiveVolume pins
// #1943 review round 2 (L2). On a volume that compares names with case, a
// recorded root Data renamed to data, with a link Data -> data left behind,
// names one directory with data, by the link: the note followed it, and said
// the volume compares names without case, which is false. Its advice, to
// give Data, resolved back to data (ResolveSourceRoot), so it looped.
func TestRefuseMixedRoot_ALinkOfAnotherCaseIsNoCaseInsensitiveVolume(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a Windows root's case names no other directory (#1826)")
	}
	dir := t.TempDir()
	if caseFolded(t, dir) {
		t.Skip("this volume compares names without case, so Data and data can't be a link and its target")
	}
	recorded, given := filepath.Join(dir, "Data"), filepath.Join(dir, "data")
	require.NoError(t, os.Remove(recorded))
	require.NoError(t, os.Mkdir(given, 0o700))
	require.NoError(t, os.Symlink("data", recorded))
	prev := &manifest.Manifest{UploadID: "u1", SourcePath: recorded,
		Files: []manifest.FileEntry{{Path: filepath.Join(recorded, "x.txt"), S3Key: "uploads/u1/x"}}}
	for _, way := range []incrementalWay{{}, {resumed: "u2"}} {
		err := refuseMixedRoot(io.Discard, prev, given, mixedRootsRuleOf(false), way)
		require.True(t, errors.Is(err, ErrUsage), "the chain would record two roots: %v", err)
		assert.NotContains(t, err.Error(), "compares names without case",
			"Data is a link to data, on a volume that compares names with case")
	}
}

// TestRefuseMixedRoot_TwoUnicodeFormsAreNoCaseInsensitiveVolume pins the
// note's first check (#1943 review round 2): the two Unicode forms of an
// accented name, composed and decomposed, name one directory on a volume
// that compares them as one, as macOS's default does, but they differ by
// more than case, so the note, which says the volume compares names without
// case, isn't given.
func TestRefuseMixedRoot_TwoUnicodeFormsAreNoCaseInsensitiveVolume(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a Windows root's case names no other directory (#1826)")
	}
	dir := t.TempDir()
	recorded, given := filepath.Join(dir, "caf\u00e9"), filepath.Join(dir, "cafe\u0301")
	require.NoError(t, os.Mkdir(recorded, 0o700))
	if _, err := os.Stat(given); err != nil {
		t.Skip("this volume takes the two Unicode forms of a name for two names")
	}
	prev := &manifest.Manifest{UploadID: "u1", SourcePath: recorded,
		Files: []manifest.FileEntry{{Path: filepath.Join(recorded, "x.txt"), S3Key: "uploads/u1/x"}}}
	err := refuseMixedRoot(io.Discard, prev, given, mixedRootsRuleOf(false), incrementalWay{})
	require.True(t, errors.Is(err, ErrUsage), "the chain would record two roots: %v", err)
	assert.NotContains(t, err.Error(), "compares names without case")
}

// TestRefuseMixedRoot_ARecordedTrailingSlashStillGetsTheNote pins #1943
// review round 2 (N3): the note compared the roots raw, so a recorded root
// with a trailing slash, which MixedSourceRoots compares clean, got none.
func TestRefuseMixedRoot_ARecordedTrailingSlashStillGetsTheNote(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a Windows root's case names no other directory (#1826)")
	}
	dir := t.TempDir()
	if !caseFolded(t, dir) {
		t.Skip("this volume compares names with case; TestRefuseMixedRoot_TwoDirectoriesOfOneNameButCase covers it")
	}
	recorded, given := filepath.Join(dir, "Data")+"/", filepath.Join(dir, "data")
	prev := &manifest.Manifest{UploadID: "u1", SourcePath: recorded,
		Files: []manifest.FileEntry{{Path: filepath.Join(recorded, "x.txt"), S3Key: "uploads/u1/x"}}}
	err := refuseMixedRoot(io.Discard, prev, given, mixedRootsRuleOf(false), incrementalWay{})
	require.True(t, errors.Is(err, ErrUsage), "the chain would record two roots: %v", err)
	assert.Contains(t, err.Error(), "On this machine the two are one directory")
}
