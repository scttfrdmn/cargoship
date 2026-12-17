package staging

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"testing"
	"testing/iotest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// emptyReader returns no bytes and no error, for ever.
type emptyReader struct{}

func (emptyReader) Read([]byte) (int, error) { return 0, nil }

// TestReadPart reads a staging request's reader until the buffer is full or
// the reader ends (#2439), and keeps the reader's own errors.
func TestReadPart(t *testing.T) {
	part := []byte("cargoship-test 2439 part")
	boom := errors.New("cargoship-test 2439 read")
	for _, tc := range []struct {
		name string
		r    io.Reader
		size int
		want []byte
		err  error
	}{
		{"whole", bytes.NewReader(part), len(part), part, nil},
		{"short reads", iotest.HalfReader(bytes.NewReader(part)), len(part), part, nil},
		{"one byte a read", iotest.OneByteReader(bytes.NewReader(part)), len(part), part, nil},
		{"the last bytes with io.EOF", iotest.DataErrReader(bytes.NewReader(part)), len(part), part, nil},
		{"ends before the buffer is full", bytes.NewReader(part), len(part) + 10, part, nil},
		{"no bytes", bytes.NewReader(nil), len(part), nil, io.EOF},
		{"the reader's error", io.MultiReader(bytes.NewReader(part[:4]), iotest.ErrReader(boom)), len(part), part[:4], boom},
		{"the reader's own ErrUnexpectedEOF", iotest.ErrReader(io.ErrUnexpectedEOF), len(part), nil, io.ErrUnexpectedEOF},
		{"no progress", emptyReader{}, len(part), nil, io.ErrNoProgress},
	} {
		t.Run(tc.name, func(t *testing.T) {
			buf := make([]byte, tc.size)
			n, err := readPart(tc.r, buf)
			if tc.err != nil {
				require.ErrorIs(t, err, tc.err)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, string(tc.want), string(buf[:n]))
		})
	}
}

// TestPredictiveStager_StagesEachByteOfThePart pins #2439. StageChunks gave
// the request's reader to the boundary prediction, whose content analysis
// read it past 10 MiB, and the staging worker then read what was left with
// a single Read. A staged chunk held the part's bytes past the first 10 MiB
// or so; a part of 10 MiB or less wasn't staged at all, its request failing
// at EOF; and a reader that returns fewer bytes than asked, as a pipe or a
// network body does, staged only its first read. A staged chunk holds every
// byte of its part.
func TestPredictiveStager_StagesEachByteOfThePart(t *testing.T) {
	whole := func(b []byte) io.Reader { return bytes.NewReader(b) }
	short := func(b []byte) io.Reader { return iotest.HalfReader(bytes.NewReader(b)) }
	// A part of 10 MiB or less, and one over the analysis's 10 MiB, read in
	// short reads: the worker's reads then go on past the bytes the analysis
	// kept. One large case only (the review of #2478, N3): each takes about
	// 19 s under -race.
	for _, tc := range []struct {
		name string
		size int
		of   func([]byte) io.Reader
	}{
		{"whole reads", 64 << 10, whole},
		{"short reads", 64 << 10, short},
		{"short reads", 10<<20 + 64<<10 + 7, short},
	} {
		data := make([]byte, tc.size)
		for i := range data {
			data[i] = byte(1 + (i>>12)%251)
		}
		t.Run(fmt.Sprintf("%d bytes, %s", tc.size, tc.name), func(t *testing.T) {
			ps := newTestStager(t, context.Background(), DefaultStagingConfig())
			require.NoError(t, ps.Start())
			t.Cleanup(func() { _ = ps.Stop() })

			const stream = "archives/c.tar.zst-part-1"
			done := make(chan error, 1)
			require.NoError(t, ps.StageChunks(&StagingRequest{
				StreamID:     stream,
				Reader:       tc.of(data),
				ExpectedSize: int64(len(data)),
				ContentType:  "binary",
				Callback:     func(_ *StagedChunk, err error) { done <- err },
			}))
			// The worker reads and analyzes each byte of the part: under
			// -race the large one took about 19 s.
			select {
			case err := <-done:
				require.NoError(t, err, "the part is staged")
			case <-time.After(time.Minute):
				t.Fatal("the part wasn't staged")
			}
			got, err := ps.GetStagedChunk(stream)
			require.NoError(t, err)
			assert.Equal(t, len(data), len(got.Data), "the staged chunk holds each byte of the part")
			assert.True(t, bytes.Equal(data, got.Data), "and they are the part's")
		})
	}
}

// countingReader counts the bytes read of r.
type countingReader struct {
	r io.Reader
	n int
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += n
	return n, err
}

// TestPredictiveStager_RefusesBeforeItReads pins the review of #2478, N4:
// StageChunks analyzed a request's content, reading and keeping its first
// 10 MiB or so, before the buffer manager's admission refused it. A request
// the buffer refuses is refused before its reader is read.
func TestPredictiveStager_RefusesBeforeItReads(t *testing.T) {
	data := make([]byte, 2<<20)
	for _, tc := range []struct {
		name     string
		capMiB   int
		size     int64
		stop     bool
		wantType string
	}{
		{"over the cap", 1, int64(len(data)), false, "buffer_full"},
		{"a negative size", 8, -1, false, "invalid_request"},
		{"the manager ended", 8, int64(len(data)), true, "shut_down"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := DefaultStagingConfig()
			config.MaxBufferSizeMB = tc.capMiB
			ps := newTestStager(t, context.Background(), config)
			require.NoError(t, ps.Start())
			t.Cleanup(func() { _ = ps.Stop() })
			if tc.stop {
				require.NoError(t, ps.stagingBuffer.Shutdown())
			}
			r := &countingReader{r: bytes.NewReader(data)}
			err := ps.StageChunks(&StagingRequest{StreamID: "archives/c.tar.zst-part-1", Reader: r,
				ExpectedSize: tc.size, ContentType: "binary", Callback: func(*StagedChunk, error) {}})
			var se *StagingError
			require.ErrorAs(t, err, &se)
			assert.Equal(t, tc.wantType, se.Type)
			assert.Zero(t, r.n, "a request refused isn't read")
		})
	}
}

// TestAnalysisBufferSize: the stager sizes the buffer it keeps the analyzed
// bytes in for what the analysis reads, at most its 10 MiB and a window more
// (the review of #2478, N1). Grown from empty it doubled to 16 MiB.
func TestAnalysisBufferSize(t *testing.T) {
	for _, tc := range []struct {
		expected int64
		want     int
	}{
		{-1, 0},
		{0, 0},
		{64 << 10, 64 << 10},
		{10 << 20, 10 << 20},
		{10<<20 + 16<<10, 10<<20 + 16<<10},
		{16 << 20, 10<<20 + 16<<10},
		{5 << 40, 10<<20 + 16<<10},
	} {
		assert.Equal(t, tc.want, analysisBufferSize(tc.expected, 16), "%d bytes expected", tc.expected)
	}
}
