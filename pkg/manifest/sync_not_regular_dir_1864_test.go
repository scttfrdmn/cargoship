package manifest

import (
	"fmt"
	"io/fs"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestComputeDelta_ATrackedDirectoryThatIsNowNotRegular pins the #1864
// review's I1. A directory the previous version holds files under that is
// now a symbolic link, or on Windows a junction, which Go reports as
// fs.ModeIrregular, isn't walked, so the scan records only the directory's
// own path. Matching that against each file's path, the delta took every
// file under it for a deleted one, and `sync --track-deletes` recorded them
// so. They are kept now, under the nearest skipped directory above them, once
// per directory, with a count of the files and of those the previous version
// never stored (#902). A sibling whose name merely starts with the
// directory's isn't under it. It runs on Windows, as the smoke job's -short
// run does, where it also pins the slash form skipUnder keys a nested entry
// in (the review's M8): an entry at e\sub must match e/sub/v.txt.
func TestComputeDelta_ATrackedDirectoryThatIsNowNotRegular(t *testing.T) {
	root := filepath.Join(t.TempDir(), "src")
	mtime := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	prev := &Manifest{UploadID: "v1", SourcePath: root}
	var local []FileInfo
	add := func(rel, key string, here bool) {
		t.Helper()
		prev.Files = append(prev.Files, FileEntry{Path: filepath.Join(root, filepath.FromSlash(rel)), Size: 1,
			ModTime: mtime, S3Key: key, ObjectETag: "e", Mode: new(uint32(0o644))})
		if here {
			local = append(local, FileInfo{Path: filepath.FromSlash(rel), Size: 1, ModTime: mtime})
		}
	}
	add("a.txt", "uploads/v1/a.txt", true)
	add("d/x.txt", "uploads/v1/d/x.txt", false)
	add("d/sub/y.txt", "uploads/v1/d/sub/y.txt", false)
	add("d/sub/never.txt", "", false)
	add("dd/z.txt", "uploads/v1/dd/z.txt", true)
	add("e/w.txt", "uploads/v1/e/w.txt", true)
	add("e/sub/v.txt", "uploads/v1/e/sub/v.txt", false)
	add("gone.txt", "uploads/v1/gone.txt", false)

	tree := &LocalTree{Root: root}
	tree.skipUnder(filepath.Join(root, "d"), "d", fs.ModeIrregular)
	tree.skipUnder(filepath.Join(root, "e", "sub"), filepath.Join("e", "sub"), fs.ModeSymlink|0o777)
	tree.skipUnder(filepath.Join(root, "new.lnk"), "new.lnk", fs.ModeSymlink)
	mode, ok := tree.SkippedPaths["e/sub"]
	require.True(t, ok, "keyed in slash form, as the previous version's paths are matched")
	assert.Equal(t, fs.ModeSymlink, mode, "the type bits alone")
	assert.Equal(t, tree.Skipped[1].Path, tree.Abs("e/sub"), "the path the walk found, from the root")

	for _, track := range []bool{true, false} {
		t.Run(fmt.Sprintf("track deletes %v", track), func(t *testing.T) {
			delta, err := ComputeDelta(local, prev, &SyncOptions{TrackDeletes: track, SkippedPaths: tree.SkippedPaths})
			require.NoError(t, err)
			if track {
				assert.Equal(t, []string{filepath.Join(root, "gone.txt")}, delta.Deleted, "only the file that is gone")
			} else {
				assert.Empty(t, delta.Deleted)
			}
			assert.Empty(t, delta.New)
			assert.Empty(t, delta.Modified)
			assert.Equal(t, []NotRegularPath{
				{At: "d", Type: fs.ModeIrregular, Dir: true, Files: 3, Unstored: 1},
				{At: "e/sub", Type: fs.ModeSymlink, Dir: true, Files: 1},
			}, delta.NotRegular, "once per directory, the nearest one above each file")
		})
	}
}

// TestNotRegularPathNote_SaysWhatStands pins the line for each kind of kept
// path (#1864 review): a file whose copy stands, as `upload --incremental`
// words it (#1818); one the previous version never stored (#902), which no
// copy of stands; and a directory, named once with how many files under it
// stand.
func TestNotRegularPathNote_SaysWhatStands(t *testing.T) {
	const at = "/src/p"
	for _, tc := range []struct {
		p    NotRegularPath
		want string
	}{
		{NotRegularPath{Type: fs.ModeSymlink, Files: 1}, "is now a symbolic link: not stored; the previous version's copy stands"},
		{NotRegularPath{Type: fs.ModeNamedPipe, Files: 1}, "is now not a regular file (p---------): not stored; the " +
			"previous version's copy stands"},
		{NotRegularPath{Type: fs.ModeSymlink, Files: 1, Unstored: 1}, "is now a symbolic link: not stored, and the " +
			"previous version never stored a copy of it either"},
		{NotRegularPath{Type: fs.ModeSymlink, Files: 1, Unordered: 1}, "is now a symbolic link: not stored; the " +
			"previous version's two copies of it, under two spellings of its root, stand, and nothing records which is newer"},
		{NotRegularPath{Type: fs.ModeSymlink, Dir: true, Files: 2, Unordered: 1}, "is now a symbolic link: nothing " +
			"under it is stored; the previous version's copies of the 2 files under it stand"},
		{NotRegularPath{Type: fs.ModeSymlink, Dir: true, Files: 1}, "is now a symbolic link: nothing under it is " +
			"stored; the previous version's copy of the file under it stands"},
		{NotRegularPath{Type: fs.ModeIrregular, Dir: true, Files: 2}, "is now not a regular file (?---------): " +
			"nothing under it is stored; the previous version's copies of the 2 files under it stand"},
		{NotRegularPath{Type: fs.ModeSymlink, Dir: true, Files: 1, Unstored: 1}, "is now a symbolic link: nothing " +
			"under it is stored, and the previous version never stored a copy of the file under it either"},
		{NotRegularPath{Type: fs.ModeSymlink, Dir: true, Files: 3, Unstored: 3}, "is now a symbolic link: nothing " +
			"under it is stored, and the previous version never stored a copy of the 3 files under it either"},
		{NotRegularPath{Type: fs.ModeSymlink, Dir: true, Files: 3, Unstored: 1}, "is now a symbolic link: nothing " +
			"under it is stored; the previous version's copies of 2 of the 3 files under it stand, and it never " +
			"stored a copy of the rest"},
	} {
		assert.Equal(t, "⚠️  \"/src/p\" "+tc.want+"\n", tc.p.Note(at), "%+v", tc.p)
	}
}
