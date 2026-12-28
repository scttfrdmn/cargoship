//go:build integration

package cmd

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRunOneSync_AManagerABoundEndedIsntUsed pins #2956 within a cycle. The
// bound of a record the cycle made before its gate, of the version it
// builds on (#1934), can end the context the agent's manager was loaded
// under, which leaves the manager unable to reach its store: the gate then
// refuses the cycle, before it stores anything, saying why, rather than
// fail on a context the cycle never cancelled, and under --ignore-budget
// the cycle's record says so, and, as no reservation counts the cycle, the
// command that records it. The next cycle loads the manager again
// (TestAgentBudget_ARecordsBoundEndsTheManagersStore).
func TestRunOneSync_AManagerABoundEndedIsntUsed(t *testing.T) {
	const said = "the budget store didn't answer an earlier cost record of this cycle within"
	for _, ignore := range []bool{false, true} {
		name := map[bool]string{false: "gated", true: "--ignore-budget"}[ignore]
		t.Run(name, func(t *testing.T) {
			e := newUploadEmulator(t)
			useBudgetStore(t)
			runBudgetCmd(t, "set", "w", "--cost", "1000")
			mgr, err := loadCostManager(context.Background())
			require.NoError(t, err)
			b := newAgentBudget(context.Background())
			t.Cleanup(b.stop)
			b.mgr = mgr
			b.cancel() // as a record's bound does
			abs, err := filepath.Abs(budgetSource(t))
			require.NoError(t, err)
			prefix := "writers/w-2956-" + map[bool]string{false: "gated", true: "ignored"}[ignore]
			p := syncRunParams{s3Client: e.s3, bucket: e.bucket, prefix: prefix, sourcePath: abs, region: testRegion,
				writerID: "w", projectID: "w", storageClass: "STANDARD", shardCount: 2, shardStrategy: "round-robin",
				costMgr: mgr, budget: b, ignoreBudget: ignore}
			res, err := runOneSync(context.Background(), p)
			if !ignore {
				require.ErrorContains(t, err, "refusing: budgets can't be enforced because "+said)
				assert.Empty(t, e.keys(t, prefix), "the cycle stored nothing")
				return
			}
			require.NoError(t, err)
			require.NotNil(t, res.Result)
			assert.Contains(t, res.CostNote, said, "the cycle's record isn't made, and the agent logs why")
			assert.Contains(t, res.CostNote, "no budget reservation counts upload "+res.Result.UploadID+" either: "+
				"`cargoship budget reconcile w --location s3://"+e.bucket+"/"+prefix+" --adopt --apply` records it",
				"and, with no reservation of the cycle's, what records it")
		})
	}
}
