package manifest

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// forkedDataset is #1842's probe: v1 is full (a, b), and two forks build on
// it. "u2" stores a new b, and "u3" records b deleted with its sync tracking
// deletes; u3First says which fork was written first. "u4" is a full version
// without b. No version tracks deletes but u3.
func forkedDataset(u3First bool) []*Manifest {
	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	v1 := datasetVersion(1, "", tracked(false), []FileEntry{fileEntry("a", "uploads/u1/files/d1a", 1), fileEntry("b", "uploads/u1/files/d1b", 1)})
	v2 := datasetVersion(2, "u1", tracked(false), []FileEntry{fileEntry("b", "uploads/u2/files/d2b", 2)})
	v3 := datasetVersion(2, "u1", tracked(true), nil, "b")
	v3.UploadID = "u3"
	v2.CreatedAt, v3.CreatedAt = t0.Add(2*time.Hour), t0.Add(time.Hour)
	if !u3First {
		v2.CreatedAt, v3.CreatedAt = v3.CreatedAt, v2.CreatedAt
	}
	v4 := datasetVersion(3, "", tracked(false), []FileEntry{fileEntry("a", "uploads/u4/files/d4a", 4)})
	v4.UploadID = "u4"
	return []*Manifest{v1, v2, v3, v4}
}

// TestUnrecordedDrops_ATombstoneOnAnotherForkExcusesNoCopy pins #1842 item
// 1. The newest mention of a path across the whole dataset decided, so when
// u3 was written after u2, its tombstone of b excused the drop of u2's b, the
// only copy of that file, and the prune went ahead with only the "Drop:"
// warning. Written the other way round, it was refused. Each copy is now
// judged along the versions that build on the one holding it: u3 builds on
// u1, not on u2.
func TestUnrecordedDrops_ATombstoneOnAnotherForkExcusesNoCopy(t *testing.T) {
	for _, u3First := range []bool{false, true} {
		plan, dropped := planOf(t, forkedDataset(u3First), 1)
		require.Equal(t, []string{"b"}, dropped, "u3 first: %v", u3First)
		assert.Equal(t, []string{"b"}, plan.UnrecordedDrops(dropped), "u2's b: u3 first: %v", u3First)
	}
}

// TestUnrecordedDrops_ATombstoneAlongTheCopysChain: a tombstone a version
// that builds on the copy's version wrote still excuses it, and one whose
// sync doesn't track deletes doesn't (#1757 review), however far down the
// chain the copy is.
func TestUnrecordedDrops_ATombstoneAlongTheCopysChain(t *testing.T) {
	for _, tc := range []struct {
		name  string
		td    *bool
		wants []string
	}{
		{name: "tracked", td: tracked(true)},
		{name: "recorded before v0.52.0", td: nil},
		{name: "untracked", td: tracked(false), wants: []string{"b"}},
	} {
		v1 := datasetVersion(1, "", tracked(false), []FileEntry{fileEntry("a", "uploads/u1/files/d1a", 1), fileEntry("b", "uploads/u1/files/d1b", 1)})
		v2 := datasetVersion(2, "u1", tracked(false), []FileEntry{fileEntry("b", "uploads/u2/files/d2b", 2)})
		v3 := datasetVersion(3, "u2", tc.td, nil, "b")
		v4 := datasetVersion(4, "", tracked(false), []FileEntry{fileEntry("a", "uploads/u4/files/d4a", 4)})
		plan, dropped := planOf(t, []*Manifest{v1, v2, v3, v4}, 1)
		require.Equal(t, []string{"b"}, dropped, tc.name)
		assert.Equal(t, tc.wants, plan.UnrecordedDrops(dropped), "u1's and u2's b, under u3's tombstone: %s", tc.name)
	}
}

// TestUnrecordedDrops_PathSpellings pins #1842 item 2: a tombstone is read
// in slash form, as an entry is, so one recorded with the OS separator is
// the dropped path spelled with "/" (#1004). On POSIX the two spellings are
// one; Windows tells them apart.
func TestUnrecordedDrops_PathSpellings(t *testing.T) {
	native := filepath.FromSlash("d/a")
	for _, c := range []struct{ stored, tomb string }{{"d/a", native}, {native, "d/a"}} {
		v1 := datasetVersion(1, "", tracked(false), []FileEntry{fileEntry(c.stored, "uploads/u1/files/d1a", 1), fileEntry("b", "uploads/u1/files/d1b", 1)})
		v2 := datasetVersion(2, "u1", tracked(true), nil, c.tomb)
		v3 := datasetVersion(3, "", tracked(false), []FileEntry{fileEntry("b", "uploads/u3/files/d3b", 3)})
		plan, dropped := planOf(t, []*Manifest{v1, v2, v3}, 1)
		require.Equal(t, []string{c.stored}, dropped)
		assert.Empty(t, plan.UnrecordedDrops(dropped), "%q stored, %q recorded deleted", c.stored, c.tomb)
	}
}
