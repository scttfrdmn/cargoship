package cmd

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
)

// #1475: the pre-write gate refuses an upload when the projected total of
// its budget's window is over the budget: what the window accrued so far,
// the data stored now kept to the window's end, and the upload kept to it,
// with its requests (#1444 §3.2). It refused on the recorded spend, each
// upload's first month, since the project's first record. Each test here
// holds whatever the date it runs on.

// gateStore is a local budget store of t's own, with a HOME of its own, and
// the path of its accrual ledger beside it.
func gateStore(t *testing.T) (store, sibling string) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	return windowStore(t)
}

// fixedWindow is a fixed window from days after today to days after that
// (UTC), both counted.
func fixedWindow(first, last int) *cost.WindowSpec {
	today := time.Now().UTC().Truncate(24 * time.Hour)
	return &cost.WindowSpec{Type: cost.WindowFixed, First: today.AddDate(0, 0, first), Last: today.AddDate(0, 0, last)}
}

// setWindowBudget sets project's cost budget to usd in window w, on the
// store at path.
func setWindowBudget(t *testing.T, path, project string, usd float64, w *cost.WindowSpec) {
	t.Helper()
	_, err := gateManager(t, path).UpdateProjectBudget(project, cost.BudgetLimitsUpdate{MaxBudget: &usd, Window: w})
	require.NoError(t, err)
}

// storeData records an upload of gib GiB in one object of class for
// project, measured, as `upload` does once it has stored it.
func storeData(t *testing.T, path, project, id string, class cargoconfig.StorageClass, gib float64) {
	t.Helper()
	size := int64(gib * (1 << 30))
	require.NoError(t, gateManager(t, path).RecordCompletedUploadByClass(context.Background(), id,
		[]cost.ClassUsage{{StorageClass: class, SizeBytes: size, StoredBytes: size, Objects: 1, Location: "s3://b/" + id}},
		"us-east-1", id, project, nil))
}

// gate gates a load of gib GiB in objects objects of class for project, on
// a fresh load of the store at path.
func gate(t *testing.T, path, project string, class cargoconfig.StorageClass, gib float64, objects int64) error {
	t.Helper()
	return enforceBudgetCaps(context.Background(), io.Discard, gateManager(t, path), project, class, "us-east-1", budgetLoad{sizeGB: gib, objects: objects})
}

// requireOver requires err to be the gate's refusal of a window's total,
// and returns its text.
func requireOver(t *testing.T, err error) string {
	t.Helper()
	var over *cost.BudgetExceededError
	require.True(t, errors.As(err, &over), "the gate must refuse, got %v", err)
	return err.Error()
}

// TestGate_ExistingDataToTheWindowsEndIsCounted is #1475's first acceptance
// case: what the window accrued is far under the budget, but the 100 GiB
// stored now, kept to the end of a year's window, is over it, so even a
// tiny upload is refused, and the refusal says the data stored alone
// reaches the budget. The recorded spend, a month of it, is under.
func TestGate_ExistingDataToTheWindowsEndIsCounted(t *testing.T) {
	store, _ := gateStore(t)
	setWindowBudget(t, store, "p", 10, fixedWindow(-1, 364))
	storeData(t, store, "p", "old", cargoconfig.StorageClassStandard, 100) // $2.30 a month

	text := requireOver(t, gate(t, store, "p", cargoconfig.StorageClassStandard, 0.001, 1))
	for _, want := range []string{
		`project budget exceeded: project "p"'s fixed window`,
		"accrued so far:",
		"existing data, kept to the window's end",
		"this upload, kept to the window's end",
		"this upload's requests:",
		"of which committed",
		"existing data alone reaches",
		"delete data past its minimum storage duration, or raise the budget",
	} {
		assert.Contains(t, text, want)
	}
}

