package cmd

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
)

// writeSpendDays writes a budget store holding n cost records for project, one
// per day ending today, to the default store file def.
func writeSpendDays(t *testing.T, def, project string, n int) {
	t.Helper()
	state := cost.LedgerState{Version: cost.StoreVersion, ProjectBudgets: map[string]config.ProjectBudget{}}
	now := time.Now()
	for i := 0; i < n; i++ {
		state.Records = append(state.Records, cost.CostRecord{
			Timestamp: now.AddDate(0, 0, -(n - 1 - i)), Operation: "upload", Service: "s3", Region: "us-east-1",
			SizeGB: 1, Cost: 0.5, Currency: "USD", ProjectID: project, JobID: "job" + string(rune('a'+i)),
		})
	}
	data, err := json.Marshal(state)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Dir(def), 0o700))
	require.NoError(t, os.WriteFile(def, data, 0o600))
}

// TestCostJSON_ShortHistories pins #1364: `cost burnrate P --json` failed with
// "json: unsupported value: NaN" for a project with one record, and the linear
// forecast (forecast, exhaustion) did the same with two days. With 0, 1 and 2
// records, each --json command must either print JSON that parses, or fail
// with its own error and print nothing; never an encoding failure.
func TestCostJSON_ShortHistories(t *testing.T) {
	commands := []struct {
		name string
		args []string
		// minDays is the history the command needs to report anything.
		minDays int
	}{
		{"burnrate", []string{"burnrate", "p1364", "--json"}, 1},
		{"forecast linear", []string{"forecast", "p1364", "--model", "linear", "--json"}, 2},
		{"forecast exponential", []string{"forecast", "p1364", "--model", "exponential", "--json"}, 2},
		{"forecast moving_average", []string{"forecast", "p1364", "--model", "moving_average", "--json"}, 2},
		{"forecast ensemble", []string{"forecast", "p1364", "--model", "ensemble", "--json"}, 2},
		{"exhaustion", []string{"exhaustion", "p1364", "--budget", "25", "--json"}, 2},
	}
	for _, records := range []int{0, 1, 2} {
		for _, c := range commands {
			t.Run(c.name+"/"+string(rune('0'+records))+" records", func(t *testing.T) {
				def := budgetStoreHome(t, "")
				writeSpendDays(t, def, "p1364", records)

				out, err := runCost(t, append(c.args, "--region", "us-east-1")...)
				if records < c.minDays {
					require.Error(t, err, "%v with %d records", c.args, records)
					assert.NotContains(t, err.Error(), "json: unsupported value")
					assert.Empty(t, out, "a failed --json command prints no partial JSON")
					return
				}
				require.NoError(t, err, "%v with %d records", c.args, records)
				var v map[string]any
				require.NoError(t, json.Unmarshal([]byte(out), &v), "%v printed: %s", c.args, out)
			})
		}
	}
}
