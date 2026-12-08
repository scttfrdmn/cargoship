package cmd

import (
	"maps"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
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

// TestSyncParentCompare_ALegacyManifestARewriteReplaced pins #1976's review
// round 3, on #1971's read order. A balance or a prune of a version judged at
// its legacy key ("<p>//uploads/…") stores its manifest at the current key
// and removes the legacy one, and #1971 takes that for the rewrite it is. But
// with a data object gone too, the version "lost 2 of its 3 objects (a
// delete removes them before the manifest)", #1976's L3 again, and a
// balance "moved the files of 2 of its 3 objects", counting the manifest it
// removed among the files it moved. A balance that removed the legacy
// manifest beside the current one it rewrote counted it so too.
func TestSyncParentCompare_ALegacyManifestARewriteReplaced(t *testing.T) {
	const prefix, id = "p1976", "20261207-00000000000001976"
	legacy := manifest.UploadsPrefixes(prefix)[1] + id + "/" + manifest.ManifestFileNameGZ
	own := manifest.UploadsPrefix(prefix) + id + "/"
	current := own + manifest.ManifestFileNameGZ
	chunk1, chunk2 := own+"shard-1/chunk-1.tar.zst", own+"shard-2/chunk-2.tar.zst"
	rebalance := own + "shard-1/chunk-rebalance-1.tar.zst"
	atLegacy := map[string]string{legacy: `"m1"`, chunk1: `"c1"`, chunk2: `"c2"`}
	atBoth := map[string]string{legacy: `"m1"`, current: `"m1"`, chunk1: `"c1"`, chunk2: `"c2"`}
	tests := []struct {
		name     string
		snapshot map[string]string
		now      map[string]string
		want     string
	}{
		{name: "a balance moved a chunk", snapshot: atLegacy,
			now:  map[string]string{current: `"m2"`, chunk2: `"c2"`, rebalance: `"r1"`},
			want: "was rewritten by a `cargoship balance --execute`, which moved the files of 1 of its 3 objects into new chunks"},
		{name: "a balance that hasn't deleted what it vacated yet", snapshot: atLegacy,
			now:  map[string]string{current: `"m2"`, chunk1: `"c1"`, chunk2: `"c2"`, rebalance: `"r1"`},
			want: "was rewritten by a `cargoship balance --execute`, which stored new chunks under it"},
		{name: "a rewrite, and a data object gone", snapshot: atLegacy,
			now: map[string]string{current: `"m2"`, chunk1: `"c1"`},
			want: "was rewritten (its manifest replaced, as a `cargoship balance --execute` or a dataset prune " +
				"replaces it), and 1 of its 3 objects is gone"},
		{name: "a rewrite", snapshot: atLegacy,
			now:  map[string]string{current: `"m2"`, chunk1: `"c1"`, chunk2: `"c2"`},
			want: "was rewritten (as a dataset prune compacts a version)"},
		{name: "a balance that removed the legacy manifest beside the current one", snapshot: atBoth,
			now:  map[string]string{current: `"m2"`, chunk1: `"c1"`, chunk2: `"c2"`, rebalance: `"r1"`},
			want: "was rewritten by a `cargoship balance --execute`, which stored new chunks under it"},
		{name: "a delete", snapshot: atLegacy,
			now:  map[string]string{legacy: `"m1"`, chunk1: `"c1"`},
			want: "lost 1 of its 3 objects (a delete removes them before the manifest)"},
		// Round 4, R3-L1: a manifest gone beside one unchanged is a loss. Only
		// a rewrite's manifests gone are its own.
		{name: "a manifest gone, and none rewritten", snapshot: map[string]string{legacy: `"m1"`, current: `"m1"`},
			now:  map[string]string{current: `"m1"`},
			want: "lost 1 of its 2 objects (a delete removes them before the manifest)"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := &syncParent{bucket: "b", prefix: prefix, uploadID: id, objects: tt.snapshot}
			changed := p.compare(tt.now)
			require.NotNil(t, changed)
			assert.Equal(t, tt.want, changed.what)
		})
	}
}

