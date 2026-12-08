//go:build integration

package cmd

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
)

// TestPrune_ClosesWhatItDeletedWhileABackupKeepsAVersion pins how #1858 and
// #1941 meet at the end of a prune: a prune that deletes versions while a
// compaction's backup keeps another exits 1, and still closes the accrual
// of what it deleted, as its deletes stand. Of a dataset v1 → v2 → v3 with
// a fork of v2 off v1, the fork's interrupted compaction keeps v1, and v3's
// f000, which the fork doesn't name, is deleted.
func TestPrune_ClosesWhatItDeletedWhileABackupKeepsAVersion(t *testing.T) {
	e := newUploadEmulator(t)
	deletionStore(t)
	ctx := context.Background()
	const prefix = "pin-and-accrual"
	_, ids, dataset := compactionRaceChain(t, e, prefix, 3, "--project", "p")
	v1, v2, v3 := ids[0], ids[1], ids[2]
	fork := e.manifestOf(t, prefix, v2)
	require.Equal(t, v1, fork.PreviousManifestID)
	fork.UploadID = "20991231-0000000000001941"
	fork.CreatedAt = fork.CreatedAt.Add(time.Hour)
	fork.VersionOrdinal = e.manifestOf(t, prefix, v3).VersionOrdinal + 1
	require.NoError(t, fork.UploadToS3(ctx, e.s3, true))
	interrupt := interruptCompaction(fork.UploadID)
	raceProxy(t, interrupt)
	out, err := e.pruneKeeping(t, prefix, dataset, 1)
	interrupt.off.Store(true)
	require.Error(t, err, out)
	e.requireBackupPending(t, prefix)
	require.Len(t, openEntriesOf(t, v3), 1, "the interrupted prune deleted nothing")

	stdout, stderr, err := e.pruneSplit(t, prefix, dataset, 1)
	require.Error(t, err, "%s%s", stdout, stderr)
	assert.Equal(t, ExitError, ExitCode(err), "%v", err)
	assert.Contains(t, stderr, "Keep: version "+v1)
	assert.Equal(t, []string{v1, fork.UploadID}, versionsUnder(t, e, prefix), "v2 and v3 are pruned, v1 kept")
	assert.Contains(t, stdout, "Budget store: closed")
	closes := closesOf(t, v3)[cargoconfig.StorageClassStandard]
	require.Len(t, closes, 1, "v3's f000 is deleted: %s%s", stdout, stderr)
	assert.Equal(t, cost.ClosePrune, closes[0].Reason)
	assert.Empty(t, openEntriesOf(t, v3), "nothing of v3's data is left")
}
