package cost

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// TestCheckProjectVolumeQuota_BudgetsFromTheMirror (#1987 review, round 3,
// M1): a volume quota checked on budgets read from the local mirror failed
// open. The mirror's records are stale too: machine A's mirror holds 250 GB
// of a 500 GB quota, machine B has since recorded 300 GB to S3, and with S3
// unreadable A's 200 GB upload passed, for 750 GB stored. As a cost budget
// does, a volume quota that applies now refuses the upload then, naming the
// cause and the way through. One that doesn't apply refuses nothing, and a
// reload once S3 can be read lets the upload through again.
func TestCheckProjectVolumeQuota_BudgetsFromTheMirror(t *testing.T) {
	ctx := context.Background()
	none := func(*testing.T, *Manager) {}
	for _, tc := range []struct {
		name string
		set  func(t *testing.T, m *Manager)
		// reloaded, when set, changes m once the mirror is read: a
		// library's budget periods are its config's, not the store's.
		reloaded func(m *Manager)
		refused  bool
	}{
		{"a project volume quota", func(t *testing.T, m *Manager) { require.NoError(t, m.SetProjectBudget("p", 0, 500, 0.8, 0.8)) }, nil, true},
		{"a global volume quota", func(t *testing.T, m *Manager) { require.NoError(t, m.SetGlobalBudget(0, 500, 0.8, 0.8)) }, nil, true},
		// Round 3b, L-b: VolumeQuotasApply's budget period clause.
		{"the active budget period's volume quota", none, func(m *Manager) {
			m.config.BudgetPeriods = []config.BudgetPeriod{{Type: config.BudgetPeriodMonthly}, {Type: config.BudgetPeriodMonthly, MaxVolumeGB: 500}}
			m.config.ActiveBudgetPeriodIndex = 1
		}, true},
		{"an inactive budget period's volume quota", none, func(m *Manager) {
			m.config.BudgetPeriods = []config.BudgetPeriod{{Type: config.BudgetPeriodMonthly}, {Type: config.BudgetPeriodMonthly, MaxVolumeGB: 500}}
			m.config.ActiveBudgetPeriodIndex = 0
		}, false},
		{"a project cost budget alone", func(t *testing.T, m *Manager) { require.NoError(t, m.SetProjectBudget("p", 1000, 0, 0.8, 0.8)) }, nil, false},
		{"another project's volume quota", func(t *testing.T, m *Manager) { require.NoError(t, m.SetProjectBudget("q", 0, 500, 0.8, 0.8)) }, nil, false},
		{"no budget", none, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateBudgetStore(t)
			var down error
			client := budgetsDownS3{s3API: newFakeS3(), err: &down}
			mirror := localStore{path: filepath.Join(t.TempDir(), "budgets.json")}
			m := testManager(t, newS3Store(ctx, client, "test-bucket", ".cargoship/", &mirror), &bytes.Buffer{})
			tc.set(t, m)
			require.NoError(t, m.RecordCompletedUploadByClass(ctx, "o", twoClassUsage[:1], "us-east-1", "o", "other", nil))
			require.NoError(t, m.CheckProjectVolumeQuota("p", 200), "budgets read from S3: 200 GB is under the quota")

			down = accessDenied()
			require.NoError(t, m.Reload(), "the mirror is served")
			if tc.reloaded != nil {
				tc.reloaded(m)
			}
			err := m.CheckProjectVolumeQuota("p", 200)
			if !tc.refused {
				assert.NoError(t, err)
				return
			}
			var unenforceable *BudgetUnenforceableError
			require.True(t, errors.As(err, &unenforceable), "got %v", err)
			assert.ErrorIs(t, err, errBudgetsFromMirror)
			assert.Contains(t, err.Error(), "the volume quota can't be enforced: the budgets were read from the budget store's local mirror, which may be stale")
			assert.Contains(t, err.Error(), "S3 denied the read: grant s3:ListBucket on the bucket and s3:GetObject on the store's objects")
			assert.NotContains(t, err.Error(), "cost budget")

			down = nil
			require.NoError(t, m.Reload())
			assert.NoError(t, m.CheckProjectVolumeQuota("p", 200), "budgets read from S3 again")
		})
	}
}

