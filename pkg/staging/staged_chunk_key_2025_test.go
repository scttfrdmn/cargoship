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

// stage2025 stages data for stream on sbm and returns the chunk its
// callback was given, once a worker has staged it.
func stage2025(t *testing.T, sbm *StagingBufferManager, stream string, data []byte) *StagedChunk {
	t.Helper()
	type result struct {
		chunk *StagedChunk
		err   error
	}
	done := make(chan result, 1)
	require.NoError(t, sbm.StageChunk(&StagingRequest{
		StreamID:     stream,
		Reader:       bytes.NewReader(data),
		ExpectedSize: int64(len(data)),
		ContentType:  "binary",
		Callback:     func(c *StagedChunk, err error) { done <- result{c, err} },
	}, ChunkBoundary{}))
	select {
	case r := <-done:
		require.NoError(t, r.err)
		require.NotNil(t, r.chunk)
		return r.chunk
	case <-time.After(10 * time.Second):
		t.Fatalf("%s wasn't staged", stream)
		return nil
	}
}

// TestStagingBufferManager_FetchesAStagedChunkByItsStream pins #2025's
// second half. A worker stored a staged chunk under its own ID,
// "stream-worker-nanos", which no caller knows before it is staged, and
// GetStagedChunk and ReleaseStagedChunk look one up by the request's
// StreamID, so a staged chunk could never be fetched or released: it stayed
// staged, its buffer with it, until CleanupExpired dropped it ten minutes
// on. A chunk is now kept under its request's StreamID, and released by it.
// A stream staged again replaces its chunk rather than leave it behind. Each
// holds its bytes: a stream released and staged again with the same ones is
// no duplicate of the chunk it released, which the deduplicator remembers
// (the #2429 review, I1).
func TestStagingBufferManager_FetchesAStagedChunkByItsStream(t *testing.T) {
	sbm := newTestBufferManager(t, DefaultStagingConfig())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sbm.Start(ctx)
	t.Cleanup(func() { _ = sbm.Shutdown() })

	const stream = "archives/a.tar.zst-part-1"
	data := bytes.Repeat([]byte{7}, 64<<10)
	staged := stage2025(t, sbm, stream, data)
	assert.NotEqual(t, stream, staged.ID, "the chunk's own ID isn't its stream's")

	got, err := sbm.GetStagedChunk(stream)
	require.NoError(t, err, "fetched by the stream it was staged for")
	assert.Same(t, staged, got)
	assert.Equal(t, data, got.Data)
	assert.Equal(t, 1, sbm.GetActiveCount())

	sbm.ReleaseStagedChunk(stream)
	assert.Equal(t, 0, sbm.GetActiveCount(), "released by its stream, so the manager holds it no longer")
	_, err = sbm.GetStagedChunk(stream)
	assert.Error(t, err)

	restaged := stage2025(t, sbm, stream, data)
	assert.Equal(t, data, restaged.Data, "staged again with the bytes it released, it holds them")
	assert.False(t, restaged.IsDuplicate)
	nines := bytes.Repeat([]byte{9}, 64<<10)
	again := stage2025(t, sbm, stream, nines)
	assert.Equal(t, 1, sbm.GetActiveCount(), "a stream staged again keeps one chunk")
	got, err = sbm.GetStagedChunk(stream)
	require.NoError(t, err)
	assert.Same(t, again, got, "the last stored")
	assert.Equal(t, nines, got.Data)
	sbm.ReleaseStagedChunk(stream)
	assert.Equal(t, 0, sbm.GetActiveCount())
}

// testParts2429 is n parts of size random bytes, each its own.
func testParts2429(t *testing.T, n, size int) [][]byte {
	t.Helper()
	parts := make([][]byte, n)
	for i := range parts {
		parts[i] = make([]byte, size)
		_, err := rand.Read(parts[i])
		require.NoError(t, err)
	}
	return parts
}

// TestStagingBufferManager_ARestageLeavesAFetchedChunksBytes (the #2429
// review, I1, a): a stream staged again dropped the chunk it replaced and
// returned that chunk's buffer to the pool, which handed it to the next
// request, whose bytes were read into it. A caller that had fetched the
// chunk, and was still uploading from its Data, read another stream's
// bytes, and nothing said so. Only a release the caller asks for recycles a
// buffer now.
func TestStagingBufferManager_ARestageLeavesAFetchedChunksBytes(t *testing.T) {
	config := DefaultStagingConfig()
	config.TargetChunkSizeMB = 5 // the pool keeps a buffer of a 5 MiB part
	sbm := newTestBufferManager(t, config)
	// Each part is its own, and the deduplicator's similarity analysis of
	// 5 MiB parts is slow: it doesn't analyze them.
	sbm.deduplicator.config.ChunkSizeThreshold = 6 << 20
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sbm.Start(ctx)
	t.Cleanup(func() { _ = sbm.Shutdown() })

	parts := testParts2429(t, 3, 5<<20)
	a1, a2, b := parts[0], parts[1], parts[2]
	stage2025(t, sbm, "a", a1)
	held, err := sbm.GetStagedChunk("a")
	require.NoError(t, err)
	stage2025(t, sbm, "a", a2)
	stage2025(t, sbm, "b", b)
	assert.True(t, bytes.Equal(a1, held.Data), "the chunk fetched before its stream was staged again keeps its bytes")
	for stream, want := range map[string][]byte{"a": a2, "b": b} {
		got, err := sbm.GetStagedChunk(stream)
		require.NoError(t, err)
		assert.True(t, bytes.Equal(want, got.Data), "%s holds its own bytes", stream)
	}
}

