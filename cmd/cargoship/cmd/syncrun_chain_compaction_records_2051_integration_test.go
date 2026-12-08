//go:build integration

package cmd

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestRunOneSync_APruneThatCompactsARecordedBalancedVersionCutsTheChain pins
// #2051, #2005 review F2's miss on #2016's chain check. A `cargoship
// balance --execute` rewrote v3, the version the entry builds on, and a
// cycle within the entry's age recorded the rewrite, so the entry's stamp of
// v3's manifest is still the one from before the balance. A `dataset prune
// --keep-last 1` then compacted v3 and removed v2, which the dataset reads
// nothing of, so the chain the entry records runs through a version that is
// gone. The compaction's backup is the balance's manifest, not the one
// stamped, so the chain check, judging by the stamps alone, saw no
// compaction. It took v2 for deleted and uploaded a full version, warning
// that the dataset might not restore. The record of the rewrite lists that
// manifest's size, so the backup is matched against it, as the expiry check
// matches it (throughCompaction): the chain is cut at v3, and the cycle
// builds on the dataset.
func TestRunOneSync_APruneThatCompactsARecordedBalancedVersionCutsTheChain(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	p, want, v1 := writeOnlyPackedWriter(t, e)
	src := p.sourcePath
	want["b.dat"] = randomText(t, 5<<20+1<<19)
	touchFile(t, src, "b.dat", want["b.dat"], time.Now().Add(-time.Hour))
	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	require.False(t, res.NoChanges)
	v2 := res.Result.UploadID
	// v3 replaces b.dat again, so the dataset reads nothing of v2's.
	want["b.dat"], want["c.dat"] = randomText(t, 5<<20+1<<19), randomText(t, 5<<20+1<<19)
	touchFile(t, src, "b.dat", want["b.dat"], time.Now().Add(-time.Hour))
	touchFile(t, src, "c.dat", want["c.dat"], time.Now().Add(-time.Hour))
	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	require.False(t, res.NoChanges)
	v3 := res.Result.UploadID
	require.Equal(t, []string{v3, v2, v1}, entryChain(t, p))

	out, err := e.balance(t, p.prefix, v3, nil, "--execute")
	require.NoError(t, err, out)
	require.Contains(t, out, "Deleted 1 of 1 vacated chunk(s)", "the balance vacated v3's chunk:\n%s", out)
	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	require.Equal(t, deltaSourceCache, res.DeltaSource, "the balance rewrote v3: it is built on")
	require.True(t, res.NoChanges)
	require.Equal(t, []string{v3}, rewritesOf(t, p), "a cycle within the entry's age recorded the rewrite")

	pruneWriter(t, e, p, 1)
	require.Len(t, deletionTestVersions(t, e, p.prefix), 1)
	require.Empty(t, e.keysUnder(t, p.prefix, v2), "the prune removed v2, which the dataset reads nothing of")
	key := p.prefix + "/uploads/" + v3 + "/" + manifest.ManifestFileNameGZ
	require.Contains(t, e.keysUnder(t, p.prefix, v3), key+preCompactBackupSuffix, "the prune compacted v3")
	assertDatasetRestores(t, e, p.prefix, want)

	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	w := heartbeatWarning(res)
	t.Logf("warning: %s; note: %s", w, res.CacheNote)
	assert.Equal(t, deltaSourceCache, res.DeltaSource)
	assert.True(t, res.NoChanges, "the compaction explains v2's absence: the cycle builds on the dataset")
	assert.NotContains(t, w, "chains through")
	assert.NotContains(t, w, "full version")
	assert.Len(t, deletionTestVersions(t, e, p.prefix), 1, "no full version")
	assert.Equal(t, []string{v3}, entryChain(t, p), "the chain as the prune left it is recorded")
	assertDatasetRestores(t, e, p.prefix, want)
}
