package manifest

import (
	"io/fs"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// bothSpellings1943 is a dataset with a version that holds both spellings of
// a UNC root in slash form (#1943 review round 2): c1, as a v0.51.1 dataset
// prune compacts a chain of //SRV/share on //srv/share, holds x.txt under
// each, A' and A, and u3, of //SRV/share, stores B over it. Merged as a
// sync's dataset is, B is the newest x.txt. c1's //srv/share/x.txt placed at
// the same path; #1982 folds it into B's key, as a spelling of the root, so
// the merged view holds B alone. It returns the merged view and the chain.
func bothSpellings1943(t *testing.T, mt time.Time) (*Manifest, []*Manifest) {
	t.Helper()
	entry := func(p string, size int64) FileEntry {
		return FileEntry{Path: p, Size: size, ModTime: mt, S3Key: "uploads/u/" + p, ObjectETag: "e", Mode: new(uint32(0o644))}
	}
	chain := []*Manifest{
		{UploadID: "u3", PreviousManifestID: "c1", SourcePath: "//SRV/share",
			Files: []FileEntry{entry("//SRV/share/x.txt", 3)}},
		{UploadID: "c1", SourcePath: "//SRV/share",
			Files: []FileEntry{entry("//SRV/share/x.txt", 4), entry("//srv/share/x.txt", 5)}},
	}
	require.Empty(t, MixedSourceRoots(chain), "a UNC root's case names no other directory (#1826)")
	m := MergeChain(chain)
	require.Len(t, m.Files, 1, "#1982: the merged view holds B alone")
	return m, chain
}

// TestComputeDelta_OfTwoEntriesAtOnePlaceTheNewestWins pins #1943 review
// round 2 (L1): the delta keyed the dataset's entries by where they place,
// and of two at one place the last won. Files are sorted by path, so c1's
// //srv/share/x.txt, A, came after u3's //SRV/share/x.txt, B, and a source
// holding B was Modified on every cycle, so every sync uploaded it again.
// The entry that places first wins: the newer version's, and of one
// version's, the one under the root as spelled. With --track-deletes the
// other spelling is recorded deleted only when the source no longer holds
// x.txt (round 3): a tombstone of it would name B after MergeChain respells
// c1's entries in a newer version's root (#1826). #1982: MergeChain folds
// c1's spellings into B's place, so a deletion records the place once, and
// its tombstone takes every spelling out of the dataset.
func TestComputeDelta_OfTwoEntriesAtOnePlaceTheNewestWins(t *testing.T) {
	mt := time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)
	dataset, chain := bothSpellings1943(t, mt)
	local := []FileInfo{{Path: "x.txt", Size: 3, ModTime: mt}}
	d, err := ComputeDelta(local, dataset, &SyncOptions{})
	require.NoError(t, err)
	assert.Empty(t, d.Modified, "the source holds B, the newest x.txt")
	assert.Len(t, d.Same, 1)
	assert.Empty(t, d.Deleted)

	d, err = ComputeDelta(local, dataset, &SyncOptions{TrackDeletes: true})
	require.NoError(t, err)
	assert.Len(t, d.Same, 1)
	assert.Empty(t, d.Deleted, "the source still holds x.txt, so no spelling of it is deleted")

	d, err = ComputeDelta(nil, dataset, &SyncOptions{TrackDeletes: true})
	require.NoError(t, err)
	assert.Equal(t, []string{"//SRV/share/x.txt"}, d.Deleted, "the place, once")
	gone := &Manifest{UploadID: "u5", PreviousManifestID: "u3", SourcePath: "//srv/share", DeletedPaths: d.Deleted}
	assert.Empty(t, MergeChain(append([]*Manifest{gone}, chain...)).Files, "no spelling of x.txt stays")

	// #1864: a path that is now a link stands, in either spelling.
	d, err = ComputeDelta(nil, dataset, &SyncOptions{TrackDeletes: true, SkippedPaths: map[string]fs.FileMode{"x.txt": fs.ModeSymlink}})
	require.NoError(t, err)
	assert.Empty(t, d.Deleted, "x.txt is a link now, so its copy stands")
	assert.Len(t, d.NotRegular, 1)
}

// TestComputeDelta_AnOlderCopyAtTheNewerOnesPathIsNoDeletion pins #1943
// review round 2 for one path from two versions. u3, of //srv/share, stores
// B, and merges over c1's //SRV/share/x.txt, a spelling of its root, but
// not over c1's //srv/share/x.txt, A, another of c1's entries, so the
// merged view holds //srv/share/x.txt twice. The newer copy wins, and with
// --track-deletes no tombstone names the path, since it still holds B.
func TestComputeDelta_AnOlderCopyAtTheNewerOnesPathIsNoDeletion(t *testing.T) {
	mt := time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)
	entry := func(p string, size int64) FileEntry {
		return FileEntry{Path: p, Size: size, ModTime: mt, S3Key: "uploads/u/" + p, ObjectETag: "e", Mode: new(uint32(0o644))}
	}
	chain := []*Manifest{
		{UploadID: "u4", PreviousManifestID: "u3", SourcePath: "//SRV/share",
			Files: []FileEntry{entry("//SRV/share/y.txt", 2)}},
		{UploadID: "u3", PreviousManifestID: "c1", SourcePath: "//srv/share",
			Files: []FileEntry{entry("//srv/share/x.txt", 3)}},
		{UploadID: "c1", SourcePath: "//SRV/share",
			Files: []FileEntry{entry("//SRV/share/x.txt", 4), entry("//srv/share/x.txt", 5)}},
	}
	require.Empty(t, MixedSourceRoots(chain), "a UNC root's case names no other directory (#1826)")
	dataset := MergeChain(chain)
	var at []int64
	for _, f := range dataset.Files {
		if f.Path == "//srv/share/x.txt" {
			at = append(at, f.Size)
		}
	}
	// #1982: c1's copies fold into u3's place, as spellings of the root, so
	// the merged view holds B alone. It held B and c1's A at one path, in an
	// order that varied from merge to merge, as the delta now needn't rank.
	require.Equal(t, []int64{3}, at, "the merged view holds B alone")
	local := []FileInfo{{Path: "x.txt", Size: 3, ModTime: mt}, {Path: "y.txt", Size: 2, ModTime: mt}}
	d, err := ComputeDelta(local, dataset, &SyncOptions{TrackDeletes: true})
	require.NoError(t, err)
	assert.Empty(t, d.Modified, "the source holds B, u3's x.txt")
	assert.Len(t, d.Same, 2)
	assert.Empty(t, d.Deleted, "the path still holds B")
}
