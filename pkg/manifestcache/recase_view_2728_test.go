package manifestcache

import (
	"sort"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestSave_ARenameOnlyInCaseMergesOverTheCachedViewAsOverTheChain pins
// #2728's review. A fleet writer merges each cycle's version over the view
// of the dataset its manifest cache holds (cacheEffective), which keeps one
// answer of whether the source ignores case, for entries of versions that
// recorded others, and drops the merge's own record of each entry's
// version. v1 recorded nothing, as each version before v0.54.0, and v2 that
// its source ignores case, so the view records v2's answer. A rename of
// v1's a.txt to A.txt in v3 hid a.txt over the cached view and kept it over
// the bucket's chain, so the writer's HEAD and the bucket's disagreed. The
// newer version's answer decides alone, and both hold A.txt only.
func TestSave_ARenameOnlyInCaseMergesOverTheCachedViewAsOverTheChain(t *testing.T) {
	s := newTestStore(t)
	k := testKey()
	folds := true
	at := func(id, prev string, f *bool, names ...string) *manifest.Manifest {
		m := version(id, prev)
		// #2728 review round 5: without testManifest's entries, which
		// record a.txt with no S3Key in each version, so v3 recorded two
		// files at the place, a.txt and A.txt, and proved no rename.
		m.SourceFoldsCase, m.Files = f, nil
		for _, n := range names {
			m.Files = append(m.Files, manifest.FileEntry{Path: m.SourcePath + "/" + n, Size: 1,
				S3Key: "uploads/" + id + "/files/" + n, ObjectETag: "e", Mode: new(uint32(0o644))})
		}
		return m
	}
	paths := func(m *manifest.Manifest) []string {
		var out []string
		for _, f := range m.Files {
			out = append(out, f.Path)
		}
		sort.Strings(out)
		return out
	}
	v1 := at("v1", "", nil, "a.txt", "c")
	v2 := at("v2", "v1", &folds, "b")
	v3 := at("v3", "v2", &folds, "A.txt")

	require.NoError(t, s.Save(k, manifest.MergeChain([]*manifest.Manifest{v2, v1}), "0.55.0"))
	cached, err := s.Load(k, 0)
	require.NoError(t, err)
	if assert.NotNil(t, cached.SourceFoldsCase) {
		assert.True(t, *cached.SourceFoldsCase, "the view records its newest version's answer")
	}
	chain := paths(manifest.MergeChain([]*manifest.Manifest{v3, v2, v1}))
	assert.Equal(t, []string{"/share/data/A.txt", "/share/data/b", "/share/data/c"}, chain, "the bucket's HEAD")
	assert.Equal(t, chain, paths(manifest.MergeChain([]*manifest.Manifest{v3, cached})), "the writer's HEAD")
}
