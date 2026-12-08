package manifestcache

import (
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRecordPruned pins #1984's record: the versions a cycle found with
// objects under their roots but no final manifest, recorded in place,
// sorted and once each, with the entry's age and everything else left as
// they are. An entry that now describes another version isn't changed, and
// none recorded leaves the field out of the JSON, as an entry written
// before it reads.
func TestRecordPruned(t *testing.T) {
	s := newTestStore(t)
	k := testKey()
	listed := time.Date(2026, 12, 7, 15, 4, 5, 0, time.UTC)
	require.NoError(t, s.Save(k, version("v2", "v1"), "0.52.0", WithListed(listed), WithEmptied([]string{"v0"})))
	before, err := s.entry(k)
	require.NoError(t, err)

	require.NoError(t, s.RecordPruned(k, "v2", []string{"v1b", "v1a", "v1b"}))
	_, rec, err := s.LoadRecorded(k, 0)
	require.NoError(t, err)
	assert.Equal(t, []string{"v1a", "v1b"}, rec.Pruned)
	after, err := s.entry(k)
	require.NoError(t, err)
	assert.True(t, after.CachedAt.Equal(before.CachedAt), "the entry's age is its own")
	assert.True(t, rec.Listed.Equal(listed))
	assert.Equal(t, []string{"v0"}, rec.Emptied)

	err = s.RecordPruned(k, "v3", []string{"v2"})
	require.Error(t, err, "the entry describes v2")
	assert.Contains(t, err.Error(), "now describes upload v2, not v3")
	_, rec, err = s.LoadRecorded(k, 0)
	require.NoError(t, err)
	assert.Equal(t, []string{"v1a", "v1b"}, rec.Pruned, "unchanged")

	require.NoError(t, s.RecordPruned(k, "v2", nil))
	data, err := os.ReadFile(s.EntryPath(k))
	require.NoError(t, err)
	var fields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(data, &fields))
	assert.NotContains(t, fields, "pruned", "none recorded, none written")

	t.Run("no entry", func(t *testing.T) {
		assert.Error(t, newTestStore(t).RecordPruned(testKey(), "v1", []string{"v0"}))
	})
}

// TestSave_KeepsPrunedForAVersionBuiltOnTheEntrys pins that the entry Save
// writes keeps the versions the one it replaces recorded pruned (#1984) when
// the version saved is that entry's or built on it, and none otherwise: a
// full version reads no other version's root.
func TestSave_KeepsPrunedForAVersionBuiltOnTheEntrys(t *testing.T) {
	for _, tc := range []struct {
		name string
		save func(s *Store, k Key) error
		want []string
	}{
		{"the entry's version saved again", func(s *Store, k Key) error {
			return s.Save(k, version("v2", "v1"), "0.52.0")
		}, []string{"v0"}},
		{"a version built on it", func(s *Store, k Key) error {
			return s.Save(k, version("v3", "v2"), "0.52.0")
		}, []string{"v0"}},
		{"a full version", func(s *Store, k Key) error {
			return s.Save(k, version("v3", ""), "0.52.0")
		}, nil},
		{"a version built on another", func(s *Store, k Key) error {
			return s.Save(k, version("v3", "vx"), "0.52.0")
		}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestStore(t)
			k := testKey()
			require.NoError(t, s.Save(k, version("v2", "v1"), "0.52.0"))
			require.NoError(t, s.RecordPruned(k, "v2", []string{"v0"}))
			require.NoError(t, tc.save(s, k))
			_, rec, err := s.LoadRecorded(k, 0)
			require.NoError(t, err)
			assert.Equal(t, tc.want, rec.Pruned)
		})
	}
}
