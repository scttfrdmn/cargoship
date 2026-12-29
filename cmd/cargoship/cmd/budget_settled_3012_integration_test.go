//go:build integration

package cmd

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// #3012: an --ignore-budget resume reserves nothing, so its record settled
// nothing, and the reservation the upload's stopped run left was counted
// beside that record for 7 days. A record of an upload now settles every
// reservation of it whose run stopped writing it before the record: the
// gate leaves it out, `budget status` doesn't list it, and the gate's write
// drops it.

// gateHolds is the upload IDs of the budget gate's reservations that the
// global budget counts, in the test's budget store, local or S3.
func gateHolds(t *testing.T) []string {
	t.Helper()
	mgr, err := loadCostManager(context.Background())
	require.NoError(t, err)
	held, err := mgr.GateReservations("", true)
	require.NoError(t, err)
	ids := []string{}
	for _, r := range held {
		ids = append(ids, r.UploadID)
	}
	return ids
}

// leaveGateReservation is leaveReservation on the test's budget store, local
// or S3: a reservation of upload id that a stopped run left, holding data
// it stored.
func leaveGateReservation(t *testing.T, id string) {
	t.Helper()
	mgr, err := loadCostManager(context.Background())
	require.NoError(t, err)
	hold, err := enforceBudgetCaps(context.Background(), io.Discard, mgr, "", "STANDARD", testRegion,
		budgetLoad{sizeGB: 0.001, objects: 1})
	require.NoError(t, err)
	nameBudgetHold(io.Discard, hold, id)
	ranBudgetHold(io.Discard, hold, storedRun, "")
	endBudgetHold(io.Discard, hold)
	require.Contains(t, gateHolds(t), id)
}

func TestResumeIgnoringTheBudget_ItsRecordSettlesTheLeftReservation(t *testing.T) {
	for _, s3Store := range []bool{false, true} {
		t.Run(fmt.Sprintf("S3 store %v", s3Store), func(t *testing.T) {
			e := newUploadEmulator(t)
			if s3Store {
				useS3BudgetStore(t, e)
			} else {
				useBudgetStore(t)
			}
			runBudgetCmd(t, "set", "--global", "--cost", "1000")
			prefix := fmt.Sprintf("settled-3012-%v", s3Store)
			src := interruptedSource(t)
			id := fmt.Sprintf("20261229-%016x", time.Now().UnixNano())
			e.interruptedPipelineUpload(t, src, prefix, id, "")
			leaveGateReservation(t, id) // its stopped run's

			out, err := runResumeCmd(t, id, "--ignore-budget")
			require.NoError(t, err, out)
			require.Len(t, ledgerEntriesOf(t, id), 1, "the resume records the upload")
			assert.Empty(t, gateHolds(t), "its record counts what the left reservation holds")

			mgr, err := loadCostManager(context.Background())
			require.NoError(t, err)
			var warn bytes.Buffer
			hold, err := enforceBudgetCaps(context.Background(), &warn, mgr, "", "STANDARD", testRegion,
				budgetLoad{sizeGB: 0.001, objects: 1})
			require.NoError(t, err)
			assert.Contains(t, warn.String(), "upload "+id+"'s reservation, whose run stopped writing it at ")
			assert.Contains(t, warn.String(), "is settled: a record of the upload made since counts what it holds")
			endBudgetHold(io.Discard, hold)
			held, err := mgr.GateReservations("", true)
			require.NoError(t, err)
			assert.Empty(t, held)
			if !s3Store {
				assert.Empty(t, heldUploads(t, storeOf(t)), "the gate's write dropped it")
			}
		})
	}
}

// TestResumeOfAnUnrecordedCompletedUpload_ItsRunsLateRecordSettlesIt is
// #2965: a resume found its upload completed by a run that hadn't recorded
// it yet, and left a reservation of it as a completed upload's that no
// record counts. That run's record then counted the upload a second time,
// for 7 days. Its record settles the reservation now.
func TestResumeOfAnUnrecordedCompletedUpload_ItsRunsLateRecordSettlesIt(t *testing.T) {
	for _, s3Store := range []bool{false, true} {
		t.Run(fmt.Sprintf("S3 store %v", s3Store), func(t *testing.T) {
			e := newUploadEmulator(t)
			prefix := fmt.Sprintf("settled-2965-%v", s3Store)
			// The other run completes the upload with no budget store, so
			// it hasn't recorded it.
			_, id := completedWithLeftState(t, e, prefix)
			if s3Store {
				useS3BudgetStore(t, e)
			} else {
				useBudgetStore(t)
			}
			runBudgetCmd(t, "set", "--global", "--cost", "1000")
			// Completed after the command's own check, which would record it
			// (#1934): the pipeline finds it so.
			proxyURL, _ := manifestHeads(t, e, prefix, id, http.StatusNotFound, 1)
			endpointFor1625(t, proxyURL)
			out, err := runResumeCmd(t, id)
			require.NoError(t, err, out)
			require.Contains(t, out, "upload "+id+" is complete, but no record counts it")
			require.Equal(t, []string{id}, gateHolds(t), "no record counts it yet")

			// The other run's record, late.
			mgr, err := loadCostManager(context.Background())
			require.NoError(t, err)
			c := completedCost{storageClass: "STANDARD", region: testRegion, uploadID: id,
				location: "s3://" + e.bucket + "/" + prefix, bytes: 1 << 20, stored: 1 << 20, objects: 1}
			require.Equal(t, costRecorded, recordCompletedCost(context.Background(), io.Discard, mgr, c))
			require.Len(t, ledgerEntriesOf(t, id), 1)
			assert.Empty(t, gateHolds(t), "its record counts the completed upload the reservation holds")
		})
	}
}
