package manifestcache

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestRecordChain_KeepsTheTimeCached pins #2012's review: a cycle that finds
// the chain its entry records cut short by a `dataset prune`, or reads the
// chain of an entry that records none, records it as Refresh does, but the
// entry expires when it would have. The caller listed none of the data
// objects it names. As for Refresh, an entry that now describes another
// version isn't changed, and the chain must start at the entry's version.
func TestRecordChain_KeepsTheTimeCached(t *testing.T) {
	s := newTestStore(t)
	k := testKey()
	require.NoError(t, s.Save(k, version("v1", ""), "0.52.0"))
	require.NoError(t, s.Save(k, version("v2", "v1"), "0.52.0"))
	require.NoError(t, s.Save(k, version("v3", "v2"), "0.52.0"))
	e, err := s.entry(k)
	require.NoError(t, err)
	cachedAt := time.Now().Add(-time.Hour).UTC().Truncate(time.Second)
	e.CachedAt = cachedAt
	require.NoError(t, s.write(k, e))

	stamps := map[string]manifest.ObjectStamp{"v3": stampOf("v3", "compacted"), "v1": stampOf("v1", "pruned")}
	require.NoError(t, s.RecordChain(k, "v3", []string{"v3"}, stamps))
	e, err = s.entry(k)
	require.NoError(t, err)
	assert.Equal(t, []string{"v3"}, e.Chain)
	assert.Equal(t, map[string]manifest.ObjectStamp{"v3": stampOf("v3", "compacted")}, e.Stamps,
		"the stamps of the chain's versions only")
	assert.True(t, e.CachedAt.Equal(cachedAt), "CachedAt = %v, want %v, as before", e.CachedAt, cachedAt)
	// So it expires an age after it was cached, not after the record.
	_, err = s.Load(k, 30*time.Minute)
	require.ErrorIs(t, err, ErrExpired, "an hour old, it has expired for an age of 30 minutes")
	m, err := s.Load(k, 2*time.Hour)
	require.NoError(t, err)
	assert.Equal(t, "v3", m.UploadID)

	err = s.RecordChain(k, "v2", []string{"v2", "v1"}, nil)
	require.Error(t, err, "the entry describes v3")
	assert.Contains(t, err.Error(), "record chain")
	require.Error(t, s.RecordChain(k, "v3", nil, nil))
	require.Error(t, s.RecordChain(k, "v3", []string{"v2"}, nil))
	e, err = s.entry(k)
	require.NoError(t, err)
	assert.Equal(t, []string{"v3"}, e.Chain, "a refused record changes nothing")

	// An expired entry stays expired.
	e.CachedAt = time.Now().Add(-DefaultMaxAge - 24*time.Hour).UTC()
	require.NoError(t, s.write(k, e))
	require.NoError(t, s.RecordChain(k, "v3", []string{"v3"}, nil))
	_, err = s.Load(k, 0)
	require.ErrorIs(t, err, ErrExpired)
}

// TestRecordChainUnread_IsTheEntrysVersions pins N2 of #2016's review: a
// writer that can't read its manifests records, in an entry that records no
// chain, why the chain of its version couldn't be read, so it doesn't ask
// again on every cycle. The record keeps the time the entry was cached, is
// the entry's version's only, and goes once a chain is recorded or the next
// version is saved.
func TestRecordChainUnread_IsTheEntrysVersions(t *testing.T) {
	s := newTestStore(t)
	k := testKey()
	require.NoError(t, s.Save(k, version("v1", ""), "0.51.1"))
	require.NoError(t, s.Save(k, version("v2", "v1"), "0.51.1"))
	e, err := s.entry(k)
	require.NoError(t, err)
	cachedAt := time.Now().Add(-time.Hour).UTC().Truncate(time.Second)
	e.CachedAt, e.Chain = cachedAt, nil // as one written before v0.52.0
	require.NoError(t, s.write(k, e))

	require.NoError(t, s.RecordChainUnread(k, "v2", "AccessDenied"))
	_, rec, err := s.LoadRecorded(k, 2*time.Hour)
	require.NoError(t, err)
	assert.Equal(t, "AccessDenied", rec.ChainUnread)
	assert.Empty(t, rec.Chain)
	e, err = s.entry(k)
	require.NoError(t, err)
	assert.True(t, e.CachedAt.Equal(cachedAt), "CachedAt = %v, want %v, as before", e.CachedAt, cachedAt)

	err = s.RecordChainUnread(k, "v1", "AccessDenied")
	require.Error(t, err, "the entry describes v2")
	assert.Contains(t, err.Error(), "record chain unread")
	require.Error(t, s.RecordChainUnread(k, "v2", ""), "a reason is needed")

	require.NoError(t, s.RecordChain(k, "v2", []string{"v2", "v1"}, nil))
	_, rec, err = s.LoadRecorded(k, 2*time.Hour)
	require.NoError(t, err)
	assert.Empty(t, rec.ChainUnread, "a recorded chain clears it")
	require.Error(t, s.RecordChainUnread(k, "v2", "AccessDenied"), "the entry records the chain")

	e, err = s.entry(k)
	require.NoError(t, err)
	e.Chain = nil
	require.NoError(t, s.write(k, e))
	require.NoError(t, s.RecordChainUnread(k, "v2", "AccessDenied"))
	require.NoError(t, s.Save(k, version("v3", "v2"), "0.52.0"))
	_, rec, err = s.LoadRecorded(k, 0)
	require.NoError(t, err)
	assert.Empty(t, rec.ChainUnread, "the next version's entry is another version's")
}
