//go:build integration

package cmd

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// TestCostCommands_ReadAnS3Store pins #1347 for an s3:// store (in the
// emulator): with CARGOSHIP_BUDGET_STORE=s3://…, the cost subcommands read the
// local default file, which on a machine that shares only the S3 store has
// none of the spend. They must read the S3 store, as the budget gates do.
func TestCostCommands_ReadAnS3Store(t *testing.T) {
	e := newUploadEmulator(t)
	def := budgetStoreHome(t, "")
	t.Setenv("CARGOSHIP_BUDGET_STORE", fmt.Sprintf("s3://%s/budgets-%d", e.bucket, time.Now().UnixNano()))
	cargoconfig.ClearGlobalCache()
	t.Cleanup(cargoconfig.ClearGlobalCache)
	recordSpend(t, "p1347s3")
	// The S3 store keeps a local copy of its own (#1776). Remove it, as on
	// another machine that shares only the S3 store.
	removeS3Mirrors(t, def)

	for _, args := range [][]string{
		{"projects", "--json"},
		{"project", "p1347s3", "--json"},
	} {
		out, err := runCost(t, append(args, "--region", testRegion)...)
		if assert.NoError(t, err, "cost %v must find the project's spend", args) {
			assert.Contains(t, out, "p1347s3", "cost %v must read the S3 store", args)
		}
	}
}
