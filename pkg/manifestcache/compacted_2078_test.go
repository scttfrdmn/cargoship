package manifestcache

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestCompactedOf pins the rule Refresh, RecordChain and Save keep an
// entry's Compacted by (#2078): the version the caller found compacted, which
// the chain ends at, or else the entry's while the chain still ends there.
func TestCompactedOf(t *testing.T) {
	for _, tc := range []struct {
		name     string
		chain    []string
		set, was string
		want     string
	}{
		{"set, the chain ends at it", []string{"v4", "v3"}, "v3", "", "v3"},
		{"set over another", []string{"v4", "v3"}, "v3", "v1", "v3"},
		{"kept while the chain ends at it", []string{"v5", "v4", "v3"}, "", "v3", "v3"},
		{"the chain ends elsewhere", []string{"v6"}, "", "v3", ""},
		{"set, the chain doesn't end at it", []string{"v4", "v3"}, "v4", "v3", ""},
		{"no chain", nil, "", "v3", ""},
		{"none", []string{"v2", "v1"}, "", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, CompactedOf(tc.chain, tc.set, tc.was))
		})
	}
}

// TestCompacted_RecordedAndKept pins Entry.Compacted (#2078). RecordChain
// and Refresh record it with CompactedAt, which the chain must end at, and
// keep it, without it, while the chain ends there. Save keeps it for a
// version built on the entry's, and the same version saved again; a full
// version clears it. It is omitted from an entry that has none, so an entry
// without it reads as one written before #2078.
func TestCompacted_RecordedAndKept(t *testing.T) {
	s := newTestStore(t)
	k := testKey()
	compacted := func() string {
		t.Helper()
		_, rec, err := s.LoadExpired(k)
		require.NoError(t, err)
		return rec.Compacted
	}
	require.NoError(t, s.Save(k, version("v1", ""), "0.52.0"))
	require.NoError(t, s.Save(k, version("v2", "v1"), "0.52.0"))
	require.NoError(t, s.Save(k, version("v3", "v2"), "0.52.0"))
	require.NoError(t, s.Save(k, version("v4", "v3"), "0.52.0"))
	assert.Empty(t, compacted())
	e, err := s.entry(k)
	require.NoError(t, err)
	raw, err := json.Marshal(e)
	require.NoError(t, err)
	assert.NotContains(t, string(raw), `"compacted"`, "omitted when none")

	err = s.RecordChain(k, "v4", []string{"v4", "v3"}, nil, CompactedAt("v4"))
	require.Error(t, err, "the chain ends at v3, not v4")
	assert.Contains(t, err.Error(), "doesn't end at upload v4")
	assert.Empty(t, compacted(), "a refused record changes nothing")

	require.NoError(t, s.RecordChain(k, "v4", []string{"v4", "v3"}, nil, CompactedAt("v3")))
	assert.Equal(t, "v3", compacted())
	require.NoError(t, s.Refresh(k, "v4", []string{"v4", "v3"}, nil))
	assert.Equal(t, "v3", compacted(), "kept while the chain ends at it")

	require.NoError(t, s.Save(k, version("v4", "v3"), "0.52.0"))
	assert.Equal(t, "v3", compacted(), "the same version saved again")
	require.NoError(t, s.Save(k, version("v5", "v4"), "0.52.0"))
	assert.Equal(t, "v3", compacted(), "a version built on the entry's")
	_, rec, err := s.LoadExpired(k)
	require.NoError(t, err)
	assert.Equal(t, []string{"v5", "v4", "v3"}, rec.Chain)

	require.NoError(t, s.Refresh(k, "v5", []string{"v5", "v4"}, nil, CompactedAt("v4")))
	assert.Equal(t, "v4", compacted(), "a compaction found later")
	require.NoError(t, s.RecordChain(k, "v5", []string{"v5"}, nil))
	assert.Empty(t, compacted(), "the chain no longer ends at it")

	require.NoError(t, s.RecordChain(k, "v5", []string{"v5", "v4"}, nil, CompactedAt("v4")))
	require.NoError(t, s.Save(k, version("v6", ""), "0.52.0"))
	assert.Empty(t, compacted(), "a full version clears it")
}
