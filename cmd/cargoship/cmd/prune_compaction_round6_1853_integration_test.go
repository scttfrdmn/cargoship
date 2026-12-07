//go:build integration

package cmd

import (
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestPrune_ABalanceDuringTheLegacyRemovalIsntOverwritten pins the #1858
// review round 6's I1. Once a compaction of a legacy version is stored at the
// normalized key, RemoveLegacyManifests HEADs that key, deletes the legacy
// manifest, reads the normalized key back, and stores the compaction again
// when it doesn't read back as it. A balance of v2 that read the compaction
// stored its manifest, on condition that the compaction was still there,
// between the HEAD and the read-back: on any store the read-back then
// differs, and the restore, a plain write, stored the compaction over the
// balance's manifest. The balance's new chunks were named by nothing, and
// the compaction named the chunks the balance deleted. The restore is on
// condition that the compaction is still the object there, so the balance's
// manifest stands, and the compaction is unchecked; the error doesn't say to
// store the backup over it.
func TestPrune_ABalanceDuringTheLegacyRemovalIsntOverwritten(t *testing.T) {
	e := newUploadEmulator(t)
	balanceSettings(t)
	const prefix = "legacy-removal-balance"
	_, ids, dataset := legacyChain(t, e, prefix, 2)
	pruned, kept := ids[0], ids[1]

	atWrite, release, balanced := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var reached, released sync.Once
	let := func() { released.Do(func() { close(release) }) }
	hold := &hookTransport{before: func(r *http.Request) {
		if isManifestWrite(kept)(r) {
			reached.Do(func() { close(atWrite) })
			<-release
		}
	}}
	var balanceOut string
	var balanceErr error
	// Once the compaction is stored, a balance of v2 reads it, copies its
	// chunks, and waits to store its manifest.
	race := &raceStep{match: isManifestWrite(kept), after: true, run: func(*http.Request) {
		go func() {
			defer close(balanced)
			balanceOut, balanceErr = e.balanceVia(prefix, kept, hold)
		}()
		select {
		case <-atWrite:
		case <-balanced:
		}
	}}
	// Its write lands, and it finishes, once prune has deleted the legacy
	// manifest, before prune reads the normalized key back.
	removed := &raceStep{after: true, run: func(*http.Request) {
		let()
		<-balanced
	}, match: func(r *http.Request) bool {
		return r.Method == http.MethodDelete && strings.HasSuffix(r.URL.Path, "/uploads/"+kept+"/"+manifest.ManifestFileNameGZ)
	}}
	raceProxy(t, race, removed)

	out, err := e.pruneKeeping(t, prefix, dataset, 1)
	let()
	require.True(t, race.fired.Load(), "the prune stored its compaction:\n%s", out)
	<-balanced
	require.True(t, removed.fired.Load(), "the prune deleted the legacy manifest:\n%s", out)
	require.NoError(t, balanceErr, balanceOut)

	m := e.manifestOf(t, prefix, kept)
	var rebalanced bool
	stored := e.keys(t, prefix)
	for _, c := range m.Chunks {
		rebalanced = rebalanced || strings.Contains(c.S3Key, "/chunk-rebalance-")
		// A chunk of v1 or v2 the balance didn't vacate is at the legacy key
		// still (#1105).
		key := manifest.ResolveObjectKey(m.Prefix, m.Bucket, c.S3Key)
		legacy, _ := manifest.LegacySlashedKey(prefix, key)
		assert.True(t, slices.Contains(stored, key) || slices.Contains(stored, legacy),
			"chunk %s, which v2 names, is stored: %v", c.S3Key, stored)
	}
	assert.True(t, rebalanced, "v2's manifest is the balance's, which names its new chunk")

	require.Error(t, err, "the compaction isn't stored again over the balance's manifest:\n%s", out)
	assert.Equal(t, ExitError, ExitCode(err), "%v", err)
	assert.ErrorIs(t, err, manifest.ErrManifestChanged)
	assert.Contains(t, err.Error(), "so that command's manifest is kept, not the compaction. Don't store the backup")
	assert.NotContains(t, err.Error(), "store that backup at", "the backup would name what the balance deleted")
	assert.Len(t, e.backups(t, prefix), 1, "the compaction is unchecked, so its backup is kept")
	require.Contains(t, anyVersionsUnder(t, e, prefix), pruned, "v1 is kept")
}
