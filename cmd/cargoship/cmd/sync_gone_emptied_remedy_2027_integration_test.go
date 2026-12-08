//go:build integration

package cmd

import (
	"context"
	"os"
	"regexp"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestRunOneSync_TheEmptiedWarningsWayToAFullVersionRestores pins #2027.
// The heartbeat warning of a cycle that takes a version for emptied by a
// balance says what to do if it was deleted instead. It named a `cargoship
// sync --force`, whose full version this writer's cycles never build on: the
// sync doesn't touch the agent's manifest cache, so the cycles after it still
// diffed against the entry, and chained through the version. The way it
// names now is removing the entry. Here the version under the balanced one
// is then removed outside CargoShip, so the dataset as cached no longer
// restores. The warning's `rm` is followed, and the next cycle uploads a full
// version of a new dataset, which restores on its own, and which the cycle
// after it builds on.
func TestRunOneSync_TheEmptiedWarningsWayToAFullVersionRestores(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	p, _, v1, want := emptiedRootWriter(t, e, false)
	vs := deletionTestVersions(t, e, p.prefix)
	require.Len(t, vs, 1)
	ds, v2 := vs[0].DatasetID, vs[0].UploadID

	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	require.True(t, res.NoChanges)
	assertEmptiedNoted(t, p, res.ParentWarning, v1, v2)
	for _, k := range e.keysUnder(t, p.prefix, v2) {
		_, err := e.s3.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(k)})
		require.NoError(t, err)
	}
	require.Empty(t, deletionTestVersions(t, e, p.prefix), "the dataset as cached has no version left")

	rm := regexp.MustCompile("or with `rm '([^']+)'` on a host").FindStringSubmatch(res.ParentWarning)
	require.Len(t, rm, 2, "the warning names the entry to remove:\n%s", res.ParentWarning)
	require.NoError(t, os.Remove(rm[1]))

	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	require.False(t, res.NoChanges)
	vs = deletionTestVersions(t, e, p.prefix)
	require.Len(t, vs, 1)
	full := vs[0]
	assert.NotEqual(t, ds, full.DatasetID, "the cycle starts a new dataset")
	assert.Equal(t, manifest.SyncTypeFull, full.SyncType)
	assert.Empty(t, full.PreviousManifestID)
	assertDatasetRestores(t, e, p.prefix, want)

	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	assert.True(t, res.NoChanges)
	assert.Empty(t, res.ParentWarning, "the writer's cycles build on the full version")
	cached, _, err := p.manifestCache.LoadRecorded(cacheKeyFor(p), 0)
	require.NoError(t, err)
	assert.Equal(t, full.UploadID, cached.UploadID)
}
