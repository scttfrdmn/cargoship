package manifest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// frameStore2033 serves framed chunks by key. It honors Range as S3 does,
// or ignores it and returns the whole object, and reports each answer's
// length, as S3 does, unless noLength. block, when set, is called before
// each answer and fails it when it returns an error. Safe for concurrent use.
type frameStore2033 struct {
	objects  map[string][]byte
	honor    bool
	noLength bool
	block    func(ctx context.Context, key string) error
}

// GetObject serves the object at the input's key, or the range of it asked for.
func (s *frameStore2033) GetObject(ctx context.Context, in *s3.GetObjectInput, _ ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	obj, ok := s.objects[aws.ToString(in.Key)]
	if !ok {
		return nil, fmt.Errorf("cargoship-test 2033: no object %q", aws.ToString(in.Key))
	}
	if s.block != nil {
		if err := s.block(ctx, aws.ToString(in.Key)); err != nil {
			return nil, err
		}
	}
	body := obj
	var cr *string
	if s.honor && in.Range != nil {
		var start, end int64
		if _, err := fmt.Sscanf(*in.Range, "bytes=%d-%d", &start, &end); err != nil {
			return nil, err
		}
		body = obj[start : end+1]
		v := fmt.Sprintf("bytes %d-%d/%d", start, end, len(obj))
		cr = &v
	}
	out := &s3.GetObjectOutput{Body: io.NopCloser(bytes.NewReader(body)), ContentRange: cr}
	if !s.noLength {
		out.ContentLength = aws.Int64(int64(len(body)))
	}
	return out, nil
}

// framedChunks2033 builds a manifest of n framed .tar.zst chunks, each of
// perChunk files of size incompressible bytes, one frame for each file, the
// store that serves them, and the files' paths. The files hold the same
// bytes, generated once.
func framedChunks2033(t *testing.T, n, perChunk int, size int64, honor bool) (*Manifest, *frameStore2033, []string) {
	t.Helper()
	data := make([]byte, size)
	_, _ = rand.NewChaCha8([32]byte{20, 33}).Read(data) // never fails
	sum := sha256hexIndep(data)
	store := &frameStore2033{objects: map[string][]byte{}, honor: honor}
	var m *Manifest
	var targets []string
	for c := 0; c < n; c++ {
		files := make([]framedFile, perChunk)
		for i := range files {
			files[i] = framedFile{name: fmt.Sprintf("c%02d/photo-%d.raw", c, i), content: data}
			targets = append(targets, files[i].name)
		}
		key := fmt.Sprintf("backups/uploads/20260909-frame/shard-0/chunk-%d.tar.zst", c)
		obj, frames, offsets := buildStdlibFramedChunk(t, files, size)
		store.objects[key] = obj
		one := framedManifest(key, files, frames, offsets)
		one.Chunks[0].ID = c
		one.Chunks[0].CompressedSize = int64(len(obj))
		for i := range one.Files {
			one.Files[i].ChunkID = c
			one.Files[i].Checksum = sum
		}
		if m == nil {
			m = one
			continue
		}
		m.Chunks = append(m.Chunks, one.Chunks[0])
		m.Files = append(m.Files, one.Files...)
	}
	m.ChecksumAlgorithm = ChecksumAlgorithmSHA256
	m.TotalFiles, m.TotalChunks = int64(len(m.Files)), len(m.Chunks)
	return m, store, targets
}

// fileFrame2033 is the frame that holds m's file at i.
func fileFrame2033(m *Manifest, i int) *FrameEntry {
	f := m.Files[i]
	return findFrame(m.Chunks[f.ChunkID].Frames, f.ArchiveOffset, f.Size)
}

// mostReserved2033 is the most one of m's frame groups reserves: its frame's
// compressed and decoded bytes, or, whole, its chunk's and its frame's
// decoded bytes.
func mostReserved2033(m *Manifest, whole bool) int64 {
	var most int64
	for i := range m.Files {
		fr := fileFrame2033(m, i)
		n := fr.CompressedSize + fr.UncompressedSize
		if whole {
			n = m.Chunks[m.Files[i].ChunkID].CompressedSize + fr.UncompressedSize
		}
		most = max(most, n)
	}
	return most
}

