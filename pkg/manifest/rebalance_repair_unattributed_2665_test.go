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

// TestRepairRebalancedFiles_RefusesAnEntryWhoseUploadItCantTell pins the
// review of #2665, round 2, finding 1. A repair recounts each shard from the
// manifest's own entries (RecomputeShardStats), and an entry whose key names
// no upload under the manifest's prefix is no one's it can tell, so it
// stored shard 1 with no file and no chunk of d.txt's, which d.txt's chunk
// is in. It refuses such a manifest, as a balance does, before it reads
// anything, when it has a moved file to check.
func TestRepairRebalancedFiles_RefusesAnEntryWhoseUploadItCantTell(t *testing.T) {
	s := newCheckStore()
	storeChunks(t, s, v2Rebal, aV1)
	storeV2Chunk(t, s, member{aV2, v2Time})
	storeBackup(t, s, backupV2, plainV2(false), compactedAt)
	s.put("p/"+legacyD, chunkTar(t, map[string]member{"d.txt": {"d\n", v2Time}}), v2Time)
	m := withUnattributedD(repairable(v2Rebal, compactedAt.Add(time.Hour)))
	before, err := m.ToJSON()
	require.NoError(t, err)

	r, err := RepairRebalancedFiles(context.Background(), s, m, "b", "p", RebalanceRepairOptions{Version: "0.55.0", Now: repairedAt})

	after, jerr := m.ToJSON()
	require.NoError(t, jerr)
	t.Logf("result %+v; shard 1 now %+v", r, m.Shards[1])
	require.ErrorIs(t, err, ErrRepairRefused)
	assert.Contains(t, err.Error(), "2 entries of the manifest name objects whose keys name no upload under its prefix "+
		"(uploads/<id>/): "+legacyD+".") // d.txt's file and chunk entries
	assert.Contains(t, err.Error(), "nothing was read or written")
	assert.Empty(t, s.gets, "nothing is read")
	assert.Empty(t, s.heads, "nothing is read")
	assert.JSONEq(t, string(before), string(after), "the manifest is as it was")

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
