package manifestcache

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestStore_Like pins #1973's lookup: the entries that are k's but for their
// source path, for which same reports true, sorted by it. Another bucket,
// prefix or writer's entry isn't one, nor is k's own, nor a file that isn't
// an entry, nor one stored under another key's name. A store with no
// directory holds none.
func TestStore_Like(t *testing.T) {
	s := newTestStore(t)
	k := testKey()
	with := func(edit func(*Key)) Key {
		o := k
		edit(&o)
		return o
	}
	upper := func(o *Key) { o.SourcePath = strings.ToUpper(o.SourcePath) }
	title := func(o *Key) { o.SourcePath = "/share/Data" }
	for _, o := range []Key{
		k,
		with(upper),
		with(title),
		with(func(o *Key) { upper(o); o.Bucket = "other-bucket" }),
		with(func(o *Key) { upper(o); o.Prefix = "base/writers/other" }),
		with(func(o *Key) { upper(o); o.WriterID = "other" }),
		with(func(o *Key) { o.SourcePath = "/elsewhere" }),
	} {
		require.NoError(t, s.Save(o, testManifest(), "0.52.0"))
	}
	require.NoError(t, os.WriteFile(filepath.Join(s.Dir(), "notes.json"), []byte(`{"key":{}}`), 0o600))
	moved := with(func(o *Key) { o.SourcePath = "/share/dATA" })
	require.NoError(t, s.Save(moved, testManifest(), "0.52.0"))
	require.NoError(t, os.Rename(filepath.Join(s.Dir(), moved.filename()),
		filepath.Join(s.Dir(), with(func(o *Key) { o.SourcePath = "/share/other" }).filename())))

	same := func(p string) bool { return strings.EqualFold(p, k.SourcePath) }
	got, err := s.Like(k, same)
	require.NoError(t, err)
	assert.Equal(t, []Key{with(upper), with(title)}, got)

	t.Run("no directory", func(t *testing.T) {
		gone, err := NewStore(filepath.Join(t.TempDir(), "none"))
		require.NoError(t, err)
		got, err := gone.Like(k, same)
		require.NoError(t, err)
		assert.Empty(t, got)
	})
}