// TestGate_AWindowEndingTomorrowCountsTwoDays is the second: in a fixed
// window ending tomorrow, an upload is charged its storage to then, not a
// month of it. A month of this one is $1, over the $0.50 budget, and a
// lifetime budget, which charges a month, refuses it.
func TestGate_AWindowEndingTomorrowCountsTwoDays(t *testing.T) {
	store, _ := gateStore(t)
	setWindowBudget(t, store, "p", 0.5, fixedWindow(0, 1))
	setWindowBudget(t, store, "life", 0.5, &cost.WindowSpec{Type: cost.WindowLifetime})

	assert.NoError(t, gate(t, store, "p", cargoconfig.StorageClassStandard, gibFor(1), 1), "at most 2 days of a $1 month")
	text := requireOver(t, gate(t, store, "life", cargoconfig.StorageClassStandard, gibFor(1), 1))
	assert.Contains(t, text, `project "life"'s budget has no window`)
	assert.Contains(t, text, "this upload, kept a month, to ")
}

// TestGate_ADeepArchiveUploadInAMonthlyWindow is the third: an upload to
// DEEP_ARCHIVE is committed to 180 days, but a monthly window counts only
// what falls in it, to its end, and the refusal shows that part as
// committed. Its 1,000 PUTs, $0.05, are over the $0.01 budget whatever the
// day of the month.
func TestGate_ADeepArchiveUploadInAMonthlyWindow(t *testing.T) {
	store, _ := gateStore(t)
	setWindowBudget(t, store, "p", 0.01, &cost.WindowSpec{Type: cost.WindowMonthly})

	text := requireOver(t, gate(t, store, "p", cargoconfig.StorageClassDeepArchive, 1, 1000))
	assert.Contains(t, text, `project "p"'s monthly window`)
	assert.Contains(t, text, "this upload, kept to the window's end")
	assert.Contains(t, text, "of which committed")
}

// TestGate_ALifetimeBudgetChargesANewUploadItsMinimum: a budget with no
// window projects a new upload to a month on or to its minimum storage
// duration's end, whichever is later (P3), so 100 GiB of DEEP_ARCHIVE is
// charged 180 days, about $0.59, not a month's $0.10.
func TestGate_ALifetimeBudgetChargesANewUploadItsMinimum(t *testing.T) {
	store, _ := gateStore(t)
	setWindowBudget(t, store, "p", 0.3, &cost.WindowSpec{Type: cost.WindowLifetime})

	text := requireOver(t, gate(t, store, "p", cargoconfig.StorageClassDeepArchive, 100, 1))
	assert.Contains(t, text, "its minimum storage duration")
	assert.Contains(t, text, "before v0.52.0, only each upload's first month counted")
}

// TestGate_AnEndedFixedWindowNamesBothWaysOn (#1474's delta 7): no window
// holds an upload after a fixed window ends, so it is refused, naming a new
// window and a lifetime one.
func TestGate_AnEndedFixedWindowNamesBothWaysOn(t *testing.T) {
	store, _ := gateStore(t)
	setWindowBudget(t, store, "p", 100, fixedWindow(-60, -30))

	err := gate(t, store, "p", cargoconfig.StorageClassStandard, 0.001, 1)
	require.Error(t, err)
	for _, want := range []string{
		`project "p"'s fixed window`,
		"ended on",
		"cargoship budget set --period monthly -- p",
		"cargoship budget set --period lifetime -- p",
	} {
		assert.Contains(t, err.Error(), want)
	}
}

// TestGate_AWindowNotStartedIsProjectedFromItsStart: an upload before a
// fixed window starts is charged what it accrues in the window, here a
// day's storage, not a month's.
func TestGate_AWindowNotStartedIsProjectedFromItsStart(t *testing.T) {
	store, _ := gateStore(t)
	setWindowBudget(t, store, "p", 0.5, fixedWindow(30, 30))

	assert.NoError(t, gate(t, store, "p", cargoconfig.StorageClassStandard, gibFor(1), 1), "a day of a $1 month")
}

