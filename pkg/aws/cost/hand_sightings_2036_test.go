package cost

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// #2036: the ledger's first sightings of data no project's budget counts
// (AccrualSighting), which bound --attribute's TIME.

// testSightings is two valid first sightings, in order.
func testSightings() []AccrualSighting {
	return []AccrualSighting{
		{UploadID: "up-a", Location: "s3://b/m", Class: "GLACIER", At: day(2027, 2, 1)},
		{UploadID: "up-a", Location: "s3://b/m", Class: "STANDARD", At: day(2027, 2, 3)},
	}
}

// TestAccrualLedger_ValidatesSightings: a first sighting names its upload,
// its location in s3://bucket[/prefix] form and its class as S3 lists it,
// and has a time; the ledger holds them sorted by location, upload and
// class, each once.
func TestAccrualLedger_ValidatesSightings(t *testing.T) {
	require.NoError(t, AccrualLedger{Sightings: testSightings()}.Validate())
	one := func(f func(*AccrualSighting)) []AccrualSighting {
		s := testSightings()[:1]
		f(&s[0])
		return s
	}
	for name, tc := range map[string]struct {
		sightings []AccrualSighting
		want      string
	}{
		"no upload":              {one(func(s *AccrualSighting) { s.UploadID = "" }), "it names no upload"},
		"no location":            {one(func(s *AccrualSighting) { s.Location = "" }), "it names no location"},
		"a location not one":     {one(func(s *AccrualSighting) { s.Location = "b/m" }), "its location: "},
		"a location not in form": {one(func(s *AccrualSighting) { s.Location = "s3://b/m/" }), `its location isn't in s3://bucket[/prefix] form ("s3://b/m")`},
		"no class":               {one(func(s *AccrualSighting) { s.Class = "" }), "it names no class"},
		"a class not as listed":  {one(func(s *AccrualSighting) { s.Class = "glacier" }), `its class isn't as S3 lists it ("GLACIER")`},
		"no time":                {one(func(s *AccrualSighting) { s.At = time.Time{} }), "it has no time"},
		"out of order":           {[]AccrualSighting{testSightings()[1], testSightings()[0]}, "aren't sorted by location, upload and class, each once"},
		"twice":                  {[]AccrualSighting{testSightings()[0], testSightings()[0]}, "aren't sorted by location, upload and class, each once"},
		"another upload first": {[]AccrualSighting{{UploadID: "up-b", Location: "s3://b/m", Class: "GLACIER", At: day(2027, 2, 1)}, testSightings()[0]},
			"aren't sorted"},
	} {
		t.Run(name, func(t *testing.T) {
			err := AccrualLedger{Sightings: tc.sightings}.Validate()
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
			assert.Contains(t, err.Error(), "first sighting")
		})
	}
}

// TestAccrualLedger_KeepsSightings: a clone holds the ledger's first
// sightings and shares none of them, and a settle keeps them as they are.
func TestAccrualLedger_KeepsSightings(t *testing.T) {
	l := testLedger(t)
	l.Sightings = testSightings()
	c := l.clone()
	require.Equal(t, testSightings(), c.Sightings)
	c.Sightings[0].At = day(2027, 2, 2)
	assert.Equal(t, testSightings(), l.Sightings, "the clone shares nothing")

	settled, err := l.Settle(day(2027, 3, 1), day(2027, 3, 10))
	require.NoError(t, err)
	require.NotEmpty(t, settled.Digests, "it settled, or the case tests nothing")
	assert.Equal(t, testSightings(), settled.Sightings)
}

