package manifest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"runtime"
	"runtime/metrics"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// heldStore2033 serves framed chunks whole, as an endpoint that ignores Range
// does, and fails the first failFirst GETs. It counts the whole answers being
// read at once: from an answer's first read to its end. When pair is set, the
// first GET it answers waits for the next to be sent, and the next closes
// pair, so two GETs are out at once. Safe for concurrent use.
type heldStore2033 struct {
	objects   map[string][]byte
	failFirst int
	pair      chan struct{}

	mu      sync.Mutex
	gets    int
	reading int
	peak    int
}

// GetObject serves the object at the input's key, whole.
func (s *heldStore2033) GetObject(ctx context.Context, in *s3.GetObjectInput, _ ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	obj, ok := s.objects[aws.ToString(in.Key)]
	if !ok {
		return nil, fmt.Errorf("cargoship-test 2033: no object %q", aws.ToString(in.Key))
	}
	s.mu.Lock()
	s.gets++
	n := s.gets
	s.mu.Unlock()
	if n <= s.failFirst {
		return nil, errors.New("cargoship-test 2033: 503 Service Unavailable")
	}
	if s.pair != nil {
		switch n {
		case s.failFirst + 1:
			select {
			case <-s.pair:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		case s.failFirst + 2:
			close(s.pair)
		}
	}
	return &s3.GetObjectOutput{Body: &countedBody2033{r: bytes.NewReader(obj), s: s},
		ContentLength: aws.Int64(int64(len(obj)))}, nil
}

// peakReading is the most whole answers read at once.
func (s *heldStore2033) peakReading() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.peak
}

// countedBody2033 is an answer's body, counted as read from its first read to
// its end or close.
type countedBody2033 struct {
	r            io.Reader
	s            *heldStore2033
	started, end bool
}

func (b *countedBody2033) Read(p []byte) (int, error) {
	if !b.started {
		b.started = true
		b.s.mu.Lock()
		b.s.reading++
		b.s.peak = max(b.s.peak, b.s.reading)
		b.s.mu.Unlock()
	}
	n, err := b.r.Read(p)
	if err != nil {
		b.stop()
	}
	return n, err
}

func (b *countedBody2033) Close() error {
	b.stop()
	return nil
}

func (b *countedBody2033) stop() {
	if !b.started || b.end {
		return
	}
	b.end = true
	b.s.mu.Lock()
	b.s.reading--
	b.s.mu.Unlock()
}

// heldChunk2033 builds a manifest of one framed chunk, a frame for each of
// sizes, each frame one file of that many incompressible bytes, the store
// that serves it whole, and the files' paths.
func heldChunk2033(t *testing.T, sizes []int64) (*Manifest, *heldStore2033, []string) {
	t.Helper()
	rng := rand.NewChaCha8([32]byte{20, 33, 20, 28})
	files := make([]framedFile, len(sizes))
	var targets []string
	for i, size := range sizes {
		data := make([]byte, size)
		_, _ = rng.Read(data) // never fails
		files[i] = framedFile{name: fmt.Sprintf("held/f-%02d.raw", i), content: data}
		targets = append(targets, files[i].name)
	}
	const key = "backups/uploads/20260909-frame/shard-0/chunk-0.tar.zst"
	obj, frames, offsets := buildStdlibFramedChunk(t, files, 1) // a frame for each file
	m := framedManifest(key, files, frames, offsets)
	m.Chunks[0].CompressedSize = int64(len(obj))
	for i := range m.Files {
		m.Files[i].Checksum = sha256hexIndep(files[i].content)
	}
	m.ChecksumAlgorithm = ChecksumAlgorithmSHA256
	m.TotalFiles, m.TotalChunks = int64(len(m.Files)), 1
	return m, &heldStore2033{objects: map[string][]byte{key: obj}}, targets
}

