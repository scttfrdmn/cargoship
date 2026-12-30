package cmd

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// #3018 review, round 3: `budget release`'s help named the one reservation
// a first dry run that finds nothing releases as one "budget status says
// may have stored data", which status and a run's own warning say of a run
// whose failure's cleanup removed its resume state too, whose data S3
// confirmed. It names it by what only an unconfirmed one's lines say.

// unconfirmedMark is what `budget status` and a run's own warning say only
// of a reservation whose run S3 confirmed none of the writes of.
const unconfirmedMark = "S3 confirmed none of its chunks or files as stored"

func TestBudgetReleaseHelp_NamesTheOneAnEmptyFirstDryRunReleasesByWhatOnlyItsLinesSay(t *testing.T) {
	help := strings.Join(strings.Fields(newBudgetReleaseCmd(new(string)).Long), " ")
	assert.Contains(t, help, "says "+unconfirmedMark, "its mark")
	assert.NotContains(t, help, "may have stored data", "status says that of a run whose data S3 confirmed too")

	for _, unconfirmed := range []bool{false, true} {
		t.Run(fmt.Sprintf("its state removed, unconfirmed %v", unconfirmed), func(t *testing.T) {
			store, load := sharedCeiling(t)
			hold, err := enforceBudgetCaps(context.Background(), io.Discard, gateManager(t, store), "a", "STANDARD", "us-east-1", load)
			require.NoError(t, err)
			nameBudgetHold(io.Discard, hold, "upload-9")
			ranBudgetHold(io.Discard, hold, &pipeline.Result{StoredData: !unconfirmed, SentUnanswered: unconfirmed,
				ResumeStateRemoved: true}, "s3://b/p")
			var warn bytes.Buffer
			endBudgetHold(&warn, hold)
			held, err := gateManager(t, store).GateReservations("", true)
			require.NoError(t, err)
			require.Len(t, held, 1)
			require.True(t, held[0].StateRemoved)
			require.Equal(t, unconfirmed, held[0].Unconfirmed)
			status := captureStdout(t, func() { printGateReservations(held) })
			for name, text := range map[string]string{"its run's own warning": warn.String(), "budget status": status} {
				assert.Equal(t, unconfirmed, strings.Contains(text, unconfirmedMark), "%s: %s", name, text)
				assert.Contains(t, text, "`cargoship delete s3://b/p/uploads/upload-9 --dry-run`", name)
			}
		})
	}
}
