package cost

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var (
	errBusy  = errors.New("busy")
	errFatal = errors.New("fatal")
)

func isBusy(err error) bool { return errors.Is(err, errBusy) }

func TestRetryTransient(t *testing.T) {
	t.Run("retries a transient error until it clears", func(t *testing.T) {
		calls := 0
		err := retryTransient(time.Second, isBusy, func() error {
			calls++
			if calls < 4 {
				return errBusy
			}
			return nil
		})
		require.NoError(t, err)
		assert.Equal(t, 4, calls)
	})
	t.Run("returns any other error at once", func(t *testing.T) {
		calls := 0
		err := retryTransient(time.Second, isBusy, func() error { calls++; return errFatal })
		assert.ErrorIs(t, err, errFatal)
		assert.Equal(t, 1, calls)
	})
	t.Run("gives up after the window with the last error", func(t *testing.T) {
		start := time.Now()
		err := retryTransient(30*time.Millisecond, isBusy, func() error { return errBusy })
		assert.ErrorIs(t, err, errBusy)
		assert.Less(t, time.Since(start), time.Second)
	})
}

func TestIsTransientFileError_NotForOrdinaryErrors(t *testing.T) {
	assert.False(t, isTransientFileError(nil))
	assert.False(t, isTransientFileError(os.ErrNotExist))
	assert.False(t, isTransientFileError(errFatal))
}

func TestRemoveStoreFile(t *testing.T) {
	p := filepath.Join(t.TempDir(), "x.lock")
	require.NoError(t, os.WriteFile(p, []byte("1\n"), 0600))
	require.NoError(t, removeStoreFile(p))
	_, err := os.Stat(p)
	assert.True(t, os.IsNotExist(err))
	assert.NoError(t, removeStoreFile(p), "already gone is not an error")
}

// countingReader counts what is read of r.
type countingReader struct {
	r io.Reader
	n int
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += n
	return n, err
}

// TestReadBounded: a budget store document is read to at most the bound
// (#3003). One over it is refused unread when its size says so, and else
// once a read past the bound finds more; either way none of it is used.
func TestReadBounded(t *testing.T) {
	assert.Equal(t, storeDocBound, maxStoreDocBytes, "the bound the store tests plant documents over")
	for name, tc := range map[string]struct {
		body   string
		size   int64
		ok     bool
		unread bool
	}{
		"at the bound":                   {body: "12345678", size: 8, ok: true},
		"at the bound, its size unknown": {body: "12345678", size: -1, ok: true},
		"over it, by its size":           {body: "123456789", size: 9, unread: true},
		"over it, its size unknown":      {body: "123456789", size: -1},
		"over it, its size understated":  {body: "123456789", size: 4},
	} {
		t.Run(name, func(t *testing.T) {
			r := &countingReader{r: strings.NewReader(tc.body)}
			data, err := readBounded(r, tc.size, 8)
			if tc.ok {
				require.NoError(t, err)
				assert.Equal(t, tc.body, string(data))
				return
			}
			require.ErrorIs(t, err, ErrBudgetStoreCorrupt, "a document that can't be used")
			assert.True(t, isStoreDocTooLarge(err))
			assert.Nil(t, data, "none of it is used")
			if tc.unread {
				assert.Zero(t, r.n, "refused unread")
				assert.Contains(t, err.Error(), "it holds 9 bytes, over the 8 bytes")
				return
			}
			assert.Equal(t, 9, r.n, "read no further than one byte past the bound")
			assert.Contains(t, err.Error(), "it holds more than 8 bytes, over the 8 bytes")
		})
	}
	t.Run("a read that fails is its error", func(t *testing.T) {
		_, err := readBounded(io.MultiReader(strings.NewReader("1234"), iotestErrReader{}), -1, 8)
		require.ErrorIs(t, err, errFatal)
		assert.False(t, isStoreDocTooLarge(err))
	})
}

// iotestErrReader fails every read with errFatal.
type iotestErrReader struct{}

func (iotestErrReader) Read([]byte) (int, error) { return 0, errFatal }

// TestReadStoreFile_OverTheBound: a file over the bound is refused by its
// size, before any of it is read; one at it is read whole.
func TestReadStoreFile_OverTheBound(t *testing.T) {
	dir := t.TempDir()
	at := filepath.Join(dir, "at.json")
	over := filepath.Join(dir, "over.json")
	overSize(t, over)
	require.NoError(t, os.WriteFile(at, []byte("{}"), 0o600))
	data, err := readStoreFile(at)
	require.NoError(t, err)
	assert.Equal(t, "{}", string(data))
	_, err = readStoreFile(over)
	require.ErrorIs(t, err, ErrBudgetStoreCorrupt)
	assert.Contains(t, err.Error(), overBound)
	assert.Contains(t, err.Error(), "To tell whether cargoship wrote it, look at how it starts and at its size")
	_, err = readStoreFile(filepath.Join(dir, "absent.json"))
	assert.True(t, os.IsNotExist(err), "a missing file is still not-exist: %v", err)
}