// heldSizes2033 is what a whole answer of m's one chunk reserves, the chunk
// and room to decode its largest frame, and the frames' compressed and
// decoded bytes, the most a group reserves for its GET.
func heldSizes2033(m *Manifest) (hold, frame int64) {
	var slot int64
	for i := range m.Files {
		fr := fileFrame2033(m, i)
		slot = max(slot, fr.UncompressedSize)
		frame = max(frame, fr.CompressedSize+fr.UncompressedSize)
	}
	return m.Chunks[0].CompressedSize + slot, frame
}

// TestBatchRestore_AChunksGroupsWaitForItsFirstAnswerHoldingNothing pins
// #2033's merge with #2028. #2028's groups wait for their chunk's first
// answer, from an endpoint that may ignore Range, instead of each sending a
// GET. Reserving its frame before that wait, as #2033 reserved before its
// GET, each waiting group held a reservation the first answer, the whole
// chunk, needed to grow into, and the first group waited for them while they
// waited for it. A group now reserves in its fetch, the one place its GET is
// sent, so a group waiting for its chunk's first answer holds nothing.
func TestBatchRestore_AChunksGroupsWaitForItsFirstAnswerHoldingNothing(t *testing.T) {
	sizes := make([]int64, 8)
	for i := range sizes {
		sizes[i] = 64 << 10
	}
	m, store, targets := heldChunk2033(t, sizes)
	hold, frame := heldSizes2033(m)
	se := NewSelectiveExtractor(m, store, 0).SetBucket("test-bucket").SetConcurrency(len(sizes))
	se.bufferCap = max(4*frame, hold+frame) // four groups' frames, or the hold and one frame's decode
	ctx := deadlineCtx(t, 20*time.Second)
	stats, err := se.BatchRestore(ctx, targets, t.TempDir())
	require.NoError(t, ctx.Err(), "the chunk's groups waited on its first answer, and it on them")
	require.NoError(t, err)
	require.Zero(t, stats.Failed, "%v", stats.Errors)
	assert.Equal(t, int64(len(targets)), stats.Restored)
	assert.Equal(t, int64(1), stats.ChunksDownloaded, "the chunk is sent once, and held for its other groups")
	assert.LessOrEqual(t, se.bufferedPeak.Load(), se.bufferCap)
	assert.Zero(t, se.buffered.Load(), "every reservation is given back, the hold's too")
}

// TestBatchRestore_AHoldKeepsRoomForItsChunksLargestFrame: the whole answer
// that becomes a chunk's hold reserves the chunk and room to decode its
// largest frame, the hold's decode slot, whichever frame its own group asked
// for. With one group in flight, in chunk order, the first group's answer
// becomes the hold. Each group, that one too, then reserves its own frame's
// decode beside the hold, so the most reserved is the hold and the largest
// frame's decode.
//
// #2033 review round 4 (aff52d6's Info 2): with the first frame the
// smallest, a hold's own group that decoded its frame with nothing reserved,
// outside the slot, went unseen, as the largest frame's decode came later.
// With the first frame the largest, it shows as the hold and a smaller
// frame's decode.
func TestBatchRestore_AHoldKeepsRoomForItsChunksLargestFrame(t *testing.T) {
	for _, c := range []struct {
		name  string
		sizes []int64
	}{
		{"the first frame the smallest", []int64{16 << 10, 256 << 10, 64 << 10}},
		{"the first frame the largest", []int64{256 << 10, 16 << 10, 64 << 10}},
	} {
		t.Run(c.name, func(t *testing.T) {
			m, store, targets := heldChunk2033(t, c.sizes)
			hold, _ := heldSizes2033(m)
			slot := hold - m.Chunks[0].CompressedSize
			se := NewSelectiveExtractor(m, store, 0).SetBucket("test-bucket").SetConcurrency(1)
			stats, err := se.BatchRestore(restoreCtx(t), targets, t.TempDir())
			require.NoError(t, err)
			require.Zero(t, stats.Failed, "%v", stats.Errors)
			assert.Equal(t, int64(1), stats.ChunksDownloaded)
			assert.Equal(t, hold+slot, se.bufferedPeak.Load(), "the hold, with its slot, and the largest frame's decode")
			assert.Zero(t, se.buffered.Load())
		})
	}
}