// TestBatchRestore_FramedChunksStayUnderTheBufferCap pins #2033 review round
// 2's medium. #2024's cap reached only the groups that read a whole object.
// Every file of a framed zstd chunk goes to a frame group, which read its
// frame with io.ReadAll's growing buffer, decoded it whole, and reserved
// nothing. So at 16 groups, 16 chunks of one incompressible 16 MiB frame
// each held 735 MiB at once, and of 32 MiB, 1615 MiB (aff52d6), #2024's 1.7
// GB again. A frame group now reserves its frame's compressed and decoded
// bytes against the same cap, and waits for room: a frame can't stream, as
// #439 checks its bytes before they are decoded. It reads the frame into one
// buffer of the length the answer reports, and decodes it into one of the
// size the frame index records.
//
// The heap stays under twice the cap, as #2024's test of whole objects does,
// for buffers let go that the collector hasn't reclaimed yet. It reads and
// writes up to 512 MiB, so -short skips it.
func TestBatchRestore_FramedChunksStayUnderTheBufferCap(t *testing.T) {
	if testing.Short() {
		t.Skip("restores up to 512 MiB")
	}
	for _, size := range []int64{16 << 20, 32 << 20} {
		t.Run(fmt.Sprintf("16 chunks of one %d MiB frame", size>>20), func(t *testing.T) {
			m, store, targets := framedChunks2033(t, 16, 1, size, true)
			se := NewSelectiveExtractor(m, store, 0).SetBucket("test-bucket")
			require.Equal(t, DefaultRestoreConcurrency, se.poolSize())
			var stats *RestoreStats
			var err error
			peak := heapPeak(func() { stats, err = se.BatchRestore(context.Background(), targets, t.TempDir()) })
			require.NoError(t, err)
			require.Zero(t, stats.Failed, "%v", stats.Errors)
			assert.Equal(t, int64(len(targets)), stats.Restored)
			const limit = 2 * 4 * maxBufferedObject // twice maxBufferedBytes, as #2024's test writes it
			t.Logf("peak heap above the start: %.1f MiB, reserved at most %.1f MiB, at %d groups (limit %d MiB)",
				float64(peak)/(1<<20), float64(se.bufferedPeak.Load())/(1<<20), se.poolSize(), limit>>20)
			assert.Less(t, peak, uint64(limit), "the restore held %.1f MiB at once", float64(peak)/(1<<20))
			assert.LessOrEqual(t, se.bufferedPeak.Load(), int64(maxBufferedBytes))
			assert.Zero(t, se.buffered.Load(), "every reservation is given back")
		})
	}
}

// TestBatchRestore_AFrameGroupReservesItsFrame pins what a frame group
// reserves, on the bytes reserved, at a cap a short run can afford. With one
// group in flight, the most reserved is one frame's compressed and decoded
// bytes; from an endpoint that ignores Range, whose answer is the whole
// chunk, the chunk's length and the frame's decoded bytes. With 16 in
// flight, never more than the cap of 3.5 groups' at once, and none after.
func TestBatchRestore_AFrameGroupReservesItsFrame(t *testing.T) {
	for _, honor := range []bool{true, false} {
		m, store, targets := framedChunks2033(t, 24, 1, 256<<10, honor)
		one := mostReserved2033(m, !honor)
		for _, workers := range []int{1, DefaultRestoreConcurrency} {
			t.Run(fmt.Sprintf("honors Range %v, %d in flight", honor, workers), func(t *testing.T) {
				se := NewSelectiveExtractor(m, store, 0).SetBucket("test-bucket").SetConcurrency(workers)
				se.bufferCap = 3*one + one/2
				ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
				defer cancel()
				stats, err := se.BatchRestore(ctx, targets, t.TempDir())
				require.NoError(t, ctx.Err(), "a group waiting for room was never let in")
				require.NoError(t, err)
				require.Zero(t, stats.Failed, "%v", stats.Errors)
				assert.Equal(t, int64(len(targets)), stats.Restored)
				if workers == 1 {
					assert.Equal(t, one, se.bufferedPeak.Load(), "one frame group's bytes")
				}
				assert.LessOrEqual(t, se.bufferedPeak.Load(), se.bufferCap, "never more than the cap at once")
				assert.Zero(t, se.buffered.Load(), "every reservation is given back")
			})
		}
	}

	t.Run("an answer of unreported length", func(t *testing.T) {
		m, store, targets := framedChunks2033(t, 4, 1, 256<<10, true)
		store.noLength = true
		se := NewSelectiveExtractor(m, store, 0).SetBucket("test-bucket").SetConcurrency(1)
		stats, err := se.BatchRestore(context.Background(), targets, t.TempDir())
		require.NoError(t, err)
		require.Zero(t, stats.Failed, "%v", stats.Errors)
		var most int64
		for i := range m.Files {
			most = max(most, se.readLimit(m.Files[i].S3Key, nil)+fileFrame2033(m, i).UncompressedSize)
		}
		assert.Equal(t, most, se.bufferedPeak.Load(), "the most it may read, and its frame's decoded bytes")
		assert.Zero(t, se.buffered.Load())
	})
}

