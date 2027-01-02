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

// pricingOff writes the config file budgetStoreHome's home reads with the
// AWS Price List off: a command that reads a store of records no accrual
// entry stands for asks it nothing, even with credentials a real-AWS run
// would give it.
func pricingOff(t *testing.T) {
	t.Helper()
	yaml := "cost_control:\n  pricing:\n    use_aws_pricing_api: false\n"
	require.NoError(t, os.WriteFile(filepath.Join(os.Getenv("HOME"), ".cargoship.yaml"), []byte(floored(yaml)), 0o600))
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
				pricingOff(t)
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

// TestCostReportJSON_NoBytesStored pins #1608: `cost report --json` failed
// with "json: unsupported value: +Inf" for a period whose records all stored
// 0 bytes (a direct upload of empty files records request cost with 0 bytes),
// since cost_per_gb divided by a total size of 0.
func TestCostReportJSON_NoBytesStored(t *testing.T) {
	def := budgetStoreHome(t, "")
	pricingOff(t)
	state := cost.LedgerState{Version: cost.StoreVersion, ProjectBudgets: map[string]config.ProjectBudget{}}
	state.Records = append(state.Records, cost.CostRecord{
		Timestamp: time.Now(), Operation: "upload", Service: "s3", Region: "us-east-1",
		SizeGB: 0, Cost: 0.000005, Currency: "USD", ProjectID: "p1608", JobID: "job1608",
	})
	data, err := json.Marshal(state)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Dir(def), 0o700))
	require.NoError(t, os.WriteFile(def, data, 0o600))

	out, err := runCost(t, "report", "--period", "today", "--json", "--region", "us-east-1")
	require.NoError(t, err)
	var v struct {
		TotalCost float64 `json:"total_cost"`
		Trends    struct {
			CostPerGB float64 `json:"cost_per_gb"`
		} `json:"trends"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &v), "cost report --json printed: %s", out)
	assert.InDelta(t, 0.000005, v.TotalCost, 1e-12)
	assert.Zero(t, v.Trends.CostPerGB)

	// A project whose records cost nothing: its breakdown percentages were
	// 0/0, printed as "NaN%".
	state.Records = []cost.CostRecord{{
		Timestamp: time.Now(), Operation: "upload", Service: "s3", Region: "us-east-1", StorageClass: "STANDARD",
		SizeGB: 1, Cost: 0, Currency: "USD", ProjectID: "p1608", JobID: "job1608",
	}}
	data, err = json.Marshal(state)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(def, data, 0o600))
	out, err = runCost(t, "project", "p1608", "--region", "us-east-1")
	require.NoError(t, err)
	assert.Contains(t, out, "us-east-1")
	assert.NotContains(t, out, "NaN")
}
