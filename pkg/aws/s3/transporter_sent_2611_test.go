package s3

import (
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestCountSent counts the bytes read from an upload's body (#2611), the
// figure Upload reports its throughput, tracing and log lines from. A body
// that can seek still can, as the transfer manager seeks one to learn its
// length, and a seek reads nothing; one that can't isn't made to seem to.
func TestCountSent(t *testing.T) {
	t.Run("a body that can seek", func(t *testing.T) {
		r, c := countSent(strings.NewReader("cargoship-test 2611"))
		s, ok := r.(io.Seeker)
		require.True(t, ok, "the transfer manager seeks the body to learn its length")
		end, err := s.Seek(0, io.SeekEnd)
		require.NoError(t, err)
		assert.Equal(t, int64(19), end)
		_, err = s.Seek(0, io.SeekStart)
		require.NoError(t, err)
		assert.Zero(t, c.n, "a seek sends nothing")
		got, err := io.ReadAll(r)
		require.NoError(t, err)
		assert.Equal(t, "cargoship-test 2611", string(got))
		assert.Equal(t, int64(19), c.n)
	})
	t.Run("a streamed body", func(t *testing.T) {
		r, c := countSent(io.MultiReader(strings.NewReader("cargoship-"), strings.NewReader("test 2611")))
		_, ok := r.(io.Seeker)
		assert.False(t, ok)
		_, ok = r.(io.ReaderAt)
		assert.False(t, ok)
		got, err := io.ReadAll(r)
		require.NoError(t, err)
		assert.Equal(t, "cargoship-test 2611", string(got))
		assert.Equal(t, int64(19), c.n)
	})
	// #2611's review: the count is of each byte once, so a body the
	// transfer manager read again, after a seek back to retry a part, isn't
	// counted twice, which made the throughput, s3.bytes_transferred and
	// file.size twice the bytes stored.
	t.Run("a body read again after a seek back", func(t *testing.T) {
		r, c := countSent(strings.NewReader("cargoship-test 2611"))
		_, err := io.ReadAll(r)
		require.NoError(t, err)
		_, err = r.(io.Seeker).Seek(0, io.SeekStart)
		require.NoError(t, err)
		got, err := io.ReadAll(r)
		require.NoError(t, err)
		assert.Equal(t, "cargoship-test 2611", string(got))
		assert.Equal(t, int64(19), c.n, "each byte once")
	})
	// #2611's review: the counter hid io.ReaderAt, so a body that has it,
	// as a file has, lost a transfer manager's way of reading parts at
	// once. A range read at an offset is counted once with what a Read
	// read of it.
	t.Run("a body that can be read at an offset", func(t *testing.T) {
		r, c := countSent(strings.NewReader("cargoship-test 2611"))
		ra, ok := r.(io.ReaderAt)
		require.True(t, ok, "it still can")
		_, ok = r.(io.Seeker)
		require.True(t, ok)
		b := make([]byte, 4)
		n, err := ra.ReadAt(b, 15)
		require.NoError(t, err)
		assert.Equal(t, "2611", string(b[:n]))
		assert.Equal(t, int64(4), c.n)
		got, err := io.ReadAll(r)
		require.NoError(t, err)
		assert.Equal(t, "cargoship-test 2611", string(got))
		assert.Equal(t, int64(19), c.n, "the range read at 15 isn't counted again")
	})
	t.Run("a body read from past its start", func(t *testing.T) {
		body := strings.NewReader("cargoship-test 2611")
		_, err := body.Seek(10, io.SeekStart)
		require.NoError(t, err)
		r, c := countSent(body)
		_, err = r.(io.Seeker).Seek(0, io.SeekEnd)
		require.NoError(t, err)
		_, err = r.(io.Seeker).Seek(10, io.SeekStart)
		require.NoError(t, err)
		got, err := io.ReadAll(r)
		require.NoError(t, err)
		assert.Equal(t, "test 2611", string(got))
		assert.Equal(t, int64(9), c.n)
	})
	t.Run("none", func(t *testing.T) {
		r, c := countSent(nil)
		assert.Nil(t, r)
		assert.Zero(t, c.n)
	})
}
