package cmd

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestBalanceHelp_SaysTheDryRunPlansBeforeItSaysExecuteWouldRefuse pins
// #3117: balance's help said --execute and --dry-run refuse, before they
// plan anything, a chunk the manifest names as the upload's own that may be
// another's (#3010). --execute does; --dry-run makes the same check first,
// but plans all the same, shows its plan, then says --execute would be
// refused, and exits 1.
func TestBalanceHelp_SaysTheDryRunPlansBeforeItSaysExecuteWouldRefuse(t *testing.T) {
	flat := strings.Join(strings.Fields(NewBalanceCmd().Long), " ")
	assert.NotContains(t, flat, "--execute and --dry-run refuse, before they plan anything")
	assert.Contains(t, flat, "Since v0.57.0 --execute refuses, before it plans anything, a chunk the manifest "+
		"names as the upload's own that may be another's")
	assert.Contains(t, flat, "To tell, it lists the upload's roots and each root a chunk may be read in "+
		"(s3:ListBucket, and s3:ListBucketMultipartUploads for a root outside the upload's), and refuses when it "+
		"can't, naming the prefixes to allow (#3010).")
	assert.Contains(t, flat, "--dry-run makes the same check, a listing that fails included, before it plans, and "+
		"plans all the same: it shows its plan, then says --execute would be REFUSED, and why, and exits 1.")
}
