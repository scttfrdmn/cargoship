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
		got, err := io.ReadAll(r)
		require.NoError(t, err)
		assert.Equal(t, "cargoship-test 2611", string(got))
		assert.Equal(t, int64(19), c.n)
	})
	t.Run("none", func(t *testing.T) {
		r, c := countSent(nil)
		assert.Nil(t, r)
		assert.Zero(t, c.n)
	})
}