// TestBatchRestore_AWholeChunkAnswerWaitsHoldingNothing pins the no-deadlock
// rule for an endpoint that ignores Range: a group whose answer is the whole
// chunk, more than it reserved, gives back what it holds before it waits for
// the whole. Two groups each hold their frame's bytes, all the cap, when both
// answers come back whole, and neither can grow. Had either waited holding
// its frame's bytes, neither would ever go ahead. The endpoint holds each GET
// until both are in flight, or 10 s pass, the failure path.
func TestBatchRestore_AWholeChunkAnswerWaitsHoldingNothing(t *testing.T) {
	m, store, targets := framedChunks2033(t, 2, 2, 64<<10, false)
	one := mostReserved2033(m, false)
	var mu sync.Mutex
	asked := 0
	both := make(chan struct{})
	store.block = func(context.Context, string) error {
		mu.Lock()
		if asked++; asked == 2 {
			close(both)
		}
		mu.Unlock()
		select {
		case <-both:
		case <-time.After(10 * time.Second):
		}
		return nil
	}
	se := NewSelectiveExtractor(m, store, 0).SetBucket("test-bucket").SetConcurrency(2)
	se.bufferCap = 2 * one // two frames' bytes; a whole chunk and a frame's decode is about one and a half
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	stats, err := se.BatchRestore(ctx, targets, t.TempDir())
	require.NoError(t, ctx.Err(), "the groups waited on each other")
	require.NoError(t, err)
	require.Zero(t, stats.Failed, "%v", stats.Errors)
	assert.Equal(t, int64(len(targets)), stats.Restored)
	assert.Zero(t, se.buffered.Load())
}

// TestBatchRestore_AFrameBiggerThanTheCapIsRestoredAlone: a frame group
// whose frame alone is more than the cap is admitted when nothing else is
// reserved, and the restore neither hangs nor holds two such frames at once,
// at 1 group in flight or 16.
func TestBatchRestore_AFrameBiggerThanTheCapIsRestoredAlone(t *testing.T) {
	m, store, targets := framedChunks2033(t, 8, 1, 256<<10, true)
	one := mostReserved2033(m, false)
	for _, workers := range []int{1, DefaultRestoreConcurrency} {
		t.Run(fmt.Sprintf("%d in flight", workers), func(t *testing.T) {
			se := NewSelectiveExtractor(m, store, 0).SetBucket("test-bucket").SetConcurrency(workers)
			se.bufferCap = one / 8
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			stats, err := se.BatchRestore(ctx, targets, t.TempDir())
			require.NoError(t, ctx.Err(), "the restore hung")
			require.NoError(t, err)
			require.Zero(t, stats.Failed, "%v", stats.Errors)
			assert.Equal(t, int64(len(targets)), stats.Restored)
			assert.Equal(t, one, se.bufferedPeak.Load(), "one frame at a time")
			assert.Zero(t, se.buffered.Load())
		})
	}
}

