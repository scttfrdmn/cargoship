package manifestcache

import (
	"encoding/json"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/internal/keep"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// rewriteRecord rewrites the record at path as edit changes its fields.
func rewriteRecord(t *testing.T, path string, edit func(map[string]json.RawMessage)) {
	t.Helper()
	data, err := os.ReadFile(path) // #nosec G304 -- a test's own temp file
	require.NoError(t, err)
	var fields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(data, &fields))
	edit(fields)
	data, err = json.Marshal(fields)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, data, 0o600))
}

// asV057 makes the record at path one v0.57.0 wrote: no format floor, and a
// manifest, where it holds one, as v0.57.0 cached it, json.Marshal's, with
// no format features.
func asV057(t *testing.T, path string) {
	t.Helper()
	rewriteRecord(t, path, func(f map[string]json.RawMessage) {
		delete(f, floor.Key)
		if _, ok := f["manifest"]; !ok {
			return
		}
		raw, err := json.Marshal(testManifest())
		require.NoError(t, err)
		sum, err := json.Marshal(sha256Hex(raw))
		require.NoError(t, err)
		f["manifest"], f["manifest_sha256"] = raw, sum
	})
}

// withFloor sets the record's format floor to mark.
func withFloor(t *testing.T, path, mark string) {
	t.Helper()
	rewriteRecord(t, path, func(f map[string]json.RawMessage) {
		v, err := json.Marshal(mark)
		require.NoError(t, err)
		f[floor.Key] = v
	})
}

// TestStore_RefusesWhatAReleaseBeforeTheFloorWrote pins #3166 for the
// manifest cache: an entry, a pending version, a last scan and a rewrites
// record a release before v0.58.0 wrote, which carry no format floor, are
// refused by every read, with the one message, and the entry's refusal is
// no reason for a full sync (not ErrNotFound, ErrExpired or "ignoring"). What
// this build writes carries the floor and reads back; a later floor is a
// newer cargoship's.
func TestStore_RefusesWhatAReleaseBeforeTheFloorWrote(t *testing.T) {
	sent := manifest.ObjectStamp{Key: "base/writers/lab-nas-1/uploads/v2/manifest.json.gz", Size: 512, ETag: `"0123"`}
	at := time.Now().UTC().Add(-time.Minute)
	records := []struct {
		name string
		path func(*Store, Key) string
		save func(*testing.T, *Store, Key)
		// reads are every read of the record, each returning its error.
		reads map[string]func(*Store, Key) error
	}{
		{
			name: "the entry",
			path: (*Store).EntryPath,
			save: func(t *testing.T, s *Store, k Key) { require.NoError(t, s.Save(k, testManifest(), "test")) },
			reads: map[string]func(*Store, Key) error{
				"Load":         func(s *Store, k Key) error { _, err := s.Load(k, 0); return err },
				"LoadRecorded": func(s *Store, k Key) error { _, _, err := s.LoadRecorded(k, 0); return err },
				"LoadExpired":  func(s *Store, k Key) error { _, _, err := s.LoadExpired(k); return err },
				"LoadIdentity": func(s *Store, k Key) error { _, err := s.LoadIdentity(k); return err },
				"CachedAt":     func(s *Store, k Key) error { _, err := s.CachedAt(k); return err },
			},
		},
		{
			name: "pending",
			path: (*Store).PendingPath,
			save: func(t *testing.T, s *Store, k Key) {
				require.NoError(t, s.SavePending(k, Pending{Base: "v1", Sent: sent}, testManifest()))
			},
			reads: map[string]func(*Store, Key) error{
				"LoadPending": func(s *Store, k Key) error { _, _, _, err := s.LoadPending(k); return err },
			},
		},
		{
			name: "last scan",
			path: (*Store).LastScanPath,
			save: func(t *testing.T, s *Store, k Key) {
				require.NoError(t, s.SaveLastScan(LastScan{Key: k, Files: 2, At: at, Anchor: 3, AnchorAt: at}))
			},
			reads: map[string]func(*Store, Key) error{
				"LoadLastScan": func(s *Store, k Key) error { _, _, err := s.LoadLastScan(k); return err },
			},
		},
		{
			name: "rewrites",
			path: (*Store).RewritesPath,
			save: func(t *testing.T, s *Store, k Key) {
				require.NoError(t, s.SaveRewrites(k, []Rewrite{{UploadID: "v1", Objects: []string{"o"}, At: at}}))
			},
			reads: map[string]func(*Store, Key) error{
				"LoadRewrites": func(s *Store, k Key) error { _, err := s.LoadRewrites(k); return err },
			},
		},
	}
	for _, rec := range records {
		t.Run(rec.name+" this build writes reads back", func(t *testing.T) {
			s, k := newTestStore(t), testKey()
			rec.save(t, s, k)
			for name, read := range rec.reads {
				assert.NoError(t, read(s, k), name)
			}
		})
		t.Run(rec.name+" a release before v0.58.0 wrote is refused", func(t *testing.T) {
			s, k := newTestStore(t), testKey()
			rec.save(t, s, k)
			asV057(t, rec.path(s, k))
			for name, read := range rec.reads {
				err := read(s, k)
				require.ErrorIs(t, err, floor.ErrBelow, name)
				assert.Equal(t, "manifestcache: "+map[string]string{
					"the entry": "the entry ", "pending": "pending ", "last scan": "last scan ", "rewrites": "rewrites ",
				}[rec.name]+rec.path(s, k)+": "+floor.Message, err.Error(), name)
				assert.False(t, errors.Is(err, ErrWrittenByNewerCargoship) || errors.Is(err, ErrNotFound) ||
					errors.Is(err, ErrExpired), "%s: %v", name, err)
			}
		})
		t.Run(rec.name+" of a later floor is a newer cargoship's", func(t *testing.T) {
			s, k := newTestStore(t), testKey()
			rec.save(t, s, k)
			withFloor(t, rec.path(s, k), "v0.59")
			for name, read := range rec.reads {
				err := read(s, k)
				require.ErrorIs(t, err, floor.ErrNewer, name)
				assert.NotErrorIs(t, err, floor.ErrBelow, name)
				if rec.name == "the entry" {
					assert.ErrorIs(t, err, ErrWrittenByNewerCargoship, name)
				}
			}
		})
	}

	// #3170 review, round 4, decision 1: a Save, S3's stamp of its manifest
	// or none, keeps the refused entry as it is: the floor's refusal is
	// never written over (CS-13(b)). Round 4 took it for this release's own
	// older form, and a stamped Save wrote over it.
	t.Run("a Save keeps a refused entry as it is", func(t *testing.T) {
		s, k := newTestStore(t), testKey()
		require.NoError(t, s.Save(k, testManifest(), "test"))
		require.NoError(t, s.RecordPruned(k, testManifest().UploadID, []string{"pruned"}))
		asV057(t, s.EntryPath(k))
		require.ErrorIs(t, s.RecordPruned(k, testManifest().UploadID, []string{"pruned"}), floor.ErrBelow)
		before, err := os.ReadFile(s.EntryPath(k)) // #nosec G304 -- a test's own temp file
		require.NoError(t, err)
		next := testManifest()
		next.PreviousManifestID = next.UploadID
		next.UploadID = "20261002-120000-abcd1234"
		err = s.Save(k, next, "test", WithStamp(manifest.ObjectStamp{Key: "k", Size: 1, ETag: `"e"`}))
		require.ErrorIs(t, err, keep.ErrKept)
		require.ErrorIs(t, err, floor.ErrBelow)
		after, err := os.ReadFile(s.EntryPath(k)) // #nosec G304 -- a test's own temp file
		require.NoError(t, err)
		assert.Equal(t, string(before), string(after), "the refused entry is left as it was")
		_, _, err = s.LoadRecorded(k, 0)
		require.ErrorIs(t, err, floor.ErrBelow, "and is still refused")
	})
}

