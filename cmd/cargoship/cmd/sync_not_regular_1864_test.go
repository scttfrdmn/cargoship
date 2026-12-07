package cmd

import (
	"bytes"
	"fmt"
	"io/fs"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestWarnSkipped_NamesAKeptFileAsUploadDoes pins sync's half of #1864's
// warnings: an entry at a path the previous version holds a file at, or
// files under, is named once, as `upload --incremental` names such a file
// (#1818), and a new link as before. Past manifest.MaxNamedSkipped, the count
// says at how many the copies stand.
func TestWarnSkipped_NamesAKeptFileAsUploadDoes(t *testing.T) {
	root := filepath.Join(t.TempDir(), "src")
	link := manifest.SkippedEntry{Path: filepath.Join(root, "b.txt"), Type: fs.ModeSymlink}
	fifo := manifest.SkippedEntry{Path: filepath.Join(root, "c.txt"), Type: fs.ModeNamedPipe}
	dir := manifest.SkippedEntry{Path: filepath.Join(root, "d", "e"), Type: fs.ModeIrregular}
	newLink := manifest.SkippedEntry{Path: filepath.Join(root, "new.lnk"), Type: fs.ModeSymlink}
	kept := []manifest.NotRegularPath{{At: "b.txt", Type: fs.ModeSymlink, Files: 1},
		{At: "c.txt", Type: fs.ModeNamedPipe, Files: 1}, {At: "d/e", Type: fs.ModeIrregular, Dir: true, Files: 2}}
	note := func(i int, at manifest.SkippedEntry) string { return kept[i].Note(at.Path) }

	var w bytes.Buffer
	warnSkipped(&w, &manifest.LocalTree{Root: root, Skipped: []manifest.SkippedEntry{link, fifo, dir, newLink},
		Symlinks: 2, NonRegular: 2}, kept)
	assert.Equal(t, note(0, link)+note(1, fifo)+note(2, dir)+
		fmt.Sprintf("⚠️  Skipping %q: symbolic link (not followed)\n", newLink.Path), w.String())
	assert.Contains(t, w.String(), "the previous version's copies of the 2 files under it stand")

	w.Reset()
	tree := &manifest.LocalTree{Root: root, Skipped: []manifest.SkippedEntry{link}, Symlinks: 30, NonRegular: 2}
	warnSkipped(&w, tree, kept)
	assert.Equal(t, note(0, link)+"⚠️  Skipped 32 entries in all: 30 symbolic links (not followed) and 2 other files "+
		"that are not regular files (FIFOs, sockets, devices); at or under 3 of them the previous version has files, "+
		"and its stored copies stand\n", w.String())

	w.Reset()
	warnSkipped(&w, tree, nil)
	assert.Equal(t, fmt.Sprintf("⚠️  Skipping %q: symbolic link (not followed)\n⚠️  Skipped 32 entries in all: 30 "+
		"symbolic links (not followed) and 2 other files that are not regular files (FIFOs, sockets, devices)\n",
		link.Path), w.String(), "with no kept file, as before")
}

// TestNotRegularWarning_NamesAtMostFive pins the heartbeat warning of
// #1864: the first maxNamedKeptPaths paths, each once, with the files under
// one that was a directory and those never stored (#902), then a count of
// the rest.
func TestNotRegularWarning_NamesAtMostFive(t *testing.T) {
	root := filepath.Join(t.TempDir(), "src")
	tree := &manifest.LocalTree{Root: root}
	q := func(rel string) string { return strconv.Quote(filepath.Join(root, filepath.FromSlash(rel))) }
	kept := func(n int) []manifest.NotRegularPath {
		out := make([]manifest.NotRegularPath, n)
		for i := range out {
			out[i] = manifest.NotRegularPath{At: fmt.Sprintf("f%d", i), Files: 1}
		}
		return out
	}
	assert.Empty(t, notRegularWarning(tree, nil))
	tail := ", so no deletion is recorded and the previous version's stored copies stand: "
	one := "1 path where the previous version holds files is now a symbolic link or a special file, which isn't stored"
	many := " paths where the previous version holds files are now symbolic links or special files, which aren't stored"
	assert.Equal(t, one+tail+q("f0"), notRegularWarning(tree, kept(1)))
	assert.Equal(t, "5"+many+tail+q("f0")+", "+q("f1")+", "+q("f2")+", "+q("f3")+", "+q("f4"),
		notRegularWarning(tree, kept(5)))
	assert.Equal(t, "7"+many+tail+q("f0")+", "+q("f1")+", "+q("f2")+", "+q("f3")+", "+q("f4")+", and 2 more",
		notRegularWarning(tree, kept(7)))

	dirs := []manifest.NotRegularPath{{At: "a/d", Dir: true, Files: 2}, {At: "b", Files: 1, Unstored: 1},
		{At: "e", Dir: true, Files: 1}, {At: "g", Dir: true, Files: 3, Unstored: 1}}
	assert.Equal(t, "4"+many+tail+q("a/d")+" (2 files), "+q("b")+" (never stored), "+q("e")+" (1 file), "+q("g")+
		" (3 files, 1 never stored)", notRegularWarning(tree, dirs), "a directory once, with its files")
}
