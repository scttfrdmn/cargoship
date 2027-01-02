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

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// damage3170 is a way a record of the cache is one a read refuses, but for
// a later release's, which TestStore_NeverWritesOverALaterReleasesRecord
// covers.
type damage3170 struct {
	name string
	do   func(t *testing.T, path string)
	// older is set for this release's own older form, which a Save with
	// S3's stamp of its manifest writes over an entry of.
	older bool
}

func damages3170() []damage3170 {
	return []damage3170{
		{"incomplete", func(t *testing.T, path string) {
			rewriteRecord(t, path, func(f map[string]json.RawMessage) { delete(f, "key") })
		}, true},
		{"a release before v0.58.0's", asV057, true},
		{"not JSON", func(t *testing.T, path string) { require.NoError(t, os.WriteFile(path, []byte("{"), 0o600)) }, false},
		{"unreadable", func(t *testing.T, path string) {
			if runtime.GOOS == "windows" || os.Geteuid() == 0 {
				t.Skip("a mode that refuses its owner a read")
			}
			require.NoError(t, os.Chmod(path, 0o000))
		}, false},
	}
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
// system won't give up. UpdateLastScan took one it couldn't use for none,
// and wrote over it; SaveRewrites of none, and RemovePending, removed one.
// An entry is written over by a Save with S3's stamp of its manifest when
// it is this release's own older form (TestStore_AStampedSaveRewritesAnOlderFormOfTheEntry).
func TestStore_KeepsARecordAReadRefuses(t *testing.T) {
	k := testKey()
	sent := manifest.ObjectStamp{Key: "base/writers/lab-nas-1/uploads/v2/manifest.json.gz", Size: 512, ETag: `"0123"`}
	id := testManifest().UploadID
	chain := []string{id}
	type writer struct {
		name  string
		write func(*Store) error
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
				{"Save", func(s *Store) error { return s.Save(k, testManifest(), "test") }},
				{"Refresh", func(s *Store) error { return s.Refresh(k, id, chain, nil) }},
				{"RecordChain", func(s *Store) error { return s.RecordChain(k, id, chain, nil) }},
				{"RecordPruned", func(s *Store) error { return s.RecordPruned(k, id, []string{"gone"}) }},
				{"RecordChainUnread", func(s *Store) error { return s.RecordChainUnread(k, id, "denied") }},
				{"Delete", func(s *Store) error { return s.Delete(k) }},
			},
		},
		{
			record: "the pending version",
			path:   (*Store).PendingPath,
			seed: func(t *testing.T, s *Store) {
				require.NoError(t, s.SavePending(k, Pending{Base: id, Sent: sent}, testManifest()))
			},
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
			writers: []writer{
				{"SaveLastScan", func(s *Store) error {
					return s.SaveLastScan(LastScan{Key: k, Files: 9, At: time.Now(), Anchor: 9, AnchorAt: time.Now()})
				}},
				{"UpdateLastScan", func(s *Store) error {
					return s.UpdateLastScan(k, func(LastScan, bool) (LastScan, bool) {
						return LastScan{Files: 9, At: time.Now(), Anchor: 9, AnchorAt: time.Now()}, true
					})
				}},
				{"Delete", func(s *Store) error { return s.Delete(k) }},
			},
		},
		{
			record: "the rewrites",
			path:   (*Store).RewritesPath,
			seed: func(t *testing.T, s *Store) {
				require.NoError(t, s.SaveRewrites(k, []Rewrite{{UploadID: id, At: time.Now(), Objects: []string{"o"}}}))
			},
			writers: []writer{
				{"SaveRewrites", func(s *Store) error {
					return s.SaveRewrites(k, []Rewrite{{UploadID: "other", At: time.Now(), Objects: []string{"p"}}})
				}},
				{"SaveRewrites of none, which removes it", func(s *Store) error { return s.SaveRewrites(k, nil) }},
				{"Delete", func(s *Store) error { return s.Delete(k) }},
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
					require.Error(t, err, "the record is kept, and that is the error")
					assert.Contains(t, err.Error(), path, "the error names the file")
					assert.True(t, bytes.Equal(before, snapshot3170(t, path)), "nothing written over it")
				})
			}
		}
	}
}

// TestStore_AStampedSaveRewritesAnOlderFormOfTheEntry pins the one
// exception to the #3170 review's round-3 rule, for "a cache of store data:
// this release's own older form is re-read from the store": a Save with
// S3's stamp of its manifest (WithStamp), as the write's response or a
// listing gives it, writes over an entry that decodes and that a release
// before v0.58.0 wrote, or that lacks a key every entry records. Without a
// stamp, a read of the store that failed or that the cycle couldn't make,
// the entry is kept as it is. An entry that doesn't decode, one the file
// system won't give up, and one a later release wrote are kept, stamp or
// none.
func TestStore_AStampedSaveRewritesAnOlderFormOfTheEntry(t *testing.T) {
	k := testKey()
	stamp := WithStamp(manifest.ObjectStamp{Key: "base/writers/lab-nas-1/uploads/u/manifest.json.gz", Size: 512,
		ETag: `"0123"`})
	later := damage3170{"a later release's", func(t *testing.T, path string) { withFloor(t, path, "v0.59") }, false}
	for _, d := range append(damages3170(), later) {
		for _, stamped := range []bool{true, false} {
			name := d.name + ", no stamp"
			if stamped {
				name = d.name + ", with S3's stamp"
			}
			t.Run(name, func(t *testing.T) {
				s := newTestStore(t)
				require.NoError(t, s.Save(k, testManifest(), "test"))
				path := s.EntryPath(k)
				t.Cleanup(func() { _ = os.Chmod(path, 0o600) })
				d.do(t, path)
				before := snapshot3170(t, path)

				next := testManifest()
				next.UploadID, next.DatasetID = "20261003-120000-full0001", "20261003-120000-full0001"
				var opts []SaveOption
				if stamped {
					opts = append(opts, stamp)
				}
				err := s.Save(k, next, "test", opts...)
				if stamped && d.older {
					require.NoError(t, err, "rewritten from the store")
					got, err := s.Load(k, 0)
					require.NoError(t, err)
					assert.Equal(t, next.UploadID, got.UploadID)
					return
				}
				require.Error(t, err)
				assert.Contains(t, err.Error(), "kept the manifest cache entry, "+path+", as it is, not written over")
				assert.True(t, bytes.Equal(before, snapshot3170(t, path)), "nothing written over it")
			})
		}
	}
}
