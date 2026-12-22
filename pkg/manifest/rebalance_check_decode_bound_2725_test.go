package manifest

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestCheckRebalancedFiles_AChunkDecodingToMoreThanItsEntryRecordsFails pins
// #2725 at the rebalance check. To vouch for a file an old balance moved, the
// check reads the chunk it came from, its members decoded until the file is
// found, and nothing bounded that decode as restore's is (#2701): a chunk
// of 128 KiB of zstd RLE blocks ahead of the file decoded to 4 GiB, and the
// check vouched for the file. The decode is bounded now as restore's is, so
// the check fails, saying why, and vouches for nothing. A chunk whose entry
// records no writer, as none before v0.55.0 does, isn't bounded, as before.
func TestCheckRebalancedFiles_AChunkDecodingToMoreThanItsEntryRecordsFails(t *testing.T) {
	const original = "uploads/v2/shard-0/chunk-0.tar.zst"
	for _, tc := range []struct {
		name, by string
		junk     int64
		fails    bool
	}{
		{"its entry records its writer, 4 GiB of RLE blocks", by2701, 4 << 30, true},
		{"its entry records its writer, and the chunk is within its bound", by2701, 0, false},
		{"its entry records no writer", "", 32 << 20, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newCheckStore()
			storeChunks(t, s, v2Rebal, aV2)
			delete(s.objects, "p/"+v2Chunk)
			s.put("p/"+original, junkThenFile2725(t, tc.junk, "a.txt", aV2, v2Time), v2Time)
			storeBackup(t, s, backupV2, plainV2(false), compactedAt)
			m := compacted(v2Rebal, compactedAt.Add(time.Hour))
			m.Chunks[1] = ChunkEntry{ID: 0, ShardID: 0, S3Key: original, FileCount: 1, FilePaths: []string{"a.txt"},
				UncompressedSize: int64(len(aV2)), WrittenBy: tc.by}

			start := time.Now()
			r, err := CheckRebalancedFiles(context.Background(), s, m, "b", "p")
			t.Logf("the check took %v", time.Since(start))
			require.True(t, slices.Contains(s.gets, "p/"+original), "the check read %s: %v", original, s.gets)
			if !tc.fails {
				require.NoError(t, err)
				assert.Equal(t, 1, r.ByContent, "the original chunk vouches for a.txt")
				return
			}
			require.Error(t, err)
			assert.Nil(t, r)
			assert.True(t, errors.Is(err, ErrChunkDecodeBound), "%v", err)
			assert.Contains(t, err.Error(), "couldn't read chunk s3://b/p/"+original)
			assert.Contains(t, err.Error(), "the most its entry allows for 1 file(s)")
			assert.Contains(t, err.Error(), "(#2701)")
		})
	}
}

// junkThenFile2725 is a .tar.zst chunk of a member junk.bin of junk zero
// bytes, its bytes zstd RLE blocks (rleZeros2701), then a member name of
// body, modified at mtime.
func junkThenFile2725(t *testing.T, junk int64, name, body string, mtime time.Time) []byte {
	t.Helper()
	var head bytes.Buffer
	require.NoError(t, tar.NewWriter(&head).WriteHeader(&tar.Header{Name: "junk.bin", Mode: 0o644, Size: junk,
		Typeflag: tar.TypeReg, Format: tar.FormatUSTAR}))
	var tail bytes.Buffer
	tw := tar.NewWriter(&tail)
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(body)), ModTime: mtime,
		Typeflag: tar.TypeReg}))
	_, err := tw.Write([]byte(body))
	require.NoError(t, err)
	require.NoError(t, tw.Close())
	if junk == 0 {
		return zstdOf2701(t, slices.Concat(head.Bytes(), tail.Bytes()))
	}
	return slices.Concat(zstdOf2701(t, head.Bytes()), rleZeros2701(junk), zstdOf2701(t, tail.Bytes()))
}

// TestCheckRebalancedFiles_ACandidateChunkPastItsBoundFailsAsACorruptOneDoes
// pins the #2746 review's reading of the bound at the check: a candidate
// chunk that decodes past what its entry records fails the check closed,
// through readMembers's one branch for a chunk it can't read (a GET, decode
// or tar error), as a chunk that isn't zstd or isn't a tar always has. It
// isn't a new kind of failure, and the check gives no verdict for any of
// them: verify --deep, balance, dataset prune and delete stop on it.
func TestCheckRebalancedFiles_ACandidateChunkPastItsBoundFailsAsACorruptOneDoes(t *testing.T) {
	const original = "uploads/v2/shard-0/chunk-0.tar.zst"
	for _, tc := range []struct {
		name  string
		chunk func(t *testing.T) []byte
		bound bool
	}{
		{"past its bound", func(t *testing.T) []byte { return junkThenFile2725(t, 4<<30, "a.txt", aV2, v2Time) }, true},
		{"not zstd", func(*testing.T) []byte { return []byte("cargoship-test 2746: these bytes are no zstd frame") }, false},
		{"zstd, not a tar", func(t *testing.T) []byte {
			return zstdOf2701(t, bytes.Repeat([]byte("cargoship-test 2746 not a tar header "), 32))
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newCheckStore()
			storeChunks(t, s, v2Rebal, aV2)
			delete(s.objects, "p/"+v2Chunk)
			s.put("p/"+original, tc.chunk(t), v2Time)
			storeBackup(t, s, backupV2, plainV2(false), compactedAt)
			m := compacted(v2Rebal, compactedAt.Add(time.Hour))
			m.Chunks[1] = ChunkEntry{ID: 0, ShardID: 0, S3Key: original, FileCount: 1, FilePaths: []string{"a.txt"},
				UncompressedSize: int64(len(aV2)), WrittenBy: by2701}

			start := time.Now()
			r, err := CheckRebalancedFiles(context.Background(), s, m, "b", "p")
			t.Logf("the check took %v: %v", time.Since(start), err)
			require.Error(t, err, "a candidate chunk the check can't read gave a verdict: %+v", r)
			assert.Nil(t, r, "a check that fails gives no verdict")
			assert.True(t, strings.HasPrefix(err.Error(), "couldn't read chunk s3://b/p/"+original+" (#1940): "), "%v", err)
			assert.Equal(t, tc.bound, errors.Is(err, ErrChunkDecodeBound), "%v", err)
			assert.Less(t, time.Since(start), 30*time.Second, "the chunk was decoded to its end")
		})
	}
}