// TestBatchRestore_AFrameGroupGivesBackItsReservation pins that a frame group
// gives back what it reserved when its GET fails, when its frame fails its
// checksum, when its answer is cut short, and when the restore is cancelled,
// both while it waits for its answer and while it waits for room.
func TestBatchRestore_AFrameGroupGivesBackItsReservation(t *testing.T) {
	restore := func(t *testing.T, se *SelectiveExtractor, ctx context.Context, targets []string) *RestoreStats {
		t.Helper()
		stats, err := se.BatchRestore(ctx, targets, t.TempDir())
		if ctx.Err() == nil {
			require.NoError(t, err)
		}
		assert.Positive(t, se.bufferedPeak.Load(), "the frame groups reserved")
		assert.Zero(t, se.buffered.Load(), "and gave it all back")
		return stats
	}

	t.Run("a failed GET", func(t *testing.T) {
		m, store, targets := framedChunks2033(t, 4, 1, 64<<10, true)
		n := 0
		var mu sync.Mutex
		store.block = func(context.Context, string) error {
			mu.Lock()
			defer mu.Unlock()
			if n++; n%2 == 1 {
				return errors.New("cargoship-test 2033: 503 Service Unavailable")
			}
			return nil
		}
		stats := restore(t, NewSelectiveExtractor(m, store, 0).SetBucket("test-bucket"), context.Background(), targets)
		assert.Equal(t, int64(2), stats.Failed)
	})

	t.Run("a frame that fails its checksum", func(t *testing.T) {
		m, store, targets := framedChunks2033(t, 4, 1, 64<<10, true)
		for _, obj := range store.objects {
			obj[len(obj)/3] ^= 0xff
			break
		}
		stats := restore(t, NewSelectiveExtractor(m, store, 0).SetBucket("test-bucket"), context.Background(), targets)
		assert.Equal(t, int64(1), stats.Failed)
		assert.True(t, hasReason(stats, "frame checksum mismatch"), "%v", stats.Errors)
	})

	t.Run("an answer cut short", func(t *testing.T) {
		m, store, targets := framedChunks2033(t, 4, 1, 64<<10, false)
		for k, obj := range store.objects {
			store.objects[k] = obj[:len(obj)/2]
		}
		stats := restore(t, NewSelectiveExtractor(m, store, 0).SetBucket("test-bucket"), context.Background(), targets)
		assert.Equal(t, int64(4), stats.Failed)
	})

	t.Run("cancelled while waiting for its answer or for room", func(t *testing.T) {
		m, store, targets := framedChunks2033(t, 4, 1, 64<<10, true)
		fr := fileFrame2033(m, 0)
		asked := make(chan struct{})
		var once sync.Once
		store.block = func(ctx context.Context, _ string) error {
			once.Do(func() { close(asked) })
			<-ctx.Done() // the answer never comes
			return ctx.Err()
		}
		se := NewSelectiveExtractor(m, store, 0).SetBucket("test-bucket").SetConcurrency(4)
		se.bufferCap = fr.CompressedSize + fr.UncompressedSize // one group holds room; the others wait for it
		ctx, cancel := context.WithCancel(context.Background())
		go func() { <-asked; time.Sleep(50 * time.Millisecond); cancel() }()
		done := make(chan *RestoreStats)
		go func() { done <- restore(t, se, ctx, targets) }()
		select {
		case stats := <-done:
			if stats != nil {
				assert.Zero(t, stats.Restored)
			}
		case <-time.After(30 * time.Second):
			t.Fatal("the restore didn't end when cancelled")
		}
	})
}

// TestBatchRestore_AWholeAnswerWithNoRoomFailsWhenTheRestoreEnds: a group
// whose answer is the whole chunk, more than it reserved, and which gets no
// room for it, gives up when the restore's context ends while it waits. Its
// file fails, nothing of the answer is read, and it holds nothing after.
// Another group's bytes, held throughout, leave it no room.
func TestBatchRestore_AWholeAnswerWithNoRoomFailsWhenTheRestoreEnds(t *testing.T) {
	m, store, targets := framedChunks2033(t, 1, 1, 64<<10, false)
	one := mostReserved2033(m, false)
	require.Greater(t, mostReserved2033(m, true), one, "the whole chunk holds more than the file's frame")
	se := NewSelectiveExtractor(m, store, 0).SetBucket("test-bucket").SetConcurrency(1)
	se.bufferCap = 2 * one
	require.True(t, se.reserveBuffer(one), "another group's bytes")
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	type result struct {
		stats *RestoreStats
		err   error
	}
	got := make(chan result, 1)
	dest := t.TempDir()
	go func() {
		stats, err := se.BatchRestore(ctx, targets, dest)
		got <- result{stats, err}
	}()
	var stats *RestoreStats
	select {
	case r := <-got:
		stats = r.stats
		require.NoError(t, r.err)
	case <-time.After(30 * time.Second):
		t.Fatal("the wait for room didn't end with the restore")
	}
	assert.Zero(t, stats.Restored, "the answer was read with no room for it")
	assert.Equal(t, int64(1), stats.Failed)
	assert.True(t, hasReason(stats, "context deadline exceeded"), "%v", stats.Errors)
	assert.Equal(t, one, se.buffered.Load(), "only the other group's bytes")
	se.releaseBuffer(one)
}

