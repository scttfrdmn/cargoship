//go:build integration

package cmd

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// balanceModeVia3184 is balanceVia, a dry run when dryRun is true.
func (e *uploadEmulator) balanceModeVia3184(prefix, id string, rt http.RoundTripper, dryRun bool) (string, error) {
	ctx := context.Background()
	client := s3.New(e.s3.Options(), func(o *s3.Options) { o.HTTPClient = &http.Client{Transport: rt} })
	m, src, err := readBalanceManifest(ctx, client, e.kms, e.bucket, prefix, id)
	if err != nil {
		return "", err
	}
	var out strings.Builder
	c := &cobra.Command{}
	c.SetIn(strings.NewReader(""))
	c.SetOut(&out)
	c.SetErr(&out)
	err = runRebalancing(ctx, c, m, src, client, e.kms, e.bucket, prefix, id, dryRun, nil, nil)
	return out.String(), err
}

// keptOnExecute3184 is what a dry run says of a pre-#1012 key of id's
// manifest under prefix that run, storing what, keeps, as the store gave no
// ETag on a HEAD to tell it from the manifest.
func (e *uploadEmulator) keptOnExecute3184(prefix, id, run, what string) string {
	return "⚠️  If " + run + " stores " + what + ", it keeps the pre-#1012 manifest s3://" + e.bucket + "/" + prefix +
		"//uploads/" + id + "/" + manifest.ManifestFileNameGZ
}

// TestBalance_ADryRunOnAStoreThatGivesNoETagOnAHeadExitsAsExecuteDoes pins
// the #3184 review, round 4, 2. On the store of
// TestBalance_AStoreThatGivesNoETagOnAHeadKeepsTheManifest, --execute
// stores the rebalanced manifest, keeps the pre-#1012 key, which may be
// the manifest itself, with the chunks it vacated, and exits 1. Its dry run
// made no such check, and exited 0. It makes the same one now, with HEADs
// alone, says what --execute keeps, and exits 1 too.
func TestBalance_ADryRunOnAStoreThatGivesNoETagOnAHeadExitsAsExecuteDoes(t *testing.T) {
	e := newUploadEmulator(t)
	balanceSettings(t)
	const prefix = "dry-no-etag-on-head-3184"
	_, ids, _ := changingChain(t, e, prefix, 2, 2) // #2629: v2's two files to move
	kept := ids[1]
	key := manifest.UploadKey(prefix, kept, manifest.ManifestFileNameGZ)
	before := e.keys(t, prefix)

	out, err := e.balanceModeVia3184(prefix, kept, foldingNoHeadETag3184{}, true)
	require.Error(t, err, "the dry run: %s", out)
	assert.Equal(t, ExitError, ExitCode(err), "the dry run: %v", err)
	assert.Contains(t, out, "Files to move:     2")
	assert.Contains(t, out, e.keptOnExecute3184(prefix, kept, "balance --execute", "the rebalanced manifest")+
		", with the chunks it vacates, which that copy may name, and exits 1")
	assert.Contains(t, out, untold3184)
	assert.Equal(t, before, e.keys(t, prefix), "a dry run changes nothing")

	out, err = e.balanceModeVia3184(prefix, kept, foldingNoHeadETag3184{}, false)
	require.Error(t, err, "--execute: %s", out)
	assert.Equal(t, ExitError, ExitCode(err), "--execute: %v", err)
	assert.Contains(t, err.Error(), "rebalanced, but its pre-#1012 copy is kept")
	assert.Contains(t, err.Error(), untold3184)
	e.requireStored(t, key, "the version has its manifest")
	e.assertNothingDeleted3184(t, prefix, before)
}

// TestBalanceRepair_ADryRunOnAStoreThatGivesNoETagOnAHeadSaysWhatExecuteKeeps
// pins round 4, 2 of balance --repair, on the same store. Its --execute
// stores the repair, keeps the pre-#1012 key, and exits 1. Its dry run, which
// exits 1 for the MISBALANCED file it finds, didn't say so. It does now. A
// rerun's --execute, which stores nothing, keeps the key with a warning, and
// exits 0, and so does its dry run, which said nothing of the key.
func TestBalanceRepair_ADryRunOnAStoreThatGivesNoETagOnAHeadSaysWhatExecuteKeeps(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "repair-dry-no-etag-on-head-3184"
	_, kept, _ := misbalancedVersion(t, e, prefix, false, func() (map[string]string, []string, string) {
		return compactionRaceChain(t, e, prefix, 2)
	})
	key := manifest.UploadKey(prefix, kept, manifest.ManifestFileNameGZ)
	before := e.keys(t, prefix)

	out, err := e.repairVia(prefix, kept, foldingNoHeadETag3184{}, balanceRepairOptions{})
	require.Error(t, err, "the dry run: %s", out)
	assert.Equal(t, ExitError, ExitCode(err), "the dry run: %v", err)
	assert.Contains(t, out, e.keptOnExecute3184(prefix, kept, "balance --repair --execute", "the repaired manifest")+
		", which names the chunks the repair moves its files out of, and exits 1")
	assert.Contains(t, out, untold3184)
	assert.Equal(t, before, e.keys(t, prefix), "a dry run changes nothing")

	out, err = e.repairVia(prefix, kept, foldingNoHeadETag3184{}, balanceRepairOptions{execute: true})
	require.Error(t, err, "--execute: %s", out)
	assert.Equal(t, ExitError, ExitCode(err), "--execute: %v", err)
	assert.Contains(t, err.Error(), untold3184)
	e.requireStored(t, key, "the version has its manifest")
	require.NotNil(t, e.manifestOf(t, prefix, kept).RebalanceCheck, "the repair is stored, and marks the version")

	warning := "⚠️  Kept the pre-#1012 manifest s3://" + e.bucket + "/" + prefix + "//uploads/" + kept + "/" +
		manifest.ManifestFileNameGZ + ": the store gave no ETag"
	for _, execute := range []bool{false, true} {
		out, err = e.repairVia(prefix, kept, foldingNoHeadETag3184{}, balanceRepairOptions{execute: execute})
		require.NoError(t, err, "the rerun stores nothing, --execute %v: %s", execute, out)
		assert.Contains(t, out, warning, "--execute %v", execute)
		assert.NotContains(t, out, "Removed the pre-#1012 manifest")
	}
	e.requireStored(t, key, "the version has its manifest")
	e.assertNothingDeleted3184(t, prefix, before)
}
