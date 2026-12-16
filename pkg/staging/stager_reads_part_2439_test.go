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
	// A part of 10 MiB or less, and one over the analysis's 10 MiB.
	for _, size := range []int{64 << 10, 10<<20 + 64<<10 + 7} {
		data := make([]byte, size)
		for i := range data {
			data[i] = byte(1 + (i>>12)%251)
		}
		for _, r := range []struct {
			name string
			of   func([]byte) io.Reader
		}{
			{"whole reads", func(b []byte) io.Reader { return bytes.NewReader(b) }},
			{"short reads", func(b []byte) io.Reader { return iotest.HalfReader(bytes.NewReader(b)) }},
		} {
			t.Run(fmt.Sprintf("%d bytes, %s", size, r.name), func(t *testing.T) {
				config := DefaultStagingConfig()
				// The memory monitor refuses a request once the heap passes
				// 0.8 of what the runtime holds, which these parts' copies
				// can reach under -race; that isn't what this tests.
				config.MemoryPressureThreshold = 1
				ps := newTestStager(t, context.Background(), config)
				require.NoError(t, ps.Start())
				t.Cleanup(func() { _ = ps.Stop() })

				const stream = "archives/c.tar.zst-part-1"
				done := make(chan error, 1)
				require.NoError(t, ps.StageChunks(&StagingRequest{
					StreamID:     stream,
					Reader:       r.of(data),
					ExpectedSize: int64(len(data)),
					ContentType:  "binary",
					Callback:     func(_ *StagedChunk, err error) { done <- err },
				}))
				select {
				case err := <-done:
					require.NoError(t, err, "the part is staged")
				case <-time.After(30 * time.Second):
					t.Fatal("the part wasn't staged")
				}
				got, err := ps.GetStagedChunk(stream)
				require.NoError(t, err)
				assert.Equal(t, len(data), len(got.Data), "the staged chunk holds each byte of the part")
				assert.True(t, bytes.Equal(data, got.Data), "and they are the part's")
			})
		}
	}
}