// TestBatchRestore_TheWholeChunkFallbackRunsWithTheFrameGivenBack: a file
// its frame doesn't hold where the index says is restored from the whole
// chunk (#1427). The frame group gives back its frame's bytes first, so with
// a cap of the whole chunk's reservation alone, the chunk is still read
// whole, not streamed for want of room the frame no longer needs.
func TestBatchRestore_TheWholeChunkFallbackRunsWithTheFrameGivenBack(t *testing.T) {
	m, chunk, files := badSpanArchive(t)
	m.Chunks[0].Frames[1].UncompressedOffset += 512
	se := NewSelectiveExtractor(m, &rangeDownloader{object: chunk, honorRange: true}, 0)
	se.bufferCap = maxBufferedObject + 1 // what an object of unreported size reserves
	stats, err := se.BatchRestore(context.Background(), []string{files[1].name}, t.TempDir())
	require.NoError(t, err)
	assert.Equal(t, int64(1), stats.Restored, "%v", stats.Errors)
	assert.Equal(t, int64(maxBufferedObject+1), se.bufferedPeak.Load(), "the whole chunk was read whole")
	assert.Zero(t, se.buffered.Load())
}

// streamedFrame2033 is data as one zstd frame written by a streaming
// encoder, as the archiver writes frames, which declares no content size.
func streamedFrame2033(t *testing.T, data []byte) []byte {
	t.Helper()
	var out bytes.Buffer
	enc, err := zstd.NewWriter(&out)
	require.NoError(t, err)
	_, err = enc.Write(data)
	require.NoError(t, err)
	require.NoError(t, enc.Close())
	return out.Bytes()
}

// TestDecodeZstdFrame_DecodesIntoOneBufferOfItsSize pins #2033 review round
// 2's decode. A frame the archiver streams declares no content size, so
// DecodeAll grew its buffer as it decoded it. It now decodes into one buffer
// of the size the frame index records, with the 32 bytes of slack the
// decoder may write past the end.
func TestDecodeZstdFrame_DecodesIntoOneBufferOfItsSize(t *testing.T) {
	data := make([]byte, 3<<20)
	_, _ = rand.NewChaCha8([32]byte{20, 33}).Read(data) // never fails
	raw, err := decodeZstdFrame(streamedFrame2033(t, data), int64(len(data)))
	require.NoError(t, err)
	assert.True(t, bytes.Equal(data, raw))
	assert.Equal(t, len(data)+32, cap(raw), "one buffer of the recorded size")
}

// TestDecodeZstdFrame_AHugeRecordedSizeIsNotAllocatedUpFront: the buffer's
// size comes from the frame index, which a crafted manifest sets, so no more
// than maxBufferedObject of a recorded size is allocated before the decode
// has refused a frame that doesn't hold it (#1430).
func TestDecodeZstdFrame_AHugeRecordedSizeIsNotAllocatedUpFront(t *testing.T) {
	frame := streamedFrame2033(t, bytes.Repeat([]byte("cargoship-2033 "), 300))
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	_, err := decodeZstdFrame(frame, 1<<30)
	runtime.ReadMemStats(&after)
	require.Error(t, err, "a 4 KiB frame recorded as 1 GiB")
	allocated := after.TotalAlloc - before.TotalAlloc
	assert.Less(t, allocated, uint64(2*maxBufferedObject), "allocated %d bytes to decode a 4 KiB frame", allocated)
}
