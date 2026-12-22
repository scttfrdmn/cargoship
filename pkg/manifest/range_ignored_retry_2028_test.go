package manifest

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestBatchRestore_AChunkWhoseGETsKeepFailingSendsThemAtOnce pins #2028
// review round 2's low. A chunk's failed first GET was handed on to its next
// group and, when that group's GET failed too, on to the next. So the GETs of
// a chunk that an endpoint kept failing ran one at a time, while the chunk's
// other groups held their pool slots waiting, where before #1621 the pool sent
// up to 16 at once. With the SDK's retries of a 5xx, a chunk of 64 frames
// took about 64 times the retry time instead of about 4. A failed first GET is
// now handed on once. When the GET it is handed to fails too, the chunk's
// other groups send their GETs at once. A chunk whose first GET fails once is
// still sent whole once after it
// (TestBatchRestore_AFailedFirstAnswerLetsTheOthersAsk).
//
// The endpoint ignores Range and fails every GET. It fails the first two at
// once, and holds each later one until 3 are in flight or 10 s pass. The
// deadline is the failure path: sent one at a time, no GET is let go before
// it.
func TestBatchRestore_AChunkWhoseGETsKeepFailingSendsThemAtOnce(t *testing.T) {
	m, objects, targets := framedChunks(t, 1, 50, 6<<10)
	frames, _ := framesHoldingFiles(m)
	require.GreaterOrEqual(t, frames, int64(5), "two GETs one after the other, then 3 at once")

	errDown := errors.New("cargoship-test 2028: 503 Service Unavailable")
	var mu sync.Mutex
	inFlight := 0
	atOnce := make(chan struct{})
	deadline := make(chan struct{})
	timer := time.AfterFunc(10*time.Second, func() { close(deadline) })
	defer timer.Stop()
	var waitedOut atomic.Int64
	fail := func(_ string, n int) error {
		if n <= 2 {
			return errDown
		}
		mu.Lock()
		if inFlight++; inFlight == 3 {
			close(atOnce)
		}
		mu.Unlock()
		select {
		case <-atOnce:
		case <-deadline:
			waitedOut.Add(1)
		}
		return errDown
	}
	start := time.Now()
	stats, w, store := sharedRestore(t, m, objects, targets, false, DefaultRestoreConcurrency, fail)
	assert.Zero(t, waitedOut.Load(), "the chunk's GETs after its second ran one at a time (%v)", time.Since(start))
	assert.Equal(t, int64(len(targets)), stats.Failed, "every file of the chunk fails")
	assert.Equal(t, frames, store.totalGets(), "each frame group sent one GET")
	assert.Zero(t, w.held)
}

// TestBatchRestore_AnEndpointThatHonorsRangeIsNotWaitedOn pins #2028 review
// round 2's S7. Once an answer in the call is partial, the endpoint honors
// Range, and a group no longer waits for its chunk's first answer: it sends
// its own GET at once. With 2 groups in flight, the endpoint holds the second
// chunk's first GET until the chunk's second GET arrives. It would never
// arrive if that group waited, but for the hold's deadline, the failure path.
//
// #2721: the deadline ran from the test's start, so it counted the restore
// of the first chunk's 50 files too. On a Windows runner, whose file writes
// took about 180 ms each, that took about 9 s of the 10, so the hold began
// as the deadline passed and the test failed with nothing waited on. The
// deadline runs from the hold now, and is at least as long as the call took
// to reach it. The second GET needs the other group in flight to finish
// one frame group, a fraction of the first chunk's, so a runner slow enough
// to miss it is slow at that same scale.
func TestBatchRestore_AnEndpointThatHonorsRangeIsNotWaitedOn(t *testing.T) {
	m, objects, targets := framedChunks(t, 2, 50, 6<<10)
	frames, _ := framesHoldingFiles(m)
	second := m.Chunks[1].S3Key // groups start in chunk order
	require.Greater(t, second, m.Chunks[0].S3Key)

	arrived := make(chan struct{})
	var waitedOut atomic.Bool
	start := time.Now()
	fail := func(key string, n int) error {
		switch {
		case key != second:
		case n == 1:
			hold := time.NewTimer(max(10*time.Second, time.Since(start)))
			defer hold.Stop()
			select {
			case <-arrived:
			case <-hold.C:
				waitedOut.Store(true)
			}
		case n == 2:
			close(arrived)
		}
		return nil
	}
	stats, w, store := sharedRestore(t, m, objects, targets, true, 2, fail)
	assert.False(t, waitedOut.Load(), "the second chunk's second group waited for its first answer")
	require.Zero(t, stats.Failed, "%v", stats.Errors)
	assert.Equal(t, int64(len(targets)), stats.Restored)
	assert.Equal(t, frames, store.totalGets(), "each frame is sent once")
	assert.Zero(t, w.peak, "no answer was whole")
}
