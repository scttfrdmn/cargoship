package manifest

import (
	"bytes"
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestWaitBuffer pins the waits a frame group makes for room: it reserves
// when the bytes fit, waits while they don't, is woken when bytes are given
// back, takes more than the cap when nothing else is reserved, and gives up,
// reserving nothing, when its context ends.
func TestWaitBuffer(t *testing.T) {
	se := NewSelectiveExtractor(&Manifest{}, &frameStore2033{}, 0)
	se.bufferCap = 100
	ctx := context.Background()
	require.NoError(t, se.waitBuffer(ctx, 60))

	got := make(chan error)
	go func() { got <- se.waitBuffer(ctx, 50) }()
	select {
	case err := <-got:
		t.Fatalf("reserved past the cap: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	se.releaseBuffer(60)
	select {
	case err := <-got:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("not woken when the bytes were given back")
	}
	assert.Equal(t, int64(50), se.buffered.Load())

	short, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	go func() { got <- se.waitBuffer(short, 51) }()
	select {
	case err := <-got:
		assert.ErrorIs(t, err, context.DeadlineExceeded)
	case <-time.After(10 * time.Second):
		t.Fatal("the wait didn't end with its context")
	}
	assert.Equal(t, int64(50), se.buffered.Load(), "nothing reserved by a wait that gave up")

	se.releaseBuffer(50)
	alone, cancelAlone := context.WithTimeout(ctx, 10*time.Second)
	defer cancelAlone()
	require.NoError(t, se.waitBuffer(alone, 250), "more than the cap, alone")
	assert.Equal(t, int64(250), se.bufferedPeak.Load())
	assert.False(t, se.reserveBuffer(1), "nothing beside it")
	se.releaseBuffer(250)
	assert.Zero(t, se.buffered.Load())
}

// TestWaitBuffer_IsWokenByAnObjectGivenBack: a frame group waiting for room
// is woken when a group that read a whole object gives its bytes back, not
// only when another frame group does.
func TestWaitBuffer_IsWokenByAnObjectGivenBack(t *testing.T) {
	m, store, _ := tarChunks2024(t, 1, 4096)
	se := NewSelectiveExtractor(m, store, 0).SetBucket("test-bucket").SetPrefix("p")
	size := m.Chunks[0].CompressedSize
	se.bufferCap = size
	_, release, _, err := se.objectReader(context.Background(), m.Chunks[0].S3Key, &RestoreStats{})
	require.NoError(t, err)
	require.Equal(t, size, se.buffered.Load(), "the object is read whole")

	got := make(chan error)
	go func() { got <- se.waitBuffer(context.Background(), 1) }()
	select {
	case err := <-got:
		t.Fatalf("reserved past the cap: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	release()
	select {
	case err := <-got:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("not woken when the object's bytes were given back")
	}
	assert.Equal(t, int64(1), se.buffered.Load())
}

// TestReadSized pins how a frame's answer is read: into one buffer of the
// length it reports, read on only when the body runs past it, and as before
// when it reports none; never past the limit.
func TestReadSized(t *testing.T) {
	body := bytes.Repeat([]byte("cargoship-2033|"), 1000)
	n := int64(len(body))
	for _, c := range []struct {
		name     string
		reported int64
	}{{"as reported", n}, {"running past it", n - 100}, {"unreported", -1}} {
		t.Run(c.name, func(t *testing.T) {
			got, err := readSized(bytes.NewReader(body), c.reported, n+10, "chunk object k")
			require.NoError(t, err)
			assert.Equal(t, body, got)
			if c.reported == n {
				assert.Equal(t, len(got), cap(got), "one buffer of the length reported")
			}
		})
	}
	got, err := readSized(bytes.NewReader(body[:100]), n, n, "chunk object k")
	require.NoError(t, err, "a short body is the caller's to refuse, by the frame's length")
	assert.Equal(t, body[:100], got)
	_, err = readSized(bytes.NewReader(body), n-100, n-1, "chunk object k")
	assert.ErrorContains(t, err, fmt.Sprintf("chunk object k exceeds safety limit of %d bytes", n-1))
	_, err = readSized(bytes.NewReader(body), -1, n-1, "chunk object k")
	assert.ErrorContains(t, err, "exceeds safety limit")
}
