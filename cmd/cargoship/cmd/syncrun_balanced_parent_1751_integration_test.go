//go:build integration

package cmd

import (
	"context"
	"crypto/rand"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestRunOneSync_BalancedCachedParentIsBuiltOn pins #1751. `balance
// --execute` repacks the files it moves into new chunks, rewrites the
// upload's manifest, then deletes the chunks it vacated. A write-only writer
// still holds the manifest it cached before the balance, which names the
// vacated chunks, so #1638's check counted them lost: the next cycle uploaded
// every file again as a full version, and its warning said an interrupted
// delete had left the version without its data. The version is whole, and a
// restore reads its stored, rebalanced manifest. The cycle builds on it.
func TestRunOneSync_BalancedCachedParentIsBuiltOn(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	// Over direct mode's 5 MB average, so the files are packed into a chunk,
	// and two files over four shards are one chunk that the balance vacates.
	want := map[string]string{"a.dat": randomText(t, 5<<20+1<<19), "b.dat": randomText(t, 5<<20+1<<19)}
	src := writeSourceTree(t, want)
	p := fleetCycleParams(t, e, src, fleetRoleS3(e.s3, "writers/w1", nil))
	p.shardCount = 4
	first, err := runOneSync(ctx, p)
	require.NoError(t, err)
	v1 := first.Result.UploadID
	before, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, p.prefix, v1)
	require.NoError(t, err)
	require.Len(t, before.Chunks, 1, "the two files are packed into one chunk")

	out, err := e.balance(t, p.prefix, v1, nil, "--execute")
	require.NoError(t, err, out)
	require.Contains(t, out, "Deleted 1 of 1 vacated chunk(s)", "the balance vacated the cached chunk:\n%s", out)

	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	assert.Equal(t, deltaSourceCache, res.DeltaSource)
	assert.True(t, res.NoChanges, "nothing changed locally, and the balanced version holds every file")
	assert.Equal(t, []string{v1}, syncUploadIDs(t, e, p.prefix), "no full version is uploaded")
	t.Logf("parent warning: %s", res.ParentWarning)
	assert.NotContains(t, res.ParentWarning, "delete", "nothing was deleted, so it must not send the operator to delete a version")
	if t.Failed() {
		t.FailNow()
	}

	// A change chains to the balanced version, and the dataset restores.
	want["b.dat"] = "cargoship-test b, version two\n"
	touchFile(t, src, "b.dat", want["b.dat"], time.Now().Add(-time.Hour))
	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	assert.Equal(t, deltaSourceCache, res.DeltaSource)
	vs := deletionTestVersions(t, e, p.prefix)
	require.Len(t, vs, 2)
	assert.Equal(t, v1, vs[1].PreviousManifestID, "it builds on the balanced version")
	assert.Equal(t, manifest.SyncTypeIncremental, vs[1].SyncType)
	assertDatasetRestores(t, e, p.prefix, want)
}

// randomText returns n random bytes as a string: content that
// compression can't shrink.
func randomText(t *testing.T, n int) string {
	t.Helper()
	b := make([]byte, n)
	_, err := rand.Read(b)
	require.NoError(t, err)
	return string(b)
}
