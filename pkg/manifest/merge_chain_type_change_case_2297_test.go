package manifest

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// foldingVersion is typeChangeVersion with the source_folds_case its
// manifest records, as JSON gives it ("" records none).
func foldingVersion(t *testing.T, folds string, id string, files ...string) *Manifest {
	t.Helper()
	m := typeChangeVersion(id, files)
	if folds == "" {
		return m
	}
	b, err := json.Marshal(m)
	require.NoError(t, err)
	var raw map[string]any
	require.NoError(t, json.Unmarshal(b, &raw))
	raw["source_folds_case"] = folds == "true"
	b, err = json.Marshal(raw)
	require.NoError(t, err)
	var out Manifest
	require.NoError(t, json.Unmarshal(b, &out))
	return &out
}

// TestMergeChain_ATypeChangeOnlyInCaseHidesTheOlderEntries pins #2297. The
// #2195 merge hides an older version's entries at the places above and
// below a newer version's file, but compared places with their case. On a
// source that ignores case, the directory Dir/ that became the file dir
// is one place, so the dataset kept Dir/x beside dir, and a restore of
// HEAD refused. A version whose source ignores case (source_folds_case)
// now hides them by the names as its source compares them. A version
// whose source keeps case, or that records nothing, as every version
// before #2297, compares them as before: Dir/x and dir are two paths there.
func TestMergeChain_ATypeChangeOnlyInCaseHidesTheOlderEntries(t *testing.T) {
	tests := []struct {
		name  string
		chain func(t *testing.T) []*Manifest // newest first
		want  map[string]string
	}{
		{name: "a directory becomes a file of another case",
			chain: func(t *testing.T) []*Manifest {
				return []*Manifest{foldingVersion(t, "true", "v2", "dir"), foldingVersion(t, "true", "v1", "a", "Dir/x", "Dir/y")}
			},
			want: map[string]string{"a": "v1", "dir": "v2"}},
		{name: "a file becomes a directory of another case",
			chain: func(t *testing.T) []*Manifest {
				return []*Manifest{foldingVersion(t, "true", "v2", "Data/x"), foldingVersion(t, "true", "v1", "a", "data")}
			},
			want: map[string]string{"a": "v1", "Data/x": "v2"}},
		{name: "a deeper directory, its case changed above",
			chain: func(t *testing.T) []*Manifest {
				return []*Manifest{foldingVersion(t, "true", "v2", "D/E"), foldingVersion(t, "true", "v1", "a", "d/e/x")}
			},
			want: map[string]string{"a": "v1", "D/E": "v2"}},
		// The newer version's source says what was one place when it was
		// written, whatever the older one's was.
		{name: "the newer version's source decides",
			chain: func(t *testing.T) []*Manifest {
				return []*Manifest{foldingVersion(t, "true", "v2", "dir"), foldingVersion(t, "", "v1", "a", "Dir/x")}
			},
			want: map[string]string{"a": "v1", "dir": "v2"}},
		{name: "a source that keeps case keeps both",
			chain: func(t *testing.T) []*Manifest {
				return []*Manifest{foldingVersion(t, "false", "v2", "dir"), foldingVersion(t, "true", "v1", "a", "Dir/x")}
			},
			want: map[string]string{"a": "v1", "Dir/x": "v1", "dir": "v2"}},
		{name: "a version that records nothing keeps both",
			chain: func(t *testing.T) []*Manifest {
				return []*Manifest{foldingVersion(t, "", "v2", "Data/x"), foldingVersion(t, "true", "v1", "a", "data")}
			},
			want: map[string]string{"a": "v1", "data": "v1", "Data/x": "v2"}},
		// A rename that only changes case isn't a type change: the restore
		// takes the newer name (#1043), as it did.
		{name: "a file renamed in case is no type change",
			chain: func(t *testing.T) []*Manifest {
				return []*Manifest{foldingVersion(t, "true", "v2", "README"), foldingVersion(t, "true", "v1", "Readme")}
			},
			want: map[string]string{"Readme": "v1", "README": "v2"}},
		{name: "a directory renamed in case is no type change",
			chain: func(t *testing.T) []*Manifest {
				return []*Manifest{foldingVersion(t, "true", "v2", "dir/x"), foldingVersion(t, "true", "v1", "Dir/x", "Dir/y")}
			},
			want: map[string]string{"Dir/x": "v1", "Dir/y": "v1", "dir/x": "v2"}},
		// Only ASCII letters are folded: every filesystem that ignores case
		// folds them alike, and a merge that folded a name more than the
		// source did would hide a file the source still holds.
		{name: "a letter beyond ASCII keeps its case",
			chain: func(t *testing.T) []*Manifest {
				return []*Manifest{foldingVersion(t, "true", "v2", "ä"), foldingVersion(t, "true", "v1", "Ä/x")}
			},
			want: map[string]string{"Ä/x": "v1", "ä": "v2"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, mergedFiles(tc.chain(t)...))
		})
	}
}

// TestPathTypeCollisions_FoldsCaseAsTheSourceDoes: a version of a source
// that ignores case can't hold dir beside Dir/x from one scan, and a
// restore of it refuses on a destination that ignores case, so verify
// fails it too (#2297). Of a source that keeps case they are two paths.
func TestPathTypeCollisions_FoldsCaseAsTheSourceDoes(t *testing.T) {
	assert.Equal(t, []PathTypeCollision{{Path: "/src/dir", Under: "/src/Dir/x", Files: 1}},
		PathTypeCollisions(foldingVersion(t, "true", "v1", "a", "dir", "Dir/x")))
	assert.Empty(t, PathTypeCollisions(foldingVersion(t, "false", "v1", "a", "dir", "Dir/x")))
	assert.Empty(t, PathTypeCollisions(foldingVersion(t, "", "v1", "a", "dir", "Dir/x")))
	assert.Empty(t, PathTypeCollisions(foldingVersion(t, "true", "v1", "a", "dir", "dirt/x")),
		"a name that only starts with the file's is no relative")
}
