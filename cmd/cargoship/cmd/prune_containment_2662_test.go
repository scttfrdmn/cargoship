package cmd

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// direct2662 is the manifest of direct upload id under prefix, of one file
// per key of keys, recorded at that key.
func direct2662(t *testing.T, prefix, id string, keys ...string) *manifest.Manifest {
	t.Helper()
	b, err := manifest.NewBuilder(id, "/src", "b", prefix, "us-west-2")
	require.NoError(t, err)
	now := time.Now()
	for i, k := range keys {
		p := fmt.Sprintf("/src/f%d.txt", i)
		b.AddFile(manifest.FileEntry{Path: p, Size: 1, ModTime: now})
		b.RecordDirect(p, manifest.DirectFileRecord{S3Key: k, Size: 1, ModTime: now, Mode: 0o600})
	}
	return b.Finalize()
}

// TestPrunedOutside pins where #2662 places each data object a prune would
// delete: in a pruned version's own root, in either form, or in the root of
// another version the prune removes, it is the prune's; anywhere else it is
// outside, with the upload whose root it is in, or none, or as another
// upload's manifest object. Those a kept version names aren't the prune's to
// delete. #2732 review, finding 1: with every other key the prune deletes it
// at, its pre-#1012 twin and its copy under the prefix cleaned, and no twin
// of a key outside every upload's root.
func TestPrunedOutside(t *testing.T) {
	const (
		v0 = "20261201-0000000000000000"
		v1 = "20261202-1111111111111111"
		x  = "20261203-2222222222222222"
	)
	tests := []struct {
		name   string
		prefix string
		key    string
		kept   bool
		want   []prunedObject
	}{
		{name: "its own root", prefix: "p", key: "p/uploads/" + v1 + "/files/a.txt"},
		{name: "its own root, before #1012", prefix: "p", key: "p//uploads/" + v1 + "/files/a.txt"},
		{name: "the root of another version it prunes", prefix: "p", key: "p/uploads/" + v0 + "/files/a.txt"},
		{name: "another upload's root", prefix: "p", key: "p/uploads/" + x + "/files/a.txt",
			want: []prunedObject{{key: "p/uploads/" + x + "/files/a.txt", by: []string{v1}, root: x,
				keys: []string{"p/uploads/" + x + "/files/a.txt", "p//uploads/" + x + "/files/a.txt"}}}},
		{name: "another upload's root, before #1012", prefix: "p", key: "p//uploads/" + x + "/files/a.txt",
			want: []prunedObject{{key: "p//uploads/" + x + "/files/a.txt", by: []string{v1}, root: x,
				keys: []string{"p//uploads/" + x + "/files/a.txt"}}}},
		{name: "another upload's manifest", prefix: "p", key: "p/uploads/" + x + "/manifest.json.gz",
			want: []prunedObject{{key: "p/uploads/" + x + "/manifest.json.gz", by: []string{v1}, manifestObject: true,
				keys: []string{"p/uploads/" + x + "/manifest.json.gz", "p//uploads/" + x + "/manifest.json.gz"}}}},
		{name: "another version's manifest it prunes", prefix: "p", key: "p/uploads/" + v0 + "/manifest.json.gz"},
		{name: "in no upload's root, with no twin", prefix: "p", key: "p/notes/keep.txt",
			want: []prunedObject{{key: "p/notes/keep.txt", by: []string{v1}, keys: []string{"p/notes/keep.txt"}}}},
		{name: "in the uploads/ tree with no ID", prefix: "p", key: "p/uploads/keep.txt",
			want: []prunedObject{{key: "p/uploads/keep.txt", by: []string{v1}, keys: []string{"p/uploads/keep.txt"}}}},
		{name: "one a kept version names", prefix: "p", key: "p/notes/keep.txt", kept: true},
		{name: "another upload's root at the bucket root", prefix: "", key: "uploads/" + x + "/files/a.txt",
			want: []prunedObject{{key: "uploads/" + x + "/files/a.txt", by: []string{v1}, root: x,
				keys: []string{"uploads/" + x + "/files/a.txt"}}}},
		{name: "its own root under the prefix cleaned", prefix: "x//y", key: "x/y/uploads/" + v1 + "/files/f0.txt"},
		{name: "another upload's root, with its copy under the prefix cleaned", prefix: "x//y",
			key: "x//y/uploads/" + x + "/files/f0.txt",
			want: []prunedObject{{key: "x//y/uploads/" + x + "/files/f0.txt", by: []string{v1}, root: x,
				keys: []string{"x//y/uploads/" + x + "/files/f0.txt", "x//y//uploads/" + x + "/files/f0.txt",
					"x/y/uploads/" + x + "/files/f0.txt"}}}},
	}
	// The #2769 review, round 5, finding 1: a key under /p/uploads/<id>/,
	// where a release before v0.44.0 stored an upload to s3://b//p, is in
	// no root of the prefix's, the pruned version's own included: prune
	// reads no version held rooted (refuseRootedPrune), so such a key is
	// another upload's, and judgePrunedOutside keeps it as one in an upload
	// root (uploadRootIn), which no flag deletes. Round 4's fix 1 took it as
	// the pruned version's own, so a version planted at p/uploads/<id>/
	// recording "/p" had prune delete that upload's objects unasked.
	rooted := func(id string) []prunedObject {
		k := "/p/uploads/" + id + "/files/a.txt"
		return []prunedObject{{key: k, by: []string{v1}, keys: []string{k}}}
	}
	tests = append(tests,
		struct {
			name   string
			prefix string
			key    string
			kept   bool
			want   []prunedObject
		}{name: "its own root, rooted", prefix: "p", key: "/p/uploads/" + v1 + "/files/a.txt", want: rooted(v1)},
		struct {
			name   string
			prefix string
			key    string
			kept   bool
			want   []prunedObject
		}{name: "another upload's root, rooted", prefix: "p", key: "/p/uploads/" + x + "/files/a.txt",
			want: rooted(x)},
	)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			recorded := tt.prefix
			if strings.HasPrefix(tt.key, "/") {
				recorded = "/" + tt.prefix
			}
			m := direct2662(t, recorded, v1, tt.key)
			require.Equal(t, tt.key, manifest.NewObjectKeys(m, m.Prefix).Key(tt.key), "the entry names %s", tt.key)
			plan := &manifest.PrunePlan{
				Prune:          []*manifest.Manifest{m, direct2662(t, recorded, v0)},
				KeepObjectKeys: map[string]bool{},
			}
			if tt.kept {
				plan.KeepObjectKeys[tt.key] = true
			}
			assert.Equal(t, tt.want, prunedOutside(tt.prefix, plan))
			deleted := pruneDeletionKeys(tt.prefix, plan)
			for _, o := range tt.want {
				for _, k := range o.keys {
					assert.Contains(t, deleted, k, "the prune deletes it at each of its keys")
				}
			}
			if !tt.kept {
				assert.NotContains(t, deleted, "p//notes/keep.txt", "and at no twin of a key in no upload's root")
			}
		})
	}
}

