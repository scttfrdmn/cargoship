package pipeline

import (
	"io/fs"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestNotRegularEntryNote_IsSyncsLine pins that `upload --incremental` and
// sync name a file the previous version holds at a path that is now a link
// or a special file with one line (#1864, #1818), and that an untracked
// entry is named as the scan names a skipped one.
func TestNotRegularEntryNote_IsSyncsLine(t *testing.T) {
	for _, mode := range []fs.FileMode{fs.ModeSymlink | 0o777, fs.ModeNamedPipe | 0o600, fs.ModeDevice | fs.ModeCharDevice} {
		e := NotRegularEntry{Path: "/src/b.txt", Mode: mode, Tracked: true}
		want := manifest.NotRegularFile{SkippedEntry: manifest.SkippedEntry{Path: "/src/b.txt", Type: mode.Type()}}.Note()
		assert.Equal(t, want, e.Note(), "mode %v", mode)
	}
	assert.Equal(t, "⚠️  \"/src/b.txt\" is now a symbolic link: not stored; the previous version's copy stands\n",
		NotRegularEntry{Path: "/src/b.txt", Mode: fs.ModeSymlink, Tracked: true}.Note())
	assert.Equal(t, "⚠️  Skipping \"/src/l\": symbolic link (not followed)\n",
		NotRegularEntry{Path: "/src/l", Mode: fs.ModeSymlink | 0o777}.Note())
	assert.Equal(t, "⚠️  Skipping \"/src/p\": not a regular file (p---------)\n",
		NotRegularEntry{Path: "/src/p", Mode: fs.ModeNamedPipe | 0o600}.Note())
}
