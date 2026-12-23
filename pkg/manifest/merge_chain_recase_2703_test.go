package manifest

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestMergeChain_ARenameOnlyInCaseHidesTheOlderName pins #2703. On a source
// that ignores case, a.txt and A.txt are one place, so a sync without
// --track-deletes that found the file renamed only in case stored the new
// name and recorded no tombstone of the old one, and HEAD held both: a
// state the source was never in, which a restore to a destination that
// ignores case refused without --newest-name-wins. A newer version's file
// now hides an older version's entry at the same place under another case
// of its ASCII letters when the newer version records that its source
// ignores case (source_folds_case), as its source said when it was written,
// whatever the older one's said: the rule of a type change (#2297). Its scan
// records that the source keeps case when a directory it reads holds two
// names equal but for case, so the older name wasn't in the source then. A
// newer version whose source keeps case, or that records nothing, as each
// before v0.54.0, hides nothing.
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
		// The newer version's source decides.
		{name: "an older version that records nothing, as one before v0.54.0",
			chain: func(t *testing.T) []*Manifest {
				return []*Manifest{foldingVersion(t, "true", "v2", "README"), foldingVersion(t, "", "v1", "Readme")}
			},
			want: map[string]string{"README": "v2"}},
		{name: "an older source that kept case",
			chain: func(t *testing.T) []*Manifest {
				return []*Manifest{foldingVersion(t, "true", "v2", "README"), foldingVersion(t, "false", "v1", "Readme")}
			},
			want: map[string]string{"README": "v2"}},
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

// TestMergeChain_ARenameOnlyInCaseMergesAlikeOverAView pins #2728's review.
// A fleet writer merges each cycle's version over its manifest cache's view
// of the dataset (cacheEffective, the pending recovery), and a prune writes
// a view as a compaction that later versions build on, so the merge of v3
// over the view of [v2, v1] must hold what the merge of [v3, v2, v1] does.
// The view records one answer for its source, though it holds entries of
// versions that recorded others, and its entries' own versions don't
// survive the cache's JSON. The hide took the older version's answer too: v1
// recorded nothing and v2 ignored case, so the chain kept v1's a.txt beside
// v3's A.txt, and the view, recording v2's answer, hid it. The writer's HEAD
// and the bucket's disagreed. Only the newer version's answer decides, and
// a view is only ever the older one. #2796: a type hide reads an older
// version that records keeping case exactly, and a view by its one record,
// so the merge over a view that records false keeps an entry of its versions
// that recorded true or nothing which the chain hides, and only that
// (https://github.com/scttfrdmn/cargoship/issues/2831).
func TestMergeChain_ARenameOnlyInCaseMergesAlikeOverAView(t *testing.T) {
	roundTrip := func(t *testing.T, m *Manifest) *Manifest {
		t.Helper()
		b, err := json.Marshal(m) // as manifestcache.Save stores it
		require.NoError(t, err)
		var out Manifest
		require.NoError(t, json.Unmarshal(b, &out))
		return &out
	}
	layouts := []struct {
		name       string
		v3, v2, v1 []string
	}{
		{"renamed after an unchanged version", []string{"A.txt"}, []string{"b"}, []string{"a.txt", "c"}},
		{"renamed in the middle", []string{"d"}, []string{"A.txt"}, []string{"a.txt", "c"}},
		{"renamed twice", []string{"a.txt"}, []string{"A.txt"}, []string{"a.txt"}},
		{"a directory renamed", []string{"dir/x"}, []string{"b"}, []string{"Dir/x", "Dir/y"}},
		{"a type change in case", []string{"dir"}, []string{"b"}, []string{"Dir/x"}},
	}
	flags := []string{"", "true", "false"}
	for _, l := range layouts {
		for _, f3 := range flags {
			for _, f2 := range flags {
				for _, f1 := range flags {
					name := fmt.Sprintf("%s, recorded %q %q %q", l.name, f3, f2, f1)
					t.Run(name, func(t *testing.T) {
						v3 := func() *Manifest { return foldingVersion(t, f3, "v3", l.v3...) }
						v2 := func() *Manifest { return foldingVersion(t, f2, "v2", l.v2...) }
						v1 := func() *Manifest { return foldingVersion(t, f1, "v1", l.v1...) }
						want := mergedFiles(v3(), v2(), v1())
						view := roundTrip(t, MergeChain([]*Manifest{v2(), v1()}))
						got := mergedFiles(v3(), view)
						for p, v := range want {
							assert.Equal(t, v, got[p], "over the cached view of [v2, v1]: %s", p)
						}
						if len(got) != len(want) {
							assert.True(t, recordsKeepingCase(view), "over the cached view of [v2, v1], which records false (#2831): %v", got)
						}
					})
				}
			}
		}
	}
}