// TestStagingBufferManager_TheSameBytesStagedAgainKeepTheirChunk (the
// #2429 review, I1, b): the deduplicator took the second of two stagings of
// one stream's bytes for a duplicate of the first, with no Data, and the
// store then dropped the first, the only chunk that held them, so the
// stream's chunk held nothing. The stream keeps its chunk. A duplicate of
// bytes another stream's chunk holds still holds none of its own: it shares
// that chunk's (#2449). Once no chunk holds them, as when both are
// released, a stream staged with them holds them itself.
func TestStagingBufferManager_TheSameBytesStagedAgainKeepTheirChunk(t *testing.T) {
	sbm := newTestBufferManager(t, DefaultStagingConfig())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sbm.Start(ctx)
	t.Cleanup(func() { _ = sbm.Shutdown() })

	x := testParts2429(t, 1, 64<<10)[0]
	first := stage2025(t, sbm, "s", x)
	second := stage2025(t, sbm, "s", x)
	assert.Equal(t, first.ID, second.ID, "the stream keeps the chunk that holds its bytes")
	assert.Same(t, &first.Data[0], &second.Data[0], "and its buffer") // staged again as of now (#2449)
	got, err := sbm.GetStagedChunk("s")
	require.NoError(t, err)
	assert.True(t, bytes.Equal(x, got.Data), "and its bytes")
	assert.False(t, got.IsDuplicate)
	assert.Equal(t, 1, sbm.GetActiveCount())
	assert.Zero(t, sbm.GetDuplicateReferenceCount(got.Hash), "no reference to itself is left")

	dup := stage2025(t, sbm, "t", x)
	assert.True(t, dup.IsDuplicate, "a duplicate of bytes s's chunk holds")
	require.NotEmpty(t, dup.Data)
	assert.Same(t, &got.Data[0], &dup.Data[0], "it shares s's buffer (#2449)")
	assert.Equal(t, 1, sbm.GetDuplicateReferenceCount(got.Hash))

	sbm.ReleaseStagedChunk("s")
	sbm.ReleaseStagedChunk("t")
	own := stage2025(t, sbm, "u", x)
	assert.False(t, own.IsDuplicate, "no chunk holds them")
	assert.True(t, bytes.Equal(x, own.Data))
}

// TestNewPredictiveStager_RefusesANonPositiveAnalysisWindow (the #2429
// review, N1): the content analyzer's window is made ContentAnalysisWindow
// KiB long, which panicked when negative, and its read of a request took
// nothing for ever at 0.
func TestNewPredictiveStager_RefusesANonPositiveAnalysisWindow(t *testing.T) {
	for _, window := range []int{-1, 0} {
		config := DefaultStagingConfig()
		config.ContentAnalysisWindow = window
		var err error
		require.NotPanics(t, func() { _, err = NewPredictiveStager(context.Background(), config) })
		assert.ErrorContains(t, err, "content analysis window", "a window of %d KiB", window)
	}
}

// TestPredictiveStager_FetchesAStagedChunkByItsStream: through the stager,
// as the staging transporter stages each part (#2025). The part is over the
// content analysis's 10 MiB, which the chunk is staged from too (#2439).
func TestPredictiveStager_FetchesAStagedChunkByItsStream(t *testing.T) {
	ps := newTestStager(t, context.Background(), DefaultStagingConfig())
	require.NoError(t, ps.Start())
	t.Cleanup(func() { _ = ps.Stop() })

	const stream = "archives/b.tar.zst-part-1"
	data := bytes.Repeat([]byte{3}, 10<<20+64<<10)
	done := make(chan error, 1)
	require.NoError(t, ps.StageChunks(&StagingRequest{
		StreamID:     stream,
		Reader:       bytes.NewReader(data),
		ExpectedSize: int64(len(data)),
		ContentType:  "binary",
		Callback:     func(_ *StagedChunk, err error) { done <- err },
	}))
	// The worker reads and analyzes each of its bytes now: under -race,
	// about 1 s a MiB.
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(time.Minute):
		t.Fatal("the part wasn't staged")
	}
	_, err := ps.GetStagedChunk(stream)
	require.NoError(t, err, "fetched by the stream it was staged for")
	assert.Equal(t, 1, ps.GetMetrics().ActiveChunks)
}

