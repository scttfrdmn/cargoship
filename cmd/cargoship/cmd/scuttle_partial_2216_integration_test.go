//go:build integration

package cmd

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestScuttle_APrefixInsideAnUploadClosesOnlyWhatItDeleted pins #2216: a
// scuttle of a prefix inside an upload's root listed only that prefix after
// the deletion, found nothing of the upload left there, and closed its whole
// accrual entry, though the rest of its files are stored. The budget counted
// too little until a reconcile, which then found them untracked. It is run
// with an S3 budget store, as the issue's repro was.
func TestScuttle_APrefixInsideAnUploadClosesOnlyWhatItDeleted(t *testing.T) {
	e := newUploadEmulator(t)
	t.Setenv("CARGOSHIP_BUDGET_STORE", fmt.Sprintf("s3://%s/budgets-2216-%d", e.bucket, time.Now().UnixNano()))
	cargoconfig.ClearGlobalCache()
	t.Cleanup(cargoconfig.ClearGlobalCache)
	t.Setenv("AWS_ENDPOINT_URL_PRICING", "http://127.0.0.1:1") // the table's prices
	runBudgetCmd(t, "set", "p", "--volume", "1")

	files := map[string]string{"sub/gone.txt": "cargoship-test 2216 " + strings.Repeat("g", 20<<10)}
	var keptBytes int64
	for i := range 5 {
		body := "cargoship-test 2216 " + strings.Repeat(string(rune('a'+i)), (10+i)<<10)
		files[fmt.Sprintf("kept-%d.txt", i)] = body
		keptBytes += int64(len(body))
	}
	src := writeSourceTree(t, files)
	id := e.uploadedIDWith(t, src, "vtest", "--project", "p")
	require.Len(t, openEntriesOf(t, id), 1)
	m := e.manifestsUnder(t, "vtest")
	require.Len(t, m, 1)
	require.True(t, m[0].IsDirectUpload(), "a direct upload stores each file an object, so a scuttle inside files/ deletes one")

	sub := manifest.UploadKey("vtest", id, "files/sub/")
	out, err := runOut(t, NewScuttleCmd(), "--bucket", e.bucket, "--prefix", sub, "--force", "--region", testRegion)
	require.NoError(t, err, out)
	assert.Contains(t, out, "Objects deleted:  1 objects")

	open := openEntriesOf(t, id)
	require.Len(t, open, 1, "five of the upload's six files are still stored, so its entry stays open:\n%s", out)
	closes := closesOf(t, id)[cargoconfig.StorageClassStandard]
	require.Len(t, closes, 1, "the scuttle closes what it deleted of the entry")
	c := closes[0]
	assert.False(t, c.Whole, "only sub/gone.txt was deleted")
	assert.Equal(t, cost.CloseScuttle, c.Reason)
	assert.EqualValues(t, 1, c.Objects)
	assert.EqualValues(t, 5, c.RemainingObjects)
	assert.Equal(t, keptBytes, c.RemainingBytes)

	// The issue's step 3: reconcile finds the ledger as S3 lists the upload,
	// with nothing untracked.
	out, err = reconcileCLI(t, "--location", "s3://"+e.bucket+"/vtest")
	require.NoError(t, err, out)
	assert.NotContains(t, out, "Untracked")
	assert.NotContains(t, out, "no open entry stands for it")
	assert.Regexp(t, `Nothing to change( in the accrual ledger)?\.`, out)

	// A scuttle of the rest of its root closes the entry whole.
	out, err = runOut(t, NewScuttleCmd(), "--bucket", e.bucket, "--prefix", manifest.UploadKey("vtest", id, ""), "--force", "--region", testRegion)
	require.NoError(t, err, out)
	assert.Empty(t, openEntriesOf(t, id), out)
	closes = closesOf(t, id)[cargoconfig.StorageClassStandard]
	require.Len(t, closes, 2)
	assert.True(t, closes[1].Whole)
}
