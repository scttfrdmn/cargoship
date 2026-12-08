package manifest

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// sharedRestore restores targets from objects through a store that honors
// Range or not, with workers groups in flight, and returns the call's stats,
// its shared chunks and the store.
func sharedRestore(t *testing.T, m *Manifest, objects map[string][]byte, targets []string, honor bool, workers int,
	fail func(string, int) error) (*RestoreStats, *wholeChunks, *rangeStore) {
	t.Helper()
	store := newRangeStore(objects, honor)
	store.fail = fail
	se := NewSelectiveExtractor(m, store, 0).SetBucket("test-bucket").SetConcurrency(workers)
	var w *wholeChunks
	se.sawWholeChunks = func(x *wholeChunks) { w = x }
	stats, err := se.BatchRestore(context.Background(), targets, t.TempDir())
	require.NoError(t, err)
	require.NotNil(t, w, "the call's shared chunks")
	return stats, w, store
}

// TestBatchRestore_ASharedChunkIsHeldOnlyWhileItsFramesAreRestored pins the
// bound #1621's sharing keeps (#2008): a restore's memory is bounded by the
// work in flight, not by the number of chunks. A chunk an endpoint returned
// whole is held while its frames are restored, and let go after the last.
// The groups start in chunk order whatever order the files were asked for
// in, so with W groups in flight at most W+1 chunks are held at once, and
// none after.
func TestBatchRestore_ASharedChunkIsHeldOnlyWhileItsFramesAreRestored(t *testing.T) {
	m, objects, targets := framedChunks(t, 24, 12, 4<<10)
	frames, _ := framesHoldingFiles(m)
	require.GreaterOrEqual(t, frames, int64(3*len(objects)), "each chunk must have several frames")
	// Asked for out of chunk order, as a --file list can be.
	rand.New(rand.NewSource(1621)).Shuffle(len(targets), func(i, j int) { targets[i], targets[j] = targets[j], targets[i] })

	for _, workers := range []int{2, 5} {
		t.Run(fmt.Sprintf("%d in flight", workers), func(t *testing.T) {
			stats, w, store := sharedRestore(t, m, objects, targets, false, workers, nil)
			require.Zero(t, stats.Failed, "%v", stats.Errors)
			require.Equal(t, int64(len(targets)), stats.Restored)
			for key := range objects {
				assert.Equal(t, 1, store.gets[key], "%s is sent once", key)
			}
			assert.Positive(t, w.peak, "the chunks were shared")
			assert.LessOrEqual(t, w.peak, workers+1, "%d chunks were held at once of %d, with %d groups in flight",
				w.peak, len(objects), workers)
			assert.Zero(t, w.held, "chunks were left held")
			assert.Empty(t, w.chunks, "chunks were left counted")
		})
	}

	t.Run("an endpoint that honors Range", func(t *testing.T) {
		stats, w, store := sharedRestore(t, m, objects, targets, true, 5, nil)
		require.Zero(t, stats.Failed, "%v", stats.Errors)
		assert.Equal(t, frames, store.totalGets(), "each frame is sent once")
		assert.Zero(t, w.peak, "nothing is held for an endpoint that honors Range")
	})
}

// TestBatchRestore_ASharedChunksFramesAreEachChecked: each frame cut from a
// chunk another group was answered with is still checked against its own
// checksum (#1429), so a tampered frame fails its files alone.
func TestBatchRestore_ASharedChunksFramesAreEachChecked(t *testing.T) {
	m, objects, targets := framedChunks(t, 1, 40, 4<<10)
	c := m.Chunks[0]
	require.GreaterOrEqual(t, len(c.Frames), 3)
	fr := c.Frames[1]
	tampered := append([]byte(nil), objects[c.S3Key]...)
	tampered[fr.CompressedOffset+fr.CompressedSize/2] ^= 0x01
	objects[c.S3Key] = tampered

	var inFrame int64
	for _, f := range m.Files {
		if findFrame(c.Frames, f.ArchiveOffset, f.Size) == &c.Frames[1] {
			inFrame++
		}
	}
	require.Positive(t, inFrame)

	stats, _, store := sharedRestore(t, m, objects, targets, false, 4, nil)
	assert.Equal(t, 1, store.gets[c.S3Key], "the chunk is sent once")
	assert.Equal(t, inFrame, stats.Failed, "only the tampered frame's files fail: %v", stats.Errors)
	assert.Equal(t, int64(len(targets))-inFrame, stats.Restored)
	assert.True(t, hasReason(stats, "frame checksum mismatch"), "reasons %v", stats.Errors)
}

// TestBatchRestore_AFailedFirstAnswerLetsTheOthersAsk: the groups that waited
// for a chunk's first answer send their own GET when it failed, rather than
// failing with it or waiting for good.
func TestBatchRestore_AFailedFirstAnswerLetsTheOthersAsk(t *testing.T) {
	m, objects, targets := framedChunks(t, 2, 40, 4<<10)
	failFirst := func(_ string, n int) error {
		if n == 1 {
			return errors.New("cargoship-test 1621: the first GET of a chunk fails")
		}
		return nil
	}
	stats, w, store := sharedRestore(t, m, objects, targets, false, 4, failFirst)
	assert.Positive(t, stats.Failed, "the first group's files fail with its GET")
	assert.Equal(t, int64(len(targets)), stats.Restored+stats.Failed)
	assert.Less(t, stats.Failed, int64(len(targets))/2, "the other groups restore: %v", stats.Errors)
	for key := range objects {
		assert.Equal(t, 2, store.gets[key], "%s: the failed GET, then one whole answer the rest share", key)
	}
	assert.Zero(t, w.held)
}
