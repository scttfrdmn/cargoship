package pipeline

import (
	"io/fs"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestNotRegularEntryNote_IsSyncsLine pins that `upload --incremental` and
// sync name a file the previous version holds at a path that is now a link
// or a special file with one line (#1864, #1818), that a file the previous
// version never stored (#902) isn't said to have a copy that stands, and that
// an untracked entry is named as the scan names a skipped one.
func TestNotRegularEntryNote_IsSyncsLine(t *testing.T) {
	stored := manifest.FileEntry{Path: "/src/b.txt", S3Key: "uploads/v1/b.txt", ObjectETag: "e", Mode: new(uint32(0o644))}
	for _, mode := range []fs.FileMode{fs.ModeSymlink | 0o777, fs.ModeNamedPipe | 0o600, fs.ModeDevice | fs.ModeCharDevice} {
		e := NotRegularEntry{Path: "/src/b.txt", Mode: mode, Tracked: true, Previous: stored}
		want := manifest.NotRegularPath{Type: mode.Type(), Files: 1}.Note("/src/b.txt")
		assert.Equal(t, want, e.Note(), "mode %v", mode)
	}
	assert.Equal(t, "⚠️  \"/src/b.txt\" is now a symbolic link: not stored; the previous version's copy stands\n",
		NotRegularEntry{Path: "/src/b.txt", Mode: fs.ModeSymlink, Tracked: true, Previous: stored}.Note())
	assert.Equal(t, "⚠️  \"/src/b.txt\" is now a symbolic link: not stored, and the previous version never stored a "+
		"copy of it either\n", NotRegularEntry{Path: "/src/b.txt", Mode: fs.ModeSymlink, Tracked: true,
		Previous: manifest.FileEntry{Path: "/src/b.txt"}}.Note())
	assert.Equal(t, "⚠️  Skipping \"/src/l\": symbolic link (not followed)\n",
		NotRegularEntry{Path: "/src/l", Mode: fs.ModeSymlink | 0o777}.Note())
	assert.Equal(t, "⚠️  Skipping \"/src/p\": not a regular file (p---------)\n",
		NotRegularEntry{Path: "/src/p", Mode: fs.ModeNamedPipe | 0o600}.Note())
}
