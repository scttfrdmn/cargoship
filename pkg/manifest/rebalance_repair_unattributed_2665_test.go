package manifest

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// legacyD is d.txt's chunk, at a key that names no upload under the
// manifest's prefix, as a layout this release doesn't attribute stores one.
const legacyD = "legacy/v2/shard-1/chunk-9.tar"

// withUnattributedD adds d.txt to m, in legacyD in shard 1, and counts it
// in shard 1's statistics, as the upload that stored it recorded it.
func withUnattributedD(m *Manifest) *Manifest {
	m.Files = append(m.Files, FileEntry{Path: "d.txt", Size: 1000, ModTime: v2Time, S3Key: legacyD, ShardID: 1, ChunkID: 9})
	m.Chunks = append(m.Chunks, ChunkEntry{ID: 9, ShardID: 1, S3Key: legacyD, FilePaths: []string{"d.txt"},
		UncompressedSize: 1000, CompressedSize: 600})
	m.TotalChunks = len(m.Chunks)
	if len(m.Shards) < 2 {
		m.ShardCount = 2
		m.Shards = []ShardEntry{{ID: 0}, {ID: 1}}
	}
	s := &m.Shards[1]
	s.FileCount++
	s.UncompressedSize += 1000
	s.CompressedSize += 600
	s.ChunkCount++
	s.ChunkKeys = append(s.ChunkKeys, legacyD)
	return m
}

// TestRepairRebalancedFiles_KeepsTheShardsOfAnEntryWhoseUploadItCantTell
// pins the review of #2665, rounds 2 to 4, finding 1. A repair recounts
// each shard from the manifest's own entries (RecomputeShardStats), and an
// entry of a compacted version whose key names no upload under the
// manifest's prefix is no one's it can tell, so it stored shard 1 with no
// file and no chunk of d.txt's, which d.txt's chunk is in. Round 2 refused
// such a manifest, before reading anything, whenever it had a moved file to
// check, though it recounts only when it repairs one: a repair that only
// vouched for its moved files, or cleared them, was refused for nothing, and
// the version stayed unmarked, so prune and delete kept refusing it. It
// repairs and marks the version, and keeps the shard statistics it records,
// saying why. Round 4: the statistics kept counted a.txt in its rebalance
// chunk's shard, 1, once the repair pointed it back at its original chunk,
// in shard 0, which a recount (v0.54.0's too) counts it in. Each repaired
// file is moved in them, and the result says how.
func TestRepairRebalancedFiles_KeepsTheShardsOfAnEntryWhoseUploadItCantTell(t *testing.T) {
	s := newCheckStore()
	storeChunks(t, s, v2Rebal, aV1)
	storeV2Chunk(t, s, member{aV2, v2Time})
	storeBackup(t, s, backupV2, plainV2(false), compactedAt)
	s.put("p/"+legacyD, chunkTar(t, map[string]member{"d.txt": {"d\n", v2Time}}), v2Time)
	m := withUnattributedD(repairable(v2Rebal, compactedAt.Add(time.Hour)))
	size := m.Files[0].Size
	m.Shards[1].UncompressedSize += size // a.txt, in R's shard, as the old balance counted it
	want := slices.Clone(m.Shards)
	want[1].FileCount, want[1].UncompressedSize = want[1].FileCount-1, want[1].UncompressedSize-size
	want[0].FileCount, want[0].UncompressedSize = want[0].FileCount+1, want[0].UncompressedSize+size

	r, err := RepairRebalancedFiles(context.Background(), s, m, "b", "p", RebalanceRepairOptions{Version: "0.55.0", Now: repairedAt})

	require.NoError(t, err)
	require.Len(t, r.Repaired, 1, "a.txt is pointed back at its original chunk")
	assert.Equal(t, v2Chunk, m.Files[0].S3Key)
	assert.True(t, r.Marked, "marked")
	require.NotNil(t, m.RebalanceCheck)
	assert.Equal(t, want, m.Shards, "the shards as the manifest recorded them, a.txt moved from shard 1 to shard 0")
	assert.Equal(t, []ShardStatsMove{{Path: "a.txt", Size: size, From: 1, To: 0}}, r.ShardStatsMoved)
	assert.Equal(t, "2 entries of the manifest name objects whose keys name no upload under its prefix "+
		"(uploads/<id>/): "+legacyD, r.ShardStatsKept) // d.txt's file and chunk entries

	for _, tc := range []struct {
		name string
		m    *Manifest
	}{
		// With nothing to check, a repair changes nothing, so it recounts
		// nothing.
		{"nothing a balance moved", withUnattributedD(plainV2(false))},
		{"marked", func() *Manifest {
			m := withUnattributedD(repairable(v2Rebal, compactedAt.Add(time.Hour)))
			m.RebalanceCheck = &RebalanceCheck{CheckedAt: repairedAt, CargoshipVersion: "0.53.0"}
			return m
		}()},
	} {
		t.Run(tc.name+": left as it is", func(t *testing.T) {
			s := newCheckStore()
			shards := slices.Clone(tc.m.Shards)
			r, err := RepairRebalancedFiles(context.Background(), s, tc.m, "b", "p",
				RebalanceRepairOptions{Version: "0.55.0", Now: repairedAt})
			require.NoError(t, err)
			assert.False(t, r.Changed())
			assert.Equal(t, shards, tc.m.Shards)
		})
	}
}

