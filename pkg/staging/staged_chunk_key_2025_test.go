package staging

import (
	"bytes"
	"context"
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
// A stream staged again replaces its chunk, whose buffer goes back to the
// pool, rather than leave it behind.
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
	assert.Equal(t, 1, sbm.GetActiveCount())

	sbm.ReleaseStagedChunk(stream)
	assert.Equal(t, 0, sbm.GetActiveCount(), "released by its stream, so the manager holds it no longer")
	_, err = sbm.GetStagedChunk(stream)
	assert.Error(t, err)

	stage2025(t, sbm, stream, data)
	again := stage2025(t, sbm, stream, bytes.Repeat([]byte{9}, 64<<10))
	assert.Equal(t, 1, sbm.GetActiveCount(), "a stream staged again keeps one chunk")
	got, err = sbm.GetStagedChunk(stream)
	require.NoError(t, err)
	assert.Same(t, again, got, "the latest")
	sbm.ReleaseStagedChunk(stream)
	assert.Equal(t, 0, sbm.GetActiveCount())
}

// TestPredictiveStager_FetchesAStagedChunkByItsStream: through the stager,
// as the staging transporter stages each part (#2025). Its content analysis
// reads the first 10 MiB of the request's reader, and the worker the rest,
// so the part is over 10 MiB.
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
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(30 * time.Second):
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
