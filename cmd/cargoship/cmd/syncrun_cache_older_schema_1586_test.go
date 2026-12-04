package cmd

import (
	"strings"
	"testing"

	"github.com/scttfrdmn/cargoship/pkg/manifestcache"
)

// TestResolvePreviousManifest_OlderSchemaEntryNamesTheDataset pins #1586: a
// write-only writer's cache entry at an older schema, as each one is after a
// SchemaVersion bump, is not diffed against, but it names the dataset, so the
// full re-upload continues it, as an expired entry's does (#1454). It named
// nothing, and that full sync started a new dataset.
func TestResolvePreviousManifest_OlderSchemaEntryNamesTheDataset(t *testing.T) {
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
	rewriteCacheEntryField(t, store, "schema_version", manifestcache.SchemaVersion-1)

	got := resolvePreviousManifest(p, accessDenied())
	if got.err != nil {
		t.Fatalf("an older entry failed the cycle: %v", got.err)
	}
	if got.manifest != nil || got.source != deltaSourceNone || !strings.Contains(got.note, "entry schema") {
		t.Fatalf("got manifest=%v source=%q note=%q, want the entry refused for the delta", got.manifest, got.source, got.note)
	}
	if got.identity == nil || got.identity.DatasetID != "ds" || got.identity.VersionOrdinal != 2 {
		t.Fatalf("identity = %+v, want dataset ds at version 2: the full sync would start a new dataset", got.identity)
	}
}
