//go:build integration

package cmd

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// TestBudgetStatus_SaysWhenTheBudgetsAreTheMirrors (#1987 review I2): when
// S3 can't be read, an S3 budget store's budgets are read from its local
// mirror, which may be stale, and `budget status` and `budget list` showed
// them as the store's, saying nothing. They now say so on stderr, with
// --json too, and that an upload a cost budget applies to is refused. With
// S3 up, they say nothing of it.
func TestBudgetStatus_SaysWhenTheBudgetsAreTheMirrors(t *testing.T) {
	e := newUploadEmulator(t)
	// Price from the fallback table: the Pricing API endpoint refuses.
	t.Setenv("AWS_ENDPOINT_URL_PRICING", "http://127.0.0.1:1")
	store := fmt.Sprintf("s3://%s/budgets-1987-%d", e.bucket, time.Now().UnixNano())
	budgetStoreHome(t, store)
	cargoconfig.ClearGlobalCache()
	t.Cleanup(cargoconfig.ClearGlobalCache)
	runBudgetStore(t, "set", "p1987", "--cost", "1000", "--store", store) // writes the store and its mirror

	const note = "the budgets were read from the budget store's local mirror, which may be stale"
	commands := [][]string{{"status", "p1987"}, {"status", "p1987", "--json"}, {"list"}, {"list", "--json"}}
	for _, args := range commands {
		assert.NotContains(t, runBudgetStore(t, append(args, "--store", store)...), note, "S3 up: %v", args)
	}

	// S3 refuses every connection, so the store's read serves the mirror.
	t.Setenv("AWS_ENDPOINT_URL_S3", "http://127.0.0.1:1")
	for _, args := range commands {
		stderr := runBudgetStore(t, append(args, "--store", store)...)
		assert.Contains(t, stderr, note, "S3 down: %v", args)
		assert.Contains(t, stderr, "an upload a cost budget applies to is refused until S3 can be read", "S3 down: %v", args)
	}
}
