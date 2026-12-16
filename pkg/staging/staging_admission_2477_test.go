package staging

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"runtime"
	"testing"
	"testing/iotest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// admissionManager2477 is a manager of 5 MiB chunks whose buffer holds
// bufferMB MiB, shut down when t ends. With start, its workers stage what it
// takes; without, what it takes stays queued.
func admissionManager2477(t *testing.T, bufferMB int, start bool) *StagingBufferManager {
	t.Helper()
	config := DefaultStagingConfig()
	config.TargetChunkSizeMB = MinTargetChunkSizeMB
	config.MaxBufferSizeMB = bufferMB
	sbm := newTestBufferManager(t, config)
	t.Cleanup(func() { _ = sbm.Shutdown() })
	if start {
		sbm.Start(context.Background())
	}
	return sbm
}

// request2477 is a request of data for stream. Its callback sends how it
// ended on done, unless done is nil.
func request2477(stream string, data []byte, done chan<- error) *StagingRequest {
	return &StagingRequest{
		StreamID:     stream,
		Reader:       bytes.NewReader(data),
		ExpectedSize: int64(len(data)),
		ContentType:  "binary",
		Callback: func(_ *StagedChunk, err error) {
			if done != nil {
				done <- err
			}
		},
	}
}

// refusedAs2477 says whether err is a StagingError of kind.
func refusedAs2477(err error, kind string) bool {
	var se *StagingError
	return errors.As(err, &se) && se.Type == kind
}

// TestStagingBufferManager_StagesUnderItsBufferHoweverDenseTheHeap pins
// #2477. StageChunk refused every request while its memory monitor's last
// sample, taken every 5 s, read the process's heap as Alloc/Sys over
// MemoryPressureThreshold, which the staging transporter sets to 0.8. That
// ratio is how much of the memory the Go runtime holds is live, not memory
// pressure: a heap of large live buffers, as staging's own parts are, reads
// over 0.8 however much the machine has free. #2449's race test failed on
// it, with both uploads' first parts uploaded directly and none staged. A
// request is refused now only for the bytes the manager holds, against
// MaxBufferSizeMB.
func TestStagingBufferManager_StagesUnderItsBufferHoweverDenseTheHeap(t *testing.T) {
	config := DefaultStagingConfig()
	config.TargetChunkSizeMB = MinTargetChunkSizeMB
	sbm := newTestBufferManager(t, config)
	t.Cleanup(func() { _ = sbm.Shutdown() })

	// A heap of large live buffers. What it reads depends on what the
	// process held before, so the threshold is set under what it reads, as
	// 0.8 is under what a heap of staged parts read on the race lane (0.94).
	live := testParts2429(t, 4, 16<<20)
	sbm.memoryMonitor.updateMemoryUsage()
	config.MemoryPressureThreshold = sbm.memoryMonitor.GetUsage() / 2
	sbm.memoryMonitor.updateMemoryUsage()
	require.True(t, sbm.memoryMonitor.IsUnderPressure(), "the monitor reads the heap as under pressure")
	runtime.KeepAlive(live)

	sbm.Start(context.Background())
	part := testParts2429(t, 1, 512<<10)[0]
	done := make(chan error, 1)
	require.NoError(t, sbm.StageChunk(request2477("part-1", part, done), ChunkBoundary{}),
		"a part far under the manager's 256 MiB is staged")
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(30 * time.Second):
		t.Fatal("the part wasn't staged")
	}
	chunk, err := sbm.GetStagedChunk("part-1")
	require.NoError(t, err)
	assert.True(t, bytes.Equal(part, chunk.Data), "with the part's bytes")
}

// TestStagingBufferManager_RefusesARequestItsBufferCantHold pins #2477's
// admission. The manager holds at most MaxBufferSizeMB of staged bytes: the
// chunks it holds, the bytes a duplicate shares counted once, and the
// requests it has taken and not yet stored. It refuses a request that would
// take it over, as buffer_full, and stages it once enough is released.
// Before, nothing bounded the bytes it held: MaxBufferSizeMB sized only its
// pool of idle buffers.
func TestStagingBufferManager_RefusesARequestItsBufferCantHold(t *testing.T) {
	const part = 512 << 10 // a buffer of 1 MiB holds two

	t.Run("the chunks it holds", func(t *testing.T) {
		sbm := admissionManager2477(t, 2, true)
		parts := testParts2429(t, 5, part)
		for i, p := range parts[:4] { // 2 MiB isn't over 2 MiB
			stage2025(t, sbm, fmt.Sprint("part-", i), p)
		}
		err := sbm.StageChunk(request2477("part-4", parts[4], nil), ChunkBoundary{})
		require.True(t, refusedAs2477(err, "buffer_full"), "2 MiB held and 512 KiB more are over 2 MiB: %v", err)
		assert.ErrorContains(t, err, "at most 2 MiB")

		sbm.ReleaseStagedChunk("part-0")
		stage2025(t, sbm, "part-4", parts[4])
		assert.Equal(t, 4, sbm.GetActiveCount())
	})

	t.Run("the requests it has taken and not stored", func(t *testing.T) {
		sbm := admissionManager2477(t, 1, false)
		parts := testParts2429(t, 3, part)
		for i, p := range parts[:2] {
			require.NoError(t, sbm.StageChunk(request2477(fmt.Sprint("part-", i), p, nil), ChunkBoundary{}))
		}
		err := sbm.StageChunk(request2477("part-2", parts[2], nil), ChunkBoundary{})
		assert.True(t, refusedAs2477(err, "buffer_full"), "1 MiB queued and 512 KiB more are over 1 MiB: %v", err)
	})

	t.Run("a duplicate's bytes once", func(t *testing.T) {
		sbm := admissionManager2477(t, 1, true)
		parts := testParts2429(t, 3, part)
		stage2025(t, sbm, "a", parts[0])
		dup := stage2025(t, sbm, "b", parts[0])
		require.True(t, dup.IsDuplicate, "b's bytes are a's")
		stage2025(t, sbm, "c", parts[1]) // a's bytes, which b shares, and c's are 1 MiB
		err := sbm.StageChunk(request2477("d", parts[2], nil), ChunkBoundary{})
		assert.True(t, refusedAs2477(err, "buffer_full"), "1 MiB held and 512 KiB more are over 1 MiB: %v", err)
	})

	t.Run("a request that fails gives its bytes back", func(t *testing.T) {
		sbm := admissionManager2477(t, 1, true)
		boom := errors.New("boom")
		done := make(chan error, 1)
		require.NoError(t, sbm.StageChunk(&StagingRequest{
			StreamID:     "failed",
			Reader:       iotest.ErrReader(boom),
			ExpectedSize: 1 << 20,
			Callback:     func(_ *StagedChunk, err error) { done <- err },
		}, ChunkBoundary{}))
		select {
		case err := <-done:
			require.ErrorIs(t, err, boom)
		case <-time.After(30 * time.Second):
			t.Fatal("the request never ended")
		}
		stage2025(t, sbm, "whole", testParts2429(t, 1, 1<<20)[0])
	})

	t.Run("a negative size", func(t *testing.T) {
		sbm := admissionManager2477(t, 1, false)
		err := sbm.StageChunk(&StagingRequest{StreamID: "negative", Reader: bytes.NewReader(nil), ExpectedSize: -1}, ChunkBoundary{})
		assert.True(t, refusedAs2477(err, "invalid_request"), "a worker's make([]byte, -1) panicked: %v", err)
	})
}