// TestStore_UpdateLastScanLeavesARefusedRecord pins #3166 review round 2:
// UpdateLastScan took a last scan the format floor refuses for none, and
// wrote over it. It returns the refusal, makes nothing of the record, and
// writes nothing.
func TestStore_UpdateLastScanLeavesARefusedRecord(t *testing.T) {
	for name, mark := range map[string]string{"below the floor": "", "a later floor": "v0.59"} {
		t.Run(name, func(t *testing.T) {
			s, k := newTestStore(t), testKey()
			at := time.Now().UTC().Add(-time.Minute)
			require.NoError(t, s.SaveLastScan(LastScan{Key: k, Files: 2, At: at, Anchor: 3, AnchorAt: at}))
			path := s.LastScanPath(k)
			if mark == "" {
				asV057(t, path)
			} else {
				withFloor(t, path, mark)
			}
			before, err := os.ReadFile(path) // #nosec G304 -- a test's own temp file
			require.NoError(t, err)
			called := false
			err = s.UpdateLastScan(k, func(LastScan, bool) (LastScan, bool) {
				called = true
				return LastScan{Files: 9, At: at, Anchor: 9, AnchorAt: at}, true
			})
			require.Error(t, err, "a refused record was written over")
			assert.True(t, errors.Is(err, floor.ErrBelow) || errors.Is(err, floor.ErrNewer), "%v", err)
			assert.Contains(t, err.Error(), path)
			assert.False(t, called, "nothing is made of a refused record")
			after, err := os.ReadFile(path) // #nosec G304 -- a test's own temp file
			require.NoError(t, err)
			assert.Equal(t, string(before), string(after), "the refused record is left as it was")
			assert.False(t, s.LastScanWritten(k), "nor is it marked written")
		})
	}
}