// TestRepairRebalancedFiles_MarksACompactedVersionItOnlyVouchesFor pins the
// review of #2665, round 3, finding 1. A compacted version that lists a
// direct file a release before v0.31.0 stored at <prefix>/<name>, whose
// upload its key can't tell, and a file an old balance moved that its
// original chunk vouches for: a repair recounts nothing, as it repairs
// nothing, but round 2 refused it before reading anything, so the version
// stayed unmarked. It records the origin and marks the version.
func TestRepairRebalancedFiles_MarksACompactedVersionItOnlyVouchesFor(t *testing.T) {
	s := newCheckStore()
	storeChunks(t, s, v2Rebal, aV2)
	storeBackup(t, s, backupV2, plainV2(false), compactedAt)
	m := repairable(v2Rebal, compactedAt.Add(time.Hour))
	m.Files = append(m.Files, FileEntry{Path: "notes.txt", Size: 5, ModTime: v1Time, S3Key: "p/notes.txt"})
	n, _ := UnattributedEntries(m)
	require.Equal(t, 1, n, "the test needs an entry whose upload can't be told")
	shards := slices.Clone(m.Shards)

	r, err := RepairRebalancedFiles(context.Background(), s, m, "b", "p", RebalanceRepairOptions{Version: "0.55.0", Now: repairedAt})

	require.NoError(t, err)
	assert.Empty(t, r.Repaired)
	assert.Equal(t, 1, r.Origins, "a.txt records its original chunk")
	assert.Equal(t, v2Chunk, m.Files[0].RebalancedFrom)
	assert.True(t, r.Marked, "marked")
	require.NotNil(t, m.RebalanceCheck)
	assert.Equal(t, RebalanceCheck{CheckedAt: repairedAt, CargoshipVersion: "0.55.0"}, *m.RebalanceCheck)
	assert.Equal(t, shards, m.Shards, "nothing repaired, so nothing recounted")
	assert.Empty(t, r.ShardStatsKept)
}

// TestRecomputeShardStats_CountsAFileAsItsUploadRecordedIt pins what a
// shard's statistics mean, on each path that stores them (the review of
// #2665, round 2): the files, not counting duplicates, and the chunks the
// manifest's own upload stored in the shard. An upload records them as it
// stores each chunk (Builder.UpdateShardStats), and a balance and a repair
// recount them the same way. A file a failed run of a release before
// v0.42.0 listed with no key (#902) was never stored: the upload counted it
// in no shard, so a recount doesn't either. A recount by a release before
// v0.55.0 counted it in the shard its entry records, 0 when it has none.
func TestRecomputeShardStats_CountsAFileAsItsUploadRecordedIt(t *testing.T) {
	b, err := NewBuilder("u1", "/s", "b", "p", "us-west-2")
	require.NoError(t, err)
	b.SetShardCount(2)
	at := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	for _, f := range []FileEntry{
		{Path: "a", Size: 100, ModTime: at, ChunkID: 0},
		{Path: "b", Size: 200, ModTime: at, ChunkID: 1},
		{Path: "never-stored", Size: 5000, ModTime: at, ChunkID: 2}, // its chunk failed
	} {
		b.AddFile(f)
	}
	for _, c := range []struct {
		id, shard int
		path      string
		size      int64
	}{{0, 0, "a", 100}, {1, 1, "b", 200}} {
		key := UploadKey("p", "u1", fmt.Sprintf("shard-%d/chunk-%d.tar.zst", c.shard, c.id))
		b.BindChunkFiles(c.id, c.shard, key, []ChunkFile{{Path: c.path, Size: c.size, ModTime: at}})
		b.AddChunk(ChunkEntry{ID: c.id, ShardID: c.shard, S3Key: key, FileCount: 1, FilePaths: []string{c.path},
			UncompressedSize: c.size, CompressedSize: c.size / 2})
		b.UpdateShardStats(c.shard, key, 1, c.size, c.size/2)
	}
	m := b.Build()
	require.Equal(t, "", m.Files[2].S3Key, "the test needs a file never stored")
	recorded := slices.Clone(m.Shards)

	m.RecomputeShardStats()

	assert.Equal(t, recorded, m.Shards, "the shards as the upload recorded them")
}

