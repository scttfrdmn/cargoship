//go:build integration

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestBalance_AStoreThatGivesNoETagsKeepsThePre1012Copy pins the #3184
// review, round 2, 1. A balance of a version a release before v0.44.0
// stored at "<prefix>//uploads/" removes that copy once it has stored its
// manifest at the normalized key, and a copy whose HEAD reports the
// manifest's ETag is the manifest, on a store that keeps both keys as one
// object. Here the store gives no ETag once the manifest is written: not in
// the response to the write, and not on a read of it back or a HEAD. ""
// matched "", so the copy was taken for the manifest and left, unsaid, and
// the balance deleted the chunks it vacated, which the copy still names.
// Now an ETag matches only when it is given, so the copy is one to delete,
// which the balance can't, as it couldn't store its manifest again should
// the delete take it: the copy and the vacated chunks are kept, and the
// error says so.
func TestBalance_AStoreThatGivesNoETagsKeepsThePre1012Copy(t *testing.T) {
	e := newUploadEmulator(t)
	balanceSettings(t)
	const prefix = "no-etag-heads-legacy-3184"
	_, ids, _ := legacyChangingChain(t, e, prefix, 2, 2) // #2629: v2's two files to move
	kept := ids[1]
	legacy := prefix + "//uploads/" + kept + "/" + manifest.ManifestFileNameGZ
	before := e.keys(t, prefix)
	require.Contains(t, before, legacy)

	var written atomic.Bool
	rt := stripETag3184(func(r *http.Request) bool {
		if r.Method == http.MethodPut {
			written.Store(true)
			return true
		}
		return written.Load() && (r.Method == http.MethodGet || r.Method == http.MethodHead)
	})
	out, err := e.balanceVia(prefix, kept, rt)
	require.Error(t, err, out)
	assert.True(t, written.Load(), "the balance stored its manifest")
	assert.Contains(t, err.Error(), "rebalanced, but its pre-#1012 copy is kept, and the chunks this run vacated are "+
		"left in place")
	assert.Contains(t, err.Error(), "the legacy manifest "+legacy+" isn't deleted")
	after := e.keys(t, prefix)
	assert.Contains(t, after, legacy, "the legacy copy is kept")
	for _, k := range before {
		assert.Contains(t, after, k, "nothing is deleted, the vacated chunks the copy names among them")
	}
}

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

// TestBalanceRepair_ARerunThatCantRemoveThePre1012CopyKeepsIt pins the
// #3184 review, round 2, 3. A rerun of balance --repair of a version a
// repair marked has nothing to repair, and removes the pre-#1012 copy that
// repair couldn't (legacyCopyLeft). On a store that gives no ETag for the
// manifest, the removal can't be undone should it take the manifest too, so
// the copy is kept, which round 1 made a failure, exit 1, before the
// findings or the --format json report: the rerun stores nothing. It is kept now
// with a warning, in a dry run too, that says an earlier repair moved the
// files, and the run exits 0, with its findings and report.
func TestBalanceRepair_ARerunThatCantRemoveThePre1012CopyKeepsIt(t *testing.T) {
	e := newUploadEmulator(t)
	url, kept, legacy := legacyCopyLeft(t, e, "balance-repair-rerun-no-etag-3184")
	etagStrippingProxy(t)
	warning := "Kept the pre-#1012 manifest s3://" + e.bucket + "/" + legacy + ", which names the chunks an earlier " +
		"balance --repair moved this version's files out of"
	for _, args := range [][]string{nil, {"--execute"}, {"--format", "json"}, {"--execute", "--format", "json"}} {
		var stdout, stderr bytes.Buffer
		c := NewBalanceCmd()
		c.SetArgs(append([]string{url, "--repair", "--region", testRegion}, args...))
		c.SetOut(&stdout)
		c.SetErr(&stderr)
		c.SilenceUsage, c.SilenceErrors = true, true
		err := c.Execute()
		require.NoError(t, err, "%v\n%s\n%s", args, stdout.String(), stderr.String())
		text := stdout.String()
		if len(args) > 0 && args[len(args)-1] == "json" {
			text = stderr.String()
			var report balanceRepairReport
			require.NoError(t, json.Unmarshal(stdout.Bytes(), &report), "%v: stdout is the report: %s", args,
				stdout.String())
			assert.False(t, report.Stored, args)
		}
		assert.Contains(t, text, kept+" was checked for the files a balance before v0.52.0 moved", args)
		assert.Contains(t, text, warning, args)
		assert.NotContains(t, text, "Removed the pre-#1012 manifest", args)
		e.requireStored(t, legacy, "the pre-#1012 copy is kept")
	}
	_, err := e.s3.HeadObject(context.Background(), &s3.HeadObjectInput{Bucket: aws.String(e.bucket),
		Key: aws.String(manifest.UploadKey("balance-repair-rerun-no-etag-3184", kept, manifest.ManifestFileNameGZ))})
	assert.NoError(t, err, "the version has its manifest")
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
