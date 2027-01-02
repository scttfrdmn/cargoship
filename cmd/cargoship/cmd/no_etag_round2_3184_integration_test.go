//go:build integration

package cmd

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestPrune_ADryRunRefusesAKeptVersionListedWithNoETag pins the #3184
// review, round 2, 2. A prune refuses to delete anything when a kept
// self-contained version was listed with no ETag, as whether another
// command stored another manifest of it while prune checked it can't be
// told (round 1). That ran only in --execute's check before the deletes,
// so a dry run exited 0 for a prune --execute refuses, exit 1. Both refuse
// now, in the plan's checks, with the same error. The dataset's kept head is
// self-contained already, so the prune compacts and stamps nothing.
func TestPrune_ADryRunRefusesAKeptVersionListedWithNoETag(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "no-etag-kept-self-3184"
	_, kept, pruned, dataset := compactionRaceDataset(t, e, prefix, 2)
	ctx := context.Background()
	head, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, kept)
	require.NoError(t, err)
	head.PreviousManifestID, head.DatasetID = "", pruned // its files are all its own (change 2)
	require.NoError(t, head.UploadToS3(ctx, e.s3, true))
	keys := e.keys(t, prefix)
	etagStrippingProxy(t)

	var refusals []string
	for _, args := range [][]string{{"--dry-run"}, nil} {
		stdout, stderr, err := e.pruneSplit(t, prefix, dataset, 1, args...)
		require.Error(t, err, "%v\n%s\n%s", args, stdout, stderr)
		assert.Equal(t, 1, ExitCode(err), args)
		assert.Contains(t, err.Error(), "refusing to delete anything: the store gave no ETag for the manifest of "+
			"version "+kept+", which this prune keeps", args)
		refusals = append(refusals, err.Error())
	}
	assert.Equal(t, refusals[0], refusals[1], "the dry run's refusal is --execute's")
	assert.Equal(t, keys, e.keys(t, prefix), "nothing was written or deleted")
}

// TestStampVersion_AVersionListedWithNoETagIsntStamped pins the #3184
// review, round 2, 1, of a stamp (#3005): it is stored only when the
// manifest read now is the one prune or delete checked when it listed it.
// A listing that got no ETag was taken for the one read, as the ETags were
// compared only when both were given, and the stamp was stored. Two reads
// are of one object only by ETags given and equal, so it isn't stored now.
func TestStampVersion_AVersionListedWithNoETagIsntStamped(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "no-etag-listed-stamp-3184"
	_, kept, _, _ := compactionRaceDataset(t, e, prefix, 2)
	key := manifest.UploadKey(prefix, kept, manifest.ManifestFileNameGZ)
	before := e.manifestBody(t, prefix, kept)
	listed := map[string]manifest.ManifestSource{kept: {Bucket: e.bucket, Key: key}}
	var warn bytes.Buffer
	stamped, err := stampVersion(context.Background(), "prune", &warn, e.s3, e.bucket, prefix, kept,
		time.Now().Add(time.Hour), listed)
	require.Error(t, err)
	assert.False(t, stamped)
	assert.Contains(t, err.Error(), "the store gave no ETag for its manifest s3://"+e.bucket+"/"+key+" when prune "+
		"listed it")
	assert.Equal(t, before, e.manifestBody(t, prefix, kept), "the version isn't stamped")
}
