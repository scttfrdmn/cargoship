package manifest

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var repairedAt = time.Date(2026, 12, 8, 9, 0, 0, 0, time.UTC)

// A third version, v0, for the rows that list one: its chunk holds a.txt
// with aV2's size, its own bytes and its own mtime.
const (
	aV0     = "cargoship-test 1940 a as v0 stored it\n"
	v0Chunk = "uploads/v0/shard-0/chunk-0.tar"
)

var v0Time = time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)

// repairable is v2's compacted manifest after the old balance, as compacted
// gives it, with its two shards' statistics as the balance left them.
func repairable(rebalanceKey string, at time.Time) *Manifest {
	m := compacted(rebalanceKey, at)
	m.Shards = []ShardEntry{{ID: 0, FileCount: 1, ChunkCount: 2}, {ID: 1, FileCount: 1, ChunkCount: 1}}
	m.TotalChunks = len(m.Chunks)
	return m
}

// storeV2Chunk stores v2's chunk with zero.txt before a.txt, so a.txt's data
// starts at 1536: zero.txt's header, its data padded to a block, and
// a.txt's header.
func storeV2Chunk(t *testing.T, s *checkStore, a member) {
	t.Helper()
	s.put("p/"+v2Chunk, chunkTar(t, map[string]member{"0.txt": {"zero\n", v2Time}, "a.txt": a}), v2Time)
}

