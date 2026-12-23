//go:build integration

package cmd

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestPrune_ReadsThePinsBeforeItPlans pins #2802. A prune planned first
// without the versions a compaction's backup pins, and returned that plan's
// refusal, so a refusal the plan with them doesn't make stopped it before
// it read the backups. Of a chunked chain v1 → v2 → v3, D, a direct version
// on v2, and F, a chunked fork of v2, an interrupted prune compacts F, and
// F's backup, which builds on v2, pins v2 and v1. A keep-last 2 keeps F and
// D. Without the pins it compacts D with v2 and v1, of another mode, and is
// refused. With them D's parent is kept, so D needs no compaction: the
// prune deletes v3, keeps v2 and v1 for the backup, and exits 1, saying so.
func TestPrune_ReadsThePinsBeforeItPlans(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	const prefix = "pins-first-2802"
	_, ids, dataset := compactionRaceChain(t, e, prefix, 3)
	v1, v2, v3 := ids[0], ids[1], ids[2]

	src := e.manifestOf(t, prefix, v2).SourcePath // the chain's source, as v3 left it
	touchFile(t, src, "f000.dat", "cargoship-test 2802 direct", time.Now().Add(time.Hour))
	out, err := e.upload(t, src, prefix, "--force-direct-upload", "--incremental", "--prev-manifest",
		e.prevManifestFile(t, prefix, v2))
	require.NoError(t, err, out)
	d := e.newUploadID(t, prefix, v1, v2, v3)
	dm := e.manifestOf(t, prefix, d)
	require.Empty(t, dm.Chunks, "the test needs a direct D")
	require.Equal(t, v2, dm.PreviousManifestID, "on v2")
	ds, err := manifest.DatasetIDOf(ctx, dm, nil)
	require.NoError(t, err)
	require.Equal(t, dataset, ds)

	fork := e.manifestOf(t, prefix, v2)
	fork.UploadID = "20991231-0000000000002802"
	fork.PreviousManifestID = v2
	fork.CreatedAt = dm.CreatedAt.Add(time.Hour)
	fork.VersionOrdinal = max(dm.VersionOrdinal, e.manifestOf(t, prefix, v3).VersionOrdinal) + 1
	require.NoError(t, fork.UploadToS3(ctx, e.s3, true))
	interrupt := interruptCompaction(fork.UploadID)
	raceProxy(t, interrupt)
	out, err = e.pruneKeeping(t, prefix, dataset, 1)
	interrupt.off.Store(true)
	require.Error(t, err, out)
	e.requireBackupPending(t, prefix)
	require.Len(t, versionsUnder(t, e, prefix), 5, "the interrupted prune deleted nothing")
	require.Empty(t, e.manifestOf(t, prefix, fork.UploadID).PreviousManifestID, "F is compacted")

	stdout, stderr, err := e.pruneSplit(t, prefix, dataset, 2)
	require.Error(t, err, "%s%s", stdout, stderr)
	assert.Equal(t, ExitError, ExitCode(err), "%v\n%s%s", err, stdout, stderr)
	assert.NotContains(t, err.Error(), "mixes", "the plan with the pins compacts nothing")
	assert.Contains(t, stderr, "Keep: version "+v2)
	assert.Contains(t, stderr, "Keep: version "+v1)
	assert.ElementsMatch(t, []string{v1, v2, d, fork.UploadID}, versionsUnder(t, e, prefix),
		"v3 is pruned; v2 and v1 are kept for the backup")
	assert.Equal(t, v2, e.manifestOf(t, prefix, d).PreviousManifestID, "D isn't compacted")
}

