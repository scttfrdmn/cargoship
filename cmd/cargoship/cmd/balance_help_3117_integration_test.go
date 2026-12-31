//go:build integration

package cmd

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestBalance_ADryRunPlansThenSaysExecuteWouldRefuseAChunkOutsideItsRoots
// pins what balance's help says of the #3010 check since #3117: --dry-run
// makes it before it plans, and plans all the same. With a manifest that
// names another dataset's chunk as its own, it shows its plan, then says
// --execute would be REFUSED, and exits 1, writing nothing.
func TestBalance_ADryRunPlansThenSaysExecuteWouldRefuseAChunkOutsideItsRoots(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "balance-help-3117"
	a := e.upload3010(t, prefix, 4, twoFiles3010)
	c := e.upload3010(t, prefix+"/sub", 1, map[string]int{"c.dat": 1000})
	planted := e.plant3010(t, prefix, a, prefix+"/sub", c)
	before := e.keys(t, prefix)

	out, err := e.balance(t, prefix, a, nil, "--dry-run", "--threshold", "1.01")
	require.Error(t, err, out)
	plan := strings.Index(out, "Dry Run Results")
	refused := strings.Index(out, "This balance --execute would be REFUSED")
	require.GreaterOrEqual(t, plan, 0, "the dry run shows its plan:\n%s", out)
	assert.Greater(t, refused, plan, "and then says --execute would refuse:\n%s", out)
	assert.Contains(t, out[refused:], "s3://"+e.bucket+"/"+planted, "and why")
	assert.Equal(t, before, e.keys(t, prefix), "nothing was written or deleted")
}
