package pipeline

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestIncrementalScanner_ALinkAtTwoCopiesSaysBothStand pins the #1993 review
// round 2 nit for `upload --incremental`, with #1972: where the previous
// version holds two copies of a file under two spellings of its root, of
// different bytes, its index has no entry (#1982), so a link at the place
// was named as a new one, "Skipping …: symbolic link", with no word that the
// two copies stand. It now says so, as sync does (NotRegularPath.Unordered).
// A link at a place of one copy keeps its note.
func TestIncrementalScanner_ALinkAtTwoCopiesSaysBothStand(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"x.txt", "y.txt"} {
		if err := os.Symlink("elsewhere", filepath.Join(dir, name)); err != nil {
			t.Skipf("no symbolic links here: %v", err)
		}
	}
	const chunk = "uploads/c1/chunk"
	prev := &manifest.Manifest{SourcePath: `C:\Data`, Files: []manifest.FileEntry{
		{Path: `C:\Data\x.txt`, Size: 4, Checksum: "sha-a0", S3Key: chunk},
		{Path: `c:\data\x.txt`, Size: 5, Checksum: "sha-a", S3Key: chunk},
		{Path: `C:\Data\y.txt`, Size: 2, Checksum: "sha-y", S3Key: chunk},
	}}
	s, err := NewIncrementalScanner(prev, "")
	require.NoError(t, err)
	for _, name := range []string{"x.txt", "y.txt"} {
		assert.False(t, s.ShouldUpload(filepath.Join(dir, name), name), "%s: a link isn't uploaded", name)
	}
	got := s.NotRegular()
	require.Len(t, got, 2)
	assert.True(t, got[0].Copies, "x.txt: the previous version's two copies")
	assert.False(t, got[0].Tracked, "x.txt has no one entry that places first")
	assert.Equal(t, manifest.NotRegularPath{Type: fs.ModeSymlink, Files: 1, Unordered: 1}.Note(got[0].Path), got[0].Note())
	assert.Contains(t, got[0].Note(), "two copies of it, under two spellings of its root, stand")
	assert.False(t, got[1].Copies, "y.txt: one copy")
	// The note quotes the path as %q does, so a Windows path's `\` is doubled.
	assert.Equal(t, fmt.Sprintf("⚠️  %q is now a symbolic link: not stored; the previous version's copy stands\n", got[1].Path), got[1].Note())
}
