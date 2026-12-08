package manifestcache

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// createdAt is testManifest's manifest, created at at.
func createdAt(at time.Time) *manifest.Manifest {
	m := testManifest()
	m.CreatedAt = at
	return m
}

// TestStore_Like pins #1973's lookup: the entries that are k's but for their
// source path, for which same reports true. Another bucket, prefix or
// writer's entry isn't one, nor is k's own, nor a file that isn't an entry,
// nor one stored under another key's name. A store with no directory holds
// none.
//
// #2034 review L1: the entry of the version written last comes first, by its
// manifest's created_at, not by its source path, which named /share/DATA,
// the older dataset, before /share/Data. An entry whose manifest records no
// created_at is ordered by when it was cached.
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
	undated := func(o *Key) { o.SourcePath = "/share/dAta" }
	at := time.Date(2020, 1, 2, 3, 0, 0, 0, time.UTC)
	for _, o := range []struct {
		key Key
		m   *manifest.Manifest
	}{
		{k, createdAt(at.Add(3 * time.Hour))},
		{with(title), createdAt(at.Add(time.Hour))},
		{with(upper), createdAt(at)},
		{with(undated), testManifest()},
		{with(func(o *Key) { upper(o); o.Bucket = "other-bucket" }), createdAt(at.Add(2 * time.Hour))},
		{with(func(o *Key) { upper(o); o.Prefix = "base/writers/other" }), createdAt(at.Add(2 * time.Hour))},
		{with(func(o *Key) { upper(o); o.WriterID = "other" }), createdAt(at.Add(2 * time.Hour))},
		{with(func(o *Key) { o.SourcePath = "/elsewhere" }), createdAt(at.Add(2 * time.Hour))},
	} {
		require.NoError(t, s.Save(o.key, o.m, "0.52.0"))
	}
	require.NoError(t, os.WriteFile(filepath.Join(s.Dir(), "notes.json"), []byte(`{"key":{}}`), 0o600))
	moved := with(func(o *Key) { o.SourcePath = "/share/dATA" })
	require.NoError(t, s.Save(moved, createdAt(at.Add(2*time.Hour)), "0.52.0"))
	require.NoError(t, os.Rename(filepath.Join(s.Dir(), moved.filename()),
		filepath.Join(s.Dir(), with(func(o *Key) { o.SourcePath = "/share/other" }).filename())))

	same := func(p string) bool { return strings.EqualFold(p, k.SourcePath) }
	got, err := s.Like(k, same)
	require.NoError(t, err)
	assert.Equal(t, []Key{with(undated), with(title), with(upper)}, got,
		"the undated entry was cached now, after either manifest was created; then /share/Data's, the newer")

	t.Run("no directory", func(t *testing.T) {
		gone, err := NewStore(filepath.Join(t.TempDir(), "none"))
		require.NoError(t, err)
		got, err := gone.Like(k, same)
		require.NoError(t, err)
		assert.Empty(t, got)
	})
}