// TestPrunedOutsideRefusal pins what the refusal says of each object.
func TestPrunedOutsideRefusal(t *testing.T) {
	err := prunedOutsideRefusal("b", "p", "ds", "nothing was changed", []prunedObject{
		{key: "p/notes/keep.txt", by: []string{"v1"}, stored: []string{"p/notes/keep.txt"}},
		{key: "p/uploads/x/a", by: []string{"v1", "v2"}, root: "x", live: true, stored: []string{"p/uploads/x/a"}},
		{key: "p/uploads/x/manifest.json.gz", by: []string{"v1"}, manifestObject: true,
			stored: []string{"p/uploads/x/manifest.json.gz", "p//uploads/x/manifest.json.gz"}},
		{key: "p/sub/uploads/z/a", by: []string{"v1"}, held: "p/sub/uploads/z/", stored: []string{"p/sub/uploads/z/a"}},
	})
	require.Error(t, err)
	for _, s := range []string{
		"refusing to prune dataset ds, so nothing was changed",
		"issues/2662",
		"p/uploads/<id>/",
		"--allow-outside-objects deletes those in no upload's root",
		"No flag deletes another upload's",
		"before v0.31.0",
		"s3://b/p/notes/keep.txt, named by version v1: in no upload's root",
		"s3://b/p/uploads/x/a, named by version v1, v2: in the uploads/<id>/ of upload x, whose manifest is stored there",
		"s3://b/p/uploads/x/manifest.json.gz, named by version v1: another upload's manifest object",
		"it would delete 5 data object(s)",
		"at any depth under the prefix",
		// #2732 review, finding 2.
		"s3://b/p/sub/uploads/z/a, named by version v1: in s3://b/p/sub/uploads/z/, the root of an upload whose " +
			"manifest is stored there",
		// #2732 review, finding 1.
		"s3://b/p//uploads/x/manifest.json.gz, another key of s3://b/p/uploads/x/manifest.json.gz, which version v1 " +
			"names: another upload's manifest object",
	} {
		assert.ErrorContains(t, err, s)
	}
	var many []prunedObject
	for i := range 12 {
		k := fmt.Sprintf("p/k%02d", i)
		many = append(many, prunedObject{key: k, by: []string{"v1"}, stored: []string{k}})
	}
	err = prunedOutsideRefusal("b", "p", "ds", "nothing was changed", many)
	assert.ErrorContains(t, err, "s3://b/p/k09")
	assert.NotContains(t, err.Error(), "s3://b/p/k10")
	assert.ErrorContains(t, err, "... and 2 more")
}

