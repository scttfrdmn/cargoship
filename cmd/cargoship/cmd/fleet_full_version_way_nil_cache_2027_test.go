package cmd

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifestcache"
)

// TestRemoveCacheEntryFor_WithNoCacheNamesSyncForce pins #2044's review,
// Low 1. removeCacheEntryFor read the entry's path from p's manifest cache,
// so a caller with a nil Store, as a cycle off the cache path has, would
// panic the cycle, and a `ghostship run` container with it into a crash
// loop. A cycle with no cache reads its manifests from S3, so its way to a
// full version is fleetForceSync (#1784), as fleetChunkFlagsWay names for
// one that read S3.
func TestRemoveCacheEntryFor_WithNoCacheNamesSyncForce(t *testing.T) {
	var none *manifestcache.Store
	p := syncRunParams{bucket: "b", prefix: "p", sourcePath: "/src", writerID: "w1", manifestCache: none}
	for name, way := range map[string]func() string{
		"removeCacheEntryFor": func() string { return removeCacheEntryFor(p, "make this writer's cycles build on one") },
		"removeCacheEntry":    func() string { return removeCacheEntry(p) },
	} {
		t.Run(name, func(t *testing.T) {
			var got string
			require.NotPanics(t, func() { got = way() })
			assert.Contains(t, got, composeExec+" "+fleetForceSyncCommand(p))
			assert.NotContains(t, got, "manifest cache entry", "there is no entry to remove")
		})
	}
}
