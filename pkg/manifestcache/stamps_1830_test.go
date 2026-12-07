package manifestcache

import (
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// stampOf is a stamp of upload id's manifest object, with etag.
func stampOf(id, etag string) manifest.ObjectStamp {
	return manifest.ObjectStamp{Key: "p/uploads/" + id + "/manifest.json.gz", Size: int64(len(etag)), ETag: `"` + etag + `"`}
}

// recordedStamps returns the stamps k's entry records.
func recordedStamps(t *testing.T, s *Store, k Key) map[string]manifest.ObjectStamp {
	t.Helper()
	_, rec, err := s.LoadExpired(k)
	require.NoError(t, err)
	return rec.Stamps
}

// TestSave_RecordsEachManifestsStamp pins #1830: an entry records the
// manifest object of each version of its chain as S3 reported it when the
// writer stored it, so that a writer that can't read its manifests can see
// in a listing that one was replaced in place. A version saved on top of the
// entry's adds its own to those the entry recorded; one whose write didn't
// report its object adds none; and an entry that doesn't know its chain
// records none.
func TestSave_RecordsEachManifestsStamp(t *testing.T) {
	s := newTestStore(t)
	k := testKey()
	steps := []struct {
		id, prev string
		stamp    bool
		want     []string
		why      string
	}{
		{"v1", "", true, []string{"v1"}, "a full version records its own"},
		{"v2", "v1", true, []string{"v1", "v2"}, "built on the entry's version, it adds its own"},
		{"v2", "v1", false, []string{"v1", "v2"}, "the same version saved again keeps them"},
		{"v3", "v2", false, []string{"v1", "v2"}, "a write that didn't report its object adds none"},
		{"v5", "v4", true, nil, "the chain isn't known, so none"},
		{"v6", "", true, []string{"v6"}, "a full version starts again"},
	}
	for _, st := range steps {
		var opts []SaveOption
		if st.stamp {
			opts = append(opts, WithStamp(stampOf(st.id, st.id)))
		}
		require.NoError(t, s.Save(k, version(st.id, st.prev), "0.52.0", opts...))
		got := recordedStamps(t, s, k)
		assert.ElementsMatch(t, st.want, slices.Collect(maps.Keys(got)), "%s: %s", st.id, st.why)
		for _, id := range st.want {
			assert.Equal(t, stampOf(id, id), got[id], "%s: %s", st.id, st.why)
		}
	}
}

// TestRefresh_RecordsTheStampsItWasGiven (#1830): a refresh records the
// stamps its caller checked, or listed of a version it read, for the chain
// it found, and no others.
func TestRefresh_RecordsTheStampsItWasGiven(t *testing.T) {
	s := newTestStore(t)
	k := testKey()
	require.NoError(t, s.Save(k, version("v1", ""), "0.52.0", WithStamp(stampOf("v1", "a"))))
	require.NoError(t, s.Save(k, version("v2", "v1"), "0.52.0", WithStamp(stampOf("v2", "b"))))
	e, err := s.entry(k)
	require.NoError(t, err)
	e.CachedAt = time.Now().Add(-DefaultMaxAge - time.Hour).UTC()
	require.NoError(t, s.write(k, e))

	require.NoError(t, s.Refresh(k, "v2", []string{"v2"}, map[string]manifest.ObjectStamp{
		"v2": stampOf("v2", "compacted"), "v1": stampOf("v1", "a"), "v9": stampOf("v9", "c"),
	}))
	assert.Equal(t, map[string]manifest.ObjectStamp{"v2": stampOf("v2", "compacted")}, recordedStamps(t, s, k))

	require.NoError(t, s.Refresh(k, "v2", []string{"v2"}, nil))
	assert.Empty(t, recordedStamps(t, s, k))
}
