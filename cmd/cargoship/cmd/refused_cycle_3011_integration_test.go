//go:build integration

package cmd

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRunOneSync_ARefusedCycleWithNoHoldBooksItsLeftoversFromItsStart pins
// #3011's review, round 2: a ghostship cycle whose parent check refused its
// version records what it left in S3 (#2039), and books it from when the
// cycle began storing, as a completed cycle's record does. With no budget
// that reserves (no cost budget or volume quota applies to the writer), its
// gate holds nothing, so that is the cycle's pipeline start. Before, the
// refused cycle's record took its start from the hold alone, and with none
// booked what the cycle left from the record, which erred low by its size
// over the cycle.
func TestRunOneSync_ARefusedCycleWithNoHoldBooksItsLeftoversFromItsStart(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	useBudgetStore(t)
	runBudgetCmd(t, "set", "other", "--volume", "1") // a store, and no budget of the writer's
	mgr, err := loadCostManager(ctx)
	require.NoError(t, err)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 3011 a\n", "b.txt": "cargoship-test 3011 b\n"})
	abs, err := filepath.Abs(src)
	require.NoError(t, err)
	p := syncRunParams{s3Client: e.s3, bucket: e.bucket, prefix: "fleet/writers/w1", sourcePath: abs, region: testRegion,
		writerID: "w1", projectID: "w1", storageClass: "STANDARD", shardCount: 2, shardStrategy: "round-robin", costMgr: mgr}
	first, err := runOneSync(ctx, p)
	require.NoError(t, err)
	touchFile(t, src, "a.txt", "cargoship-test 3011 a, version two\n", time.Now().Add(-time.Hour))
	second, err := runOneSync(ctx, p)
	require.NoError(t, err)
	v1, parent := first.Result.UploadID, second.Result.UploadID

	race := newParentRace(t, e, firstDataWrite(p.prefix, v1, parent), parentChanges[2].act(t, e, p.prefix, parent))
	p.s3Client, _ = fleetWriterClient(s3.New(e.s3.Options(), func(o *s3.Options) { o.BaseEndpoint = aws.String(race.url) }))
	touchFile(t, src, "b.txt", "cargoship-test 3011 b, version three\n", time.Now().Add(-30*time.Minute))
	began := time.Now().UTC()
	_, err = runOneSync(ctx, p)
	require.True(t, race.fired, "the cycle never stored a data object")
	require.NoError(t, race.actErr)
	require.Error(t, err, "the parent check refuses the version")

	id, left := e.refusedCycleObjects(t, p.prefix, v1, parent)
	require.NotEmpty(t, left, "the cycle stored objects, which it can't delete")
	entries := ledgerEntriesOf(t, id)
	require.NotEmpty(t, entries, "the ledger counts what the cycle left")
	for _, en := range entries {
		require.NotNil(t, en.Resumed, "booked from before its record")
		assert.False(t, en.Start.Before(began.Add(-time.Second)), "not before the cycle began: %s, %s", en.Start, began)
		assert.True(t, en.Start.Before(en.Resumed.At), "from the cycle's start, %s, before its record, %s", en.Start, en.Resumed.At)
	}
}
