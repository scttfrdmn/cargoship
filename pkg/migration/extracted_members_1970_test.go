package migration

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// TestExtractedMembers pins #1970: the gate prices a migration's archive on
// the extracted tree's members, scanned, and, when the tree can't be scanned,
// on the files extracted, each with the longest name a path can be. #2097
// re-review, nit: at the frames the upload cuts, which a size not given
// bounded as 64 KiB ones, erring high.
func TestExtractedMembers(t *testing.T) {
	dir := t.TempDir()
	long := filepath.Join("data", "nested", "a-long-file-name.txt")
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "data", "nested"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, long), []byte("a"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "b.txt"), []byte("b"), 0o600))

	got := extractedMembers(dir, 99, pipeline.DefaultFrameSize)
	assert.Equal(t, int64(2), got.Files, "the files scanned, not the count given")
	assert.Equal(t, pipeline.DefaultFrameSize, got.FrameSize, "the frames the upload cuts")
	assert.Equal(t, len(filepath.ToSlash(dir))+1+len(filepath.ToSlash(long)), got.LongestName,
		"the longest member name: the absolute path the archiver names it by")

	assert.Equal(t, pipeline.ArchiveMembers{Files: 3, LongestName: pipeline.UnknownMemberName, FrameSize: 1 << 20},
		extractedMembers(filepath.Join(dir, "missing"), 3, 1<<20), "a tree that can't be scanned: the longest name a path can be")
}
