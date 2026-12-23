package cmd

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"

	"github.com/scttfrdmn/cargoship/pkg/manifestcache"
)

// TestResolvePreviousManifest_ALaterBuildsViewStateCostsAFullVersion pins
// #2848. A write-only writer's cache entry whose view state a later build
// saved (manifest.UnmarshalViewState) was refused as one a newer cargoship
// wrote (#1582), so after a downgrade every cycle failed, and nothing was
// backed up until the entry was removed by hand, though this build reads its
// manifest and the dataset it names. It costs a full version of that dataset
// now, as an entry whose state an earlier build saved does: a view state is
// the cache's, and no format of the manifest's.
func TestResolvePreviousManifest_ALaterBuildsViewStateCostsAFullVersion(t *testing.T) {
	store, err := manifestcache.NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	p := cacheTestParams(t, store)
	m := cachedManifest("v2")
	m.DatasetID, m.VersionOrdinal = "ds", 2
	if err := store.Save(cacheKeyFor(p), m, "test"); err != nil {
		t.Fatalf("seed Save: %v", err)
	}
	const view = `{"version":99}`
	sum := sha256.Sum256([]byte(view))
	rewriteCacheEntryField(t, store, "view", map[string]int{"version": 99})
	rewriteCacheEntryField(t, store, "view_sha256", hex.EncodeToString(sum[:]))
	rewriteCacheEntryField(t, store, "cargoship_version", "0.99.0")

	got := resolvePreviousManifest(p, accessDenied())
	if got.err != nil {
		t.Fatalf("the cycle failed: %v", got.err)
	}
	if got.manifest != nil || got.source != deltaSourceNone {
		t.Fatalf("got manifest=%v source=%q, want no manifest to diff against", got.manifest, got.source)
	}
	if !strings.Contains(got.note, "(ignoring)") || !strings.Contains(got.note, "version 99") {
		t.Errorf("note %q doesn't say the entry's view state is ignored", got.note)
	}
	if got.identity == nil || got.identity.DatasetID != "ds" || got.identity.VersionOrdinal != 2 || !got.own {
		t.Fatalf("identity %+v own %v, want dataset ds at version 2 continued: a full version would start a new dataset",
			got.identity, got.own)
	}
}
