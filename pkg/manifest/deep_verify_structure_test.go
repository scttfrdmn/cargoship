package manifest

import (
	"bytes"
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestVerifyChunks_FramesWithoutChecksums pins #1334: a framed chunk whose
// frames record no checksum was reported OK after verifyChunk checked only the
// frame tiling and the zstd frame magic. It compared no digest, so the chunk
// is now ChunkVerifyStructureOnly, never OK. That status doesn't fail the
// chunk phase, so the overall verdict is unchanged: it rests on the files,
// which VerifyFiles still reports unverifiable unless they have their own
// checksums.
func TestVerifyChunks_FramesWithoutChecksums(t *testing.T) {
	files := []framedFile{
		{"d/1", bytes.Repeat([]byte("1"), 20000)},
		{"d/2", bytes.Repeat([]byte("2"), 20000)},
	}
	key := "backups/uploads/20260909-frame/shard-0/chunk-0.tar.zst"
	chunkBytes, frames, offsets := buildStdlibFramedChunk(t, files, 16*1024)
	require.Greater(t, len(frames), 1)
	dl := &rangeDownloader{object: chunkBytes, honorRange: true}

	build := func(modify func(m *Manifest)) *Manifest {
		fs := append([]FrameEntry(nil), frames...)
		m := framedManifest(key, files, fs, offsets)
		m.ChecksumAlgorithm = ChecksumAlgorithmSHA256
		modify(m)
		return m
	}
	strip := func(m *Manifest) {
		for i := range m.Chunks[0].Frames {
			m.Chunks[0].Frames[i].Checksum = ""
		}
	}
	verify := func(m *Manifest) (*DeepVerifyResult, *FilesVerifyResult) {
		dv := NewDeepVerifier(m, dl).SetBucket("test-bucket")
		chunks, err := dv.VerifyChunks(context.Background())
		require.NoError(t, err)
		fileRes, err := dv.VerifyFiles(context.Background())
		require.NoError(t, err)
		return chunks, fileRes
	}

	t.Run("no frame checksums", func(t *testing.T) {
		res, fileRes := verify(build(strip))
		require.Len(t, res.Chunks, 1)
		assert.Equal(t, ChunkVerifyStructureOnly, res.Chunks[0].Status)
		assert.Equal(t, "structure checked, no checksum to compare", res.Chunks[0].Detail)
		assert.Zero(t, res.OK)
		assert.Equal(t, 1, res.StructureOnly)
		assert.True(t, res.Passed(), "the chunk phase doesn't fail, as before")
		assert.False(t, fileRes.Passed(), "files with no checksum of their own still can't be proven")
	})

	t.Run("no frame checksums, files checksummed", func(t *testing.T) {
		res, fileRes := verify(build(func(m *Manifest) {
			strip(m)
			for i := range m.Files {
				m.Files[i].Checksum = sha256hexIndep(files[i].content)
			}
		}))
		assert.Equal(t, ChunkVerifyStructureOnly, res.Chunks[0].Status)
		assert.True(t, res.Passed())
		assert.True(t, fileRes.Passed(), "each file is proven by its own checksum, as before")
	})

	t.Run("a frame without a checksum", func(t *testing.T) {
		res, _ := verify(build(func(m *Manifest) { m.Chunks[0].Frames[1].Checksum = "" }))
		assert.Equal(t, ChunkVerifyStructureOnly, res.Chunks[0].Status)
		assert.Equal(t, fmt.Sprintf("structure checked; 1 of %d frames have no checksum to compare", len(frames)), res.Chunks[0].Detail)
	})

	t.Run("every frame checksummed", func(t *testing.T) {
		res, _ := verify(build(func(*Manifest) {}))
		assert.Equal(t, ChunkVerifyOK, res.Chunks[0].Status)
		assert.Equal(t, 1, res.OK)
		assert.Zero(t, res.StructureOnly)
	})

	t.Run("a whole-object checksum proves checksum-less frames", func(t *testing.T) {
		res, _ := verify(build(func(m *Manifest) {
			strip(m)
			m.Chunks[0].Checksum = sha256hexIndep(chunkBytes)
		}))
		assert.Equal(t, ChunkVerifyOK, res.Chunks[0].Status)
	})

	t.Run("a broken structure is still a mismatch", func(t *testing.T) {
		res, _ := verify(build(func(m *Manifest) {
			strip(m)
			m.Chunks[0].Frames[0].CompressedOffset = 7
		}))
		assert.Equal(t, ChunkVerifyMismatch, res.Chunks[0].Status)
		assert.False(t, res.Passed())
	})
}
