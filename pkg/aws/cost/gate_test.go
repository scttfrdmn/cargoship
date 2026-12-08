package cost

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// The budget gate's fail-closed contract (#1475, #1768's): a cost budget is
// enforced on the accrual ledger, so while the ledger can't be used an
// upload a cost budget applies to is refused, naming why. With no cost limit
// nothing is enforced on the ledger, so nothing is refused for it.

// unusableLedger is a way the accrual ledger can't be used: open makes a
// store, sets its budgets with set through a manager that can use it
// (usable), and returns a manager on the store that can't (down).
type unusableLedger struct {
	name  string
	open  func(t *testing.T, set func(*Manager)) (usable, down *Manager)
	cause error
	says  []string
}

// unusableLedgers is each way: the store denied the ledger, only the local
// mirror could be read, a newer cargoship wrote it, and it can't be parsed.
func unusableLedgers() []unusableLedger {
	ctx := context.Background()
	quiet := func() *bytes.Buffer { return &bytes.Buffer{} }
	s3Pair := func(t *testing.T, down func(*fakeS3) s3API, set func(*Manager)) (*Manager, *Manager) {
		t.Helper()
		isolateBudgetStore(t)
		f := newFakeS3()
		mirror := localStore{path: filepath.Join(t.TempDir(), "budgets.json")}
		up := testManager(t, newS3Store(ctx, f, "test-bucket", ".cargoship/", &mirror), quiet())
		set(up)
		// Another project's upload saves the ledger, and so writes its
		// mirror.
		require.NoError(t, up.RecordCompletedUploadByClass(ctx, "o", twoClassUsage[:1], "us-east-1", "o", "other", nil))
		return up, testManager(t, newS3Store(ctx, down(f), "test-bucket", ".cargoship/", &mirror), quiet())
	}
	localPair := func(t *testing.T, doc string, set func(*Manager)) (*Manager, *Manager) {
		t.Helper()
		store, sibling := localTestStore(t)
		up := testManager(t, store, quiet())
		set(up)
		require.NoError(t, os.WriteFile(sibling, []byte(doc), 0o600))
		return up, testManager(t, store, quiet())
	}
	return []unusableLedger{
		{
			name: "denied",
			open: func(t *testing.T, set func(*Manager)) (*Manager, *Manager) {
				return s3Pair(t, func(f *fakeS3) s3API { return deniedS3{s3API: f, get: true} }, set)
			},
			cause: errAccrualAccessDenied,
			says:  []string{"s3:GetObject", "arn:aws:s3:::test-bucket/.cargoship/accrual/*"},
		},
		{
			name: "the local mirror",
			open: func(t *testing.T, set func(*Manager)) (*Manager, *Manager) {
				up, down := s3Pair(t, func(f *fakeS3) s3API { return unreachableAccrualS3{f} }, set)
				require.True(t, down.accrualBook().mirror, "the mirror was read")
				return up, down
			},
			cause: errAccrualFromMirror,
			says:  []string{"local mirror, which may be stale", "a budget isn't enforced on a copy that may be stale, so retry once the store can be reached"},
		},
		{
			name: "a newer format",
			open: func(t *testing.T, set func(*Manager)) (*Manager, *Manager) {
				return localPair(t, `{"format": 2}`, set)
			},
			cause: errAccrualNewerFormat,
			says:  []string{"upgrade cargoship"},
		},
		{
			name: "corrupt",
			open: func(t *testing.T, set func(*Manager)) (*Manager, *Manager) {
				return localPair(t, `{"format": 1, "entries": [`, set)
			},
			cause: ErrBudgetStoreCorrupt,
			says:  []string{"the accrual ledger is corrupt: "},
		},
	}
}

