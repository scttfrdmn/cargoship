package manifest

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestTypeChanges (#2299): of the files a prune drops, those whose place a
// kept version holds as the other type, as a path that changed between a
// directory and a file leaves them (#2195), are named with a kept file
// there. A file a full version left out, beside a kept file of its
// directory, isn't one.
func TestTypeChanges(t *testing.T) {
	under := func(root string, m *Manifest) *Manifest {
		m.SourcePath = root
		return m
	}
	off := tracked(false)
	for _, tc := range []struct {
		name    string
		vs      []*Manifest
		dropped []string
		want    []TypeChange
	}{
		{
			name: "a directory became a file, under the root",
			vs: []*Manifest{
				under("/src", datasetVersion(1, "", off, []FileEntry{fileEntry("/src/a", "d1a", 1), fileEntry("/src/d/x", "d1x", 1)})),
				under("/src", datasetVersion(2, "u1", off, []FileEntry{fileEntry("/src/d", "d2d", 2)})),
				under("/src", datasetVersion(3, "u2", off, []FileEntry{fileEntry("/src/e", "d3e", 3)})),
			},
			dropped: []string{"/src/d/x"},
			want:    []TypeChange{{Path: "/src/d/x", At: "d/x", File: "d", Under: true}},
		},
		// #2299 review: places are compared under each version's own root,
		// so under two roots a file at d/x of one isn't under the file d of
		// the other. The root changed (a chain of two source roots), and
		// the refusal names that cause.
		{
			name: "a chain of two source roots",
			vs: []*Manifest{
				under("/a", datasetVersion(1, "", off, []FileEntry{fileEntry("/a/a", "d1a", 1), fileEntry("/a/d/x", "d1x", 1)})),
				under("/b", datasetVersion(2, "", off, []FileEntry{fileEntry("/b/a", "d2a", 2), fileEntry("/b/d", "d2d", 2)})),
				under("/b", datasetVersion(3, "u2", off, []FileEntry{fileEntry("/b/e", "d3e", 3)})),
			},
			dropped: []string{"/a/d/x"},
		},
		// #2299 review: a path dropped at two places is refused when either
		// is unrecorded, so it is a type change only when both are.
		{
			name: "a path at two places, one of them no type change",
			vs: []*Manifest{
				datasetVersion(1, "", off, []FileEntry{fileEntry("/src/d/x", "d1x", 1)}), // no root: its place is the path
				under("/src", datasetVersion(2, "u1", off, []FileEntry{fileEntry("/src/a", "d2a", 2), fileEntry("/src/d/x", "d2x", 2)})),
				under("/src", datasetVersion(3, "u2", off, []FileEntry{fileEntry("/src/d", "d3d", 3)})),
				under("/src", datasetVersion(4, "u3", off, []FileEntry{fileEntry("/src/e", "d4e", 4)})),
			},
			dropped: []string{"/src/d/x"},
		},
		{
			name: "a file became a directory: the least kept file under it",
			vs: []*Manifest{
				datasetVersion(1, "", off, []FileEntry{fileEntry("a", "d1a", 1), fileEntry("data", "d1d", 1)}),
				datasetVersion(2, "u1", off, []FileEntry{fileEntry("data/y", "d2y", 2), fileEntry("data/x/z", "d2z", 2)}),
				datasetVersion(3, "u2", off, []FileEntry{fileEntry("e", "d3e", 3)}),
			},
			dropped: []string{"data"},
			want:    []TypeChange{{Path: "data", At: "data", File: "data/x/z"}},
		},
		{
			name: "only the type change of two drops",
			vs: []*Manifest{
				datasetVersion(1, "", off, []FileEntry{fileEntry("a", "d1a", 1), fileEntry("b", "d1b", 1), fileEntry("d/e/x", "d1x", 1)}),
				datasetVersion(2, "", off, []FileEntry{fileEntry("a", "d2a", 2), fileEntry("d", "d2d", 2)}),
				datasetVersion(3, "u2", off, []FileEntry{fileEntry("e", "d3e", 3)}),
			},
			dropped: []string{"b", "d/e/x"},
			want:    []TypeChange{{Path: "d/e/x", At: "d/e/x", File: "d", Under: true}},
		},
		{
			name: "a file a full version left out beside a kept one",
			vs: []*Manifest{
				datasetVersion(1, "", off, []FileEntry{fileEntry("d/x", "d1x", 1)}),
				datasetVersion(2, "", off, []FileEntry{fileEntry("d/y", "d2y", 2)}),
				datasetVersion(3, "u2", off, []FileEntry{fileEntry("e", "d3e", 3)}),
			},
			dropped: []string{"d/x"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plan, dropped := planOf(t, tc.vs, 2)
			require.Equal(t, tc.dropped, dropped)
			assert.Equal(t, tc.want, plan.TypeChanges(dropped))
		})
	}
	assert.Nil(t, (&PrunePlan{}).TypeChanges([]string{"d/x"}), "before DroppedPaths")
}
