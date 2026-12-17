package cost

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
)

// TestAccrualClose_ADuplicateBooksNoEarlyDeletion pins #2496 review: a
// reconcile's close of a count another entry of the upload makes too
// (counted_twice, #2480) booked the rest of the class's minimum, as a
// deletion does, though the data is still stored, and counted there: about
// $12 a TiB in STANDARD_IA. A duplicate's close books none, and the entry
// accrues as it does for any close. A document that holds one is still
// format 1: a build that drops the flag books the early deletion, as
// v0.53.0 did, which errs high.
func TestAccrualClose_ADuplicateBooksNoEarlyDeletion(t *testing.T) {
	start := day(2027, 3, 1)
	closed := day(2027, 3, 11)
	for _, tc := range []struct {
		name      string
		close     AccrualClose
		wantEarly bool
	}{
		{"a reconcile's close", AccrualClose{ID: "c", At: closed, Whole: true, Reason: CloseReconcile}, true},
		{"a duplicate's close", AccrualClose{ID: "c", At: closed, Whole: true, Reason: CloseReconcile, Duplicate: true}, false},
		{"a duplicate's cut", AccrualClose{ID: "c", At: closed, StoredBytes: 1 << 30, Objects: 1, RemainingBytes: 1 << 30,
			RemainingObjects: 1, Reason: CloseReconcile, Duplicate: true}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := testEntry("e", "p", config.StorageClassStandardIA, 2<<30, 2, start)
			e.MinDays = pricingfallback.MinStorageDays(config.StorageClassStandardIA)
			e.Closes = []AccrualClose{tc.close}
			require.NoError(t, AccrualLedger{Entries: []AccrualEntry{e}}.Validate())
			early := e.earlyDeletionBooked()
			if tc.wantEarly {
				assert.Positive(t, early.ListCost, "the rest of STANDARD_IA's 30 days")
			} else {
				assert.Zero(t, early, "nothing was deleted")
			}
			spans, _ := e.timeline()
			require.NotEmpty(t, spans)
			assert.Equal(t, closed, spans[0].to.UTC(), "it accrues until the close, as for any")
			assert.Equal(t, 1, e.format(), "a build that drops it errs high")
		})
	}
}

// TestAccrualClose_OnlyAReconcileClosesADuplicate: Duplicate is a
// reconcile's (#2480): a close of any other reason that says so is refused.
// A close recorded before it existed reads as it did, and one that says
// so round-trips.
func TestAccrualClose_OnlyAReconcileClosesADuplicate(t *testing.T) {
	at := day(2027, 3, 11)
	for _, r := range []CloseReason{CloseDelete, ClosePrune, CloseScuttle, CloseRebalance} {
		err := AccrualClose{ID: "c", At: at, Whole: true, Reason: r, Duplicate: true}.validate()
		assert.ErrorContains(t, err, "only a reconcile", r)
	}
	require.NoError(t, AccrualClose{ID: "c", At: at, Whole: true, Reason: CloseReconcile, Duplicate: true}.validate())

	var old AccrualClose
	require.NoError(t, json.Unmarshal([]byte(`{"id":"c","at":"2027-03-11T00:00:00Z","whole":true,"reason":"reconcile"}`), &old))
	assert.False(t, old.Duplicate, "a close recorded before it reads as it did")
	b, err := json.Marshal(AccrualClose{ID: "c", At: at, Whole: true, Reason: CloseReconcile, Duplicate: true})
	require.NoError(t, err)
	assert.Contains(t, string(b), `"duplicate":true`)
	b, err = json.Marshal(old)
	require.NoError(t, err)
	assert.NotContains(t, string(b), "duplicate", "one that isn't one writes nothing new")
}