// TestGate_TheGlobalWindow: the global budget is projected over every
// project's entries, in the ledger's global window.
func TestGate_TheGlobalWindow(t *testing.T) {
	store, _ := gateStore(t)
	usd := 10.0
	_, err := gateManager(t, store).UpdateGlobalBudget(cost.BudgetLimitsUpdate{MaxBudget: &usd, Window: fixedWindow(-1, 364)})
	require.NoError(t, err)
	storeData(t, store, "a", "old-a", cargoconfig.StorageClassStandard, 50)
	storeData(t, store, "b", "old-b", cargoconfig.StorageClassStandard, 50)

	text := requireOver(t, gate(t, store, "c", cargoconfig.StorageClassStandard, 0.001, 1))
	assert.Contains(t, text, "global budget exceeded: the global fixed window")
	assert.Contains(t, text, "existing data alone reaches")
	assert.Contains(t, text, "cargoship budget set --global")
}

// The fail-closed contract (#1768's, for #1475): a cost budget is enforced
// on the accrual ledger, so one this build can't use refuses the upload,
// naming why and --ignore-budget. It warned, and enforced the records.

// TestGate_RefusesOnALedgerItCantUse: a ledger a newer cargoship wrote, and
// one that can't be parsed, each refuse an upload a cost budget applies to.
func TestGate_RefusesOnALedgerItCantUse(t *testing.T) {
	for name, tc := range map[string]struct {
		doc  string
		says []string
	}{
		"a newer format": {`{"format": 2}`, []string{"a newer cargoship wrote the accrual ledger", "upgrade cargoship"}},
		"unparseable":    {`{"format": 1, "entries": [`, []string{"the accrual ledger is corrupt", "cargoship will not overwrite it"}},
	} {
		t.Run(name, func(t *testing.T) {
			store, sibling := gateStore(t)
			setWindowBudget(t, store, "p", 100, &cost.WindowSpec{Type: cost.WindowMonthly})
			require.NoError(t, os.WriteFile(sibling, []byte(tc.doc), 0o600))

			err := gate(t, store, "p", cargoconfig.StorageClassStandard, 0.001, 1)
			require.Error(t, err)
			for _, want := range append(tc.says, "the cost budget can't be enforced", "--ignore-budget") {
				assert.Contains(t, err.Error(), want)
			}
			data, rerr := os.ReadFile(sibling) //nolint:gosec // test-owned temp path
			require.NoError(t, rerr)
			assert.Equal(t, tc.doc, string(data), "never written")
		})
	}
}

// TestGate_DoesntRefuseWithNoCostLimitOnALedgerItCantUse: with no cost
// limit, a volume-only budget or none, nothing is enforced on the ledger,
// so one it can't use refuses nothing; the volume quota is the records',
// as before.
func TestGate_DoesntRefuseWithNoCostLimitOnALedgerItCantUse(t *testing.T) {
	for name, set := range map[string]func(t *testing.T, store string){
		"no budget": func(*testing.T, string) {},
		"a volume-only budget": func(t *testing.T, store string) {
			gb := 500.0
			_, err := gateManager(t, store).UpdateProjectBudget("p", cost.BudgetLimitsUpdate{MaxVolumeGB: &gb})
			require.NoError(t, err)
		},
		"another project's cost budget": func(t *testing.T, store string) {
			setWindowBudget(t, store, "other", 100, &cost.WindowSpec{Type: cost.WindowMonthly})
		},
	} {
		t.Run(name, func(t *testing.T) {
			store, sibling := gateStore(t)
			set(t, store)
			require.NoError(t, os.MkdirAll(filepath.Dir(sibling), 0o700))
			require.NoError(t, os.WriteFile(sibling, []byte(`{"format": 2}`), 0o600))
			assert.NoError(t, gate(t, store, "p", cargoconfig.StorageClassStandard, 0.001, 1))
		})
	}
	t.Run("a volume quota is still enforced", func(t *testing.T) {
		store, sibling := gateStore(t)
		gb := 1.0
		_, err := gateManager(t, store).UpdateProjectBudget("p", cost.BudgetLimitsUpdate{MaxVolumeGB: &gb})
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(sibling, []byte(`{"format": 2}`), 0o600))
		var over *cost.VolumeQuotaExceededError
		assert.True(t, errors.As(gate(t, store, "p", cargoconfig.StorageClassStandard, 2, 1), &over))
	})
}
