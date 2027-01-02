package manifestcache

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/internal/floor/floortest"
	"github.com/scttfrdmn/cargoship/internal/keep"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestStore_DiscardsAnOlderSchema pins #3170: the manifest cache is a cache.
// An entry at an older schema, which only a later bump of SchemaVersion
// makes, as the format floor refuses every entry a release before v0.58.0
// wrote, is refused by every read, LoadIdentity's included, which read the
// dataset identity from it (#1586), and none of the refusals is a reason to
// refuse the cycle: not ErrWrittenByNewerCargoship, nor the floor's. The
// next Save writes over it. The pending version recorded beside it (#1952)
// is left as it is, with the entry it was recorded against: nothing
// discards it, and the cycle that stores the full version after the
// discard uploads every file of the source, so nothing it didn't upload is
// lost.
func TestStore_DiscardsAnOlderSchema(t *testing.T) {
	s := newTestStore(t)
	k := testKey()
	writeRawEntry(t, s, k, func(e *Entry) { e.SchemaVersion = SchemaVersion - 1 })
	entryID := testManifest().UploadID
	pending := testManifest()
	pending.UploadID, pending.PreviousManifestID = "20261002-120000-pend0001", entryID
	sent := manifest.ObjectStamp{Key: "base/writers/lab-nas-1/uploads/20261002-120000-pend0001/manifest.json.gz",
		Size: 512, ETag: `"0123"`}
	require.NoError(t, s.SavePending(k, Pending{Base: entryID, Sent: sent}, pending))
	pendingBytes, err := os.ReadFile(s.PendingPath(k))
	require.NoError(t, err)

	for name, read := range map[string]func() error{
		"Load":         func() error { _, err := s.Load(k, 0); return err },
		"LoadExpired":  func() error { _, _, err := s.LoadExpired(k); return err },
		"LoadIdentity": func() error { _, err := s.LoadIdentity(k); return err },
		"CachedAt":     func() error { _, err := s.CachedAt(k); return err },
	} {
		err := read()
		require.Error(t, err, "%s: an older schema's entry is refused, its dataset identity too", name)
		assert.Contains(t, err.Error(), "entry schema 1, want 2", name)
		assert.False(t, errors.Is(err, ErrWrittenByNewerCargoship), "%s: not a newer cargoship's: %v", name, err)
		assert.False(t, floor.Refused(err), "%s: no floor refusal, which refuses the cycle: %v", name, err)
		assert.False(t, errors.Is(err, ErrNotFound), "%s: it is there: %v", name, err)
	}

	// Its pending version stays, as it was recorded.
	p, m, ok, err := s.LoadPending(k)
	require.NoError(t, err)
	require.True(t, ok, "the discard leaves the pending version")
	assert.Equal(t, entryID, p.Base)
	assert.Equal(t, pending.UploadID, m.UploadID)

	// The next Save with S3's stamp of its manifest writes over the entry,
	// and leaves the pending version to the cycle that settles it
	// (settlePendingVersion): as the entry describes another version now, it
	// is stale then. #3170 review, round 3: one without a stamp keeps it, as
	// a read of the store that failed does.
	full := testManifest()
	full.UploadID, full.DatasetID, full.VersionOrdinal = "20261003-120000-full0001", "20261003-120000-full0001", 1
	require.ErrorIs(t, s.Save(k, full, "test"), keep.ErrKept)
	require.NoError(t, s.Save(k, full, "test", WithStamp(manifest.ObjectStamp{Key: "k", Size: 1, ETag: `"e"`})))
	got, err := s.Load(k, 0)
	require.NoError(t, err)
	assert.Equal(t, full.UploadID, got.UploadID)
	after, err := os.ReadFile(s.PendingPath(k))
	require.NoError(t, err)
	assert.Equal(t, pendingBytes, after, "Save leaves the pending version as it is")
}

