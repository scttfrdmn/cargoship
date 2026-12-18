package staging

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// startedTestManager is a started staging buffer manager on the default
// config, shut down when t ends.
func startedTestManager(t *testing.T) *StagingBufferManager {
	t.Helper()
	sbm := newTestBufferManager(t, DefaultStagingConfig())
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	sbm.Start(ctx)
	t.Cleanup(func() { _ = sbm.Shutdown() })
	return sbm
}

// TestStagingBufferManager_ASimilarChunkHoldsItsOwnBytes pins #2449's first
// item. A chunk the deduplicator found similar to another, once that one's
// delta chain was full, was staged as ActionSimilarityReplace with no Data
// and the similar chunk's Hash: its stream referenced a chunk with other
// bytes, and nothing held its own. It is stored as a plain chunk is.
func TestStagingBufferManager_ASimilarChunkHoldsItsOwnBytes(t *testing.T) {
	sbm := startedTestManager(t)
	// #2494: of chunks as similar, which is found most similar is now the
	// shingle sketches' estimate's to say, so a's chain filling first, as
	// b to f were each found most similar to a, isn't assured. With no
	// delta chain, each chain is full.
	sbm.deduplicator.config.MaxDeltaChainLength = 0
	a := testParts2429(t, 1, 64<<10)[0]
	streams := map[string][]byte{"a": a}
	stage2025(t, sbm, "a", a)
	similar := 0
	for i := range 8 {
		stream := fmt.Sprintf("%c", 'b'+i)
		data := bytes.Clone(a)
		_, err := rand.Read(data[:len(data)/20])
		require.NoError(t, err)
		streams[stream] = data
		c := stage2025(t, sbm, stream, data)
		if c.SimilarityScore >= sbm.deduplicator.config.SimilarityThreshold && c.DeltaParent == "" {
			similar++
			assert.Equal(t, ActionStore, c.DeduplicationAction, "%s is stored as a plain chunk is", stream)
			assert.False(t, c.IsDuplicate)
			assert.Zero(t, c.BytesSaved, "%s saves nothing", stream)
		}
	}
	require.Equal(t, 8, similar, "the deduplicator finds each chunk similar to a, whose delta chain is full")
	for stream, want := range streams {
		got, err := sbm.GetStagedChunk(stream)
		require.NoError(t, err)
		assert.True(t, bytes.Equal(want, got.Data), "%s holds its own bytes", stream)
		sum := sha256.Sum256(want)
		assert.Equal(t, hex.EncodeToString(sum[:]), got.Hash, "%s is named by its own bytes", stream)
	}
}

// TestStagingBufferManager_AReleaseBeforeTheStoreLeavesADuplicateItsBytes
// pins #2449's second item. A worker decided a request was a duplicate of
// bytes a chunk held, returned its buffer to the pool, and only then stored
// the chunk, in another critical section. A release of that chunk in between
// left the stream a duplicate, with no Data, of bytes nothing held: the
// #2429 review's I1(b) again. The store decides it again, and the buffer is
// returned only once it is stored. The chunk holding the bytes may be the
// stream's own, staged again, or another stream's (#2461's review).
func TestStagingBufferManager_AReleaseBeforeTheStoreLeavesADuplicateItsBytes(t *testing.T) {
	for _, holder := range []string{"s", "h"} {
		t.Run("holder "+holder, func(t *testing.T) {
			sbm := startedTestManager(t)
			parts := testParts2429(t, 2, 64<<10)
			x, y := parts[0], parts[1]
			stage2025(t, sbm, holder, x)
			released := false
			sbm.beforeStore = func() {
				if !released {
					released = true
					sbm.ReleaseStagedChunk(holder) // as CleanupExpired, or the caller done with it, may
				}
			}
			stage2025(t, sbm, "s", x)
			require.True(t, released)
			stage2025(t, sbm, "u", y) // which a buffer returned to the pool would be read into

			got, err := sbm.GetStagedChunk("s")
			require.NoError(t, err)
			assert.True(t, bytes.Equal(x, got.Data), "s holds its bytes, which no other chunk does")
			assert.False(t, got.IsDuplicate)
			assert.Zero(t, sbm.GetDuplicateReferenceCount(got.Hash), "it references no chunk")
			u, err := sbm.GetStagedChunk("u")
			require.NoError(t, err)
			assert.True(t, bytes.Equal(y, u.Data))
			if holder != "s" {
				_, err := sbm.GetStagedChunk(holder)
				assert.Error(t, err, "%s is released", holder)
			}
		})
	}
}

// TestStagingBufferManager_AKeptChunkIsStagedAgainNow pins #2449's fifth
// item. The same bytes staged again for a stream keep the chunk that holds
// them (the #2429 review, I1), with its first StagedAt, so CleanupExpired
// dropped it ten minutes after its first staging, however recently it was
// staged again. It is staged as of the re-stage.
func TestStagingBufferManager_AKeptChunkIsStagedAgainNow(t *testing.T) {
	sbm := startedTestManager(t)
	x := testParts2429(t, 1, 64<<10)[0]
	first := stage2025(t, sbm, "s", x)
	sbm.mu.Lock()
	first.StagedAt = time.Now().Add(-11 * time.Minute) // staged eleven minutes ago
	sbm.mu.Unlock()

	again := stage2025(t, sbm, "s", x)
	assert.WithinDuration(t, time.Now(), again.StagedAt, time.Minute, "staged as of the re-stage")
	sbm.CleanupExpired()
	got, err := sbm.GetStagedChunk("s")
	require.NoError(t, err, "a chunk staged again just now hasn't expired")
	assert.True(t, bytes.Equal(x, got.Data))
}