// TestBatchRestore_AHeldChunksGroupsDecodeInItsSlot: at a cap with no room
// for a frame's decode beside the hold, the chunk's groups decode in the
// hold's slot, one at a time. Had they waited for room of their own, the
// hold, given back only once they are done, would have kept them waiting for
// good.
func TestBatchRestore_AHeldChunksGroupsDecodeInItsSlot(t *testing.T) {
	sizes := []int64{64 << 10, 64 << 10, 64 << 10, 64 << 10, 64 << 10, 64 << 10}
	m, store, targets := heldChunk2033(t, sizes)
	hold, _ := heldSizes2033(m)
	for _, workers := range []int{1, DefaultRestoreConcurrency} {
		t.Run(fmt.Sprintf("%d in flight", workers), func(t *testing.T) {
			store.gets = 0
			se := NewSelectiveExtractor(m, store, 0).SetBucket("test-bucket").SetConcurrency(workers)
			se.bufferCap = hold + (16 << 10) // the hold, and less than a frame's decode
			ctx := deadlineCtx(t, 20*time.Second)
			stats, err := se.BatchRestore(ctx, targets, t.TempDir())
			require.NoError(t, ctx.Err(), "a held chunk's group waited for room its hold kept")
			require.NoError(t, err)
			require.Zero(t, stats.Failed, "%v", stats.Errors)
			assert.Equal(t, int64(len(targets)), stats.Restored)
			assert.Equal(t, int64(1), stats.ChunksDownloaded)
			assert.Equal(t, hold, se.bufferedPeak.Load(), "the hold alone: every decode was in its slot")
			assert.Zero(t, se.buffered.Load())
		})
	}
}

// TestBatchRestore_WholeAnswersSentAtOnceStayUnderTheCap pins #2028 review
// round 2's input for #2033 (aff52d6's probe): once a chunk's first GET has
// failed twice, its groups each send their own GET at once, and an endpoint
// that ignores Range answers each with the whole chunk, 16 of them in flight.
// Each counts against the cap, so no more are read at once than fit. While
// other groups of the chunk are fetching, no answer becomes its hold: at a
// cap with no room for a second whole answer beside it, they would wait for
// the room it takes, and it would be given back only once they are done.
//
// #2033 review round 4 (aff52d6's Info 1): whether another group was still
// fetching when the first whole answer came depended on timing, so a hold
// made while others fetched went unseen in one batch run of the pins. The
// first GET answered now waits for the next to be sent.
func TestBatchRestore_WholeAnswersSentAtOnceStayUnderTheCap(t *testing.T) {
	sizes := make([]int64, 16)
	for i := range sizes {
		sizes[i] = 64 << 10
	}
	m, store, targets := heldChunk2033(t, sizes)
	hold, _ := heldSizes2033(m)
	for _, c := range []struct {
		name   string
		cap    int64
		atOnce int
	}{
		{"one fits", hold + hold/2, 1},
		{"two fit", 2*hold + hold/2, 2},
	} {
		t.Run(c.name, func(t *testing.T) {
			store.gets, store.peak = 0, 0
			store.failFirst, store.pair = 2, make(chan struct{})
			se := NewSelectiveExtractor(m, store, 0).SetBucket("test-bucket").SetConcurrency(len(sizes))
			se.bufferCap = c.cap
			ctx := deadlineCtx(t, 20*time.Second)
			stats, err := se.BatchRestore(ctx, targets, t.TempDir())
			require.NoError(t, ctx.Err(), "a group waited for room a hold of its own chunk took")
			require.NoError(t, err)
			assert.Equal(t, int64(2), stats.Failed, "the two groups whose GETs failed: %v", stats.Errors)
			assert.Equal(t, int64(len(targets)-2), stats.Restored)
			assert.LessOrEqual(t, store.peakReading(), c.atOnce, "whole answers read at once")
			assert.LessOrEqual(t, se.bufferedPeak.Load(), se.bufferCap)
			assert.Zero(t, se.buffered.Load())
		})
	}
}

