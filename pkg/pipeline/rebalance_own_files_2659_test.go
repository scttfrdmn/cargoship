package pipeline

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// placed is a file of a version: its path, the shard it is in and its size.
type placed struct {
	path  string
	shard int
	size  int64
}

// syncedVersion is version id of a chain, over shards shards, as the
// pipeline writes it: a chunk 0 in each shard that holds a file, keyed under
// its own upload, and each shard's statistics, which count its files.
func syncedVersion(id, prev string, shards int, files ...placed) *manifest.Manifest {
	m := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: id, PreviousManifestID: prev, Bucket: "b",
		Region: "us-east-1", Prefix: "p", ShardCount: shards}
	for s := range shards {
		m.Shards = append(m.Shards, manifest.ShardEntry{ID: s})
	}
	chunks := map[int]int{}
	for _, f := range files {
		key := fmt.Sprintf("uploads/%s/shard-%d/chunk-0.tar", id, f.shard)
		if _, ok := chunks[f.shard]; !ok {
			chunks[f.shard] = len(m.Chunks)
			m.Chunks = append(m.Chunks, manifest.ChunkEntry{ID: 0, ShardID: f.shard, S3Key: key})
			m.Shards[f.shard].ChunkCount++
			m.Shards[f.shard].ChunkKeys = append(m.Shards[f.shard].ChunkKeys, key)
		}
		c := &m.Chunks[chunks[f.shard]]
		c.FileCount++
		c.FilePaths = append(c.FilePaths, f.path)
		c.UncompressedSize += f.size
		c.CompressedSize += f.size
		m.Shards[f.shard].FileCount++
		m.Shards[f.shard].UncompressedSize += f.size
		m.Shards[f.shard].CompressedSize += f.size
		m.Files = append(m.Files, manifest.FileEntry{Path: f.path, Size: f.size, ShardID: f.shard, S3Key: key, ObjectETag: "e", Mode: new(uint32(0o644))})
		m.TotalBytes += f.size
	}
	m.TotalChunks, m.TotalFiles = len(m.Chunks), int64(len(m.Files))
	return m
}

// TestRebalanceShards_MovesOnlyTheVersionsOwnFiles pins #2659. A version
// dataset prune compacted lists the files of each version it merged, each in
// the shard of the upload that stored it, numbered in that upload's shards
// (#1451). The plan grouped every file by its shard ID: v1's small.dat, in
// v1's shard 0, was taken to be in v2's shard 0 and moved, its bytes written
// again under v2's root and v1's chunk deleted once vacated; v1's far.dat, in
// v1's shard 3, past v2's two, was never counted or moved. A balance counts
// and moves v2's own files only. A version a balance before v0.55.0 balanced
// stores shard statistics that count v1's files with the same shard IDs as
// v2's; the analysis counts v2's own.
func TestRebalanceShards_MovesOnlyTheVersionsOwnFiles(t *testing.T) {
	v1 := syncedVersion("v1", "", 4, placed{"/s/small.dat", 0, 10}, placed{"/s/x.dat", 0, 100},
		placed{"/s/mid.dat", 1, 40}, placed{"/s/far.dat", 3, 500})
	v2 := syncedVersion("v2", "v1", 2, placed{"/s/x.dat", 0, 100}, placed{"/s/y.dat", 0, 100},
		placed{"/s/z.dat", 0, 100})

	for _, tc := range []struct {
		name string
		// stats is what a balance before v0.55.0 stored as the shards'
		// statistics, or nil for the ones the compaction copied from v2.
		stats []manifest.ShardEntry
	}{
		{"as compacted", nil},
		{"as a balance before v0.55.0 counted it", []manifest.ShardEntry{
			{ID: 0, FileCount: 4, UncompressedSize: 310, ChunkCount: 2},
			{ID: 1, FileCount: 1, UncompressedSize: 40, ChunkCount: 1},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := manifest.MergeChain([]*manifest.Manifest{v2, v1})
			require.Len(t, m.Files, 6)
			if tc.stats != nil {
				m.Shards = tc.stats
			}

			result, err := RebalanceShards(context.Background(), m, &RebalanceConfig{ImbalanceThreshold: 1.5, DryRun: true})
			require.NoError(t, err)
			sizes := map[int]int64{}
			for _, s := range result.InitialBalance.ShardStats {
				sizes[s.ShardID] = s.UncompressedSize
			}
			assert.Equal(t, map[int]int64{0: 300, 1: 0}, sizes, "the shards count v2's own files")
			require.NotNil(t, result.Plan)
			require.NotEmpty(t, result.Plan.Moves, "v2's own files are imbalanced")
			for _, mv := range result.Plan.Moves {
				assert.True(t, strings.HasPrefix(mv.File.S3Key, "uploads/v2/"),
					"%s (%d bytes) moved from shard %d to shard %d: it is in v1's chunk %s",
					mv.File.Path, mv.File.Size, mv.SourceShard, mv.TargetShard, mv.File.S3Key)
			}
		})
	}
}

// TestShardBalance_OtherUploadsNote: the analysis names the files of other
// uploads it leaves, and up to five of the uploads that stored them (#2659).
func TestShardBalance_OtherUploadsNote(t *testing.T) {
	for _, tc := range []struct {
		name    string
		files   int
		uploads []string
		want    string
	}{
		{"none", 0, nil, ""},
		{"one file", 1, []string{"v1"}, "1 file of other upload (v1) left where they are: "},
		{"two uploads", 3, []string{"v0", "v1"}, "3 files of other uploads (v0, v1) left where they are: "},
		{"more than five", 7, []string{"a", "b", "c", "d", "e", "f", "g"},
			"7 files of other uploads (a, b, c, d, e and 2 more) left where they are: "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			note := (&ShardBalance{OtherUploadsFiles: tc.files, OtherUploads: tc.uploads}).OtherUploadsNote()
			if tc.want == "" {
				assert.Empty(t, note)
				return
			}
			assert.True(t, strings.HasPrefix(note, tc.want), note)
			assert.Contains(t, note, "a balance counts and moves only this upload's own files")
		})
	}
}
