package manifest

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestAddOpenedFile pins #1755's AddOpenedFile: the file the caller opened is
// hashed, under the path given, as AddFile hashes the path.
func TestAddOpenedFile(t *testing.T) {
	dir := t.TempDir()
	a, b := filepath.Join(dir, "a"), filepath.Join(dir, "b")
	require.NoError(t, os.WriteFile(a, []byte("cargoship-test 1755 same"), 0o600))
	require.NoError(t, os.WriteFile(b, []byte("cargoship-test 1755 same"), 0o600))
	idx := NewFileDeduplicationIndex()

	dup, loc, err := idx.AddFile(a, -1, -1, "")
	require.NoError(t, err)
	assert.False(t, dup)
	assert.Nil(t, loc)

	f, err := os.Open(b) //nolint:gosec // a test fixture
	require.NoError(t, err)
	defer func() { _ = f.Close() }()
	dup, loc, err = idx.AddOpenedFile(f, b, -1, -1, "")
	require.NoError(t, err)
	assert.True(t, dup, "b has a's content")
	require.NotNil(t, loc)
	assert.Equal(t, a, loc.Path)

	require.NoError(t, f.Close())
	_, _, err = idx.AddOpenedFile(f, b, -1, -1, "")
	require.Error(t, err, "a closed file can't be hashed")
	assert.Contains(t, err.Error(), b)
}

// TestHashCache_GetOrComputeFrom pins #1755's GetOrComputeFrom: open's error
// is returned even when the path has a cached hash, a cached hash is used
// while the opened file's size and time are the entry's, and a stale one, of
// another size or another time, is computed again.
func TestHashCache_GetOrComputeFrom(t *testing.T) {
	p := filepath.Join(t.TempDir(), "f")
	require.NoError(t, os.WriteFile(p, []byte("cargoship-test 1755 v1"), 0o600))
	c, err := NewHashCache("")
	require.NoError(t, err)
	open := func() (*os.File, error) { return os.Open(p) } //nolint:gosec // a test fixture

	h1, err := c.GetOrComputeFrom(p, open)
	require.NoError(t, err)
	want, err := ComputeContentHash(p)
	require.NoError(t, err)
	assert.Equal(t, want, h1)

	refused := errors.New("cargoship-test: refused")
	_, err = c.GetOrComputeFrom(p, func() (*os.File, error) { return nil, refused })
	assert.ErrorIs(t, err, refused, "a refused open isn't answered from the cache")

	c.Set(p, "cached", int64(len("cargoship-test 1755 v1")), mtime(t, p))
	h, err := c.GetOrComputeFrom(p, open)
	require.NoError(t, err)
	assert.Equal(t, "cached", h, "an entry matching the opened file is used")

	require.NoError(t, os.WriteFile(p, []byte("cargoship-test 1755 v2, longer"), 0o600))
	h, err = c.GetOrComputeFrom(p, open)
	require.NoError(t, err)
	want, err = ComputeContentHash(p)
	require.NoError(t, err)
	assert.Equal(t, want, h, "a stale entry is computed again")

	// #1889: an entry of the opened file's size is stale too when its time
	// isn't the file's, as when a file is rewritten in place at the same size.
	c.Set(p, "cached", int64(len("cargoship-test 1755 v2, longer")), mtime(t, p).Add(-time.Second))
	h, err = c.GetOrComputeFrom(p, open)
	require.NoError(t, err)
	assert.Equal(t, want, h, "an entry of the file's size but another time is computed again")
}

func mtime(t *testing.T, p string) time.Time {
	t.Helper()
	fi, err := os.Stat(p)
	require.NoError(t, err)
	return fi.ModTime()
}
