package staging

import (
	"bytes"
	"context"
	"crypto/rand"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// pooledTestManager is a started staging buffer manager whose pool keeps
// the buffers of parts of size bytes, so a buffer recycled while a chunk
// still has it is handed to the next request, and read into. It is shut
// down when t ends.
func pooledTestManager(t *testing.T, size int) *StagingBufferManager {
	t.Helper()
	sbm := newTestBufferManager(t, DefaultStagingConfig())
	sbm.bufferPool = &BufferPool{maxBuffers: 8, bufferSize: size}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	sbm.Start(ctx)
	t.Cleanup(func() { _ = sbm.Shutdown() })
	return sbm
}

// TestStagingBufferManager_ADuplicateKeepsTheBytesItShares pins #2449's
// third item. A duplicate held no bytes, and nothing pinned the bytes of the
// chunk it referenced. Once that chunk was released, expired or staged
// over, the duplicate's stream had its bytes nowhere, and a released
// chunk's buffer went back to the pool, for the next request to be read
// into. A duplicate now shares the buffer of the chunk that holds its bytes,
// and the manager doesn't recycle a buffer that chunks share.
func TestStagingBufferManager_ADuplicateKeepsTheBytesItShares(t *testing.T) {
	const size = 64 << 10
	for _, tc := range []struct {
		name string
		drop func(t *testing.T, sbm *StagingBufferManager, other []byte)
		// fetched: a caller that fetched a's chunk may still read it, as it
		// may a chunk its stream is staged again over (the #2429 review, I1).
		fetched bool
	}{
		{name: "its holder released", drop: func(_ *testing.T, sbm *StagingBufferManager, _ []byte) {
			sbm.ReleaseStagedChunk("a")
		}},
		{name: "its holder expired", drop: func(_ *testing.T, sbm *StagingBufferManager, _ []byte) {
			sbm.mu.Lock()
			sbm.activeBuffers["a"].StagedAt = time.Now().Add(-11 * time.Minute)
			sbm.mu.Unlock()
			sbm.CleanupExpired()
		}},
		{name: "its holder's stream staged again", fetched: true, drop: func(t *testing.T, sbm *StagingBufferManager, other []byte) {
			stage2025(t, sbm, "a", other)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sbm := pooledTestManager(t, size)
			parts := testParts2429(t, 4, size)
			x, y, z, w := parts[0], parts[1], parts[2], parts[3]
			stage2025(t, sbm, "a", x)
			fetched, err := sbm.GetStagedChunk("a")
			require.NoError(t, err)
			dup := stage2025(t, sbm, "b", x)
			require.True(t, dup.IsDuplicate, "b duplicates the bytes a's chunk holds")
			assert.Equal(t, 1, sbm.GetDuplicateReferenceCount(dup.Hash))

			tc.drop(t, sbm, z)
			stage2025(t, sbm, "c", y) // read into the buffer the pool hands out

			got, err := sbm.GetStagedChunk("b")
			require.NoError(t, err)
			assert.True(t, bytes.Equal(x, got.Data), "b has the bytes it duplicates")
			c, err := sbm.GetStagedChunk("c")
			require.NoError(t, err)
			assert.True(t, bytes.Equal(y, c.Data))

			sbm.ReleaseStagedChunk("b")
			assert.Zero(t, sbm.GetDuplicateReferenceCount(dup.Hash))
			stage2025(t, sbm, "d", w)
			if tc.fetched {
				assert.True(t, bytes.Equal(x, fetched.Data), "the chunk a caller fetched keeps its bytes once b is released")
			}
		})
	}
}

// TestStagingBufferManager_SavesOnlyTheBytesADuplicateShares pins a
// follow-up from #2461's review. GetDeduplicationStats counted a duplicate
// stored with bytes of its own as saving them. Its deduplication ratio also
// counted a chunk found similar to another, which the manager stores whole.
// Only a duplicate that shares another chunk's bytes saves any.
func TestStagingBufferManager_SavesOnlyTheBytesADuplicateShares(t *testing.T) {
	sbm := startedTestManager(t)
	x := testParts2429(t, 1, 64<<10)[0]
	stage2025(t, sbm, "a", x)
	similar := bytes.Clone(x)
	_, err := rand.Read(similar[:len(similar)/20])
	require.NoError(t, err)
	stage2025(t, sbm, "b", similar)
	sbm.ReleaseStagedChunk("a")
	own := stage2025(t, sbm, "c", x) // bytes the deduplicator has seen, which no chunk holds
	require.False(t, own.IsDuplicate, "c holds x itself")

	stats := sbm.GetDeduplicationStats()
	require.Positive(t, stats.SimilarChunksFound, "b is found similar to a")
	require.Positive(t, stats.DuplicateChunksFound, "c is found a duplicate of a")
	assert.Zero(t, stats.BytesSaved, "no chunk shares another's bytes")
	assert.Zero(t, stats.DeduplicationRatio)

	stage2025(t, sbm, "d", x) // shares c's
	stats = sbm.GetDeduplicationStats()
	assert.Equal(t, int64(len(x)), stats.BytesSaved, "d shares c's bytes")
	assert.InDelta(t, 1/float64(stats.TotalChunksProcessed), stats.DeduplicationRatio, 1e-9)
}
