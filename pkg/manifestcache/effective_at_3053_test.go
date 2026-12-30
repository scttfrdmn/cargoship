package manifestcache

import (
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestSave_RecordsTheEffectiveTime pins #3053's second item for a fleet
// writer that can't read its manifests: its cache entry records the time a
// read by date counts the entry's version from (manifest.EffectiveTimes),
// which the full version it stores in place of that one records as
// not_before. A full version records its own, with its not_before; a
// version saved on the one before extends it; the same version saved again
// keeps it; and one saved on an entry that records none, as one written
// before v0.57.0, or on another version, records none, until the writer's
// next full version.
func TestSave_RecordsTheEffectiveTime(t *testing.T) {
	at := func(s string) time.Time {
		t.Helper()
		v, err := time.Parse(time.RFC3339, s)
		require.NoError(t, err)
		return v
	}
	dated := func(id, prev, created, notBefore string) *manifest.Manifest {
		m := version(id, prev)
		m.CreatedAt = at(created)
		if notBefore != "" {
			m.NotBefore = at(notBefore)
		}
		return m
	}
	effective := func(t *testing.T, s *Store) time.Time {
		t.Helper()
		_, rec, err := s.LoadRecorded(testKey(), 0)
		require.NoError(t, err)
		return rec.EffectiveAt
	}
	k := testKey()

	s := newTestStore(t)
	require.NoError(t, s.Save(k, dated("v1", "", "2000-01-01T00:00:00Z", "2026-03-11T00:30:00Z"), "0.57.0"))
	assert.Equal(t, at("2026-03-11T00:30:00Z"), effective(t, s), "a full version: its not_before")
	require.NoError(t, s.Save(k, dated("v2", "v1", "2000-01-02T00:00:00Z", ""), "0.57.0"))
	assert.Equal(t, at("2026-03-11T00:30:00Z"), effective(t, s), "built on v1, v2 counts from v1's time")
	require.NoError(t, s.Save(k, dated("v2", "v1", "2000-01-02T00:00:00Z", ""), "0.57.0"))
	assert.Equal(t, at("2026-03-11T00:30:00Z"), effective(t, s), "saved again, kept")
	require.NoError(t, s.Save(k, dated("v3", "v2", "2027-01-01T00:00:00Z", ""), "0.57.0"))
	assert.Equal(t, at("2027-01-01T00:00:00Z"), effective(t, s), "its own, when later")
	assert.Equal(t, time.UTC, effective(t, s).Location())

	e, err := s.entry(k)
	require.NoError(t, err)
	e.CachedAt = time.Now().Add(-DefaultMaxAge - time.Hour).UTC()
	require.NoError(t, s.write(k, e))
	_, rec, err := s.LoadExpired(k)
	require.NoError(t, err)
	assert.Equal(t, at("2027-01-01T00:00:00Z"), rec.EffectiveAt, "an expired entry has it too")
	require.NoError(t, s.Refresh(k, "v3", []string{"v3", "v2", "v1"}, nil))
	assert.Equal(t, at("2027-01-01T00:00:00Z"), effective(t, s), "a refresh keeps it")

	require.NoError(t, s.Save(k, dated("v5", "v4", "2027-01-02T00:00:00Z", ""), "0.57.0"))
	assert.True(t, effective(t, s).IsZero(), "built on a version the entry isn't: none")
	require.NoError(t, s.Save(k, dated("v6", "v5", "2027-01-03T00:00:00Z", ""), "0.57.0"))
	assert.True(t, effective(t, s).IsZero(), "nor on one that records none")

	s = newTestStore(t)
	writeRawEntry(t, s, k, func(e *Entry) { e.UploadID = "v1" }) // as v0.56.0 wrote it
	require.NoError(t, s.Save(k, dated("v2", "v1", "2027-01-01T00:00:00Z", ""), "0.57.0"))
	assert.True(t, effective(t, s).IsZero(), "an entry written before v0.57.0 records none")
	require.NoError(t, s.Save(k, dated("v3", "", "2027-01-02T00:00:00Z", ""), "0.57.0"))
	assert.Equal(t, at("2027-01-02T00:00:00Z"), effective(t, s), "until the next full version")
	// The #3089 review, round 1: a caller that listed the versions gives
	// the time, in place of one Save can't extend from the entry before.
	require.NoError(t, s.Save(k, dated("v5", "v4", "2027-01-03T00:00:00Z", ""), "0.57.0",
		WithEffectiveAt(at("2099-03-01T00:00:00Z"), true)))
	assert.Equal(t, at("2099-03-01T00:00:00Z"), effective(t, s), "built on a version the entry isn't: the time given")
	// The #3089 review, round 3, finding 4, as round 4 narrows it: a caller
	// that couldn't read every version it listed gives a lower bound, and
	// the entry of the version it is built on records a time that may count:
	// it is kept.
	require.NoError(t, s.Save(k, dated("v6", "v5", "2027-01-04T00:00:00Z", ""), "0.57.0",
		WithEffectiveAt(at("2027-01-04T00:00:00Z"), false)))
	assert.Equal(t, at("2099-03-01T00:00:00Z"), effective(t, s), "built on v5, whose entry records a later time")
	require.NoError(t, s.Save(k, dated("v6", "v5", "2027-01-04T00:00:00Z", ""), "0.57.0",
		WithEffectiveAt(at("2000-01-01T00:00:00Z"), false)))
	assert.Equal(t, at("2099-03-01T00:00:00Z"), effective(t, s), "saved again: kept")
	require.NoError(t, s.Save(k, dated("v8", "v7", "2027-01-05T00:00:00Z", ""), "0.57.0",
		WithEffectiveAt(at("2000-01-01T00:00:00Z"), false)))
	assert.Equal(t, at("2027-01-05T00:00:00Z"), effective(t, s), "its own time, when later than the time given")
	require.NoError(t, s.Save(k, dated("v9", "v8", "2027-01-05T00:00:00Z", ""), "0.57.0",
		WithEffectiveAt(at("2000-01-01T00:00:00Z"), true)))
	assert.Equal(t, at("2027-01-05T00:00:00Z"), effective(t, s), "complete: still no earlier than its own time")

	// The #3089 review, round 4, finding 3: an entry that records a time
	// too late, as of a version since deleted, would be kept by every cycle
	// after it. A cycle that read every version it listed gives the time a
	// read counts the version from, which may be earlier.
	s = newTestStore(t)
	require.NoError(t, s.Save(k, dated("w1", "", "2027-01-01T00:00:00Z", ""), "0.57.0",
		WithEffectiveAt(at("2099-03-01T00:00:00Z"), true)))
	require.NoError(t, s.Save(k, dated("w2", "w1", "2027-01-02T00:00:00Z", ""), "0.57.0",
		WithEffectiveAt(at("2027-01-02T00:00:00Z"), true)))
	assert.Equal(t, at("2027-01-02T00:00:00Z"), effective(t, s), "a listing of every version: the time it counted")
	require.NoError(t, s.Save(k, dated("w3", "w2", "2027-01-03T00:00:00Z", ""), "0.57.0"))
	assert.Equal(t, at("2027-01-03T00:00:00Z"), effective(t, s), "then extended from it")
	require.NoError(t, s.Save(k, dated("v3", "", "2027-01-02T00:00:00Z", ""), "0.57.0"))
	data, err := os.ReadFile(s.EntryPath(k))
	require.NoError(t, err)
	var fields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(data, &fields))
	assert.JSONEq(t, `"2027-01-02T00:00:00Z"`, string(fields["effective_at"]))
}
