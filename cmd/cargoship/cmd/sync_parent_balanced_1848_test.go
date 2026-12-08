package cmd

import (
	"maps"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestSyncParentCompare_SaysABalance pins #1848's item 3. A `cargoship
// balance --execute` of the version a sync, a cycle or an upload builds on,
// between a resume's snapshot and the resume, or while one runs, moves the
// version's files into new chunks under its root, rewrites its manifest,
// and deletes the chunks it vacated. The refusal said the version "lost N of
// its M objects (a delete removes them before the manifest)", which pointed
// at a delete. A balance chunk the snapshot doesn't hold says it was a
// balance, as a delete never stores one; a delete is still said as one.
func TestSyncParentCompare_SaysABalance(t *testing.T) {
	const id = "20261207-00000000000000c3"
	own := "p/uploads/" + id + "/"
	snapshot := map[string]string{
		own + "manifest.json.gz":        `"m1"`,
		own + "shard-1/chunk-1.tar.zst": `"c1"`,
		own + "shard-2/chunk-2.tar.zst": `"c2"`,
	}
	rebalance := own + "shard-1/chunk-rebalance-1.tar.zst"
	tests := []struct {
		name   string
		held   map[string]string // in the snapshot, beside snapshot's
		change func(now map[string]string)
		want   string
	}{
		{name: "a balance moved a chunk", change: func(now map[string]string) {
			delete(now, own+"shard-1/chunk-1.tar.zst")
			now[own+"manifest.json.gz"], now[rebalance] = `"m2"`, `"r1"`
		}, want: "was rewritten by a `cargoship balance --execute`, which moved the files of 1 of its 3 objects into new chunks"},
		{name: "a balance that hasn't deleted what it vacated yet", change: func(now map[string]string) {
			now[own+"manifest.json.gz"], now[rebalance] = `"m2"`, `"r1"`
		}, want: "was rewritten by a `cargoship balance --execute`, which stored new chunks under it"},
		{name: "a delete", change: func(now map[string]string) {
			delete(now, own+"shard-1/chunk-1.tar.zst")
		}, want: "lost 1 of its 3 objects (a delete removes them before the manifest)"},
		{name: "a delete, beside a balance chunk the snapshot holds", held: map[string]string{rebalance: `"r0"`},
			change: func(now map[string]string) {
				delete(now, own+"shard-1/chunk-1.tar.zst")
			}, want: "lost 1 of its 4 objects (a delete removes them before the manifest)"},
		{name: "a delete, and a new object that isn't a balance's", change: func(now map[string]string) {
			delete(now, own+"shard-1/chunk-1.tar.zst")
			now[own+"shard-1/chunk-9.tar.zst"] = `"c9"`
		}, want: "lost 1 of its 3 objects (a delete removes them before the manifest)"},
		{name: "a prune's compaction", change: func(now map[string]string) {
			now[own+"manifest.json.gz"] = `"m2"`
		}, want: "was rewritten (as a dataset prune compacts a version)"},
		// #1976 review L3: a delete removes a version's data objects and
		// then its manifest, and never rewrites it. Objects gone beside a
		// rewritten manifest are a rewrite's.
		{name: "objects gone, and the manifest rewritten", change: func(now map[string]string) {
			delete(now, own+"shard-1/chunk-1.tar.zst")
			now[own+"manifest.json.gz"] = `"m2"`
		}, want: "was rewritten (its manifest replaced, as a `cargoship balance --execute` or a dataset prune " +
			"replaces it), and 1 of its 3 objects is gone"},
		{name: "a balance chunk under another root", change: func(now map[string]string) {
			delete(now, own+"shard-1/chunk-1.tar.zst")
			now["p/uploads/20261207-00000000000000d4/shard-1/chunk-rebalance-1.tar.zst"] = `"r1"`
		}, want: "lost 1 of its 3 objects (a delete removes them before the manifest)"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			objects := maps.Clone(snapshot)
			maps.Copy(objects, tt.held)
			p := &syncParent{bucket: "b", prefix: "p", uploadID: id, objects: objects}
			now := maps.Clone(objects)
			tt.change(now)
			changed := p.compare(now)
			require.NotNil(t, changed)
			assert.Equal(t, tt.want, changed.what)
		})
	}
	p := &syncParent{bucket: "b", prefix: "p", uploadID: id, objects: snapshot}
	assert.Nil(t, p.compare(maps.Clone(snapshot)), "unchanged")
}

// TestJudgedEmptied_KeepsTheOlderJudgments pins #1976's review N1 (X7): a
// cycle that judges a version emptied by a balance records it beside the
// versions the entry already records so. Recording only the new ones forgot
// the older, which the next cycle judged again, after the balance that
// emptied them was older than the entry, and took for deleted.
func TestJudgedEmptied_KeepsTheOlderJudgments(t *testing.T) {
	prev := []string{"v1"}
	assert.Equal(t, []string{"v1", "v3"}, judgedEmptied(prev, []string{"v3"}))
	assert.Equal(t, []string{"v1"}, prev, "the entry's own list is left as it is")
	assert.Equal(t, []string{"v3"}, judgedEmptied(nil, []string{"v3"}))
}