// TestSyncParent_BalanceProofIsAfterTheNewestBackup pins #1976's review
// round 3, R2-L1. A chunk an interrupted balance left was taken for a
// finished balance's once a `dataset prune` compacted its version, as the
// compaction writes the version's manifest after it. A compaction stores the
// manifest's .pre-compact.bak before it writes it, and records its check on
// the backup after, so a chunk listed before the newest backup in the
// version's roots, or in its second, isn't proof of a balance. A tie is taken for before: a
// needless full version, not a hidden delete. N2: a backup is a final
// manifest's name and the suffix, directly under the upload's root; a user's
// file of a direct upload named so, under files/, isn't one.
func TestSyncParent_BalanceProofIsAfterTheNewestBackup(t *testing.T) {
	const id = "20261207-00000000000000c3"
	own := "p/uploads/" + id + "/"
	t0 := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	at := func(s int) time.Time { return t0.Add(time.Duration(s) * time.Second) }
	chunk := own + "shard-1/chunk-rebalance-9.tar.zst"
	mf := own + "manifest.json.gz"
	bak := mf + preCompactBackupSuffix
	legacyBak := "p//uploads/" + id + "/manifest.json.gz" + preCompactBackupSuffix
	tests := []struct {
		name     string
		modified map[string]time.Time
		want     string
	}{
		{name: "a balance after the compaction", modified: map[string]time.Time{bak: at(1), chunk: at(2), mf: at(3)},
			want: chunk},
		{name: "an orphan a compaction followed", modified: map[string]time.Time{chunk: at(1), bak: at(2), mf: at(3)}},
		{name: "an orphan in the second of the backup", modified: map[string]time.Time{bak: at(1), chunk: at(1), mf: at(1)}},
		{name: "a balance in a root with no backup", modified: map[string]time.Time{chunk: at(1), mf: at(2)}, want: chunk},
		{name: "an orphan no manifest follows", modified: map[string]time.Time{bak: at(1), mf: at(2), chunk: at(3)}},
		{name: "an orphan a compaction at the legacy key followed",
			modified: map[string]time.Time{chunk: at(1), legacyBak: at(2), mf: at(3)}},
		{name: "a user's file named like a backup",
			modified: map[string]time.Time{chunk: at(1), own + "files/notes" + preCompactBackupSuffix: at(2), mf: at(3)},
			want:     chunk},
		{name: "a user's file named as a backup is",
			modified: map[string]time.Time{chunk: at(1), own + "files/manifest.json.gz" + preCompactBackupSuffix: at(2),
				mf: at(3)},
			want: chunk},
		// Round 4, R3-N4: the newest backup in the version's roots, not the
		// first listed, nor the oldest.
		{name: "an orphan between two backups",
			modified: map[string]time.Time{legacyBak: at(1), chunk: at(2), bak: at(3), mf: at(4)}},
		{name: "an orphan between two backups, the newer at the legacy key",
			modified: map[string]time.Time{bak: at(1), chunk: at(2), legacyBak: at(3), mf: at(4)}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := &syncParent{bucket: "b", prefix: "p", uploadID: id, modified: tt.modified}
			// A map's order is random: each case is judged in more than one.
			for range 16 {
				assert.Equal(t, tt.want, p.balanceProof(nil, at(0)))
			}
		})
	}
}

// TestSyncParent_HoldsCompactionBackup pins #1976's review round 3, N2: the
// backup a `dataset prune` keeps of a manifest it compacts is a final
// manifest's name and preCompactBackupSuffix, directly under the version's
// root. A direct upload stores a user's files under files/, and one named
// with the suffix was taken for a backup, so a dataset no prune compacted
// passed for one that a prune had.
func TestSyncParent_HoldsCompactionBackup(t *testing.T) {
	const id = "20261207-00000000000000c3"
	own := "p/uploads/" + id + "/"
	for key, want := range map[string]bool{
		own + "manifest.json.gz" + preCompactBackupSuffix:                      true,
		own + "manifest.json" + preCompactBackupSuffix:                         true,
		"p//uploads/" + id + "/manifest.json.gz" + preCompactBackupSuffix:      true,
		own + "files/notes" + preCompactBackupSuffix:                           false,
		own + "files/manifest.json.gz" + preCompactBackupSuffix:                false,
		own + "shard-1/chunk-1.tar.zst" + preCompactBackupSuffix:               false,
		"p/uploads/20261207-00000000000000d4/manifest.json.gz.pre-compact.bak": false,
	} {
		p := &syncParent{bucket: "b", prefix: "p", uploadID: id, objects: map[string]string{key: `"b"`}}
		assert.Equal(t, want, p.holdsCompactionBackup(), key)
	}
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
