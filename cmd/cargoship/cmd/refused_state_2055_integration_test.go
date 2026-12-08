//go:build integration

package cmd

import (
	"context"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// interruptedFleetCycle stores a source as two versions with a ghostship
// cycle that records in a budget store, interrupts a third cycle once it
// stored a chunk and saved its resume state, and compacts the second version
// as a dataset prune does. It returns the cycle's params, the second version
// and the interrupted cycle's upload ID, whose state is what a cycle refused
// once it stored something leaves (#2055).
func interruptedFleetCycle(t *testing.T, e *uploadEmulator) (p syncRunParams, parent, id string) {
	t.Helper()
	ctx := context.Background()
	useBudgetStore(t)
	runBudgetCmd(t, "set", "w1", "--volume", "1")
	mgr, err := loadCostManager(ctx)
	require.NoError(t, err)
	src := interruptedSource(t)
	p = fleetCycleParams(t, e, src, e.s3)
	p.projectID, p.costMgr = "w1", mgr
	_, err = runOneSync(ctx, p)
	require.NoError(t, err)
	rewriteVersion(t, src, "v2")
	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	parent = res.Result.UploadID
	rewriteVersion(t, src, "v3")
	id = e.interruptedCycle(t, p.prefix, func(ctx context.Context, endpoint string) error {
		held := p
		held.s3Client = s3.New(e.s3.Options(), func(o *s3.Options) { o.BaseEndpoint = aws.String(endpoint) })
		_, err := runOneSync(ctx, held)
		return err
	})
	require.NoError(t, parentChanges[2].act(t, e, p.prefix, parent)())
	return p, parent, id
}

// refuseCycle is the end of the cycle id when its check refuses the version
// because parent was rewritten (cycleFailure).
func refuseCycle(t *testing.T, p syncRunParams, parent, id string) error {
	t.Helper()
	err := refusedCycleVersion(context.Background(), p, id, []error{&parentChangedError{uploadID: parent,
		what: "was rewritten (as a dataset prune compacts a version)"}})
	require.Error(t, err)
	t.Log(err)
	return err
}

// TestResume_ARefusedCyclesStateIsRefusedUpFront pins #2055. A cycle whose
// check refused its version records what it stored in the budget ledger
// (#2039) and keeps its resume state. A resume of a state with no snapshot of
// the version it builds on, as a cycle that couldn't save one leaves (#1848),
// couldn't see that version change: it completed the upload on it as it is
// now and recorded it whole, beside the leftovers' entry, which `budget
// reconcile` doesn't correct. The refusal marks the state now, and a resume
// refuses it before it writes anything, as it refuses one whose snapshot
// shows the change, saying why.
func TestResume_ARefusedCyclesStateIsRefusedUpFront(t *testing.T) {
	for _, tc := range []struct {
		name     string
		snapshot bool
	}{
		{"without a snapshot of the version it builds on", false},
		{"with a snapshot of the version it builds on", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			p, parent, id := interruptedFleetCycle(t, e)
			assert.NotContains(t, refuseCycle(t, p, parent, id).Error(), "couldn't be marked refused")
			if !tc.snapshot {
				require.NoError(t, resume.DeleteParentSnapshot(id))
			}
			snap, err := resume.LoadParentSnapshot(id)
			require.NoError(t, err)
			require.Equal(t, tc.snapshot, snap != nil)
			left := ledgerEntriesOf(t, id)
			require.Len(t, left, 1, "the refusal records what the cycle stored")

			out, err := runResumeCmd(t, id)
			t.Log(out)
			require.Error(t, err, "a resume of a refused cycle's state must be refused")
			t.Log(err)
			assert.ErrorContains(t, err, "the version upload "+id+" builds on (upload "+parent+") changed while a run of "+
				"it stored its objects, and the check just before its manifest was written refused the version")
			assert.ErrorContains(t, err, ". Upload "+id+" can't be resumed. Nothing was written, and its local resume "+
				"state is kept")
			assert.NotContains(t, versionsUnder(t, e, p.prefix), id, "no version is recorded")
			assert.True(t, resume.StateExists(id))
			assert.Equal(t, left, ledgerEntriesOf(t, id), "the ledger keeps the leftovers' one entry")
		})
	}
}