// TestRepairRebalancedFiles pins #1940's repair, PR 4 of its design (balance
// --repair). An entry an old balance filled with another version's bytes
// (MISBALANCED) is pointed back at its original chunk: its key, chunk ID,
// shard and offset there, so restore reads its own bytes and header again.
// An entry its content vouches for records the original it matched
// (RebalancedFrom). The manifest is marked checked (RebalanceCheck) once
// every moved file is cleared or repaired, or the operator accepts the rest;
// the old rebalance chunk stays listed, so prune and delete reclaim it, and
// the shard statistics are recomputed.
func TestRepairRebalancedFiles(t *testing.T) {
	type want struct {
		repaired   []RepairedFile
		unrepaired []string
		origins    int
		origin     string // a.txt's RebalancedFrom
		marked     bool
		unresolved []string // in the mark
		why        string   // in the one file unrepaired, when set
	}
	repairedA := RepairedFile{Path: "a.txt", Key: v2Rebal, Original: v2Chunk, ChunkID: 0, ShardID: 0, ArchiveOffset: 1536}
	for _, tc := range []struct {
		name   string
		build  func(t *testing.T, s *checkStore) *Manifest
		accept bool
		want   want
	}{
		{
			name: "misbalanced, no per-file checksum: pointed back at its original chunk",
			build: func(t *testing.T, s *checkStore) *Manifest {
				storeChunks(t, s, v2Rebal, aV1)
				storeV2Chunk(t, s, member{aV2, v2Time})
				storeBackup(t, s, backupV2, plainV2(false), compactedAt)
				return repairable(v2Rebal, compactedAt.Add(time.Hour))
			},
			want: want{repaired: []RepairedFile{repairedA}, marked: true},
		},
		{
			// #2063 review round 1, M1: a size other than its entry's is
			// another version's bytes, with no copy of it listed.
			name: "misbalanced, no per-file checksum, its rebalance chunk holding another size: pointed back",
			build: func(t *testing.T, s *checkStore) *Manifest {
				storeChunks(t, s, v2Rebal, aV1+"another version, longer\n")
				storeV2Chunk(t, s, member{aV2, v2Time})
				storeBackup(t, s, backupV2, plainV2(false), compactedAt)
				return repairable(v2Rebal, compactedAt.Add(time.Hour))
			},
			want: want{repaired: []RepairedFile{repairedA}, marked: true},
		},
		{
			name: "misbalanced, with a per-file checksum: the original is the chunk whose copy matches it",
			build: func(t *testing.T, s *checkStore) *Manifest {
				storeChunks(t, s, v2Rebal, aV1)
				storeV2Chunk(t, s, member{aV2, v2Time.Add(time.Hour)}) // the checksum decides, not the mtime
				storeBackup(t, s, backupV2, plainV2(false), compactedAt)
				m := repairable(v2Rebal, compactedAt.Add(time.Hour))
				m.Files[0].Checksum = sha(aV2)
				return m
			},
			want: want{repaired: []RepairedFile{repairedA}, marked: true},
		},
		{
			// #2063 review round 1, M1 (the reviewer's probe): R holds a.txt's
			// own bytes, its own chunk is gone, and the only copy left with its
			// size and mtime, to the second, is v1's, stored in the same second
			// a sync later stored v2's. Without a checksum that copy can't be
			// told from a.txt's original, and R holds no other listed copy's
			// bytes, so nothing proves R holds another version's: pointing a.txt
			// at v1's chunk would restore v1's bytes, and leave R, which holds
			// its own, named by nothing.
			name: "misbalanced, no per-file checksum, its rebalance chunk holding no other version's copy: not repaired",
			build: func(t *testing.T, s *checkStore) *Manifest {
				storeChunks(t, s, v2Rebal, aV2)
				delete(s.objects, "p/"+v2Chunk)
				s.put("p/"+v1Chunk, chunkTar(t, map[string]member{"a.txt": {aV1, v2Time}, "c.txt": {cBody, v1Time}}), v1Time)
				m := repairable(v2Rebal, compactedAt.Add(time.Hour))
				m.Files[0].ModTime = v2Time.Add(300 * time.Millisecond)
				return m
			},
			want: want{unrepaired: []string{"a.txt"}, why: "its rebalance chunk holds no other version's copy of it"},
		},
		{
			// #2063 review round 2, R1 (the reviewer's E3): the probe above,
			// with a third version, v0, listed, whose copy of a.txt has its
			// size and other bytes than R's. Only a copy with R's bytes shows
			// R was filled from another version.
			name: "misbalanced, no per-file checksum, another listed copy holding other bytes than its rebalance chunk: not repaired",
			build: func(t *testing.T, s *checkStore) *Manifest {
				storeChunks(t, s, v2Rebal, aV2)
				delete(s.objects, "p/"+v2Chunk)
				s.put("p/"+v1Chunk, chunkTar(t, map[string]member{"a.txt": {aV1, v2Time}, "c.txt": {cBody, v1Time}}), v1Time)
				s.put("p/"+v0Chunk, chunkTar(t, map[string]member{"a.txt": {aV0, v0Time}}), v0Time)
				m := repairable(v2Rebal, compactedAt.Add(time.Hour))
				m.Chunks = append(m.Chunks, ChunkEntry{ID: 0, ShardID: 0, S3Key: v0Chunk, FilePaths: []string{"a.txt"}})
				m.Files[0].ModTime = v2Time.Add(300 * time.Millisecond)
				return m
			},
			want: want{unrepaired: []string{"a.txt"}, why: "its rebalance chunk holds no other version's copy of it"},
		},
		{
			// #2063 review round 2, nit (the reviewer's E4): genuine damage,
			// R holding v1's bytes, but a lifecycle rule archived v1's chunk,
			// the copy that would show it. The reason names that chunk, as it
			// names an archived original, since restoring it makes the file
			// repairable.
			name: "misbalanced, no per-file checksum, the copy its rebalance chunk holds archived: not repaired, and says to restore it",
			build: func(t *testing.T, s *checkStore) *Manifest {
				storeChunks(t, s, v2Rebal, aV1)
				storeV2Chunk(t, s, member{aV2, v2Time})
				storeBackup(t, s, backupV2, plainV2(false), compactedAt)
				s.archived["p/"+v1Chunk] = true
				return repairable(v2Rebal, compactedAt.Add(time.Hour))
			},
			want: want{unrepaired: []string{"a.txt"},
				why: "archived, and not restored, so not compared with it: " + v1Chunk + ". Restore them, then run the repair again"},
		},
		{
			// #2063 review round 1: an entry that isn't MISBALANCED is never
			// repointed, though its original is stored. Its rebalance chunk
			// doesn't hold it, and the order is unknown (no backup, and the
			// version names v1's chunk).
			name: "order unknown, its rebalance chunk not holding it, its original stored: not repointed",
			build: func(t *testing.T, s *checkStore) *Manifest {
				storeChunks(t, s, v2Rebal, aV2)
				s.put("p/"+v2Rebal, chunkTar(t, map[string]member{"b.txt": {aV2, v2Time}}), compactedAt)
				storeV2Chunk(t, s, member{aV2, v2Time})
				m := repairable(v2Rebal, compactedAt.Add(time.Hour))
				m.Files[0].Checksum = sha(aV2)
				return m
			},
		},
		{
			name: "misbalanced, and no stored chunk holds its bytes: not repaired, and not marked",
			build: func(t *testing.T, s *checkStore) *Manifest {
				storeChunks(t, s, v2Rebal, aV1)
				delete(s.objects, "p/"+v2Chunk)
				storeBackup(t, s, backupV2, plainV2(false), compactedAt)
				m := repairable(v2Rebal, compactedAt.Add(time.Hour))
				m.Files[0].Checksum = sha(aV2)
				return m
			},
			want: want{unrepaired: []string{"a.txt"}},
		},
		{
			name: "misbalanced, and no stored chunk holds its bytes, accepted: marked with it",
			build: func(t *testing.T, s *checkStore) *Manifest {
				storeChunks(t, s, v2Rebal, aV1)
				delete(s.objects, "p/"+v2Chunk)
				storeBackup(t, s, backupV2, plainV2(false), compactedAt)
				m := repairable(v2Rebal, compactedAt.Add(time.Hour))
				m.Files[0].Checksum = sha(aV2)
				return m
			},
			accept: true,
			want:   want{unrepaired: []string{"a.txt"}, marked: true, unresolved: []string{"a.txt"}},
		},
		{
			name: "unresolved: not marked",
			build: func(t *testing.T, s *checkStore) *Manifest {
				storeChunks(t, s, v2Rebal, aV2)
				delete(s.objects, "p/"+v2Chunk)
				storeBackup(t, s, backupV2, plainV2(false), compactedAt)
				return repairable(v2Rebal, compactedAt.Add(time.Hour))
			},
		},
		{
			name: "unresolved, accepted: marked with it",
			build: func(t *testing.T, s *checkStore) *Manifest {
				storeChunks(t, s, v2Rebal, aV2)
				delete(s.objects, "p/"+v2Chunk)
				storeBackup(t, s, backupV2, plainV2(false), compactedAt)
				return repairable(v2Rebal, compactedAt.Add(time.Hour))
			},
			accept: true,
			want:   want{marked: true, unresolved: []string{"a.txt"}},
		},
		{
			name: "order unknown: not marked",
			build: func(t *testing.T, s *checkStore) *Manifest {
				storeChunks(t, s, v2Rebal, aV2)
				delete(s.objects, "p/"+v2Chunk)
				return repairable(v2Rebal, compactedAt.Add(time.Hour))
			},
		},
		{
			name: "order unknown, accepted: marked with it",
			build: func(t *testing.T, s *checkStore) *Manifest {
				storeChunks(t, s, v2Rebal, aV2)
				delete(s.objects, "p/"+v2Chunk)
				return repairable(v2Rebal, compactedAt.Add(time.Hour))
			},
			accept: true,
			want:   want{marked: true, unresolved: []string{"a.txt"}},
		},
		{
			name: "vouched by its original chunk: records it, and marked",
			build: func(t *testing.T, s *checkStore) *Manifest {
				storeChunks(t, s, v2Rebal, aV2)
				storeBackup(t, s, backupV2, plainV2(false), compactedAt)
				return repairable(v2Rebal, compactedAt.Add(time.Hour))
			},
			want: want{origins: 1, origin: v2Chunk, marked: true},
		},
		{
			name: "vouched by its checksum: records the chunk that holds the same bytes, and marked",
			build: func(t *testing.T, s *checkStore) *Manifest {
				storeChunks(t, s, v2Rebal, aV2)
				storeBackup(t, s, backupV2, plainV2(false), compactedAt)
				m := repairable(v2Rebal, compactedAt.Add(time.Hour))
				m.Files[0].Checksum = sha(aV2)
				return m
			},
			want: want{origins: 1, origin: v2Chunk, marked: true},
		},
		{
			name: "cleared by its order: marked, and its entry as it was",
			build: func(t *testing.T, s *checkStore) *Manifest {
				m := plainV2(true)
				s.put("p/"+v2Rebal, chunkTar(t, map[string]member{"a.txt": {aV2, v2Time}}), v2Time)
				return m
			},
			want: want{marked: true},
		},
		{
			name: "cleared by its chunk's mark: marked, and its entry as it was",
			build: func(t *testing.T, s *checkStore) *Manifest {
				storeChunks(t, s, v2Rebal, aV1)
				s.meta["p/"+v2Rebal] = map[string]string{RebalanceChunkMetaKey: RebalanceChunkByKey}
				storeBackup(t, s, backupV2, plainV2(false), compactedAt)
				return repairable(v2Rebal, compactedAt.Add(time.Hour))
			},
			want: want{marked: true},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newCheckStore()
			m := tc.build(t, s)
			before := m.Files[0]
			r, err := RepairRebalancedFiles(context.Background(), s, m, "b", "p",
				RebalanceRepairOptions{AcceptUnresolved: tc.accept, Version: "0.52.0", Now: repairedAt})
			require.NoError(t, err)
			assert.Equal(t, tc.want.repaired, r.Repaired, "repaired")
			var unrepaired []string
			for _, f := range r.Unrepaired {
				unrepaired = append(unrepaired, f.Path)
			}
			assert.Equal(t, tc.want.unrepaired, unrepaired, "unrepaired: %+v", r.Unrepaired)
			if tc.want.why != "" {
				require.Len(t, r.Unrepaired, 1)
				assert.Contains(t, r.Unrepaired[0].Why, tc.want.why)
			}
			assert.Equal(t, tc.want.origins, r.Origins, "origins recorded")
			assert.Equal(t, tc.want.marked, r.Marked, "marked")
			assert.Equal(t, tc.want.unresolved, r.Accepted, "accepted")

			a := m.Files[0]
			assert.Equal(t, tc.want.origin, a.RebalancedFrom, "a.txt's origin")
			if len(tc.want.repaired) > 0 {
				assert.Equal(t, v2Chunk, a.S3Key)
				assert.Equal(t, 0, a.ChunkID)
				assert.Equal(t, 0, a.ShardID)
				assert.Equal(t, int64(1536), a.ArchiveOffset)
			} else {
				a.RebalancedFrom = before.RebalancedFrom
				assert.Equal(t, before, a, "a.txt's entry is as it was")
			}
			if !tc.want.marked {
				assert.Nil(t, m.RebalanceCheck, "not marked")
				return
			}
			require.NotNil(t, m.RebalanceCheck, "marked")
			assert.Equal(t, RebalanceCheck{CheckedAt: repairedAt, CargoshipVersion: "0.52.0", Unresolved: tc.want.unresolved},
				*m.RebalanceCheck)
		})
	}
}