// TestCheckWindowBudgets_FailsClosed: while the accrual ledger can't be used,
// each cost budget that applies to an upload, the project's or the global
// one, refuses it, naming why; the same budgets on a ledger it can use let
// it through. A volume quota alone, another project's cost budget, or no
// budget refuses nothing: the volume quota is the records' (CheckBudgets).
func TestCheckWindowBudgets_FailsClosed(t *testing.T) {
	budgets := []struct {
		name    string
		set     func(t *testing.T, m *Manager)
		refused bool
	}{
		{"a project cost budget", func(t *testing.T, m *Manager) { require.NoError(t, m.SetProjectBudget("p", 1000, 0, 0.8, 0.8)) }, true},
		{"a project cost budget and volume quota", func(t *testing.T, m *Manager) { require.NoError(t, m.SetProjectBudget("p", 1000, 500, 0.8, 0.8)) }, true},
		{"a global cost budget", func(t *testing.T, m *Manager) { require.NoError(t, m.SetGlobalBudget(1000, 0, 0.8, 0.8)) }, true},
		{"a project volume quota alone", func(t *testing.T, m *Manager) { require.NoError(t, m.SetProjectBudget("p", 0, 500, 0.8, 0.8)) }, false},
		{"a global volume quota alone", func(t *testing.T, m *Manager) { require.NoError(t, m.SetGlobalBudget(0, 500, 0.8, 0.8)) }, false},
		{"another project's cost budget", func(t *testing.T, m *Manager) { require.NoError(t, m.SetProjectBudget("other", 1000, 0, 0.8, 0.8)) }, false},
		{"no budget", func(*testing.T, *Manager) {}, false},
	}
	load := []NewUpload{gatedUpload(config.StorageClassStandard, gib, 10)}
	for _, ledger := range unusableLedgers() {
		t.Run(ledger.name, func(t *testing.T) {
			for _, b := range budgets {
				t.Run(b.name, func(t *testing.T) {
					up, down := ledger.open(t, func(m *Manager) { b.set(t, m) })
					require.NoError(t, up.CheckWindowBudgets("p", load), "a ledger it can use lets the upload through")
					for name, err := range map[string]error{"an upload": down.CheckWindowBudgets("p", load), "no load": down.CheckWindowBudgets("p")} {
						if !b.refused {
							assert.NoError(t, err, name)
							continue
						}
						var unenforceable *BudgetUnenforceableError
						require.True(t, errors.As(err, &unenforceable), "%s: got %v", name, err)
						assert.ErrorIs(t, err, ledger.cause, name)
						assert.Contains(t, err.Error(), "the cost budget can't be enforced: ", name)
						for _, want := range ledger.says {
							assert.Contains(t, err.Error(), want, name)
						}
					}
				})
			}
		})
	}
}

// TestCheckWindowBudgets_TheDearestClass: a load that can land in more than
// one class (--auto-tier, #1443) is priced at the class whose cost in the
// window is the most, whichever order the classes come in. In a lifetime
// window 100 GiB of STANDARD is a month of it, $1.84 net, and of
// DEEP_ARCHIVE 180 days, about $0.47: a $1 budget is between them.
func TestCheckWindowBudgets_TheDearestClass(t *testing.T) {
	store, _ := localTestStore(t)
	m := testManager(t, store, &bytes.Buffer{})
	require.NoError(t, m.SetProjectBudget("p", 1, 0, 0.8, 0.8))
	_, err := m.UpdateProjectBudget("p", BudgetLimitsUpdate{Window: &WindowSpec{Type: WindowLifetime}})
	require.NoError(t, err)
	std := gatedUpload(config.StorageClassStandard, 100*gib, 1)
	deep := gatedUpload(config.StorageClassDeepArchive, 100*gib, 1)

	require.NoError(t, m.CheckWindowBudgets("p", []NewUpload{deep}), "DEEP_ARCHIVE alone is under the budget")
	for name, alts := range map[string][]NewUpload{"the dearest last": {deep, std}, "the dearest first": {std, deep}} {
		var over *BudgetExceededError
		require.True(t, errors.As(m.CheckWindowBudgets("p", alts), &over), name)
		p, err := m.AccrualLedger().ProjectWindow(over.Projection.Window, "p", false, over.Projection.At, std)
		require.NoError(t, err)
		assert.InDelta(t, p.Total().NetCost, over.ProjectedSpend, 1e-12, "%s: priced as STANDARD", name)
	}
}
