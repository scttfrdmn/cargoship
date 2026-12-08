package manifest

import (
	"context"
	"io"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestBatchRestore_BufferedBytesStayUnderTheCap pins #2024's cap at a size
// a short run can afford: with the cap at 3.5 objects, 40 objects at 16
// groups never hold more than it, some are read whole, the rest stream, all
// restore verified, and the restore gives back what it reserved.
func TestBatchRestore_BufferedBytesStayUnderTheCap(t *testing.T) {
	const objects, size = 40, 1 << 20
	m, store, targets := tarChunks2024(t, objects, size)
	se := NewSelectiveExtractor(m, store, 0).SetBucket("test-bucket").SetPrefix("p")
	se.bufferCap = 3*size + size/2
	stats, err := se.BatchRestore(context.Background(), targets, t.TempDir())
	require.NoError(t, err)
	require.Zero(t, stats.Failed, "%v", stats.Errors)
	assert.Equal(t, int64(objects), stats.Restored)
	assert.Equal(t, int64(objects), stats.ChunksDownloaded)
	assert.LessOrEqual(t, se.bufferedPeak.Load(), se.bufferCap, "never more than the cap at once")
	assert.Positive(t, se.bufferedPeak.Load(), "objects under the cap are read whole")
	assert.Zero(t, se.buffered.Load(), "every reservation is given back")

	// One cached, as shell caches: the bytes are the cache's, and what the
	// read reserved is given back.
	shell := NewSelectiveExtractor(m, store, 1<<30).SetBucket("test-bucket").SetPrefix("p")
	_, err = shell.BatchRestore(context.Background(), targets[:2], t.TempDir())
	require.NoError(t, err)
	assert.Zero(t, shell.buffered.Load())
	assert.Positive(t, shell.cache.Size(), "shell keeps its cache")
}

// TestReserveBuffer_TheCapIsMaxBufferedBytes pins the cap a restore runs
// with: maxBufferedBytes, four objects of maxBufferedObject (256 MiB), when
// no test sets bufferCap.
func TestReserveBuffer_TheCapIsMaxBufferedBytes(t *testing.T) {
	require.Equal(t, int64(256<<20), int64(maxBufferedBytes))
	se := NewSelectiveExtractor(&Manifest{}, &tarChunkStore{}, 0)
	for i := 0; i < 4; i++ {
		require.True(t, se.reserveBuffer(maxBufferedObject), "object %d of the four the cap holds", i+1)
	}
	assert.False(t, se.reserveBuffer(1), "a byte past the cap")
	assert.Equal(t, int64(maxBufferedBytes), se.bufferedPeak.Load())
}

// TestBatchRestore_AFailedReadGivesBackItsReservation pins that a read that
// fails partway gives back the bytes it reserved, so a restore that fails
// some objects doesn't stream every object after them.
func TestBatchRestore_AFailedReadGivesBackItsReservation(t *testing.T) {
	m, store, targets := tarChunks2024(t, 3, 4096)
	for k := range store.heads {
		store.heads[k] = store.heads[k][:100] // the body ends short of the size reported
	}
	se := NewSelectiveExtractor(m, &shortBodyStore{store}, 0).SetBucket("test-bucket").SetPrefix("p")
	stats, err := se.BatchRestore(context.Background(), targets, t.TempDir())
	require.NoError(t, err)
	assert.Equal(t, int64(3), stats.Failed)
	assert.Positive(t, se.bufferedPeak.Load())
	assert.Zero(t, se.buffered.Load(), "a failed read gives back what it reserved")
}

// shortBodyStore serves tarChunkStore's objects with the size they should
// have, and a body that ends early.
type shortBodyStore struct{ s *tarChunkStore }

// GetObject serves the object, reporting 412 bytes it doesn't send.
func (s *shortBodyStore) GetObject(ctx context.Context, in *s3.GetObjectInput, opts ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	out, err := s.s.GetObject(ctx, in, opts...)
	if err == nil {
		*out.ContentLength += 412
	}
	return out, err
}

// TestBatchRestore_AnObjectOfUnreportedSizeReservesTheMostItCanBuffer pins
// #2024's reservation for an object whose size S3 doesn't report: it may be
// read up to maxBufferedObject+1 bytes, so it reserves that, and a cap of two
// such objects holds no more than two at once, however small they turn out.
func TestBatchRestore_AnObjectOfUnreportedSizeReservesTheMostItCanBuffer(t *testing.T) {
	m, store, targets := tarChunks2024(t, 40, 4096)
	se := NewSelectiveExtractor(m, &noLengthStore{store}, 0).SetBucket("test-bucket").SetPrefix("p")
	se.bufferCap = 2 * (maxBufferedObject + 1)
	stats, err := se.BatchRestore(context.Background(), targets, t.TempDir())
	require.NoError(t, err)
	require.Zero(t, stats.Failed, "%v", stats.Errors)
	assert.Equal(t, int64(40), stats.Restored)
	peak := se.bufferedPeak.Load()
	assert.Positive(t, peak, "objects of unreported size are read whole while they fit")
	assert.Zero(t, peak%(maxBufferedObject+1), "each reserves maxBufferedObject+1, got a peak of %d", peak)
	assert.LessOrEqual(t, peak, se.bufferCap)
	assert.Zero(t, se.buffered.Load(), "every reservation is given back")
}

// TestBatchRestore_AnObjectOfUnreportedSizeThatStreamsGivesBackItsReservation:
// one that turns out larger than maxBufferedObject streams on from what was
// read of it, and gives back its reservation when its files are written, so
// the cap isn't lost to it for the rest of the restore.
func TestBatchRestore_AnObjectOfUnreportedSizeThatStreamsGivesBackItsReservation(t *testing.T) {
	m, store, targets := tarChunks2024(t, 1, maxBufferedObject+4096)
	se := NewSelectiveExtractor(m, &noLengthStore{store}, 0).SetBucket("test-bucket").SetPrefix("p")
	stats, err := se.BatchRestore(context.Background(), targets, t.TempDir())
	require.NoError(t, err)
	require.Zero(t, stats.Failed, "%v", stats.Errors)
	assert.Equal(t, int64(1), stats.Restored)
	assert.Equal(t, int64(maxBufferedObject+1), se.bufferedPeak.Load(), "it reserved what it could read whole")
	assert.Zero(t, se.buffered.Load(), "and gave it back")
}

// noLengthStore serves tarChunkStore's objects without a reported size.
type noLengthStore struct{ s *tarChunkStore }

// GetObject serves the object with no ContentLength.
func (s *noLengthStore) GetObject(ctx context.Context, in *s3.GetObjectInput, opts ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	out, err := s.s.GetObject(ctx, in, opts...)
	if err == nil {
		out.ContentLength = nil
	}
	return out, err
}

// TestReadHead pins how #2024 reads an object whole: into one buffer of its
// reported size, read on only when the body runs past it, as io.ReadAll
// read; and an object of no reported size as before.
func TestReadHead(t *testing.T) {
	body := strings.Repeat("x", 10000)

	head, err := readHead(strings.NewReader(body), int64(len(body)))
	require.NoError(t, err)
	assert.Equal(t, body, string(head))
	assert.Equal(t, len(body), cap(head), "one buffer of the reported size")

	head, err = readHead(strings.NewReader(body), 4000)
	require.NoError(t, err)
	assert.Equal(t, body, string(head), "a body that runs past its size is read on")

	_, err = readHead(strings.NewReader(body), 20000)
	assert.ErrorIs(t, err, io.ErrUnexpectedEOF, "one that ends short of it fails")

	head, err = readHead(strings.NewReader(body), -1)
	require.NoError(t, err)
	assert.Equal(t, body, string(head), "of no reported size")

	head, err = readHead(strings.NewReader(""), 0)
	require.NoError(t, err)
	assert.Empty(t, head)
}