// TestWholeChunks_AHoldsBytesAreGivenBackAfterItsLastGroup pins the hold's
// accounting: the answer kept for a chunk's other groups owns the bytes its
// group reserved, and they are given back once, after the chunk's last group
// is done. The decode slot admits one group at a time.
func TestWholeChunks_AHoldsBytesAreGivenBackAfterItsLastGroup(t *testing.T) {
	chunk := &ChunkEntry{S3Key: "k"}
	groups := []*frameGroup{
		{chunk: chunk, frame: &FrameEntry{UncompressedSize: 10}},
		{chunk: chunk, frame: &FrameEntry{UncompressedSize: 30, CompressedOffset: 1}},
		{chunk: chunk, frame: &FrameEntry{UncompressedSize: 20, CompressedOffset: 2}},
	}
	var given []int64
	w := newWholeChunks(groups, func(n int64) { given = append(given, n) })
	assert.Equal(t, int64(30), w.slot("k"), "the chunk's largest frame")

	ctx := t.Context()
	whole := []byte("the whole chunk")
	body, partial, fetched, held, err := w.frame(ctx, "k", func() ([]byte, bool, error) { return whole, false, nil },
		func() int64 { return 1000 })
	require.NoError(t, err)
	assert.True(t, fetched && held && !partial, "the first answer is held")
	assert.Equal(t, whole, body)
	body, _, fetched, held, err = w.frame(ctx, "k", func() ([]byte, bool, error) { panic("the chunk is held") }, nil)
	require.NoError(t, err)
	assert.False(t, fetched || held, "served from the hold")
	assert.Equal(t, whole, body)

	leave, reserved, err := w.inSlot(ctx, "k")
	require.NoError(t, err)
	assert.Equal(t, int64(1000), reserved, "the slot is within the hold's reservation")
	short, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	_, _, err = w.inSlot(short, "k")
	assert.ErrorIs(t, err, context.DeadlineExceeded, "one group in the slot at a time")
	leave()

	w.done("k")
	w.done("k")
	assert.Empty(t, given, "held while the chunk has groups left")
	w.done("k")
	assert.Equal(t, []int64{1000}, given, "given back once, after the last")
	assert.Zero(t, w.held)
}

// liveHeapPeak runs restore while it collects the heap's garbage, one cycle
// after another, and reads the heap after each. It returns the most the heap
// held when a cycle began, above what it held before restore, and how many
// collections it read.
//
// The heap after a cycle is what was reachable when its marking began, and
// all that was allocated since: an object allocated while a cycle marks is
// marked with it, and survives it (gcmarknewobject), so /gc/heap/live:bytes
// counts it too. A cycle made long by load let that grow past the test's
// limit (#2440 merge-test: 128.2 MiB, of a restore that reserved 56). So what
// the heap gained during each cycle, /gc/heap/allocs:bytes from before the
// cycle to after it, is taken off its reading. What is left is what was
// allocated before the cycle's first read and not freed by its sweep: what
// restore held when the cycle began, never more, whatever the load. The
// garbage heapPeak also counts isn't in it (#2436).
//
// It can read less than was held, three ways: what is allocated between
// the first read and the cycle's start isn't counted, live or not, and load
// that holds up this goroutine there makes that window longer; small
// objects' allocations are counted a span at a time, so a few MiB of them
// can lag (an 8 MiB frame is counted at once); and the min clamp reads a
// cycle that gained more than the heap holds as nothing. None of them makes
// a restore that holds too much at a cycle's start pass unseen for good:
// what was allocated in the window and is still held is counted at the next
// cycle's start. So a low reading can only make the check miss a hold
// briefer than a cycle, never fail a restore that holds what it reserves.
//
// It sees only what is held as a cycle begins. A cycle made long by load
// sees less of what is held briefly, so it is checked against a limit near
// what restore reserves, not twice the cap.
func liveHeapPeak(restore func()) (peak uint64, collections int) {
	sample := []metrics.Sample{{Name: "/memory/classes/heap/objects:bytes"}, {Name: "/gc/heap/allocs:bytes"}}
	read := func() (objects, allocs uint64) {
		metrics.Read(sample)
		return sample[0].Value.Uint64(), sample[1].Value.Uint64()
	}
	runtime.GC()
	base, _ := read()
	var most uint64
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			_, before := read()
			runtime.GC()
			objects, after := read()
			most = max(most, objects-min(objects, after-before))
			collections++
			select {
			case <-done:
				return
			default:
			}
		}
	}()
	restore()
	close(done)
	wg.Wait()
	if most < base {
		return 0, collections
	}
	return most - base, collections
}

