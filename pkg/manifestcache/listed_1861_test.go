package manifestcache

import (
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestSave_RecordsListedAndEmptied pins #1861: an entry records the S3 time
// of its version's manifest and the versions the writer judged emptied by a
// balance, as Save was given them, in UTC and sorted. Load hands them back,
// and so does LoadExpired. Save keeps none of the entry it replaces, so a
// cycle that doesn't give them records none, and leaves them out of the
// JSON, as an entry written before them reads. A refresh keeps them.
func TestSave_RecordsListedAndEmptied(t *testing.T) {
	s := newTestStore(t)
	k := testKey()
	listed := time.Date(2026, 12, 7, 15, 4, 5, 0, time.FixedZone("PST", -8*3600))

	require.NoError(t, s.Save(k, version("v1", ""), "0.52.0", WithListed(listed), WithEmptied([]string{"v0b", "v0a"})))
	_, rec, err := s.LoadRecorded(k, 0)
	require.NoError(t, err)
	assert.True(t, rec.Listed.Equal(listed))
	assert.Equal(t, time.UTC, rec.Listed.Location())
	assert.Equal(t, []string{"v0a", "v0b"}, rec.Emptied)

	e, err := s.entry(k)
	require.NoError(t, err)
	e.CachedAt = time.Now().Add(-DefaultMaxAge - time.Hour).UTC()
	require.NoError(t, s.write(k, e))
	_, rec, err = s.LoadExpired(k)
	require.NoError(t, err)
	assert.True(t, rec.Listed.Equal(listed), "an expired entry has them too")
	assert.Equal(t, []string{"v0a", "v0b"}, rec.Emptied)
	require.NoError(t, s.Refresh(k, "v1", []string{"v1"}, nil))
	_, rec, err = s.LoadRecorded(k, 0)
	require.NoError(t, err)
	assert.True(t, rec.Listed.Equal(listed), "a refresh keeps them")
	assert.Equal(t, []string{"v0a", "v0b"}, rec.Emptied)

	require.NoError(t, s.Save(k, version("v2", "v1"), "0.52.0"))
	_, rec, err = s.LoadRecorded(k, 0)
	require.NoError(t, err)
	assert.True(t, rec.Listed.IsZero(), "none given, none kept")
	assert.Empty(t, rec.Emptied)
	data, err := os.ReadFile(s.EntryPath(k))
	require.NoError(t, err)
	var fields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(data, &fields))
	assert.NotContains(t, fields, "listed")
	assert.NotContains(t, fields, "emptied")
}
