package cmd

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/internal/floor/floortest"
	"github.com/scttfrdmn/cargoship/pkg/manifestcache"
)

// rewriteCacheEntryField sets field of store's one entry to value, leaving the
// rest of the entry, its manifest bytes and their digest included, as stored.
func rewriteCacheEntryField(t *testing.T, store *manifestcache.Store, field string, value any) {
	t.Helper()
	entries, err := filepath.Glob(filepath.Join(store.Dir(), "*.json"))
	if err != nil || len(entries) != 1 {
		t.Fatalf("glob: %v %v", entries, err)
	}
	data, err := os.ReadFile(entries[0])
	if err != nil {
		t.Fatal(err)
	}
	var e map[string]json.RawMessage
	if err := json.Unmarshal(data, &e); err != nil {
		t.Fatal(err)
	}
	if e[field], err = json.Marshal(value); err != nil {
		t.Fatal(err)
	}
	if data, err = json.Marshal(e); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(entries[0], data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestResolvePreviousManifest_NewerCargoshipEntryFailsTheCycle pins #1582: a
// write-only writer's cache entry that a newer cargoship wrote, one whose
// manifest needs a format feature this build doesn't know or is a newer major
// format version, or whose schema is newer than this build's, was refused like
// a corrupt one: a note, and a full
// sync that, with no dataset identity to continue, started a new dataset. It
// now fails the cycle and says why. A corrupt, stale or older entry still
// costs a full sync, as before.
func TestResolvePreviousManifest_NewerCargoshipEntryFailsTheCycle(t *testing.T) {
	seed := func(t *testing.T, version string, required ...string) (*manifestcache.Store, syncRunParams) {
		t.Helper()
		store, err := manifestcache.NewStore(t.TempDir())
		if err != nil {
			t.Fatalf("NewStore: %v", err)
		}
		p := cacheTestParams(t, store)
		m := cachedManifest("v2")
		m.Version, m.DatasetID, m.VersionOrdinal, m.RequiredFeatures = version, "ds", 2, required
		if err := store.Save(cacheKeyFor(p), m, "test"); err != nil {
			t.Fatalf("seed Save: %v", err)
		}
		return store, p
	}

	for _, tc := range []struct {
		name  string
		setup func(t *testing.T) syncRunParams
		want  []string // in the error; none: no error, a full sync
	}{
		{"its manifest needs a feature this cargoship doesn't know", func(t *testing.T) syncRunParams {
			_, p := seed(t, "2.3", "cargoship-test-future-layout-1582")
			return p
			// #3166 review round 10, rule G: a later release's refusal,
			// whose way on is to upgrade, and not to remove the entry,
			// which the #1582 way on said to start a new dataset.
		}, []string{"newer cargoship", `"cargoship-test-future-layout-1582"`, "s3://fleet-bucket/base/writers/lab-nas-1", floor.NewerWayOn}},
		{"its manifest is a newer major format version", func(t *testing.T) syncRunParams {
			_, p := seed(t, "3.0")
			return p
		}, []string{"newer cargoship", "manifest format version \"3.0\" is newer than this cargoship reads", floor.NewerWayOn}},
		{"its schema is newer than this cargoship's", func(t *testing.T) syncRunParams {
			store, p := seed(t, "2.3")
			rewriteCacheEntryField(t, store, "schema_version", manifestcache.SchemaVersion+1)
			return p
			// #3170: a later release's refusal too, whose way on is to
			// upgrade, with its file named.
		}, []string{"newer cargoship", "schema 3", ".json was written by", floor.NewerWayOn}},
		{"it is corrupt", func(t *testing.T) syncRunParams {
			store, p := seed(t, "2.3")
			rewriteCacheEntryField(t, store, "manifest_sha256", "cargoship-test-not-the-digest")
			return p
		}, nil},
		{"its schema is older", func(t *testing.T) syncRunParams {
			store, p := seed(t, "2.3")
			rewriteCacheEntryField(t, store, "schema_version", manifestcache.SchemaVersion-1)
			return p
		}, nil},
		{"it is stale", func(t *testing.T) syncRunParams {
			store, p := seed(t, "2.3")
			backdateCacheEntry(t, store, manifestcache.DefaultMaxAge+time.Hour)
			return p
		}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := resolvePreviousManifest(tc.setup(t), accessDenied())
			if got.manifest != nil || got.source != deltaSourceNone {
				t.Fatalf("got manifest=%v source=%q, want no manifest to diff against", got.manifest, got.source)
			}
			if len(tc.want) == 0 {
				if got.err != nil || got.note == "" {
					t.Fatalf("err=%v note=%q, want a note and a full sync", got.err, got.note)
				}
				return
			}
			if got.err == nil {
				t.Fatalf("no error (note %q, identity %+v): the full sync would start a new dataset", got.note, got.identity)
			}
			for _, w := range tc.want {
				if !strings.Contains(got.err.Error(), w) {
					t.Errorf("error %q doesn't say %q", got.err, w)
				}
			}
			if slices.Contains(tc.want, floor.NewerWayOn) { // rule A: nothing says to remove it
				for _, rm := range []string{"docker compose exec ghostship rm", "Remove-Item", "remove"} {
					if strings.Contains(got.err.Error(), rm) {
						t.Errorf("error %q says %q of a later release's entry", got.err, rm)
					}
				}
				floortest.AssertEachWayOnOnce(t, got.err.Error(), floor.NewerWayOn)
			}
		})
	}
}