// TestBatchRestore_HeldChunksStayUnderTheBufferCap: chunks held for their
// other frame groups count against the cap. An endpoint that ignores Range
// answers each chunk whole, and #2028 holds it while its groups are in
// flight, up to one more chunk than there are groups in flight, which
// nothing counted: 8 chunks of four 8 MiB frames, 16 groups in flight, held
// 5 chunks at once, 160 MiB, under a 64 MiB cap. Held and counted, what the
// restore holds stays within what it reserves. It restores 256 MiB, so
// -short skips it.
//
// #2436, #2440: the heap is read as each of a run of collections begins
// (liveHeapPeak), which neither the garbage heapPeak counted nor what restore
// allocates during a cycle inflates. Read after each collection instead,
// load let the reading reach 176.2 MiB, over twice the cap, in 7 of 157 runs
// under load. Read as a cycle begins, the same restore reads the 56.0 MiB
// it reserves and 0.1 more, in every run, so the limit is what it reserved
// and half an 8 MiB frame. With its holds left uncounted (a hold gives back
// the reservation it takes), it reads a whole frame or more over what it
// reserves: as little as 72.1 MiB at a load average of 59 to 79, only 0.1
// MiB over a limit of the cap and one frame, and under twice the cap's, 11
// of 60 runs passed.
func TestBatchRestore_HeldChunksStayUnderTheBufferCap(t *testing.T) {
	if testing.Short() {
		t.Skip("restores 256 MiB")
	}
	const frame = 8 << 20
	m, store, targets := framedChunks2033(t, 8, 4, frame, false)
	se := NewSelectiveExtractor(m, store, 0).SetBucket("test-bucket")
	se.bufferCap = 64 << 20
	var stats *RestoreStats
	var err error
	peak, collections := liveHeapPeak(func() { stats, err = se.BatchRestore(heapCtx(t), targets, t.TempDir()) })
	require.NoError(t, err)
	require.Zero(t, stats.Failed, "%v", stats.Errors)
	assert.Equal(t, int64(len(targets)), stats.Restored)
	assert.Equal(t, int64(len(m.Chunks)), stats.ChunksDownloaded, "each chunk sent once")
	reserved := uint64(se.bufferedPeak.Load())
	limit := reserved + frame/2
	mib := func(n uint64) float64 { return float64(n) / (1 << 20) }
	t.Logf("peak heap above the start as a collection began: %.1f MiB, over %d collections, reserved at most %.1f MiB "+
		"(limit %.1f MiB, margin %.1f MiB)", mib(peak), collections, mib(reserved), mib(limit), mib(limit)-mib(peak))
	assert.Less(t, peak, limit, "the restore held %.1f MiB at once, reserving %.1f", mib(peak), mib(reserved))
	assert.LessOrEqual(t, se.bufferedPeak.Load(), se.bufferCap)
	assert.Zero(t, se.buffered.Load())
}
