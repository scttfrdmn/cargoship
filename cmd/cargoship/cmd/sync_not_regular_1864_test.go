package cmd

import (
	"bytes"
	"fmt"
	"io/fs"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestWarnSkipped_NamesAKeptFileAsUploadDoes pins sync's half of #1864's
// warnings: an entry at a path the previous version holds a file at is named
// as `upload --incremental` names it (#1818), once, and a new link as before.
// Past manifest.MaxNamedSkipped, the count says at how many the copy stands.
func TestWarnSkipped_NamesAKeptFileAsUploadDoes(t *testing.T) {
	link := manifest.SkippedEntry{Path: "/src/b.txt", Type: fs.ModeSymlink}
	fifo := manifest.SkippedEntry{Path: "/src/c.txt", Type: fs.ModeNamedPipe}
	newLink := manifest.SkippedEntry{Path: "/src/new.lnk", Type: fs.ModeSymlink}
	kept := []manifest.NotRegularFile{{SkippedEntry: link}, {SkippedEntry: fifo}}

	var w bytes.Buffer
	warnSkipped(&w, &manifest.LocalTree{Skipped: []manifest.SkippedEntry{link, fifo, newLink}, Symlinks: 2, NonRegular: 1}, kept)
	assert.Equal(t, kept[0].Note()+kept[1].Note()+"⚠️  Skipping \"/src/new.lnk\": symbolic link (not followed)\n", w.String())

	w.Reset()
	tree := &manifest.LocalTree{Skipped: []manifest.SkippedEntry{link}, Symlinks: 30, NonRegular: 2}
	warnSkipped(&w, tree, kept)
	assert.Equal(t, kept[0].Note()+"⚠️  Skipped 32 entries in all: 30 symbolic links (not followed) and 2 other files "+
		"that are not regular files (FIFOs, sockets, devices); at 2 of them the previous version has a file, and its "+
		"copy stands\n", w.String())

	w.Reset()
	warnSkipped(&w, tree, nil)
	assert.Equal(t, "⚠️  Skipping \"/src/b.txt\": symbolic link (not followed)\n⚠️  Skipped 32 entries in all: 30 "+
		"symbolic links (not followed) and 2 other files that are not regular files (FIFOs, sockets, devices)\n",
		w.String(), "with no kept file, as before")
}

// TestNotRegularWarning_NamesAtMostFive pins the heartbeat warning of
// #1864: the first maxNamedKeptPaths paths, then a count of the rest.
func TestNotRegularWarning_NamesAtMostFive(t *testing.T) {
	kept := func(n int) []manifest.NotRegularFile {
		out := make([]manifest.NotRegularFile, n)
		for i := range out {
			out[i].Path = fmt.Sprintf("/src/f%d", i)
		}
		return out
	}
	assert.Empty(t, notRegularWarning(nil))
	lead := "file(s) the previous version holds are now symbolic links or special files, which aren't stored, so no " +
		"deletion is recorded and the previous version's copy of each stands: "
	assert.Equal(t, "1 "+lead+`"/src/f0"`, notRegularWarning(kept(1)))
	assert.Equal(t, "5 "+lead+`"/src/f0", "/src/f1", "/src/f2", "/src/f3", "/src/f4"`, notRegularWarning(kept(5)))
	assert.Equal(t, "7 "+lead+`"/src/f0", "/src/f1", "/src/f2", "/src/f3", "/src/f4", and 2 more`,
		notRegularWarning(kept(7)))
}
