package cmd

import (
	"fmt"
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
// delete: in a pruned version's own root, or in the root of another version
// the prune removes, it is the prune's; anywhere else it is outside, with the
// upload whose root it is in, or none, or as another upload's manifest
// object. Those a kept version names aren't the prune's to delete, and each
// is deleted at its one key (#3168), at no twin of a key outside every
// upload's root.
// #3167: a key with an empty segment before uploads/, as a release before
// #1012 stored, is in no root of the prefix's trees, its own ID's included
// (judgePrunedOutside keeps it as one in an upload root, uploadRootIn).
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
		{name: "its own ID after an empty segment", prefix: "p", key: "p//uploads/" + v1 + "/files/a.txt",
			want: []prunedObject{{key: "p//uploads/" + v1 + "/files/a.txt", by: []string{v1}}}},
		{name: "the root of another version it prunes", prefix: "p", key: "p/uploads/" + v0 + "/files/a.txt"},
		{name: "another upload's root", prefix: "p", key: "p/uploads/" + x + "/files/a.txt",
			want: []prunedObject{{key: "p/uploads/" + x + "/files/a.txt", by: []string{v1}, root: x}}},
		{name: "another upload's ID after an empty segment", prefix: "p", key: "p//uploads/" + x + "/files/a.txt",
			want: []prunedObject{{key: "p//uploads/" + x + "/files/a.txt", by: []string{v1}}}},
		{name: "another upload's manifest", prefix: "p", key: "p/uploads/" + x + "/manifest.json.gz",
			want: []prunedObject{{key: "p/uploads/" + x + "/manifest.json.gz", by: []string{v1}, manifestObject: true}}},
		{name: "another version's manifest it prunes", prefix: "p", key: "p/uploads/" + v0 + "/manifest.json.gz"},
		{name: "in no upload's root, with no twin", prefix: "p", key: "p/notes/keep.txt",
			want: []prunedObject{{key: "p/notes/keep.txt", by: []string{v1}}}},
		{name: "in the uploads/ tree with no ID", prefix: "p", key: "p/uploads/keep.txt",
			want: []prunedObject{{key: "p/uploads/keep.txt", by: []string{v1}}}},
		{name: "one a kept version names", prefix: "p", key: "p/notes/keep.txt", kept: true},
		{name: "another upload's root at the bucket root", prefix: "", key: "uploads/" + x + "/files/a.txt",
			want: []prunedObject{{key: "uploads/" + x + "/files/a.txt", by: []string{v1}, root: x}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			recorded := tt.prefix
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
				assert.Contains(t, deleted, o.key, "the prune deletes it at its key")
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
		{key: "p/d/a", by: []string{"v1", "v2"}, stored: []string{"p/d/a"}},
	})
	require.Error(t, err)
	for _, s := range []string{
		"refusing to prune dataset ds, so nothing was changed",
		"issues/2662",
		"p/uploads/<id>/",
		"--allow-outside-objects deletes those in no upload's root",
		"Prune deletes no other upload's",
		"refuses no prune over one",
		"s3://b/p/notes/keep.txt, named by version v1: in no upload's root",
		"s3://b/p/d/a, named by version v1, v2: in no upload's root",
		"it would delete 2 data object(s)",
		"at any depth under the prefix",
	} {
		assert.ErrorContains(t, err, s)
	}
	assert.NotContains(t, err.Error(), "before v0.31.0", "no release stores a direct file outside its root (#3168)")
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
// place, and names what it takes and what it leaves.
func TestPrunedOutsideJudgment(t *testing.T) {
	j := prunedOutsideJudgment{
		taken: []prunedObject{{key: "p/notes/keep.txt", by: []string{"v1"}, stored: []string{"p/notes/keep.txt"}}},
		kept: []prunedObject{{key: "p/uploads/x/a", by: []string{"v1"}, root: "x", live: true,
			stored: []string{"p/uploads/x/a"}}},
	}
	keys := []string{"p/uploads/v1/files/a", "p/notes/keep.txt", "p/uploads/x/a"}
	assert.Equal(t, []string{"p/uploads/v1/files/a", "p/notes/keep.txt"}, j.leave(keys), "another upload's object is left")
	assert.Equal(t, keys, prunedOutsideJudgment{taken: j.taken}.leave(keys), "what it takes is deleted")

	var b strings.Builder
	j.print(&b, "b", "")
	assert.Contains(t, b.String(), "Outside: 1 object(s)")
	assert.Contains(t, b.String(), "s3://b/p/notes/keep.txt (named by version v1)")
	assert.Contains(t, b.String(), "Not deleted: 1 object(s)")
	assert.Contains(t, b.String(), "s3://b/p/uploads/x/a (named by version v1)")
	b.Reset()
	j.print(&b, "b", " (since)")
	assert.NotContains(t, b.String(), "Outside:", "what it takes is said once, at the plan")
	assert.Contains(t, b.String(), "Not deleted (since): 1 object(s)")

	assert.True(t, prunedObject{manifestObject: true}.another(), "another upload's manifest is that upload's")
	assert.False(t, prunedObject{root: "x"}.another(), "an object in a root with no manifest is a pruned ancestor's")
	assert.True(t, prunedObject{held: "p/sub/uploads/z/"}.another(),
		"one in the root of an upload whose manifest is stored there, at any depth, is that upload's")
	assert.False(t, prunedObject{}.another(), "one in no upload's root is no upload's")
	assert.True(t, prunedObject{inRoot: "q/uploads/x/"}.another(),
		"one in another upload root, outside the prefix's own, is kept (#2769)")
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

// TestStoredLinesNameEachKeysRoot pins the #2769 review, round 7, finding 2,
// and round 8, finding 1: the line of an object kept in an upload root
// outside the prefix's own trees (prunedObject.inRoot) names that root, and
// the dataset whose root it may be, and gives no command that deletes what
// may be another dataset's, nor says its root holds no manifest.
func TestStoredLinesNameEachKeysRoot(t *testing.T) {
	const (
		inB   = "q/web/uploads/logo/a.txt"
		rootB = "q/web/uploads/logo/"
	)
	o := prunedObject{key: inB, by: []string{"P"}, stored: []string{inB}, inRoot: rootB}
	lines := storedLines("b", []prunedObject{o})
	require.Len(t, lines, 1)
	l := lines[0]
	assert.Contains(t, l, "s3://b/"+inB+" (named by version P)")
	assert.Contains(t, l, "in s3://b/"+rootB+", an upload root of the dataset at s3://b/q/web/")
	assert.NotContains(t, l, "aws s3 rm")
	assert.NotContains(t, l, "holds no manifest")
	assert.Contains(t, l, "check who wrote the versions that name it before you remove it")
}
