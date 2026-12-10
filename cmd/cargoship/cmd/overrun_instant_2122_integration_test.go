//go:build integration

package cmd

import (
	"context"
	"fmt"
	"math"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestDelete_WarnsOfAnOverrunReadInTheDeletionsInstant pins #2122 through
// delete. Its accrual clock stands still from before the delete through
// it, as a wall clock that moves in steps (Windows') does between a
// deletion and the read just after it. So the budgets are judged in the
// instant the early deletion was booked. A window totalled to that instant,
// over [its start, now), didn't hold the charge, and the delete warned of
// no budget its early deletion took over. Now each budget is judged just
// past the booking. The total it names is the one budget status gives a
// moment later.
func TestDelete_WarnsOfAnOverrunReadInTheDeletionsInstant(t *testing.T) {
	e := newUploadEmulator(t)
	deletionStore(t)
	src := writeSourceTree(t, map[string]string{"a.bin": strings.Repeat("cargoship-test 2122 budget ", 4<<20/27)})
	id := e.uploadedIDWith(t, src, "instant", "--project", "p", "--storage-class", "STANDARD_IA")

	var now atomic.Int64
	now.Store(time.Now().UTC().Add(time.Minute).Truncate(time.Second).UnixNano())
	prev := costManagerClock
	t.Cleanup(func() { costManagerClock = prev })
	costManagerClock = func() time.Time { return time.Unix(0, now.Load()).UTC() }
	accrued := func() float64 {
		t.Helper()
		mgr, err := loadCostManager(context.Background())
		require.NoError(t, err)
		st, err := mgr.GetProjectBudgetStatus("p")
		require.NoError(t, err)
		require.NotNil(t, st.WindowAccrued)
		return st.WindowAccrued.NetCost
	}
	// Each limit is a little over what the window has accrued (the upload's
	// PUTs): $0.00001 over, where 4 MiB of STANDARD_IA deleted at once books
	// about $0.00005.
	limit := math.Ceil((accrued()+0.00001)*1e6) / 1e6
	runBudgetCmd(t, "set", "p", "--cost", fmt.Sprintf("%.6f", limit))
	runBudgetCmd(t, "set", "--global", "--cost", fmt.Sprintf("%.6f", limit))

	out, err := runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/instant/uploads/"+id, "--yes", "--region", testRegion)
	require.NoError(t, err, out)
	assert.Empty(t, openEntriesOf(t, id), "deleted and closed")
	assert.Contains(t, out, fmt.Sprintf(`takes project "p"'s cost budget of %s over: `, dollars(limit)))
	assert.Contains(t, out, fmt.Sprintf("takes the global cost budget of %s over: ", dollars(limit)))
	now.Add(int64(time.Second))
	assert.Contains(t, out, dollars(accrued())+" accrued in its window", "the total budget status gives a second later")
}