// TestStagingBufferManager_UtilizationWithNoChunkSize: GetUtilization
// divided by the chunk size in MiB, so a manager whose config's was 0
// panicked (#2025). No constructor makes one now; one made otherwise, or
// whose config was changed after, is at 0.
func TestStagingBufferManager_UtilizationWithNoChunkSize(t *testing.T) {
	sbm := &StagingBufferManager{
		activeBuffers: map[string]*StagedChunk{"s": {ID: "s"}},
		config:        &StagingConfig{MaxBufferSizeMB: 256},
	}
	var u float64
	require.NotPanics(t, func() { u = sbm.GetUtilization() })
	assert.Zero(t, u)
}

// newTestBufferManager is a staging buffer manager on config, which tb's
// test gives valid.
func newTestBufferManager(tb testing.TB, config *StagingConfig) *StagingBufferManager {
	tb.Helper()
	sbm, err := NewStagingBufferManager(config)
	require.NoError(tb, err)
	return sbm
}

// newTestStager is a predictive stager on ctx and config, which tb's test
// gives valid.
func newTestStager(tb testing.TB, ctx context.Context, config *StagingConfig) *PredictiveStager {
	tb.Helper()
	ps, err := NewPredictiveStager(ctx, config)
	require.NoError(tb, err)
	return ps
}

// newTestBufferPool is a buffer pool on config, which tb's test gives
// valid.
func newTestBufferPool(tb testing.TB, config *StagingConfig) *BufferPool {
	tb.Helper()
	bp, err := NewBufferPool(config)
	require.NoError(tb, err)
	return bp
}

// TestNewBufferPool_RefusesAChunkSizeUnderS3sMinimum pins #2025's first
// half in the staging package: a chunk size under 1 MiB, 0 included,
// divided by zero, and one under 5 MiB, S3's minimum part size, made a pool
// of buffers no part but the last could be uploaded from. A negative buffer
// size panicked too. Each constructor that makes a pool refuses them with an
// error.
func TestNewBufferPool_RefusesAChunkSizeUnderS3sMinimum(t *testing.T) {
	config := func(chunkMB, bufferMB, queue int) *StagingConfig {
		c := DefaultStagingConfig()
		c.TargetChunkSizeMB, c.MaxBufferSizeMB, c.StagingQueueDepth = chunkMB, bufferMB, queue
		return c
	}
	for _, tt := range []struct {
		name   string
		config *StagingConfig
		want   string
	}{
		{"no chunk size", config(0, 256, 4), "under S3's 5 MiB minimum part size"},
		{"1 MiB", config(1, 256, 4), "under S3's 5 MiB minimum part size"},
		{"4 MiB", config(MinTargetChunkSizeMB-1, 256, 4), "under S3's 5 MiB minimum part size"},
		{"a negative chunk size", config(-1, 256, 4), "under S3's 5 MiB minimum part size"},
		{"a negative buffer size", config(16, -1, 4), "negative"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			require.NotPanics(t, func() {
				bp, err := NewBufferPool(tt.config)
				assert.Nil(t, bp)
				if assert.Error(t, err) {
					assert.Contains(t, err.Error(), tt.want)
				}
				sbm, err := NewStagingBufferManager(tt.config)
				assert.Nil(t, sbm)
				assert.Error(t, err)
				ps, err := NewPredictiveStager(context.Background(), tt.config)
				assert.Nil(t, ps)
				assert.Error(t, err)
			})
		})
	}
	_, err := NewStagingBufferManager(config(16, 256, -1))
	assert.ErrorContains(t, err, "negative", "a queue depth make can't make")

	bp, err := NewBufferPool(config(MinTargetChunkSizeMB, 0, 4))
	require.NoError(t, err, "S3's minimum, and no buffers kept")
	assert.Equal(t, MinTargetChunkSizeMB<<20, bp.bufferSize)
	assert.Zero(t, bp.maxBuffers)
}

// TestPredictiveStager_ReleasesAStagedChunkByItsStream: the stager releases
// a chunk by its stream, as the staging transporter releases each part once
// it is uploaded (#2025).
func TestPredictiveStager_ReleasesAStagedChunkByItsStream(t *testing.T) {
	ps := newTestStager(t, context.Background(), DefaultStagingConfig())
	require.NoError(t, ps.Start())
	t.Cleanup(func() { _ = ps.Stop() })
	ps.stagingBuffer.mu.Lock()
	ps.stagingBuffer.activeBuffers["s"] = &StagedChunk{ID: "s-0-1", StreamID: "s"}
	ps.stagingBuffer.mu.Unlock()
	ps.ReleaseStagedChunk("s")
	assert.Zero(t, ps.GetMetrics().ActiveChunks)
}
