package manifestcache

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/internal/keep"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestStore_ARecordBelowTheFloorIsKeptByASoundReplacement pins #3170's
// review, round 4, decision 1: a record of the cache a release before
// v0.58.0 wrote is Older by class (floor.ErrBelow), but the format floor
// refuses it (#3166, CS-13(b)), and a pre-floor record is refused, never
// written over or removed on that account. Each sound replacement of the
// cache took it for this release's own older form, and healed it: a Save
// with S3's stamp wrote over the entry, a fresh scan over the last scan,
// and a confirmed full version removed the rewrites record, each with a
// note. Each keeps it as it is, with the floor's refusal and its way on
// once, and notes nothing.
func TestStore_ARecordBelowTheFloorIsKeptByASoundReplacement(t *testing.T) {
	at := time.Now().UTC().Add(-time.Minute)
	stamp := WithStamp(manifest.ObjectStamp{Key: "k", Size: 1, ETag: `"e"`})
	for _, rec := range []struct {
		name string
		path func(*Store, Key) string
		save func(t *testing.T, s *Store, k Key) // as this build writes it
		read func(s *Store, k Key) error         // the read a write over it makes
		heal func(s *Store, k Key) error         // its sound replacement
		op   string
	}{
		{"the entry", (*Store).EntryPath,
			func(t *testing.T, s *Store, k Key) { require.NoError(t, s.Save(k, testManifest(), "test")) },
			func(s *Store, k Key) error { return s.readEntry(k) },
			func(s *Store, k Key) error { return s.Save(k, testManifest(), "test", stamp) },
			"written over"},
		{"the last scan", (*Store).LastScanPath,
			func(t *testing.T, s *Store, k Key) {
				require.NoError(t, s.SaveLastScan(LastScan{Key: k, Files: 2, At: at, Anchor: 3, AnchorAt: at}))
			},
			func(s *Store, k Key) error { _, _, err := s.LoadLastScan(k); return err },
			func(s *Store, k Key) error {
				return s.SaveLastScan(LastScan{Key: k, Files: 9, At: at, Anchor: 9, AnchorAt: at})
			},
			"written over"},
		{"the rewrites record", (*Store).RewritesPath,
			func(t *testing.T, s *Store, k Key) {
				require.NoError(t, s.SaveRewrites(k, []Rewrite{{UploadID: "v1", Objects: []string{"o"}, At: at}}))
			},
			func(s *Store, k Key) error { _, err := s.LoadRewrites(k); return err },
			func(s *Store, k Key) error { return s.ClearRewrites(k) },
			"removed"},
	} {
		t.Run(rec.name, func(t *testing.T) {
			s, k := newTestStore(t), testKey()
			rec.save(t, s, k)
			path := rec.path(s, k)
			asV057(t, path)
			before, err := os.ReadFile(path) // #nosec G304 -- a test's own temp file
			require.NoError(t, err)
			rerr := rec.read(s, k)
			require.ErrorIs(t, rerr, floor.ErrBelow)
			assert.Equal(t, keep.Older, keep.ClassOf(rerr), "Older by class")

			err = rec.heal(s, k)
			require.ErrorIs(t, err, keep.ErrKept, "a sound replacement kept a record below the floor")
			require.ErrorIs(t, err, floor.ErrBelow)
			assert.Contains(t, err.Error(), ", "+path+", as it is, not "+rec.op+": ")
			way := floor.WayOn(err)
			require.NotEmpty(t, way)
			assert.Equal(t, 1, strings.Count(err.Error(), way), "the way on once: %s", err)
			after, err := os.ReadFile(path) // #nosec G304 -- a test's own temp file
			require.NoError(t, err)
			assert.Equal(t, string(before), string(after), "nothing writes over it, or removes it")
			assert.Empty(t, s.TakeReplaced(k), "and nothing is noted replaced")
		})
	}
}