// pinnedOldestVersion makes, under prefix, the dataset of #2802's delete
// part: v1, holding b.txt, v2, a full version without it, and F, a fork of
// v1 that an interrupted prune compacted, whose backup builds on v1. It
// returns the dataset's ID and the three upload IDs.
func pinnedOldestVersion(t *testing.T, e *uploadEmulator, prefix string) (dataset, v1, v2, f string) {
	t.Helper()
	dataset, vs := keptDeletedFileDataset(t, e, prefix)
	v1, v2 = vs[0].UploadID, vs[1].UploadID
	fork := e.manifestOf(t, prefix, v1)
	fork.UploadID = "20991231-0000000000002803"
	fork.PreviousManifestID = v1
	fork.CreatedAt = vs[1].CreatedAt.Add(time.Hour)
	fork.VersionOrdinal = vs[1].VersionOrdinal + 1
	require.NoError(t, fork.UploadToS3(context.Background(), e.s3, true))
	interrupt := interruptCompaction(fork.UploadID)
	raceProxy(t, interrupt)
	out, err := e.pruneKeeping(t, prefix, dataset, 2)
	interrupt.off.Store(true)
	require.Error(t, err, out)
	e.requireBackupPending(t, prefix)
	require.ElementsMatch(t, []string{v1, v2, fork.UploadID}, versionsUnder(t, e, prefix), "the interrupted prune deleted nothing")
	require.Empty(t, e.manifestOf(t, prefix, fork.UploadID).PreviousManifestID, "F is compacted")
	return dataset, v1, v2, fork.UploadID
}

// TestDelete_NamesNoPruneThatKeepsTheVersion pins #2802's delete part. A
// delete refused for a file its dataset keeps names the dataset prune that
// removes the version alone (manifest.KeepLastOf), but read no backup, so
// it named one that keeps it. Of v1, holding b.txt, v2, a full version
// without it, and F, a fork of v1 that an interrupted prune compacted, F's
// backup builds on v1, so a prune keeps v1 (#1858), and the --keep-last 2
// the refusal named prunes nothing. No prune is named now.
func TestDelete_NamesNoPruneThatKeepsTheVersion(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "delete-pinned-2802"
	dataset, v1, v2, fork := pinnedOldestVersion(t, e, prefix)

	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + v1
	out, err := runOut(t, NewDeleteCmd(), url, "--yes", "--allow-dependents", "--region", testRegion)
	require.Error(t, err, out)
	assert.Contains(t, err.Error(), "refusing to delete", out)
	assert.Contains(t, err.Error(), "b.txt")
	assert.NotContains(t, err.Error(), "--keep-last", "a prune keeps v1 for F's backup")
	assert.ElementsMatch(t, []string{v1, v2, fork}, versionsUnder(t, e, prefix), "nothing was deleted")

	// The prune the refusal named before keeps v1, and prunes nothing.
	stdout, stderr, err := e.pruneSplit(t, prefix, dataset, 2, "--allow-dropping-files")
	require.Error(t, err, "%s%s", stdout, stderr)
	assert.Contains(t, stderr, "Keep: version "+v1)
	assert.ElementsMatch(t, []string{v1, v2, fork}, versionsUnder(t, e, prefix))
}

// TestDelete_RefusesAsBeforeWhenTheBackupsCantBeRead pins #2824 review
// round 1. A delete whose refusal names a prune reads the backups beside
// the dataset's versions (#2802), and when S3 refused a read it failed
// with that error, not the refusal v0.54.0 gave: the files it would drop
// weren't listed, nor --allow-dropping-files. It refuses as before now,
// names no prune, and says the backups couldn't be read.
func TestDelete_RefusesAsBeforeWhenTheBackupsCantBeRead(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "delete-pins-unread-2824"
	_, v1, v2, fork := pinnedOldestVersion(t, e, prefix)
	raceProxy(t, &raceStep{every: true, status: http.StatusForbidden, match: func(r *http.Request) bool {
		return strings.HasSuffix(r.URL.Path, preCompactBackupSuffix)
	}})

	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + v1
	out, err := runOut(t, NewDeleteCmd(), url, "--yes", "--allow-dependents", "--region", testRegion)
	require.Error(t, err, out)
	assert.Contains(t, err.Error(), "refusing to delete", out)
	assert.Contains(t, err.Error(), "b.txt", "the files it would drop are listed")
	assert.Contains(t, err.Error(), "--allow-dropping-files to delete it anyway")
	assert.Contains(t, err.Error(), "no dataset prune is named: the backups beside the dataset's versions")
	assert.Contains(t, err.Error(), "couldn't be read")
	assert.NotContains(t, err.Error(), "--keep-last")
	assert.ElementsMatch(t, []string{v1, v2, fork}, versionsUnder(t, e, prefix), "nothing was deleted")
}
