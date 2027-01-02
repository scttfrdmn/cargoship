package manifest

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestDroppedPaths_UnstoredEntries: an entry with no S3Key was never stored
// (#902), so it neither keeps a file nor is one a prune drops (#1757 review).
// A kept version that builds on nothing is its own effective view, unstored
// entries and all, so its unstored b hid that the prune deletes the pruned
// v1's b, the only copy.
func TestDroppedPaths_UnstoredEntries(t *testing.T) {
	unstored := func(path string) FileEntry { return FileEntry{Path: path, Size: 1} }

	v1 := datasetVersion(1, "", tracked(false), []FileEntry{fileEntry("a", "uploads/u1/files/d1a", 1), fileEntry("b", "uploads/u1/files/d1b", 1)})
	v2 := datasetVersion(2, "", tracked(false), []FileEntry{fileEntry("a", "uploads/u2/files/d2a", 2), unstored("b")})
	plan, dropped := planOf(t, []*Manifest{v1, v2}, 1)
	assert.Equal(t, []string{"b"}, dropped, "v1 holds the only stored b")
	assert.Equal(t, []string{"b"}, plan.UnrecordedDrops(dropped))

	v1 = datasetVersion(1, "", tracked(false), []FileEntry{fileEntry("a", "uploads/u1/files/d1a", 1), unstored("c")})
	v2 = datasetVersion(2, "", tracked(false), []FileEntry{fileEntry("a", "uploads/u2/files/d2a", 2)})
	_, dropped = planOf(t, []*Manifest{v1, v2}, 1)
	assert.Empty(t, dropped, "v1 never stored c, so the prune deletes no copy of it")
}

