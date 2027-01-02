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
		return manifest.FileEntry{Path: path, Size: 5, ModTime: mt, S3Key: "uploads/u/x", ObjectETag: "e", Mode: new(uint32(0o644))}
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
		return manifest.FileEntry{Path: path, Size: size, ModTime: mt, S3Key: "uploads/u/" + path, ObjectETag: "e", Mode: new(uint32(0o644))}
	}
	chain := []*manifest.Manifest{
		{UploadID: "u3", PreviousManifestID: "c1", SourcePath: "//SRV/share",
			Files: []manifest.FileEntry{entry("//SRV/share/x.txt", 3)}},
		{UploadID: "c1", SourcePath: "//SRV/share",
			Files: []manifest.FileEntry{entry("//SRV/share/x.txt", 4), entry("//srv/share/x.txt", 5)}},
	}
	dataset := manifest.MergeChain(chain)
	require.Len(t, dataset.Files, 1, "#1982: c1's copies fold into u3's place, as spellings of the root")
	s, err := NewIncrementalScanner(dataset, "")
	require.NoError(t, err)
	assert.False(t, s.ShouldUpload(p, "x.txt"), "the source holds B, the newest x.txt")
}

// TestIncrementalScanner_TwoCopiesOfOneFileInOneVersionAreStoredAgain pins
// #1982 for `upload --incremental`'s index. c1, as a v0.51.1 dataset prune
// compacts a chain whose root changed case, holds x.txt under each spelling
// of the root, A0, which u2 stored, and A, which u3 stored over it, and
// nothing c1 records orders them. The index took the one under the root as
// recorded, A0, so a source that held A0, the older copy, was unchanged, and
// a restore that wrote either would guess. Neither is the file at the place
// (manifest.PlacedFiles): the source's x.txt is stored again, and the
// version that stores it decides the place. Of one file's bytes under two
// spellings, the source's copy is unchanged.
func TestIncrementalScanner_TwoCopiesOfOneFileInOneVersionAreStoredAgain(t *testing.T) {
	src := t.TempDir()
	p := filepath.Join(src, "x.txt")
	require.NoError(t, os.WriteFile(p, []byte("A0A0"), 0o600))
	mt := time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)
	require.NoError(t, os.Chtimes(p, mt, mt))
	entry := func(path string, size int64, sum string) manifest.FileEntry {
		return manifest.FileEntry{Path: path, Size: size, ModTime: mt, S3Key: "uploads/c1/chunk", Checksum: sum}
	}
	for _, c := range []struct {
		name   string
		a      manifest.FileEntry
		upload bool
	}{
		{"two contents", entry("//srv/share/x.txt", 5, "sha-a"), true},
		{"one file's bytes", entry("//srv/share/x.txt", 4, "sha-a0"), false},
	} {
		t.Run(c.name, func(t *testing.T) {
			chain := []*manifest.Manifest{
				{UploadID: "u5", PreviousManifestID: "c1", SourcePath: "//SRV/share",
					Files: []manifest.FileEntry{{Path: "//SRV/share/y.txt", Size: 2, ModTime: mt, S3Key: "uploads/u5/chunk"}}},
				{UploadID: "c1", SourcePath: "//SRV/share",
					Files: []manifest.FileEntry{entry("//SRV/share/x.txt", 4, "sha-a0"), c.a}},
			}
			s, err := NewIncrementalScanner(manifest.MergeChain(chain), "")
			require.NoError(t, err)
			assert.Equal(t, c.upload, s.ShouldUpload(p, "x.txt"), "the source holds A0's bytes")
		})
	}
}