// TestBudgetsFromMirrorError_NamesTheTimeInUTC (#1987 review, round 3, L2):
// the time the mirror was last written is named in UTC, whatever zone it
// was read in. The integration pin formats its expected time in UTC from a
// local mtime, so under TZ=UTC it held with the conversion dropped.
func TestBudgetsFromMirrorError_NamesTheTimeInUTC(t *testing.T) {
	pacific := time.FixedZone("UTC-8", -8*60*60)
	cause := errors.New("dial tcp: no route to host")
	e := &BudgetsFromMirrorError{Store: "s3://b/budgets/", Written: time.Date(2026, 12, 7, 20, 38, 0, 0, pacific), Err: cause}
	assert.Equal(t, "the budgets were read from the budget store's local mirror, which may be stale (last written 2026-12-08 04:38 UTC), "+
		"because S3 couldn't be read: s3://b/budgets/: dial tcp: no route to host", e.Error())
	assert.Equal(t, "2026-12-08 04:38 UTC", e.Since())

	unknown := &BudgetsFromMirrorError{Store: "s3://b/budgets/", Err: cause}
	assert.Equal(t, "the budgets were read from the budget store's local mirror, which may be stale, "+
		"because S3 couldn't be read: s3://b/budgets/: dial tcp: no route to host", unknown.Error())
	assert.Equal(t, "the mirror was last written", unknown.Since())
}

// TestAccrualBook_ASaveThatFailsOnAnUnusableLedger (#1987 review, round 3,
// nit): a save that fails for a reason none of the problems names, while an
// earlier read or save found the ledger can't be used, says so, naming that
// problem. It said "the last read of it failed", though the problem may be
// a save's, and a read that merely failed sets none.
func TestAccrualBook_ASaveThatFailsOnAnUnusableLedger(t *testing.T) {
	store, _ := localTestStore(t)
	var log bytes.Buffer
	m := testManager(t, store, &log)
	b := m.accrualBook()
	b.mu.Lock()
	b.problem = fmt.Errorf("put accrual/ledger.json: %w", errAccrualAccessDenied)
	err := b.failed(errors.New("dial tcp: i/o timeout"))
	b.mu.Unlock()
	require.Error(t, err)
	assert.Contains(t, log.String(), "the accrual ledger couldn't be saved, and an earlier read or save found it can't be used "+
		"(put accrual/ledger.json: access to the accrual ledger is denied), so a cost budget can't be enforced")
	assert.Contains(t, log.String(), "is refused until a load reads it")
	assert.NotContains(t, log.String(), "the last read of it failed")
}

// TestRecordOperationCost_AGlobalQuotaOnTheMirrorsBudgets (#1987 review,
// round 3b, L-a): RecordOperationCost with no project checks the global
// volume quota alone. With the budgets read from the mirror, it refuses as
// CheckProjectVolumeQuota does, before it prices or records anything; with
// them read from S3, the same call is under the quota.
func TestRecordOperationCost_AGlobalQuotaOnTheMirrorsBudgets(t *testing.T) {
	isolateBudgetStore(t)
	ctx := context.Background()
	var down error
	client := budgetsDownS3{s3API: newFakeS3(), err: &down}
	mirror := localStore{path: filepath.Join(t.TempDir(), "budgets.json")}
	m := testManager(t, newS3Store(ctx, client, "test-bucket", ".cargoship/", &mirror), &bytes.Buffer{})
	require.NoError(t, m.SetGlobalBudget(0, 500, 0.8, 0.8))
	record := func() error {
		return m.RecordOperationCost(ctx, "upload", "f.dat", 200<<30, 1, config.StorageClassStandard, "us-east-1", "j1987", "", nil)
	}

	down = accessDenied()
	err := record()
	var unenforceable *BudgetUnenforceableError
	require.True(t, errors.As(err, &unenforceable), "got %v", err)
	assert.True(t, unenforceable.VolumeQuota)
	assert.ErrorIs(t, err, errBudgetsFromMirror)
	assert.Contains(t, err.Error(), "volume quota enforcement: the volume quota can't be enforced: the budgets were read from the budget store's local mirror")
	assert.Empty(t, m.GetReporter().SnapshotRecords(), "nothing is recorded")

	down = nil
	assert.NoError(t, record(), "budgets read from S3: 200 GB is under the quota")
}
