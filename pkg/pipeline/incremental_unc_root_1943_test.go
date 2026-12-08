package pipeline

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestIncrementalScanner_AUNCRootInSlashFormKeepsNoCase pins #1943 for
// `upload --incremental`'s index. It keyed the previous version's files by
// RelativeToSource, which can't tell a UNC root in slash form, //SRV/share,
// as a Windows writer has recorded one since v0.45.0, from a POSIX root, so
// it kept the root's case: x.txt, which the chain stores under //srv/share,
// was new to an upload of //SRV/share and uploaded again. It keys each as a
// restore places it (manifest.SourceRelative).
func TestIncrementalScanner_AUNCRootInSlashFormKeepsNoCase(t *testing.T) {
	src := t.TempDir()
	p := filepath.Join(src, "x.txt")
	require.NoError(t, os.WriteFile(p, []byte("x1943"), 0o600))
	mt := time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)
	require.NoError(t, os.Chtimes(p, mt, mt))
	entry := func(path string) manifest.FileEntry {
		return manifest.FileEntry{Path: path, Size: 5, ModTime: mt, S3Key: "uploads/u/x"}
	}
	chain := []*manifest.Manifest{
		{UploadID: "u2", PreviousManifestID: "u1", SourcePath: "//SRV/share", Files: []manifest.FileEntry{entry("//SRV/share/y.txt")}},
		{UploadID: "u1", SourcePath: "//srv/share", Files: []manifest.FileEntry{entry("//srv/share/x.txt")}},
	}
	require.Empty(t, manifest.MixedSourceRoots(chain), "a UNC root's case names no other directory (#1826)")
	s, err := NewIncrementalScanner(manifest.MergeChain(chain), "")
	require.NoError(t, err)
	assert.False(t, s.ShouldUpload(p, "x.txt"), "x.txt is stored, under the root's other spelling")
}

// TestIncrementalScanner_OfTwoEntriesAtOnePlaceTheNewestWins pins #1943
// review round 2 (L1) for `upload --incremental`'s index: of two entries at
// one place, the last won. c1, as a v0.51.1 dataset prune compacts a chain
// of //SRV/share on //srv/share, holds x.txt under each spelling, and u3
// stores B over it. Files are sorted by path, so c1's //srv/share/x.txt
// came last, and a source holding B was uploaded again on every run. The
// entry that places first wins (manifest.PlacedFiles): the newer version's.
func TestIncrementalScanner_OfTwoEntriesAtOnePlaceTheNewestWins(t *testing.T) {
	src := t.TempDir()
	p := filepath.Join(src, "x.txt")
	require.NoError(t, os.WriteFile(p, []byte("B19"), 0o600))
	mt := time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)
	require.NoError(t, os.Chtimes(p, mt, mt))
	entry := func(path string, size int64) manifest.FileEntry {
		return manifest.FileEntry{Path: path, Size: size, ModTime: mt, S3Key: "uploads/u/" + path}
	}
	chain := []*manifest.Manifest{
		{UploadID: "u3", PreviousManifestID: "c1", SourcePath: "//SRV/share",
			Files: []manifest.FileEntry{entry("//SRV/share/x.txt", 3)}},
		{UploadID: "c1", SourcePath: "//SRV/share",
			Files: []manifest.FileEntry{entry("//SRV/share/x.txt", 4), entry("//srv/share/x.txt", 5)}},
	}
	dataset := manifest.MergeChain(chain)
	require.Len(t, dataset.Files, 2, "the merged view holds B and c1's //srv/share/x.txt")
	s, err := NewIncrementalScanner(dataset, "")
	require.NoError(t, err)
	assert.False(t, s.ShouldUpload(p, "x.txt"), "the source holds B, the newest x.txt")
}