// TestAccrualStores_KeepSightings: a local store's ledger file holds the
// first sightings; an S3 store's meta.json does, and no shard, and its
// mirror; each reads them back, and an unchanged ledger writes nothing.
func TestAccrualStores_KeepSightings(t *testing.T) {
	l := testLedger(t)
	l.Sightings = testSightings()
	t.Run("local", func(t *testing.T) {
		s, sibling := localTestStore(t)
		a := s.accrualStore()
		r, err := a.loadAccrual()
		require.NoError(t, err)
		require.NoError(t, a.saveAccrual(l, r.token))
		assert.Equal(t, testSightings(), readAccrualDoc(t, sibling).Sightings)
		got, err := a.loadAccrual()
		require.NoError(t, err)
		assert.Equal(t, testSightings(), got.ledger.Sightings)
	})
	t.Run("s3", func(t *testing.T) {
		f := newFakeS3()
		mirror := localStore{path: filepath.Join(t.TempDir(), "budgets.json")}
		a := newS3Store(context.Background(), f, "test-bucket", "team/", &mirror).accrualStore().(*s3AccrualStore)
		r, err := a.loadAccrual()
		require.NoError(t, err)
		require.NoError(t, a.saveAccrual(l, r.token))
		for key, body := range accrualObjectsOf(f) {
			if key == a.metaKey() {
				assert.Contains(t, string(body), `"sightings"`, "meta.json holds them")
			} else {
				assert.NotContains(t, string(body), `"sightings"`, "no shard does: %s", key)
			}
		}
		got, err := a.loadAccrual()
		require.NoError(t, err)
		assert.Equal(t, testSightings(), got.ledger.Sightings)
		assert.Equal(t, testSightings(), readAccrualDoc(t, accrualSibling(mirror.path)).Sightings, "the mirror holds them")
		puts := f.puts
		require.NoError(t, a.saveAccrual(got.ledger, got.token))
		assert.Equal(t, puts, f.puts, "an unchanged ledger writes nothing")
	})
}

// TestAccrualLedger_AnUploadKeepsSightings: an upload's save keeps the
// ledger's first sightings, in a local store's file and an S3 store's
// meta.json, as every save does.
func TestAccrualLedger_AnUploadKeepsSightings(t *testing.T) {
	const doc = `{"format":1,"sightings":[{"upload_id":"up-a","location":"s3://b/m","class":"GLACIER","at":"2027-02-01T00:00:00Z"}]}`
	want := testSightings()[:1]
	t.Run("local", func(t *testing.T) {
		store, sibling := localTestStore(t)
		require.NoError(t, os.WriteFile(sibling, []byte(doc), 0o600))
		m := testManager(t, store, nil)
		require.NoError(t, m.RecordCompletedUploadByClass(context.Background(), "j1", twoClassUsage, "us-east-1", "j1", "p", nil))
		d := readAccrualDoc(t, sibling)
		require.NotEmpty(t, d.Entries, "the upload's entries were saved, or the case tests nothing")
		assert.Equal(t, want, d.Sightings)
	})
	t.Run("s3", func(t *testing.T) {
		isolateBudgetStore(t)
		f := newFakeS3()
		meta := newTestS3Store(f).accrualStore().(*s3AccrualStore).metaKey()
		f.objects[meta], f.etags[meta] = []byte(doc), `"e1"`
		m := testManager(t, newTestS3Store(f), nil)
		require.NoError(t, m.RecordCompletedUploadByClass(context.Background(), "j1", twoClassUsage, "us-east-1", "j1", "p", nil))
		require.Greater(t, len(accrualObjectsOf(f)), 1, "the upload's entries were saved, or the case tests nothing")
		d, err := decodeAccrualDoc(accrualObjectsOf(f)[meta])
		require.NoError(t, err)
		assert.Equal(t, want, d.Sightings)
	})
}

// TestS3AccrualStore_ASightingInAShard: a shard that holds first sightings,
// which only meta.json holds, is refused, naming it.
func TestS3AccrualStore_ASightingInAShard(t *testing.T) {
	f := newFakeS3()
	store := newTestS3Store(f).accrualStore().(*s3AccrualStore)
	key := store.shardKey(accrualShard("alpha"))
	f.objects[key], f.etags[key] = []byte(`{"format":1,"sightings":[{"upload_id":"up-a","location":"s3://b/m","class":"GLACIER","at":"2027-02-01T00:00:00Z"}]}`), `"e1"`
	_, err := store.loadAccrual()
	require.ErrorIs(t, err, ErrBudgetStoreCorrupt)
	assert.Contains(t, err.Error(), key)
	assert.Contains(t, err.Error(), "first sightings (sightings), which only meta.json holds")
}