// TestUnrecordedDrops: a file a sync recorded deleted while it tracked deletes
// is one the dataset dropped on purpose, so a prune that removes its last
// copy doesn't break the promise of a later sync that doesn't track deletes
// (#1757 review). It is one only while the tombstone is the file's newest
// mention.
func TestUnrecordedDrops(t *testing.T) {
	ab := []FileEntry{fileEntry("a", "uploads/u1/files/d1a", 1), fileEntry("b", "uploads/u1/files/d1b", 1)}
	native := filepath.FromSlash("d/a")
	for _, c := range []struct {
		name       string
		vs         []*Manifest
		keep       int
		dropped    []string
		unrecorded []string
	}{
		{
			name: "deleted while tracked, then tracking stopped",
			vs: []*Manifest{
				datasetVersion(1, "", tracked(true), ab),
				datasetVersion(2, "u1", tracked(true), nil, "b"),
				datasetVersion(3, "u2", tracked(false), []FileEntry{fileEntry("c", "uploads/u3/files/d3c", 3)}),
				datasetVersion(4, "u3", tracked(false), []FileEntry{fileEntry("e", "uploads/u4/files/d4e", 4)}),
			},
			keep: 2, dropped: []string{"b"},
		},
		{
			name: "deleted by a sync before v0.52.0, which recorded a tombstone only with --track-deletes (#555)",
			vs: []*Manifest{
				datasetVersion(1, "", nil, ab),
				datasetVersion(2, "u1", nil, nil, "b"),
				datasetVersion(3, "u2", tracked(false), []FileEntry{fileEntry("c", "uploads/u3/files/d3c", 3)}),
				datasetVersion(4, "u3", tracked(false), []FileEntry{fileEntry("e", "uploads/u4/files/d4e", 4)}),
			},
			keep: 2, dropped: []string{"b"},
		},
		{
			name: "a tombstone spelled with slashes, of a file spelled with the OS separator (#1004)",
			vs: []*Manifest{
				datasetVersion(1, "", tracked(true), []FileEntry{fileEntry(native, "uploads/u1/files/d1a", 1), fileEntry("b", "uploads/u1/files/d1b", 1)}),
				datasetVersion(2, "u1", tracked(true), nil, "d/a"),
				datasetVersion(3, "u2", tracked(false), []FileEntry{fileEntry("c", "uploads/u3/files/d3c", 3)}),
				datasetVersion(4, "u3", tracked(false), []FileEntry{fileEntry("e", "uploads/u4/files/d4e", 4)}),
			},
			keep: 2, dropped: []string{native},
		},
		{
			name: "a kept version's tombstone is newer than a pruned version's entry",
			vs: []*Manifest{
				datasetVersion(1, "", tracked(true), ab),
				datasetVersion(2, "u1", tracked(true), nil, "b"),
			},
			keep: 1, dropped: []string{"b"},
		},
		{
			name: "re-added after the tombstone, then left out by a full version",
			vs: []*Manifest{
				datasetVersion(1, "", tracked(true), ab),
				datasetVersion(2, "u1", tracked(true), nil, "b"),
				datasetVersion(3, "u2", tracked(false), []FileEntry{fileEntry("b", "uploads/u3/files/d3b", 3)}),
				datasetVersion(4, "", tracked(false), []FileEntry{fileEntry("a", "uploads/u4/files/d4a", 4)}),
				datasetVersion(5, "u4", tracked(false), []FileEntry{fileEntry("e", "uploads/u5/files/d5e", 5)}),
			},
			keep: 2, dropped: []string{"b"}, unrecorded: []string{"b"},
		},
		{
			name: "a tombstone in a version that records it doesn't track deletes",
			vs: []*Manifest{
				datasetVersion(1, "", tracked(false), ab),
				datasetVersion(2, "u1", tracked(false), nil, "b"),
				datasetVersion(3, "u2", tracked(false), []FileEntry{fileEntry("c", "uploads/u3/files/d3c", 3)}),
				datasetVersion(4, "u3", tracked(false), []FileEntry{fileEntry("e", "uploads/u4/files/d4e", 4)}),
			},
			keep: 2, dropped: []string{"b"}, unrecorded: []string{"b"},
		},
		{
			name: "a tombstone beside a stored entry of the path decides nothing (#1004)",
			vs: []*Manifest{
				datasetVersion(1, "", tracked(true), ab),
				datasetVersion(2, "u1", tracked(true), []FileEntry{fileEntry("b", "uploads/u2/files/d2b", 2)}, "b"),
				datasetVersion(3, "", tracked(false), []FileEntry{fileEntry("a", "uploads/u3/files/d3a", 3)}),
				datasetVersion(4, "u3", tracked(false), []FileEntry{fileEntry("e", "uploads/u4/files/d4e", 4)}),
			},
			keep: 2, dropped: []string{"b"}, unrecorded: []string{"b"},
		},
		{
			name: "an unstored entry after the tombstone isn't a mention (#902)",
			vs: []*Manifest{
				datasetVersion(1, "", tracked(true), ab),
				datasetVersion(2, "u1", tracked(true), nil, "b"),
				datasetVersion(3, "u2", tracked(false), []FileEntry{{Path: "b", Size: 3}, fileEntry("c", "uploads/u3/files/d3c", 3)}),
				datasetVersion(4, "u3", tracked(false), []FileEntry{fileEntry("e", "uploads/u4/files/d4e", 4)}),
			},
			keep: 2, dropped: []string{"b"},
		},
		{
			name: "a full version left it out, and no version recorded it deleted",
			vs: []*Manifest{
				datasetVersion(1, "", tracked(false), ab),
				datasetVersion(2, "", tracked(false), []FileEntry{fileEntry("a", "uploads/u2/files/d2a", 2)}),
			},
			keep: 1, dropped: []string{"b"}, unrecorded: []string{"b"},
		},
	} {
		plan, dropped := planOf(t, c.vs, c.keep)
		assert.Equal(t, c.dropped, dropped, c.name)
		assert.Equal(t, c.unrecorded, plan.UnrecordedDrops(dropped), c.name)
	}
}
