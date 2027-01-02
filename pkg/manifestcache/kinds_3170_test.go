package manifestcache

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/internal/floor/floortest"
	"github.com/scttfrdmn/cargoship/internal/keep"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestStore_ALaterReleasesEntryIsTheirsEvenWhereItDoesntDecode pins #3170's
// review, round 4, rule A: the format floor's check comes before the body's
// decode, so an entry a later release wrote is refused as that,
// floor.ErrNewer, even where its body doesn't decode, as a later format's
// may not, and where it is torn after its mark. The read a write over it
// makes, readEntry, decoded it first, and took it for damage: it was kept,
// with the way on to remove it, not to upgrade. It is kept, stamp or none,
// with the way on to upgrade, once, and no note of a replacement.
func TestStore_ALaterReleasesEntryIsTheirsEvenWhereItDoesntDecode(t *testing.T) {
	k := testKey()
	for _, tc := range []struct{ name, data string }{
		{"a body this release doesn't decode", `{"format_floor":"v0.99","schema_version":"two","key":7}`},
		{"torn after its mark", `{"format_floor":"v0.99","schema_version":2,"manifest":{"upload_id":"u`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestStore(t)
			require.NoError(t, s.Save(k, testManifest(), "test"))
			path := s.EntryPath(k)
			require.NoError(t, os.WriteFile(path, []byte(tc.data), 0o600))

			_, err := s.LoadIdentity(k)
			require.ErrorIs(t, err, floor.ErrNewer, "a read refuses it as a later release's")
			assert.Equal(t, keep.Newer, keep.ClassOf(s.readEntry(k)), "and so does a write's read of it")

			for _, opts := range [][]SaveOption{nil, {WithStamp(manifest.ObjectStamp{Key: "k", Size: 1, ETag: `"e"`})}} {
				err = s.Save(k, testManifest(), "test", opts...)
				require.ErrorIs(t, err, keep.ErrKept, "kept, stamp or none")
				require.ErrorIs(t, err, floor.ErrNewer)
				assert.Contains(t, err.Error(), "kept the manifest cache entry, "+path+", as it is, not written over")
				floortest.AssertEachWayOnOnce(t, err.Error(), floor.NewerWayOn)
				assert.NotContains(t, err.Error(), "remove it", "its way on is to upgrade, not to remove it")
				data, rerr := os.ReadFile(path) // #nosec G304 -- a test's own temp file
				require.NoError(t, rerr)
				assert.Equal(t, tc.data, string(data), "nothing writes over it")
				assert.Empty(t, s.TakeReplaced(k))
			}
		})
	}
}

// TestStore_AnOlderViewStateIsReplaced pins #3170's review, round 4 (the
// cache.go:577 finding): an entry whose view state is of an older version
// than this build writes, this release's own older form of the entry, was
// kept from every Save, the stamped one too, as the older forms a stamped
// Save wrote over were named one by one (floor.ErrBelow, ErrIncomplete,
// errOlderSchema), and an older view's wasn't among them. Its read tags it
// as this release's own older form (keep.Older), and a stamped Save
// replaces it, and notes that.
func TestStore_AnOlderViewStateIsReplaced(t *testing.T) {
	k := testKey()
	s := newTestStore(t)
	m := manifest.MergeView(dedupChain2775())
	require.NoError(t, s.Save(k, m, "test"))
	path := s.EntryPath(k)
	rewriteRecord(t, path, func(f map[string]json.RawMessage) {
		var view map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(f["view"], &view))
		view["version"] = json.RawMessage("1")
		data, err := json.Marshal(view)
		require.NoError(t, err)
		sum, err := json.Marshal(sha256Hex(data))
		require.NoError(t, err)
		f["view"], f["view_sha256"] = data, sum
	})
	rerr := s.readEntry(k)
	require.ErrorIs(t, rerr, manifest.ErrOlderViewState)
	assert.Equal(t, keep.Older, keep.ClassOf(rerr))

	require.ErrorIs(t, s.Save(k, m, "test"), keep.ErrKept, "a Save with no stamp is no sound replacement")
	require.NoError(t, s.Save(k, m, "test", WithStamp(manifest.ObjectStamp{Key: "k", Size: 1, ETag: `"e"`})))
	notes := s.TakeReplaced(k)
	require.Len(t, notes, 1)
	assert.Contains(t, notes[0], "replaced the manifest cache entry, "+path+", which was this release's own older form")
	_, err := s.Load(k, 0)
	require.NoError(t, err, "the entry is the stamped Save's, with this build's view")
}
