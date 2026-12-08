package cmd

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	pricelist "github.com/scttfrdmn/cargoship/pkg/aws/pricing"
)

// uncountedReport is a report of a copy made by S3 Replication of closed
// entries of two projects in one class, whose owner can't be told: counted
// by no project's budget (#1979 review, round 4, F4).
func uncountedReport() cost.ReconcileReport {
	return cost.ReconcileReport{
		At: time.Date(2027, 3, 1, 12, 0, 0, 0, time.UTC),
		Untracked: []cost.ReconcileUntrackedData{{
			Code: cost.ReconcileReplica, Location: "s3://m/x", UploadID: "up-a",
			Data:  map[string]cost.ListedClass{"GLACIER_IR": {Bytes: 2 << 30, Objects: 2}},
			Bytes: 2 << 30, Objects: 2, Reason: "whose it is can't be told",
			Rate:      &cost.AccrualRate{List: 0.004, Net: 0.004, Source: "table"},
			Uncounted: &pricelist.Amount{ListCost: 0.008, NetCost: 0.008},
		}},
	}
}

// TestReconcileReport_SaysWhatNoProjectCounts (F4): data no project's
// budget counts, since whose it is can't be told, has a section of its own
// in the text report, naming its size, class, rate and what a month of it
// leaves out, and saying the budget gate doesn't see it. In the untracked
// list alone, it read as any data waiting for a run.
func TestReconcileReport_SaysWhatNoProjectCounts(t *testing.T) {
	var out strings.Builder
	printReconcile(&out, uncountedReport(), false)
	s := out.String()
	assert.Contains(t, s, "\nCounted by no project's budget, so the ledger errs low, and the budget gate doesn't see it: about $0.01 a month (net):\n")
	assert.Contains(t, s, `  "up-a" under "s3://m/x": `+formatBytes(2<<30)+` of "GLACIER_IR" at $0.0040 a GB-month (net): about $0.01 a month: whose it is can't be told`)

	out.Reset()
	printReconcile(&out, cost.ReconcileReport{At: uncountedReport().At}, false)
	assert.NotContains(t, out.String(), "Counted by no project's budget")
}

// TestReconcileReport_WarnsOfWhatNoProjectCounts (F4): every run warns on
// stderr of such data, with --json too, which prints no text report.
func TestReconcileReport_WarnsOfWhatNoProjectCounts(t *testing.T) {
	var w strings.Builder
	warnUncounted(&w, uncountedReport())
	assert.Equal(t, `warning: `+formatBytes(2<<30)+` of "GLACIER_IR" under "s3://m/x" (upload "up-a") is counted by no project's budget, `+
		`about $0.01 a month (net), and the budget gate doesn't see it: whose it is can't be told by its class; see the report`+"\n", w.String())

	w.Reset()
	warnUncounted(&w, cost.ReconcileReport{})
	assert.Empty(t, w.String())
}
