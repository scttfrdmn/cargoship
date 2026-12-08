//go:build integration

package cmd

import (
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestPrune_DeletesTheChunksABalanceOfAPrunedVersionStoredMeanwhile pins
// #1865. A balance of a version prune removes that lands while prune runs,
// once prune has planned, stores its new chunks under that version's root.
// Prune then deleted the version's manifest and the objects it had planned
// to, and left the balance's chunks: named by nothing, and billed. Here the
// balance of v1 runs once prune has compacted v2 and checked that every
// object v2 names is stored, just before the deletes. Prune lists the pruned
// versions' roots again before it deletes, and deletes a balance's chunks
// that no manifest it keeps names.
func TestPrune_DeletesTheChunksABalanceOfAPrunedVersionStoredMeanwhile(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "prune-balance-1865"
	want, ids, dataset := compactionRaceChain(t, e, prefix, 2)
	pruned, kept := ids[0], ids[1]

	var written atomic.Bool
	write := isManifestWrite(kept)
	list := isListOf(prefix + "/uploads/" + pruned + "/")
	var balanceOut string
	var balanceErr error
	balance := &raceStep{after: true, match: func(r *http.Request) bool {
		if write(r) {
			written.Store(true)
			return false
		}
		return written.Load() && list(r)
	}, run: func(*http.Request) { balanceOut, balanceErr = e.balanceNow(prefix, pruned) }}
	raceProxy(t, balance)

	out, err := e.pruneKeeping(t, prefix, dataset, 1)
	balance.off.Store(true)
	require.True(t, balance.fired.Load(), "the balance ran: %s", out)
	require.NoError(t, balanceErr, balanceOut)
	require.Contains(t, balanceOut, "Files moved:")
	require.NoError(t, err, out)
	assert.Contains(t, out, "a balance of a pruned version stored while this prune ran")
	m := e.manifestOf(t, prefix, kept)
	named := map[string]bool{}
	for _, c := range m.Chunks {
		named[manifest.ResolveObjectKey(m.Prefix, m.Bucket, c.S3Key)] = true
	}
	for _, k := range e.keys(t, prefix+"/uploads/"+pruned) {
		assert.True(t, named[k], "%s is left under v1's root, and v2 doesn't name it: %s", k, out)
	}
	assert.Equal(t, []string{kept}, versionsUnder(t, e, prefix))
	restoresAll(t, "s3://"+e.bucket+"/"+prefix+"/uploads/"+kept, want)
}