// TestRepairRebalancedFiles_KeepsTheOldChunkAndRecountsTheShards: the
// rebalance chunk a repaired entry named stays listed, so prune and delete
// reclaim it, and each shard's statistics count the entries as repaired.
//
// #2659: they count v2's own entries. c.txt and its chunk are v1's, in v1's
// shard 0, so shard 0 counts a.txt and v2's chunk. It counted c.txt and v1's
// chunk too, by their shard ID: 2 files and 2 chunks.
func TestRepairRebalancedFiles_KeepsTheOldChunkAndRecountsTheShards(t *testing.T) {
	s := newCheckStore()
	storeChunks(t, s, v2Rebal, aV1)
	storeV2Chunk(t, s, member{aV2, v2Time})
	storeBackup(t, s, backupV2, plainV2(false), compactedAt)
	m := repairable(v2Rebal, compactedAt.Add(time.Hour))
	chunks := append([]ChunkEntry{}, m.Chunks...)

	_, err := RepairRebalancedFiles(context.Background(), s, m, "b", "p", RebalanceRepairOptions{Version: "0.52.0", Now: repairedAt})
	require.NoError(t, err)
	assert.Equal(t, chunks, m.Chunks, "every chunk stays listed, the rebalance chunk too")
	require.Len(t, m.Shards, 2)
	assert.Equal(t, int64(1), m.Shards[0].FileCount, "a.txt is in shard 0 again")
	assert.Equal(t, 1, m.Shards[0].ChunkCount)
	assert.ElementsMatch(t, []string{v2Chunk}, m.Shards[0].ChunkKeys, "v2's own chunk")
	assert.Equal(t, int64(0), m.Shards[1].FileCount)
	assert.Equal(t, 1, m.Shards[1].ChunkCount, "the rebalance chunk is still in shard 1")
	assert.ElementsMatch(t, []string{v2Rebal}, m.Shards[1].ChunkKeys)
}

