package manifest

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestMergeChain_ARenameOnlyInCaseHidesTheOlderName pins #2703. On a source
// that ignores case, a.txt and A.txt are one place, so a sync without
// --track-deletes that found the file renamed only in case stored the new
// name and recorded no tombstone of the old one, and HEAD held both: a
// state the source was never in, which a restore to a destination that
// ignores case refused without --newest-name-wins. A newer version's file
// now hides an older version's entry at the same place under another case
// of its ASCII letters, but only when both versions record that their
// source ignores case (source_folds_case). A version whose source keeps
// case, or that records nothing, as every version before v0.54.0, may hold
// two files there, so nothing is inferred, and both stay.
func TestMergeChain_ARenameOnlyInCaseHidesTheOlderName(t *testing.T) {
	tests := []struct {
		name  string
		chain func(t *testing.T) []*Manifest // newest first
		want  map[string]string
	}{
		{name: "a file renamed in case",
			chain: func(t *testing.T) []*Manifest {
				return []*Manifest{foldingVersion(t, "true", "v2", "README", "b"), foldingVersion(t, "true", "v1", "Readme", "b")}
			},
			want: map[string]string{"README": "v2", "b": "v2"}},
		{name: "a directory renamed in case",
			chain: func(t *testing.T) []*Manifest {
				return []*Manifest{foldingVersion(t, "true", "v2", "dir/x", "dir/y"), foldingVersion(t, "true", "v1", "Dir/x", "Dir/y")}
			},
			want: map[string]string{"dir/x": "v2", "dir/y": "v2"}},
		// A file the newer version doesn't store under the new spelling isn't
		// at its place: a sync without --track-deletes keeps it.
		{name: "a file the newer version doesn't store stays",
			chain: func(t *testing.T) []*Manifest {
				return []*Manifest{foldingVersion(t, "true", "v2", "dir/x"), foldingVersion(t, "true", "v1", "Dir/x", "Dir/y")}
			},
			want: map[string]string{"Dir/y": "v1", "dir/x": "v2"}},
		// The older version's own copy of the old name is older than the
		// renamed one, so an older version still can't bring it back.
		{name: "an older copy of the old name stays hidden",
			chain: func(t *testing.T) []*Manifest {
				return []*Manifest{foldingVersion(t, "true", "v3", "A.txt"), foldingVersion(t, "true", "v2", "a.txt"),
					foldingVersion(t, "", "v1", "a.txt")}
			},
			want: map[string]string{"A.txt": "v3"}},
		{name: "renamed back",
			chain: func(t *testing.T) []*Manifest {
				return []*Manifest{foldingVersion(t, "true", "v3", "a.txt"), foldingVersion(t, "true", "v2", "A.txt"),
					foldingVersion(t, "true", "v1", "a.txt")}
			},
			want: map[string]string{"a.txt": "v3"}},
		// Both versions must record that their source ignores case.
		{name: "a newer source that keeps case keeps both",
			chain: func(t *testing.T) []*Manifest {
				return []*Manifest{foldingVersion(t, "false", "v2", "README"), foldingVersion(t, "true", "v1", "Readme")}
			},
			want: map[string]string{"Readme": "v1", "README": "v2"}},
		{name: "a newer version that records nothing keeps both",
			chain: func(t *testing.T) []*Manifest {
				return []*Manifest{foldingVersion(t, "", "v2", "README"), foldingVersion(t, "true", "v1", "Readme")}
			},
			want: map[string]string{"Readme": "v1", "README": "v2"}},
		{name: "an older source that keeps case keeps both",
			chain: func(t *testing.T) []*Manifest {
				return []*Manifest{foldingVersion(t, "true", "v2", "README"), foldingVersion(t, "false", "v1", "Readme")}
			},
			want: map[string]string{"Readme": "v1", "README": "v2"}},
		{name: "an older version that records nothing keeps both",
			chain: func(t *testing.T) []*Manifest {
				return []*Manifest{foldingVersion(t, "true", "v2", "README"), foldingVersion(t, "", "v1", "Readme")}
			},
			want: map[string]string{"Readme": "v1", "README": "v2"}},
		// Only ASCII letters are folded, as for a type change (#2297).
		{name: "a letter beyond ASCII keeps its case",
			chain: func(t *testing.T) []*Manifest {
				return []*Manifest{foldingVersion(t, "true", "v2", "Ä.txt"), foldingVersion(t, "true", "v1", "ä.txt")}
			},
			want: map[string]string{"Ä.txt": "v2", "ä.txt": "v1"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, mergedFiles(tc.chain(t)...))
		})
	}
}
