package manifestcache

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// version is a manifest of upload id, built on prev ("" for a full version).
func version(id, prev string) *manifest.Manifest {
	m := testManifest()
	m.UploadID, m.PreviousManifestID = id, prev
	return m
}

// TestSave_RecordsTheChain: a full version starts the entry's chain, a
// version saved on top of the one before extends it, the same version saved
// again keeps it, and a version saved on top of any other has none, until the
// next full version (#1757).
func TestSave_RecordsTheChain(t *testing.T) {
	s := newTestStore(t)
	k := testKey()
	chain := func() []string {
		t.Helper()
		_, rec, err := s.LoadExpired(k)
		require.NoError(t, err)
		return rec.Chain
	}
	steps := []struct {
		id, prev string
		want     []string
		why      string
	}{
		{"v1", "", []string{"v1"}, "a full version starts it"},
		{"v2", "v1", []string{"v2", "v1"}, "built on the entry's version"},
		{"v2", "v1", []string{"v2", "v1"}, "the same version saved again"},
		{"v4", "v3", nil, "v3 isn't the entry's version, so the chain isn't known"},
		{"v5", "v4", nil, "nor on top of one that doesn't know it"},
		{"v6", "", []string{"v6"}, "a full version starts it again"},
	}
	for _, st := range steps {
		require.NoError(t, s.Save(k, version(st.id, st.prev), "0.52.0"))
		assert.Equal(t, st.want, chain(), "%s %s", st.id, st.why)
	}
}

// TestLoadExpired_AndRefresh: Load refuses an entry older than maxAge with
// ErrExpired. LoadExpired reads it, with its chain, and Refresh trusts it
// again, only for the version the caller listed, recording the chain the
// caller found (#1757, round 2).
func TestLoadExpired_AndRefresh(t *testing.T) {
	s := newTestStore(t)
	k := testKey()
	require.NoError(t, s.Save(k, version("v1", ""), "0.52.0"))
	e, err := s.entry(k)
	require.NoError(t, err)
	e.CachedAt = time.Now().Add(-DefaultMaxAge - 24*time.Hour).UTC()
	require.NoError(t, s.write(k, e))

	_, err = s.Load(k, 0)
	require.ErrorIs(t, err, ErrExpired)
	m, rec, err := s.LoadExpired(k)
	chain := rec.Chain
	require.NoError(t, err)
	assert.Equal(t, "v1", m.UploadID)
	assert.Equal(t, []string{"v1"}, chain)

	err = s.Refresh(k, "v2", []string{"v2"}, nil)
	require.Error(t, err, "the entry describes v1, not the version the caller listed")
	assert.Contains(t, err.Error(), "v1")
	_, err = s.Load(k, 0)
	require.ErrorIs(t, err, ErrExpired, "a refused refresh leaves it expired")

	require.Error(t, s.Refresh(k, "v1", nil, nil), "a refresh records the chain it found")
	require.Error(t, s.Refresh(k, "v1", []string{"v0"}, nil), "which starts at the entry's version")
	_, err = s.Load(k, 0)
	require.ErrorIs(t, err, ErrExpired)

	require.NoError(t, s.Refresh(k, "v1", []string{"v1"}, nil))
	m, err = s.Load(k, 0)
	require.NoError(t, err, "a refreshed entry is trusted again")
	assert.Equal(t, "v1", m.UploadID)
	_, rec, err = s.LoadExpired(k)
	chain = rec.Chain
	require.NoError(t, err)
	assert.Equal(t, []string{"v1"}, chain)
}

// TestRefresh_RecordsTheChainFound: a refresh replaces the chain the entry
// recorded with the one its caller found, as after a `dataset prune`
// compacted a version and removed the manifests before it (#1757 round 2).
func TestRefresh_RecordsTheChainFound(t *testing.T) {
	s := newTestStore(t)
	k := testKey()
	require.NoError(t, s.Save(k, version("v1", ""), "0.52.0"))
	require.NoError(t, s.Save(k, version("v2", "v1"), "0.52.0"))
	require.NoError(t, s.Save(k, version("v3", "v2"), "0.52.0"))
	_, rec, err := s.LoadExpired(k)
	chain := rec.Chain
	require.NoError(t, err)
	require.Equal(t, []string{"v3", "v2", "v1"}, chain)

	found := []string{"v3", "v2"}
	require.NoError(t, s.Refresh(k, "v3", found, nil))
	found[1] = "changed" // the entry keeps its own copy
	_, rec, err = s.LoadExpired(k)
	chain = rec.Chain
	require.NoError(t, err)
	assert.Equal(t, []string{"v3", "v2"}, chain)

	require.NoError(t, s.Save(k, version("v4", "v3"), "0.52.0"))
	_, rec, err = s.LoadExpired(k)
	chain = rec.Chain
	require.NoError(t, err)
	assert.Equal(t, []string{"v4", "v3", "v2"}, chain, "the next version extends the chain found")
}

// TestLoadExpired_RefusesWhatLoadRefusesForAnythingButAge: an entry Load
// refuses for anything but its age isn't ErrExpired, and LoadExpired and
// Refresh refuse it too (#1757).
func TestLoadExpired_RefusesWhatLoadRefusesForAnythingButAge(t *testing.T) {
	for _, c := range []struct {
		name   string
		mutate func(*Entry)
	}{
		{"an older schema", func(e *Entry) { e.SchemaVersion = SchemaVersion - 1 }},
		{"another destination", func(e *Entry) { e.Key.WriterID = "someone-else" }},
		{"a checksum mismatch", func(e *Entry) { e.ManifestSHA256 = "00" }},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := newTestStore(t)
			k := testKey()
			writeRawEntry(t, s, k, func(e *Entry) {
				e.CachedAt = time.Now().Add(-DefaultMaxAge - 24*time.Hour).UTC()
				c.mutate(e)
			})
			_, err := s.Load(k, 0)
			require.Error(t, err)
			assert.NotErrorIs(t, err, ErrExpired)
			_, _, err = s.LoadExpired(k)
			require.Error(t, err)
			require.Error(t, s.Refresh(k, "20261001-120000-abcd1234", []string{"20261001-120000-abcd1234"}, nil))
		})
	}
}