// TestRepairRebalancedFiles_JudgesEachEntryAsTheManifestWasRead pins the
// review of #2665, round 4, finding 4: whose each entry is, and so whether
// the shard statistics can be recounted, is judged as the manifest was read,
// before a repair points an entry at another chunk. Here a.txt's checksum
// names v1's copy, so the repair points it at v1's chunk, an older version's.
// A repair points an entry only at a chunk the manifest lists, which
// EntryOwners judged already, so the answer is the same after: the version
// lists v1's chunk, so it may list another upload's entries, and d.txt's
// chunk, whose key names no upload, is no upload's it can tell.
func TestRepairRebalancedFiles_JudgesEachEntryAsTheManifestWasRead(t *testing.T) {
	s := newCheckStore()
	storeChunks(t, s, v2Rebal, "cargoship-test 1940 a as v9 stored it\n")
	storeV2Chunk(t, s, member{aV2, v2Time})
	storeBackup(t, s, backupV2, plainV2(false), compactedAt)
	s.put("p/"+legacyD, chunkTar(t, map[string]member{"d.txt": {"d\n", v2Time}}), v2Time)
	m := withUnattributedD(repairable(v2Rebal, compactedAt.Add(time.Hour)))
	m.Files[0].Checksum = sha(aV1)
	asRead, _ := UnattributedEntries(m)
	require.Equal(t, 2, asRead, "d.txt's file and chunk entries, as the manifest was read")

	r, err := RepairRebalancedFiles(context.Background(), s, m, "b", "p", RebalanceRepairOptions{Version: "0.55.0", Now: repairedAt})

	require.NoError(t, err)
	require.Len(t, r.Repaired, 1)
	assert.Equal(t, v1Chunk, r.Repaired[0].Original, "a.txt points at v1's chunk")
	assert.NotEmpty(t, r.ShardStatsKept, "judged as read: d.txt's entries are no upload's it can tell")
	after, _ := UnattributedEntries(m)
	assert.Equal(t, asRead, after, "and the same after")
}

