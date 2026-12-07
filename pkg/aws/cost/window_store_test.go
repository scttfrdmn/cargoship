package cost

import (
	"context"
	"encoding/json"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// rawGlobalPeriod is the global_period an accrual document holds, the raw
// JSON, or "" for none.
func rawGlobalPeriod(t *testing.T, data []byte) string {
	t.Helper()
	var doc map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(data, &doc))
	return string(doc["global_period"])
}

// TestAccrualLedger_KeepsTheGlobalPeriod: the global budget's window is the
// accrual ledger's global_period (#1474, R2), in a local store's sibling file
// or an S3 store's meta.json. Every save of the ledger keeps it as found, an
// upload's included, and one this build doesn't support too (delta 4). A
// ledger that dropped it would turn a monthly global budget into a lifetime
// one at the next upload.
func TestAccrualLedger_KeepsTheGlobalPeriod(t *testing.T) {
	for _, period := range []string{
		`{"type":"quarterly","max_budget":0,"alert_threshold":0}`,
		`{"type":"custom","start_date":"2026-07-01T00:00:00Z","end_date":"2027-06-30T00:00:00Z","max_budget":0,"alert_threshold":0}`,
		`{"type":"weekly","max_budget":0,"alert_threshold":0}`,
	} {
		t.Run("local "+period, func(t *testing.T) {
			store, sibling := localTestStore(t)
			require.NoError(t, os.WriteFile(sibling, []byte(`{"format":1,"global_period":`+period+`}`), 0o600))
			m := testManager(t, store, nil)
			require.NoError(t, m.RecordCompletedUploadByClass(context.Background(), "j1", twoClassUsage, "us-east-1", "j1", "p", nil))
			data, err := os.ReadFile(sibling)
			require.NoError(t, err)
			require.NotEmpty(t, readAccrualDoc(t, sibling).Entries, "the upload's entries were saved, or the case tests nothing")
			got := rawGlobalPeriod(t, data)
			require.NotEmpty(t, got, "the upload's save kept the global budget's window")
			assert.JSONEq(t, period, got)
		})
		t.Run("s3 "+period, func(t *testing.T) {
			isolateBudgetStore(t)
			f := newFakeS3()
			meta := newTestS3Store(f).accrualStore().(*s3AccrualStore).metaKey()
			f.objects[meta], f.etags[meta] = []byte(`{"format":1,"global_period":`+period+`}`), `"e1"`
			m := testManager(t, newTestS3Store(f), nil)
			require.NoError(t, m.RecordCompletedUploadByClass(context.Background(), "j1", twoClassUsage, "us-east-1", "j1", "p", nil))
			require.Greater(t, len(accrualObjectsOf(f)), 1, "the upload's entries were saved, or the case tests nothing")
			got := rawGlobalPeriod(t, accrualObjectsOf(f)[meta])
			require.NotEmpty(t, got, "the upload's save kept meta.json's global_period")
			assert.JSONEq(t, period, got)
		})
	}
}
