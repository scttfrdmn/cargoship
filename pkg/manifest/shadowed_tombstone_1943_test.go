package manifest

import (
	"path"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestComputeDelta_AShadowedSpellingOfALiveFileIsNoDeletion pins #1943
// review round 3 (I1). c1, of a Windows root, holds x.txt spelled with the
// root's other case, A, and u3 stores x.txt spelled as the root is, B, over
// it. A --track-deletes sync from the root's other spelling found x.txt
// Same, and recorded c1's spelling deleted, as the shadowed one. But
// MergeChain gives an older version's paths the newest root's spelling
// (mergeKeys, #1826) and keys the newest version's tombstones as written,
// so with the new version's root, u3's B took c1's spelling, and the
// tombstone took B out of the dataset: a restore of it lacked a live file,
// and so did every version after it, as u6. A shadowed spelling is recorded
// deleted only when the source no longer holds a file at its place.
func TestComputeDelta_AShadowedSpellingOfALiveFileIsNoDeletion(t *testing.T) {
	mt := time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)
	entry := func(p string, size int64) FileEntry {
		return FileEntry{Path: p, Size: size, ModTime: mt, S3Key: "uploads/u/" + filepath.ToSlash(p), ObjectETag: "e", Mode: new(uint32(0o644))}
	}
	holdsB := func(t *testing.T, m *Manifest, why string) {
		t.Helper()
		var at []int64
		for _, f := range m.Files {
			if path.Base(filepath.ToSlash(f.Path)) == "x.txt" || path.Base(slashed(true, f.Path)) == "x.txt" {
				at = append(at, f.Size)
			}
		}
		assert.Contains(t, at, int64(3), "%s: the dataset holds B, the file the source holds", why)
	}
	for _, c := range []struct {
		name, root, older, newer, next, later string
	}{
		{"a drive root", "C:/Data", "c:/data/x.txt", "C:/Data/x.txt", `c:\data`, "c:/data"},
		{"a drive root with `\\`", `C:\Data`, `c:\data\x.txt`, `C:\Data\x.txt`, `c:\data`, "c:/data"},
		{"a UNC root in slash form", "//SRV/share", "//srv/share/x.txt", "//SRV/share/x.txt", "//srv/share", "//srv/share"},
		{"a UNC root with `\\`", `\\SRV\share`, `\\srv\share\x.txt`, `\\SRV\share\x.txt`, `\\srv\share`, "//srv/share"},
	} {
		t.Run(c.name, func(t *testing.T) {
			c1 := &Manifest{UploadID: "c1", SourcePath: c.root, Files: []FileEntry{entry(c.older, 5)}}
			u3 := &Manifest{UploadID: "u3", PreviousManifestID: "c1", SourcePath: c.root, Files: []FileEntry{entry(c.newer, 3)}}
			dataset := MergeChain([]*Manifest{u3, c1})
			require.Len(t, dataset.Files, 1, "#1982: c1's x.txt folds into u3's place, as a spelling of the root")

			local := []FileInfo{{Path: "x.txt", Size: 3, ModTime: mt}}
			d, err := ComputeDelta(local, dataset, &SyncOptions{TrackDeletes: true})
			require.NoError(t, err)
			assert.Len(t, d.Same, 1, "the source holds B")
			assert.Empty(t, d.Deleted, "the source still holds a file at x.txt")

			u5 := &Manifest{UploadID: "u5", PreviousManifestID: "u3", SourcePath: c.next, DeletedPaths: d.Deleted, TrackDeletes: true}
			holdsB(t, MergeChain([]*Manifest{u5, u3, c1}), "the sync's version")
			u6 := &Manifest{UploadID: "u6", PreviousManifestID: "u5", SourcePath: c.later,
				Files: []FileEntry{entry(c.later+"/y.txt", 2)}}
			holdsB(t, MergeChain([]*Manifest{u6, u5, u3, c1}), "a later version that stores no x.txt")

			// A real deletion records the place, and its tombstone takes
			// every spelling of x.txt out of the dataset (#1982).
			d, err = ComputeDelta(nil, dataset, &SyncOptions{TrackDeletes: true})
			require.NoError(t, err)
			assert.Equal(t, []string{c.newer}, d.Deleted)
			u7 := &Manifest{UploadID: "u7", PreviousManifestID: "u3", SourcePath: c.next, DeletedPaths: d.Deleted, TrackDeletes: true}
			assert.Empty(t, MergeChain([]*Manifest{u7, u3, c1}).Files, "no spelling of x.txt stays")
		})
	}
}