// TestMoveInShardStats pins how a repair that keeps the shard statistics
// moves each file it repaired in them (the review of #2665, round 4,
// finding 1): as a recount counts it, out of the shard its entry named, in
// which a recount counted only an own entry, and into the one it names, if
// its key is the upload's own; a duplicate counts in none, and no count
// goes below zero.
func TestMoveInShardStats(t *testing.T) {
	const (
		reb   = "uploads/u1/shard-1/chunk-rebalance-7.tar"
		own0  = "uploads/u1/shard-0/chunk-0.tar"
		older = "uploads/u0/shard-0/chunk-0.tar"
	)
	tests := []struct {
		name      string
		dup       bool
		from, to  string
		fromShard int
		toShard   int
		low       bool // shard 1 counts less than the file
		want      []ShardStatsMove
		wantStats []ShardEntry
	}{
		{name: "into an own chunk's shard", from: reb, fromShard: 1, to: own0, toShard: 0,
			want:      []ShardStatsMove{{Path: "a.txt", Size: 10, From: 1, To: 0}},
			wantStats: []ShardEntry{{ID: 0, FileCount: 2, UncompressedSize: 110}, {ID: 1, FileCount: 0, UncompressedSize: 90}}},
		{name: "into an older version's chunk", from: reb, fromShard: 1, to: older, toShard: 0,
			want:      []ShardStatsMove{{Path: "a.txt", Size: 10, From: 1, To: -1}},
			wantStats: []ShardEntry{{ID: 0, FileCount: 1, UncompressedSize: 100}, {ID: 1, FileCount: 0, UncompressedSize: 90}}},
		{name: "a shard the manifest doesn't list", from: reb, fromShard: 1, to: own0, toShard: 5,
			want:      []ShardStatsMove{{Path: "a.txt", Size: 10, From: 1, To: -1}},
			wantStats: []ShardEntry{{ID: 0, FileCount: 1, UncompressedSize: 100}, {ID: 1, FileCount: 0, UncompressedSize: 90}}},
		{name: "the same shard", from: reb, fromShard: 1, to: "uploads/u1/shard-1/chunk-3.tar", toShard: 1,
			wantStats: []ShardEntry{{ID: 0, FileCount: 1, UncompressedSize: 100}, {ID: 1, FileCount: 1, UncompressedSize: 100}}},
		{name: "a duplicate", dup: true, from: reb, fromShard: 1, to: own0, toShard: 0,
			wantStats: []ShardEntry{{ID: 0, FileCount: 1, UncompressedSize: 100}, {ID: 1, FileCount: 1, UncompressedSize: 100}}},
		{name: "never below zero", low: true, from: reb, fromShard: 1, to: own0, toShard: 0,
			want:      []ShardStatsMove{{Path: "a.txt", Size: 10, From: 1, To: 0}},
			wantStats: []ShardEntry{{ID: 0, FileCount: 2, UncompressedSize: 110}, {ID: 1, FileCount: 0, UncompressedSize: 0}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := &Manifest{UploadID: "u1", Bucket: "b", Prefix: "p", Version: "2.0",
				Files:  []FileEntry{{Path: "a.txt", Size: 10, IsDuplicate: tt.dup, S3Key: tt.to, ShardID: tt.toShard}},
				Shards: []ShardEntry{{ID: 0, FileCount: 1, UncompressedSize: 100}, {ID: 1, FileCount: 1, UncompressedSize: 100}}}
			if tt.low {
				m.Shards[1].UncompressedSize = 4
			}
			got := moveInShardStats(m, NewEntryOwners(m),
				[]repointedEntry{{f: &m.Files[0], key: tt.from, shard: tt.fromShard}})
			assert.Equal(t, tt.want, got)
			assert.Equal(t, tt.wantStats, m.Shards)
		})
	}
}

// TestRepairRebalancedFiles_AnUnattributedOriginalStaysInItsShard pins the
// review of #2665, round 6, finding 2. With the shard statistics kept, a
// repaired file was counted in its original chunk's shard only when that
// chunk's key named the manifest's own upload. One whose key names no
// upload, as a layout EntryOwners doesn't recognize stores it, left every
// shard, and the report said its chunk is in no shard of the upload, though
// the statistics kept count such a chunk in the shard its entry records. It
// is counted there.
func TestRepairRebalancedFiles_AnUnattributedOriginalStaysInItsShard(t *testing.T) {
	const legacyV2 = "legacy/v2/shard-0/chunk-0.tar"
	s := newCheckStore()
	storeChunks(t, s, v2Rebal, aV1)
	s.put("p/"+legacyV2, chunkTar(t, map[string]member{"0.txt": {"zero\n", v2Time}, "a.txt": {aV2, v2Time}}), v2Time)
	storeBackup(t, s, backupV2, plainV2(false), compactedAt)
	m := repairable(v2Rebal, compactedAt.Add(time.Hour))
	m.Chunks[1].S3Key = legacyV2
	size := m.Files[0].Size
	m.Shards[1].UncompressedSize += size // a.txt, in R's shard, as the old balance counted it
	require.True(t, NewEntryOwners(m).Unattributed(legacyV2), "the test needs an original whose upload can't be told")
	want := slices.Clone(m.Shards)
	want[1].FileCount, want[1].UncompressedSize = want[1].FileCount-1, want[1].UncompressedSize-size
	want[0].FileCount, want[0].UncompressedSize = want[0].FileCount+1, want[0].UncompressedSize+size

	r, err := RepairRebalancedFiles(context.Background(), s, m, "b", "p", RebalanceRepairOptions{Version: "0.55.0", Now: repairedAt})

	require.NoError(t, err)
	require.Len(t, r.Repaired, 1, "a.txt is pointed back at its original chunk")
	assert.Equal(t, legacyV2, m.Files[0].S3Key)
	assert.NotEmpty(t, r.ShardStatsKept)
	assert.Equal(t, []ShardStatsMove{{Path: "a.txt", Size: size, From: 1, To: 0}}, r.ShardStatsMoved)
	assert.Equal(t, want, m.Shards, "a.txt moved from shard 1 to shard 0, where its original chunk is")
}
