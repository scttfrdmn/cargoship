package manifestcache

import (
	"errors"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/internal/jsonkeys/jsonkeystest"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestStore_RefusesARecordWithoutAnyKeyItAlwaysRecords pins #3170's review,
// finding 1, for the manifest cache: each record is written from its type
// by encoding/json, which writes every field whose tag has no omitempty,
// and each read judged decoded values, so a missing key read as zero. Every
// read of an entry, a pending version, a last scan and the versions found
// rewritten refuses a record without any such key, at every depth, naming
// it (ErrIncomplete), as a record it can't use. A field added later without
// omitempty is checked too, or this fails until the record's value holds it.
func TestStore_RefusesARecordWithoutAnyKeyItAlwaysRecords(t *testing.T) {
	incomplete := func(err error) bool { return errors.Is(err, ErrIncomplete) }
	floorFirst := jsonkeystest.Elsewhere{Key: floor.Key, Refused: func(err error) bool {
		return errors.Is(err, floor.ErrBelow)
	}}
	// read writes a record's document to path and reads it with load.
	read := func(path string, load func() error) func([]byte) error {
		return func(data []byte) error {
			if err := os.WriteFile(path, data, 0o600); err != nil {
				return err
			}
			return load()
		}
	}
	doc := func(t *testing.T, path string) []byte {
		t.Helper()
		data, err := os.ReadFile(path) // #nosec G304 -- the test's own record
		require.NoError(t, err)
		return data
	}
	k := testKey()
	m := testManifest()
	stamp := manifest.ObjectStamp{Key: k.Prefix + "/uploads/" + m.UploadID + "/manifest.json", Size: 10, ETag: `"e"`}

	t.Run("an entry", func(t *testing.T) {
		s := newTestStore(t)
		require.NoError(t, s.Save(k, m, "0.58.0", WithStamp(stamp)))
		path := s.EntryPath(k)
		for name, load := range map[string]func() error{
			"Load":         func() error { _, err := s.Load(k, time.Hour); return err },
			"LoadExpired":  func() error { _, _, err := s.LoadExpired(k); return err },
			"LoadIdentity": func() error { _, err := s.LoadIdentity(k); return err },
			// entry, the read of each change of an entry (RecordChainUnread's).
			"RecordChainUnread": func() error {
				_, err := s.entry(k)
				return err
			},
		} {
			t.Run(name, func(t *testing.T) {
				before := doc(t, path)
				t.Cleanup(func() { require.NoError(t, os.WriteFile(path, before, 0o600)) })
				jsonkeystest.EachRequiredKeyRefused(t, before, &Entry{}, read(path, load), incomplete, floorFirst)
			})
		}
	})

	t.Run("a pending version", func(t *testing.T) {
		s := newTestStore(t)
		require.NoError(t, s.SavePending(k, Pending{Base: "v1", Sent: stamp, KMS: true}, m))
		path := s.PendingPath(k)
		jsonkeystest.EachRequiredKeyRefused(t, doc(t, path), &pendingFile{}, read(path, func() error {
			_, _, _, err := s.LoadPending(k)
			return err
		}), incomplete, floorFirst)
	})

	t.Run("a last scan", func(t *testing.T) {
		s := newTestStore(t)
		now := time.Now()
		require.NoError(t, s.SaveLastScan(LastScan{Key: k, Files: 3, At: now, Anchor: 4, AnchorAt: now}))
		path := s.LastScanPath(k)
		jsonkeystest.EachRequiredKeyRefused(t, doc(t, path), &lastScanFile{}, read(path, func() error {
			_, _, err := s.LoadLastScan(k)
			return err
		}), incomplete, floorFirst)
	})

	t.Run("the versions found rewritten", func(t *testing.T) {
		s := newTestStore(t)
		require.NoError(t, s.SaveRewrites(k, []Rewrite{{UploadID: "v1", At: time.Now(),
			Objects: []string{k.Prefix + "/uploads/v1/shard-0/chunk-0.tar.zst"}}}))
		path := s.RewritesPath(k)
		jsonkeystest.EachRequiredKeyRefused(t, doc(t, path), &rewritesFile{}, read(path, func() error {
			_, err := s.LoadRewrites(k)
			return err
		}), incomplete, floorFirst)
	})
}
