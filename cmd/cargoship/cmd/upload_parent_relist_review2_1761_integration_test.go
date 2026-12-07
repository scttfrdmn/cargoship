//go:build integration

package cmd

import (
	"context"
	"crypto/rand"
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestCheckIncrementalParentData_ListedBeforeARebalance: the version an
// incremental upload builds on is listed (its snapshot, #1562) before its
// manifest is read, so a `cargoship balance --execute` between the two
// leaves a manifest naming chunks the listing doesn't hold, at the keys the
// rebalance wrote after it (#1761 review round 2). That isn't data a delete
// removed: the version is listed again before it is refused. The change is
// the snapshot's to see, just before the new manifest is written.
func TestCheckIncrementalParentData_ListedBeforeARebalance(t *testing.T) {
	ctx := context.Background()
	e := newUploadEmulator(t)
	const prefix = "incr-listed-before-rebalance-1761"
	files := map[string]string{}
	for _, name := range []string{"f000.dat", "f001.dat"} {
		buf := make([]byte, 16*1024)
		_, err := rand.Read(buf)
		require.NoError(t, err)
		files[name] = string(buf)
	}
	_, err := e.upload(t, writeSourceTree(t, files), prefix, "--direct-upload=false", "--shard-count", "4")
	require.NoError(t, err)
	v1 := e.newUploadID(t, prefix)
	local, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, v1)
	require.NoError(t, err)
	listed, err := incrementalParent(ctx, io.Discard, e.s3, e.bucket, prefix, v1, parentRole{})
	require.NoError(t, err)
	require.NotNil(t, listed)

	out, err := e.balance(t, prefix, v1, nil, "--execute")
	require.NoError(t, err, out)
	require.NotEmpty(t, rebalanceChunks(e.keys(t, prefix)), "the rebalance moved its chunk:\n%s", out)

	store := syncManifestStore{s3: e.s3, bucket: e.bucket, prefix: prefix}
	assert.NoError(t, checkIncrementalParentData(ctx, io.Discard, listed, parentRole{}, local, storedVersion(store, v1, false)))
}
