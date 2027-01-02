package manifestcache

import (
	"bytes"
	"encoding/json"
	"os"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/keep"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// damage3170 is a way a record of the cache is one a read refuses, but for
// a later release's, which TestStore_NeverWritesOverALaterReleasesRecord
// covers, with what a read finds of it (keep.ClassOf).
type damage3170 struct {
	name  string
	do    func(t *testing.T, path string)
	class keep.Class
	// belowFloor is set for a record a release before v0.58.0 wrote,
	// which is Older by class, but the format floor refuses it (#3166).
	belowFloor bool
}

func damages3170() []damage3170 {
	return []damage3170{
		{"incomplete", func(t *testing.T, path string) {
			rewriteRecord(t, path, func(f map[string]json.RawMessage) { delete(f, "key") })
		}, keep.Older, false},
		{"a release before v0.58.0's", asV057, keep.Older, true},
		{"not JSON", func(t *testing.T, path string) { require.NoError(t, os.WriteFile(path, []byte("{"), 0o600)) },
			keep.Damaged, false},
		{"unreadable", func(t *testing.T, path string) {
			if runtime.GOOS == "windows" || os.Geteuid() == 0 {
				t.Skip("a mode that refuses its owner a read")
			}
			require.NoError(t, os.Chmod(path, 0o000))
		}, keep.Unreadable, false},
	}
}

// heals reports whether a sound replacement writes over, or removes, a
// record of the cache damaged as d (#3170 review, round 4, rule C): this
// release's own older form of it, and a damaged one. Not one a release
// before v0.58.0 wrote, which is Older by class: the format floor refuses
// it (#3166, CS-13(b); round 4, decision 1), and it is kept.
func (d damage3170) heals() bool {
	return !d.belowFloor && (d.class == keep.Older || d.class == keep.Damaged)
}

// snapshot3170 returns what path holds, read with its mode set to let it.
func snapshot3170(t *testing.T, path string) []byte {
	t.Helper()
	fi, err := os.Stat(path)
	require.NoError(t, err, "nothing removes it")
	require.NoError(t, os.Chmod(path, 0o600))
	data, err := os.ReadFile(path) // #nosec G304 -- a test's own temp file
	require.NoError(t, err)
	require.NoError(t, os.Chmod(path, fi.Mode().Perm()))
	return data
}

// TestStore_KeepsARecordAReadRefuses pins #3170's review, round 3, for the
// manifest cache: each write over, and each removal of, an entry, a pending
// version, a last scan and a record of the versions found rewritten
// refused only one a later release wrote. Each reads the record first now,
// and keeps it as it is on any error of that read but one that confirms
// there is none: one that lacks a key every record of its kind records, one
// a release before v0.58.0 wrote, one that isn't JSON, and one the file
// system won't give up. SaveRewrites of none, and RemovePending, removed
// one.
//
// Round 4, rule C: but a sound replacement of a record of the cache, a
// fresh scan's count (SaveLastScan, UpdateLastScan) or the removal of the
// versions found rewritten once a full version is stored (ClearRewrites),
// writes over, or removes, this release's own older form of it and a
// damaged one, and notes that (TakeReplaced); round 3 kept those too. A
// pending version is a record of state (keep.KindState), kept whatever
// its read finds. A record a release before v0.58.0 wrote is kept by every
// writer, a sound replacement too: the format floor refuses it (#3166,
// CS-13(b); round 4, decision 1), as a cycle does every record beside the
// entry (#3166 review, round 2). An entry's sound replacement, a stamped
// Save, is TestStore_AStampedSaveReplacesAnOlderFormOrADamagedEntry's.
func TestStore_KeepsARecordAReadRefuses(t *testing.T) {
	k := testKey()
	sent := manifest.ObjectStamp{Key: "base/writers/lab-nas-1/uploads/v2/manifest.json.gz", Size: 512, ETag: `"0123"`}
	id := testManifest().UploadID
	chain := []string{id}
	type writer struct {
		name  string
		write func(*Store) error
		// sound is set for a sound replacement, which heals a damage that
		// heals (damage3170.heals).
		sound bool
	}
	for _, tc := range []struct {
		record  string
		path    func(*Store, Key) string
		seed    func(*testing.T, *Store)
		writers []writer
	}{
		{
			record: "the entry",
			path:   (*Store).EntryPath,
			seed:   func(t *testing.T, s *Store) { require.NoError(t, s.Save(k, testManifest(), "test")) },
			writers: []writer{
				{name: "Save", write: func(s *Store) error { return s.Save(k, testManifest(), "test") }},
				{name: "Refresh", write: func(s *Store) error { return s.Refresh(k, id, chain, nil) }},
				{name: "RecordChain", write: func(s *Store) error { return s.RecordChain(k, id, chain, nil) }},
				{name: "RecordPruned", write: func(s *Store) error { return s.RecordPruned(k, id, []string{"gone"}) }},
				{name: "RecordChainUnread", write: func(s *Store) error { return s.RecordChainUnread(k, id, "denied") }},
				{name: "Delete", write: func(s *Store) error { return s.Delete(k) }, sound: true}, // #3170 review, round 6
			},
		},
		{
			record: "the pending version",
			path:   (*Store).PendingPath,
			seed: func(t *testing.T, s *Store) {
				require.NoError(t, s.SavePending(k, Pending{Base: id, Sent: sent}, testManifest()))
			},
			writers: []writer{
				{name: "SavePending", write: func(s *Store) error { return s.SavePending(k, Pending{Sent: sent}, testManifest()) }},
				{name: "RemovePending", write: func(s *Store) error { return s.RemovePending(k) }},
			},
		},
		{
			record: "the last scan",
			path:   (*Store).LastScanPath,
			seed: func(t *testing.T, s *Store) {
				require.NoError(t, s.SaveLastScan(LastScan{Key: k, Files: 3, At: time.Now(), Anchor: 3, AnchorAt: time.Now()}))
			},
			writers: []writer{
				{name: "SaveLastScan", write: func(s *Store) error {
					return s.SaveLastScan(LastScan{Key: k, Files: 9, At: time.Now(), Anchor: 9, AnchorAt: time.Now()})
				}, sound: true},
				{name: "UpdateLastScan", write: func(s *Store) error {
					return s.UpdateLastScan(k, func(LastScan, bool) (LastScan, bool) {
						return LastScan{Files: 9, At: time.Now(), Anchor: 9, AnchorAt: time.Now()}, true
					})
				}, sound: true},
				{name: "Delete", write: func(s *Store) error { return s.Delete(k) }, sound: true}, // #3170 review, round 6
			},
		},
		{
			record: "the rewrites",
			path:   (*Store).RewritesPath,
			seed: func(t *testing.T, s *Store) {
				require.NoError(t, s.SaveRewrites(k, []Rewrite{{UploadID: id, At: time.Now(), Objects: []string{"o"}}}))
			},
			writers: []writer{
				{name: "SaveRewrites", write: func(s *Store) error {
					return s.SaveRewrites(k, []Rewrite{{UploadID: "other", At: time.Now(), Objects: []string{"p"}}})
				}},
				{name: "SaveRewrites of none, which removes it", write: func(s *Store) error { return s.SaveRewrites(k, nil) }},
				{name: "ClearRewrites, once a full version is stored", write: func(s *Store) error { return s.ClearRewrites(k) },
					sound: true},
				{name: "Delete", write: func(s *Store) error { return s.Delete(k) }, sound: true}, // #3170 review, round 6
			},
		},
	} {
		for _, d := range damages3170() {
			for _, w := range tc.writers {
				t.Run(tc.record+", "+d.name+": "+w.name, func(t *testing.T) {
					s := newTestStore(t)
					tc.seed(t, s)
					path := tc.path(s, k)
					t.Cleanup(func() { _ = os.Chmod(path, 0o600) })
					d.do(t, path)
					before := snapshot3170(t, path)

					err := w.write(s)
					if w.sound && d.heals() {
						require.NoError(t, err, "a sound replacement of a cache's record heals it")
						notes := s.TakeReplaced(k)
						require.Len(t, notes, 1, "and notes it")
						assert.Contains(t, notes[0], path)
						assert.Contains(t, notes[0], "which was "+d.class.String())
						return
					}
					require.Error(t, err, "the record is kept, and that is the error")
					assert.Contains(t, err.Error(), path, "the error names the file")
					assert.True(t, bytes.Equal(before, snapshot3170(t, path)), "nothing written over it")
					assert.Empty(t, s.TakeReplaced(k))
				})
			}
		}
	}
}

// TestStore_AStampedSaveReplacesAnOlderFormOrADamagedEntry pins the sound
// replacement of an entry (#3170 review, round 4, rule C): a Save with S3's
// stamp of the bytes it caches, the response to their PUT or to the GET
// that read them back (WithStamp), or a listing whose ETag is theirs
// (WithListedStamp, round 3, item 2), writes over this release's own older
// form of the entry, and a damaged one, and notes that. Round 3 kept a
// damaged one, so a write-only writer with a torn entry started a new
// dataset every cycle. Without a stamp, and with a listing's whose ETag is
// no bytes' the Save holds, as under a KMS key, the entry is kept as it is:
// a listing alone says nothing of the bytes. An entry the file system won't
// give up, one a later release wrote, and one a release before v0.58.0
// wrote, which the format floor refuses (#3166, CS-13(b); round 4,
// decision 1), are kept, stamp or none.
func TestStore_AStampedSaveReplacesAnOlderFormOrADamagedEntry(t *testing.T) {
	k := testKey()
	object := manifest.ObjectStamp{Key: "base/writers/lab-nas-1/uploads/u/manifest.json.gz", Size: 512,
		ETag: `"0123"`}
	later := damage3170{"a later release's", func(t *testing.T, path string) { withFloor(t, path, "v0.59") },
		keep.Newer, false}
	for _, d := range append(damages3170(), later) {
		for _, st := range []struct {
			name  string
			opts  []SaveOption
			sound bool
		}{
			{"no stamp", nil, false},
			{"with S3's stamp", []SaveOption{WithStamp(object)}, true},
			{"with a listing's stamp of the bytes held", []SaveOption{WithListedStamp(object, "0123")}, true},
			{"with a listing's stamp of no bytes held", []SaveOption{WithListedStamp(object, `"4567"`)}, false},
			{"with a listing's stamp, and no bytes' ETag", []SaveOption{WithListedStamp(object, "")}, false},
		} {
			t.Run(d.name+", "+st.name, func(t *testing.T) {
				s := newTestStore(t)
				require.NoError(t, s.Save(k, testManifest(), "test"))
				path := s.EntryPath(k)
				t.Cleanup(func() { _ = os.Chmod(path, 0o600) })
				d.do(t, path)
				before := snapshot3170(t, path)

				next := testManifest()
				next.UploadID, next.DatasetID = "20261003-120000-full0001", "20261003-120000-full0001"
				err := s.Save(k, next, "test", st.opts...)
				if st.sound && d.heals() {
					require.NoError(t, err, "replaced from the store")
					got, err := s.Load(k, 0)
					require.NoError(t, err)
					assert.Equal(t, next.UploadID, got.UploadID)
					notes := s.TakeReplaced(k)
					require.Len(t, notes, 1, "and the replacement noted")
					assert.Contains(t, notes[0], "replaced the manifest cache entry, "+path+", which was "+d.class.String())
					return
				}
				require.Error(t, err)
				require.ErrorIs(t, err, keep.ErrKept)
				assert.Contains(t, err.Error(), "kept the manifest cache entry, "+path+", as it is, not written over")
				assert.True(t, bytes.Equal(before, snapshot3170(t, path)), "nothing written over it")
				assert.Empty(t, s.TakeReplaced(k))
			})
		}
	}
}