// TestPrunedOutsideJudgment pins what --allow-outside-objects does with the
// objects outside the pruned versions' roots: it leaves another upload's in
// place, at each key a prune deletes such an object at, and names what it
// takes and what it leaves.
func TestPrunedOutsideJudgment(t *testing.T) {
	j := prunedOutsideJudgment{
		taken: []prunedObject{{key: "p/notes/keep.txt", by: []string{"v1"}, keys: []string{"p/notes/keep.txt"},
			stored: []string{"p/notes/keep.txt"}}},
		kept: []prunedObject{{key: "p/uploads/x/a", by: []string{"v1"}, root: "x", live: true,
			keys: []string{"p/uploads/x/a", "p//uploads/x/a"}, stored: []string{"p/uploads/x/a", "p//uploads/x/a"}}},
	}
	keys := []string{"p/uploads/v1/files/a", "p/notes/keep.txt", "p/uploads/x/a", "p//uploads/x/a"}
	assert.Equal(t, []string{"p/uploads/v1/files/a", "p/notes/keep.txt"}, j.leave("p", keys),
		"another upload's object is left, at its legacy twin too")
	assert.Equal(t, keys, prunedOutsideJudgment{taken: j.taken}.leave("p", keys), "what it takes is deleted")

	var b strings.Builder
	j.print(&b, "b", "")
	assert.Contains(t, b.String(), "Outside: 1 object(s)")
	assert.Contains(t, b.String(), "s3://b/p/notes/keep.txt (named by version v1)")
	assert.Contains(t, b.String(), "Not deleted: 2 object(s)")
	assert.Contains(t, b.String(), "s3://b/p/uploads/x/a (named by version v1)")
	assert.Contains(t, b.String(), "s3://b/p//uploads/x/a (another key of s3://b/p/uploads/x/a, which version v1 names)")
	b.Reset()
	j.print(&b, "b", " (since)")
	assert.NotContains(t, b.String(), "Outside:", "what it takes is said once, at the plan")
	assert.Contains(t, b.String(), "Not deleted (since): 2 object(s)")

	assert.True(t, prunedObject{manifestObject: true}.another(), "another upload's manifest is that upload's")
	assert.False(t, prunedObject{root: "x"}.another(), "an object in a root with no manifest is a pruned ancestor's")
	assert.True(t, prunedObject{held: "p/sub/uploads/z/"}.another(),
		"one in the root of an upload whose manifest is stored there, at any depth, is that upload's")
	assert.False(t, prunedObject{}.another(), "one in no upload's root is no upload's")
	assert.True(t, prunedObject{inRoot: "q/uploads/x/"}.another(),
		"one in an upload root that holds no manifest, outside the prefix's own, is for the operator to remove (#2769)")
}

// TestUploadRootIn pins the upload root an object outside the prefix's own
// trees is in, which no flag deletes in (the #2769 review, round 4): the
// deepest, in any spelling, and none for a key in none.
func TestUploadRootIn(t *testing.T) {
	for _, tc := range []struct{ key, want string }{
		{key: "q/uploads/20200101-0000000000002769/shard-0/chunk-0.tar.zst", want: "q/uploads/20200101-0000000000002769/"},
		{key: "uploads/x/shard-0/chunk-rebalance-0.tar.zst", want: "uploads/x/"},
		{key: "q//uploads/x/a", want: "q//uploads/x/"},
		{key: "/q/uploads/x/a", want: "/q/uploads/x/"},
		{key: "q/uploads/p/uploads/x/a", want: "q/uploads/p/uploads/x/"},
		{key: "q/notes/keep.txt"},
		{key: "q/uploads/x"},
		{key: "q/myuploads/x/a"},
	} {
		assert.Equal(t, tc.want, uploadRootIn(tc.key), tc.key)
	}
}

