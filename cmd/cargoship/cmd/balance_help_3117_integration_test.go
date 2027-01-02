//go:build integration

package cmd

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestBalance_ADryRunPlansThenSaysExecuteWouldRefuse pins what balance's
// help says of the #3010 check since #3117: --dry-run makes it, a listing
// that fails included, before it plans, and plans all the same. With S3
// denying the listing of the upload's root, it shows its plan, then says
// --execute would be REFUSED, and why, and exits 1, writing nothing. #3168:
// a manifest that names another dataset's chunk, which this pinned before,
// is refused before the balance plans (D1), so the listing is the check's
// refusal a dry run still plans past.
func TestBalance_ADryRunPlansThenSaysExecuteWouldRefuse(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "balance-help-3117"
	a := e.upload3010(t, prefix, 4, twoFiles3010)
	before := e.keys(t, prefix)
	root := prefix + "/uploads/" + a + "/"
	denyListing3010(t, root)

	out, err := e.balance(t, prefix, a, nil, "--dry-run", "--threshold", "1.01")
	require.Error(t, err, out)
	plan := strings.Index(out, "Dry Run Results")
	refused := strings.Index(out, "This balance --execute would be REFUSED")
	require.GreaterOrEqual(t, plan, 0, "the dry run shows its plan:\n%s", out)
	assert.Greater(t, refused, plan, "and then says --execute would refuse:\n%s", out)
	assert.Contains(t, out[refused:], "s3://"+e.bucket+"/"+root, "and why")
	assert.Equal(t, before, e.keys(t, prefix), "nothing was written or deleted")
}
