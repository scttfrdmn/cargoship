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
			want:    []TypeChange{{Path: "/src/d/x", File: "d", Under: true}},
		},
		{
			name: "a file became a directory: the least kept file under it",
			vs: []*Manifest{
				datasetVersion(1, "", off, []FileEntry{fileEntry("a", "d1a", 1), fileEntry("data", "d1d", 1)}),
				datasetVersion(2, "u1", off, []FileEntry{fileEntry("data/y", "d2y", 2), fileEntry("data/x/z", "d2z", 2)}),
				datasetVersion(3, "u2", off, []FileEntry{fileEntry("e", "d3e", 3)}),
			},
			dropped: []string{"data"},
			want:    []TypeChange{{Path: "data", File: "data/x/z"}},
		},
		{
			name: "only the type change of two drops",
			vs: []*Manifest{
				datasetVersion(1, "", off, []FileEntry{fileEntry("a", "d1a", 1), fileEntry("b", "d1b", 1), fileEntry("d/e/x", "d1x", 1)}),
				datasetVersion(2, "", off, []FileEntry{fileEntry("a", "d2a", 2), fileEntry("d", "d2d", 2)}),
				datasetVersion(3, "u2", off, []FileEntry{fileEntry("e", "d3e", 3)}),
			},
			dropped: []string{"b", "d/e/x"},
			want:    []TypeChange{{Path: "d/e/x", File: "d", Under: true}},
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