// TestKeptElsewhere pins what keptElsewhere keeps of an object in a pruned
// root that holds no manifest (the #2769 review, rounds 4, 6 and 7).
func TestKeptElsewhere(t *testing.T) {
	const (
		own   = "q/uploads/uploads/A/shard-0/chunk-rebalance-0.tar.zst"
		twin  = "q/uploads//uploads/A/shard-0/chunk-rebalance-0.tar.zst"
		prior = "q/uploads/A/shard-0/chunk-rebalance-0.tar.zst"
		other = "q/uploads/B/shard-0/chunk-rebalance-0.tar.zst"
		rootA = "q/uploads/A/"
		rootB = "q/uploads/B/"
	)
	o := prunedObject{key: own, by: []string{"P"}, keys: []string{own, twin, prior, other}, root: "A"}
	// elsewhere: prior and other are in another upload root, own and twin
	// in o's.
	elsewhere := func(k, root string) string {
		return map[string]string{prior: rootA, other: rootB}[k]
	}
	tests := []struct {
		name   string
		at     []string
		priors map[string][]string
		stored map[string]bool
		want   []prunedObject
	}{
		{
			name:   "a prior key alone, kept at that key",
			at:     []string{own, twin, prior},
			priors: map[string][]string{prior: {own, twin}},
			stored: map[string]bool{prior: true},
			want: []prunedObject{{key: prior, by: []string{"P"}, keys: []string{prior}, stored: []string{prior},
				priorOf: own, others: []string{own, twin}, inRoot: rootA}},
		},
		{
			name:   "a prior key the chunk's own key holds, left to deletablePriors",
			at:     []string{own, twin, prior},
			priors: map[string][]string{prior: {own, twin}},
			stored: map[string]bool{own: true, prior: true},
		},
		{
			name:   "nothing stored in another root",
			at:     []string{own, twin, prior},
			priors: map[string][]string{prior: {own, twin}},
			stored: map[string]bool{own: true},
		},
		{
			// Round 7, finding 1: kept at every key, so each key S3 stores
			// it at is named, its own too, to be removed by hand.
			name:   "another key in another root, kept at every key",
			at:     []string{own, twin, other},
			stored: map[string]bool{own: true, twin: true, other: true},
			want: []prunedObject{{key: own, by: []string{"P"}, keys: []string{own, twin, prior, other}, root: "A",
				stored: []string{own, twin, other}, inRoot: rootB}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := keptElsewhere(o, tt.at, tt.priors, elsewhere,
				func(k string) (bool, error) { return tt.stored[k], nil },
				func(keys []string) (bool, error) {
					return slices.ContainsFunc(keys, func(k string) bool { return tt.stored[k] }), nil
				})
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
	t.Run("a HEAD that fails", func(t *testing.T) {
		_, err := keptElsewhere(o, []string{prior}, nil, elsewhere,
			func(string) (bool, error) { return false, fmt.Errorf("HEAD: 403") }, nil)
		assert.ErrorContains(t, err, "403")
	})
}

// TestStoredLinesNameEachKeysRoot pins the #2769 review, round 7, finding 2:
// each line of an object kept in an upload root that holds no manifest
// said the object's one root (prunedObject.inRoot) for every key S3 stores
// it at, so a key in no root, or in another, was told it was the data of a
// dataset at the first one's base. Each key's line now names the root that
// key is in, and a key in none is said kept with the object.
func TestStoredLinesNameEachKeysRoot(t *testing.T) {
	const (
		none  = "q/notes/a.txt"
		inB   = "q/web/uploads/logo/a.txt"
		inC   = "q/img/uploads/icon/a.txt"
		rootB = "q/web/uploads/logo/"
		rootC = "q/img/uploads/icon/"
	)
	o := prunedObject{key: none, by: []string{"P"}, keys: []string{none, inB, inC}, stored: []string{none, inB, inC},
		inRoot: rootB}
	lines := storedLines("b", []prunedObject{o})
	require.Len(t, lines, 3)
	assert.NotContains(t, lines[0], ": in s3://b/", "a key in no root names none")
	assert.Contains(t, lines[0], ": in no upload's root, kept with the object")
	assert.Contains(t, lines[0], "remove it by hand: aws s3 rm s3://b/"+none, "kept with the object, so named how to remove")
	assert.Contains(t, lines[1], "in s3://b/"+rootB+", an upload root that holds no manifest: the data of a dataset at s3://b/q/web/")
	assert.Contains(t, lines[2], "in s3://b/"+rootC+", an upload root that holds no manifest: the data of a dataset at s3://b/q/img/")
	assert.NotContains(t, lines[2], rootB, "not the first key's root")

	err := prunedOutsideRefusal("b", "q", "D", "nothing was changed", []prunedObject{o})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "s3://b/"+none+", named by version P: in no upload's root, kept with")
	assert.Contains(t, err.Error(), "s3://b/"+inC+", another key of s3://b/"+none+", which version P names: in s3://b/"+rootC)
}
