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
// delete: in a pruned version's own root, in either form, or in the root of
// another version the prune removes, it is the prune's; anywhere else it is
// outside, with the upload whose root it is in, or none, or as another
// upload's manifest object. Those a kept version names aren't the prune's to
// delete.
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
			want: []prunedObject{{key: "p/uploads/" + x + "/files/a.txt", by: []string{v1}, root: x}}},
		{name: "another upload's root, before #1012", prefix: "p", key: "p//uploads/" + x + "/files/a.txt",
			want: []prunedObject{{key: "p//uploads/" + x + "/files/a.txt", by: []string{v1}, root: x}}},
		{name: "another upload's manifest", prefix: "p", key: "p/uploads/" + x + "/manifest.json.gz",
			want: []prunedObject{{key: "p/uploads/" + x + "/manifest.json.gz", by: []string{v1}, manifestObject: true}}},
		{name: "another version's manifest it prunes", prefix: "p", key: "p/uploads/" + v0 + "/manifest.json.gz"},
		{name: "in no upload's root", prefix: "p", key: "p/notes/keep.txt",
			want: []prunedObject{{key: "p/notes/keep.txt", by: []string{v1}}}},
		{name: "in the uploads/ tree with no ID", prefix: "p", key: "p/uploads/keep.txt",
			want: []prunedObject{{key: "p/uploads/keep.txt", by: []string{v1}}}},
		{name: "one a kept version names", prefix: "p", key: "p/notes/keep.txt", kept: true},
		{name: "another upload's root at the bucket root", prefix: "", key: "uploads/" + x + "/files/a.txt",
			want: []prunedObject{{key: "uploads/" + x + "/files/a.txt", by: []string{v1}, root: x}}},
		{name: "its own root under the prefix cleaned", prefix: "x//y", key: "x/y/uploads/" + v1 + "/files/f0.txt"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := direct2662(t, tt.prefix, v1, tt.key)
			require.Equal(t, tt.key, manifest.NewObjectKeys(m, m.Prefix).Key(tt.key), "the entry names %s", tt.key)
			plan := &manifest.PrunePlan{
				Prune:          []*manifest.Manifest{m, direct2662(t, tt.prefix, v0)},
				KeepObjectKeys: map[string]bool{},
			}
			if tt.kept {
				plan.KeepObjectKeys[tt.key] = true
			}
			assert.Equal(t, tt.want, prunedOutside(tt.prefix, plan))
		})
	}
}

// TestPrunedOutsideRefusal pins what the refusal says of each object.
func TestPrunedOutsideRefusal(t *testing.T) {
	err := prunedOutsideRefusal("b", "p", "ds", "nothing was changed", []prunedObject{
		{key: "p/notes/keep.txt", by: []string{"v1"}},
		{key: "p/uploads/x/a", by: []string{"v1", "v2"}, root: "x", live: true},
		{key: "p/uploads/x/manifest.json.gz", by: []string{"v1"}, manifestObject: true},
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
	} {
		assert.ErrorContains(t, err, s)
	}
	var many []prunedObject
	for i := range 12 {
		many = append(many, prunedObject{key: fmt.Sprintf("p/k%02d", i), by: []string{"v1"}})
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
		taken: []prunedObject{{key: "p/notes/keep.txt", by: []string{"v1"}}},
		kept:  []prunedObject{{key: "p/uploads/x/a", by: []string{"v1"}, root: "x", live: true}},
	}
	keys := []string{"p/uploads/v1/files/a", "p/notes/keep.txt", "p/uploads/x/a", "p//uploads/x/a"}
	assert.Equal(t, []string{"p/uploads/v1/files/a", "p/notes/keep.txt"}, j.leave("p", keys),
		"another upload's object is left, at its legacy twin too")
	assert.Equal(t, keys, prunedOutsideJudgment{taken: j.taken}.leave("p", keys), "what it takes is deleted")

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
}