// TestRepairRebalancedFiles_ASecondRunChangesNothing: a manifest a repair
// marked isn't checked again, and with the mark gone, the repaired entry no
// longer names a rebalance chunk.
func TestRepairRebalancedFiles_ASecondRunChangesNothing(t *testing.T) {
	s := newCheckStore()
	storeChunks(t, s, v2Rebal, aV1)
	storeV2Chunk(t, s, member{aV2, v2Time})
	storeBackup(t, s, backupV2, plainV2(false), compactedAt)
	m := repairable(v2Rebal, compactedAt.Add(time.Hour))
	opts := RebalanceRepairOptions{Version: "0.52.0", Now: repairedAt}
	r, err := RepairRebalancedFiles(context.Background(), s, m, "b", "p", opts)
	require.NoError(t, err)
	require.Len(t, r.Repaired, 1)
	once, err := m.ToJSON()
	require.NoError(t, err)

	s.gets = nil
	opts.Now = repairedAt.Add(time.Hour)
	r, err = RepairRebalancedFiles(context.Background(), s, m, "b", "p", opts)
	require.NoError(t, err)
	assert.Equal(t, "0.52.0", r.CheckedBy)
	assert.False(t, r.Marked, "already marked: not marked again")
	assert.Empty(t, s.gets)
	twice, err := m.ToJSON()
	require.NoError(t, err)
	assert.JSONEq(t, string(once), string(twice))

	m.RebalanceCheck = nil
	r, err = RepairRebalancedFiles(context.Background(), s, m, "b", "p", opts)
	require.NoError(t, err)
	assert.Zero(t, r.Unrecorded, "the repaired entry names its original chunk")
	assert.False(t, r.Marked)
	assert.Nil(t, m.RebalanceCheck, "nothing to mark")
}
