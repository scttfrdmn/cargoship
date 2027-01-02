package manifest

import (
	"encoding/json"
	"strconv"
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
	require.NoError(t, json.Unmarshal(b, (*rawManifest)(&out))) // its fields: json.Marshal records no floor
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
		// A rename that only changes case isn't a type change. #2703: the
		// newer name hides the older one at its place, and nothing else.
		{name: "a file renamed in case is no type change",
			chain: func(t *testing.T) []*Manifest {
				return []*Manifest{foldingVersion(t, "true", "v2", "README"), foldingVersion(t, "true", "v1", "Readme")}
			},
			want: map[string]string{"README": "v2"}},
		{name: "a directory renamed in case is no type change",
			chain: func(t *testing.T) []*Manifest {
				return []*Manifest{foldingVersion(t, "true", "v2", "dir/x"), foldingVersion(t, "true", "v1", "Dir/x", "Dir/y")}
			},
			want: map[string]string{"Dir/y": "v1", "dir/x": "v2"}},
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

// TestMergeChain_TheViewFoldsCaseOnlyWhereEachVersionItHoldsDoes pins
// #2297's review, round 3, point 1. The merged view took the newest
// version's source_folds_case, so a version that excluded cs/, a directory
// that keeps case below a root that ignores it, recorded true, while the
// view held an older version's cs/dir beside cs/Dir/x, which that version's
// scan had seen and recorded false for. Verify then failed path-types on
// the pair, at each version from then on. The view now records that its
// source ignores case only when no version it holds an entry of records
// that its source keeps case. Round 4: one that records nothing, as each
// before v0.54.0, defers to the newest, so verify still finds the pair a
// merge before #2297 left (TestMergeChain_AnUpgradedDatasetsCaseResidueFailsVerify).
func TestMergeChain_TheViewFoldsCaseOnlyWhereEachVersionItHoldsDoes(t *testing.T) {
	folds := func(m *Manifest) string { // as foldingVersion takes it
		if m.SourceFoldsCase == nil {
			return ""
		}
		return strconv.FormatBool(*m.SourceFoldsCase)
	}
	no, yes := "false", "true"
	for _, tc := range []struct {
		name  string
		chain []*Manifest
		want  string
	}{
		{"a newer version that ignores case over an older one's pair", []*Manifest{
			foldingVersion(t, "true", "v2", "b"), foldingVersion(t, "false", "v1", "a", "cs/dir", "cs/Dir/x")}, no},
		{"an older version that records nothing defers to the newest", []*Manifest{
			foldingVersion(t, "true", "v2", "b"), foldingVersion(t, "", "v1", "a")}, yes},
		{"each version ignores case", []*Manifest{
			foldingVersion(t, "true", "v2", "b"), foldingVersion(t, "true", "v1", "a")}, yes},
		{"an older version none of whose entries the view holds", []*Manifest{
			foldingVersion(t, "true", "v2", "a"), foldingVersion(t, "false", "v1", "a")}, yes},
		{"the newest keeps case", []*Manifest{
			foldingVersion(t, "false", "v2", "b"), foldingVersion(t, "true", "v1", "a")}, no},
		{"the newest records nothing", []*Manifest{
			foldingVersion(t, "", "v2", "b"), foldingVersion(t, "true", "v1", "a")}, ""},
		// Round 4, nit 4: a version whose only change is deletions records
		// the view it builds on, false here, so the view after it stays false
		// though its tombstones leave no file of v1's, until a version that
		// stores a file records true.
		{"a deletion-only newest of the view it builds on", []*Manifest{
			onlyDeleting2297(foldingVersion(t, "false", "v3"), "a"), foldingVersion(t, "true", "v2", "b"),
			foldingVersion(t, "false", "v1", "a")}, no},
		{"a version after it", []*Manifest{
			foldingVersion(t, "true", "v4", "c"), onlyDeleting2297(foldingVersion(t, "false", "v3"), "a"),
			foldingVersion(t, "true", "v2", "b"), foldingVersion(t, "false", "v1", "a")}, yes},
		// A compaction a prune writes is the view (compactVersion), false
		// while it holds a file of a version that keeps case, and a newer
		// version that ignores case is compared exactly over it.
		{"a version over a compaction of a view that keeps case", []*Manifest{
			foldingVersion(t, "true", "v3", "c"), MergeChain([]*Manifest{foldingVersion(t, "true", "v2", "b"),
				foldingVersion(t, "false", "v1", "a")})}, no},
	} {
		t.Run(tc.name, func(t *testing.T) {
			newest := folds(tc.chain[0])
			assert.Equal(t, tc.want, folds(MergeChain(tc.chain)))
			assert.Equal(t, newest, folds(tc.chain[0]), "the newest version's own record is left as it is")
		})
	}
	v := MergeChain([]*Manifest{foldingVersion(t, "true", "v2", "b"),
		foldingVersion(t, "false", "v1", "a", "cs/dir", "cs/Dir/x")})
	assert.Empty(t, PathTypeCollisions(v), "cs/dir beside cs/Dir/x, as v1's source kept them")
	res := &ValidationResult{}
	CheckPathTypes(res, v)
	assert.True(t, res.Checks["path-types"])
}

// onlyDeleting2297 is m with the deletions of each of paths, under /src, and
// no file.
func onlyDeleting2297(m *Manifest, paths ...string) *Manifest {
	m.Files = nil
	for _, p := range paths {
		m.DeletedPaths = append(m.DeletedPaths, "/src/"+p)
	}
	return m
}

// TestMergeChain_AnUpgradedDatasetsCaseResidueFailsVerify pins #2297's
// review, round 4, point 1. A merge before #2297 kept Dir/x beside dir when
// the directory became the file, which a restore to a destination that
// ignores case refuses. Such versions record nothing of their source. Round
// 3 compared a view that holds a file of one exactly, so verify of an
// upgraded dataset passed the pair once a v0.54.0 sync recorded true over
// it. Only a version that records that its source keeps case does that
// now; one that records nothing defers to the newest.
func TestMergeChain_AnUpgradedDatasetsCaseResidueFailsVerify(t *testing.T) {
	v := MergeChain([]*Manifest{foldingVersion(t, "true", "v3", "b"), foldingVersion(t, "", "v2", "dir"),
		foldingVersion(t, "", "v1", "a", "Dir/x")})
	require.Equal(t, map[string]string{"a": "v1", "Dir/x": "v1", "b": "v3", "dir": "v2"},
		mergedFiles(foldingVersion(t, "true", "v3", "b"), foldingVersion(t, "", "v2", "dir"),
			foldingVersion(t, "", "v1", "a", "Dir/x")), "the residue: v2, before #2297, hid nothing")
	assert.Equal(t, []PathTypeCollision{{Path: "/src/dir", Under: "/src/Dir/x", Files: 1}}, PathTypeCollisions(v))
	res := &ValidationResult{}
	CheckPathTypes(res, v)
	assert.False(t, res.Checks["path-types"])
	if assert.Len(t, res.Errors, 1) {
		assert.Contains(t, res.Errors[0].Message, "(its source ignores case)")
		assert.Contains(t, res.Errors[0].Message, "or before #2297 when their names differ only in case")
	}
}