// TestStore_NeverWritesOverALaterReleasesRecord pins #3170: no writer of the
// manifest cache writes over, or removes, a record a later release wrote:
// an entry, a pending version, a last scan and a rewrites record with a
// later release's format floor, and an entry of a newer schema. A Save of a
// cycle that read S3 wrote over such an entry, and the pending, last-scan
// and rewrites writers over any. Each refusal names the file and gives the
// way on from it, to upgrade, once, and the file is left as it was.
func TestStore_NeverWritesOverALaterReleasesRecord(t *testing.T) {
	k := testKey()
	sent := manifest.ObjectStamp{Key: "base/writers/lab-nas-1/uploads/v2/manifest.json.gz", Size: 512, ETag: `"0123"`}
	id := testManifest().UploadID
	chain := []string{id}
	laterFloor := func(t *testing.T, path string) { withFloor(t, path, "v0.59") }
	newerSchemaOf := func(t *testing.T, path string) {
		rewriteRecord(t, path, func(f map[string]json.RawMessage) {
			f["schema_version"] = json.RawMessage(`3`)
		})
	}
	type writer struct {
		name  string
		write func(*Store) error
	}
	for _, tc := range []struct {
		record  string
		path    func(*Store, Key) string
		seed    func(*testing.T, *Store)
		later   map[string]func(*testing.T, string)
		writers []writer
	}{
		{
			record: "the entry",
			path:   (*Store).EntryPath,
			seed:   func(t *testing.T, s *Store) { require.NoError(t, s.Save(k, testManifest(), "test")) },
			later:  map[string]func(*testing.T, string){"a later floor": laterFloor, "a newer schema": newerSchemaOf},
			writers: []writer{
				{"Save", func(s *Store) error { return s.Save(k, testManifest(), "test") }},
				{"Refresh", func(s *Store) error { return s.Refresh(k, id, chain, nil) }},
				{"RecordChain", func(s *Store) error { return s.RecordChain(k, id, chain, nil) }},
				{"RecordPruned", func(s *Store) error { return s.RecordPruned(k, id, []string{"gone"}) }},
				{"RecordChainUnread", func(s *Store) error { return s.RecordChainUnread(k, id, "denied") }},
			},
		},
		{
			record: "the pending version",
			path:   (*Store).PendingPath,
			seed: func(t *testing.T, s *Store) {
				require.NoError(t, s.SavePending(k, Pending{Base: id, Sent: sent}, testManifest()))
			},
			later: map[string]func(*testing.T, string){"a later floor": laterFloor},
			writers: []writer{
				{"SavePending", func(s *Store) error { return s.SavePending(k, Pending{Sent: sent}, testManifest()) }},
				{"RemovePending", func(s *Store) error { return s.RemovePending(k) }},
			},
		},
		{
			record: "the last scan",
			path:   (*Store).LastScanPath,
			seed: func(t *testing.T, s *Store) {
				require.NoError(t, s.SaveLastScan(LastScan{Key: k, Files: 3, At: time.Now(), Anchor: 3, AnchorAt: time.Now()}))
			},
			later: map[string]func(*testing.T, string){"a later floor": laterFloor},
			writers: []writer{
				{"SaveLastScan", func(s *Store) error {
					return s.SaveLastScan(LastScan{Key: k, Files: 9, At: time.Now(), Anchor: 9, AnchorAt: time.Now()})
				}},
				{"UpdateLastScan", func(s *Store) error {
					return s.UpdateLastScan(k, func(LastScan, bool) (LastScan, bool) {
						return LastScan{Files: 9, At: time.Now(), Anchor: 9, AnchorAt: time.Now()}, true
					})
				}},
			},
		},
		{
			record: "the rewrites",
			path:   (*Store).RewritesPath,
			seed: func(t *testing.T, s *Store) {
				require.NoError(t, s.SaveRewrites(k, []Rewrite{{UploadID: id, At: time.Now(), Objects: []string{"o"}}}))
			},
			later: map[string]func(*testing.T, string){"a later floor": laterFloor},
			writers: []writer{
				{"SaveRewrites", func(s *Store) error {
					return s.SaveRewrites(k, []Rewrite{{UploadID: "other", At: time.Now(), Objects: []string{"p"}}})
				}},
				{"SaveRewrites of none, which removes it", func(s *Store) error { return s.SaveRewrites(k, nil) }},
			},
		},
	} {
		for how, mark := range tc.later {
			for _, w := range tc.writers {
				t.Run(tc.record+" with "+how+": "+w.name, func(t *testing.T) {
					s := newTestStore(t)
					tc.seed(t, s)
					path := tc.path(s, k)
					mark(t, path)
					before, err := os.ReadFile(path)
					require.NoError(t, err)

					err = w.write(s)
					require.Error(t, err, "a later release's record is written over")
					assert.ErrorIs(t, err, floor.ErrNewer)
					assert.Equal(t, floor.NewerWayOn, floor.WayOn(err), "the way on, to upgrade: %v", err)
					assert.Contains(t, err.Error(), path, "the refusal names the file")
					floortest.AssertEachWayOnOnce(t, err.Error(), floor.NewerWayOn)
					after, rerr := os.ReadFile(path)
					require.NoError(t, rerr, "nothing removed")
					assert.True(t, bytes.Equal(before, after), "nothing written over it")
				})
			}
		}
	}
}

// TestLoad_ANewerSchemaIsALaterReleases pins #3170 for the reads: an entry
// of a newer schema is a later release's refusal (floor.ErrNewer), as an
// entry a later floor marks or whose manifest this build can't read is
// since #3166 (review round 10, rule G), with the way on to upgrade, once,
// and its file named. It was #1582's alone, whose way on said to remove it.
func TestLoad_ANewerSchemaIsALaterReleases(t *testing.T) {
	s := newTestStore(t)
	k := testKey()
	writeRawEntry(t, s, k, func(e *Entry) { e.SchemaVersion = SchemaVersion + 1 })
	for name, read := range map[string]func() error{
		"Load":         func() error { _, err := s.Load(k, 0); return err },
		"LoadExpired":  func() error { _, _, err := s.LoadExpired(k); return err },
		"LoadIdentity": func() error { _, err := s.LoadIdentity(k); return err },
		"CachedAt":     func() error { _, err := s.CachedAt(k); return err },
	} {
		err := read()
		require.Error(t, err, name)
		assert.ErrorIs(t, err, ErrWrittenByNewerCargoship, name)
		assert.ErrorIs(t, err, floor.ErrNewer, name)
		assert.Equal(t, floor.NewerWayOn, floor.WayOn(err), name)
		assert.Contains(t, err.Error(), s.EntryPath(k), name)
		floortest.AssertEachWayOnOnce(t, err.Error(), floor.NewerWayOn)
	}
}
