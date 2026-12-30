//go:build integration

package cmd

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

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
	commands := [][]string{{"status", "p1987"}, {"status", "p1987", "--json"}, {"status", "--global"}, {"status", "--global", "--json"}, {"list"}, {"list", "--json"}}
	for _, args := range commands {
		assert.NotContains(t, runBudgetStore(t, append(args, "--store", store)...), note, "S3 up: %v", args)
	}

	// S3 refuses every connection, so the store's read serves the mirror.
	// #3025: `budget status` can't read the budget gate's reservations
	// either, which the mirror doesn't hold, so it can't judge the budget,
	// and exits 1, still saying where its budgets came from; `budget list`
	// reads no reservations. No global limit is set, so the global status
	// has nothing to judge: it warns, and exits 0 (#3051 review).
	t.Setenv("AWS_ENDPOINT_URL_S3", "http://127.0.0.1:1")
	for _, args := range commands {
		_, stderr, err := runSplit(t, append(append([]string{"budget"}, args...), "--store", store)...)
		switch {
		case args[0] == "status" && args[1] == "--global":
			require.NoError(t, err, "S3 down: %v: %s", args, stderr)
			assert.Contains(t, stderr, "the budget gate's reservations can't be read, but no global cost budget or volume ceiling "+
				"is set", "S3 down: %v", args)
		case args[0] == "status":
			require.Error(t, err, "S3 down: %v", args)
			assert.Equal(t, ExitError, ExitCode(err), "S3 down: %v", args)
			assert.ErrorContains(t, err, "the budget gate's reservations can't be read, so the budget can't be judged", "S3 down: %v", args)
		default:
			require.NoError(t, err, "S3 down: %v: %s", args, stderr)
		}
		assert.Contains(t, stderr, note, "S3 down: %v", args)
		assert.Contains(t, stderr, "an upload a cost budget or volume quota applies to is refused until S3 can be read", "S3 down: %v", args)
	}
}

// TestUpload_ABudgetlessUploadOnTheMirrorsBudgetsWarns (#1475's decision,
// issuecomment-7506047969): when the gate reads its budgets from the local
// mirror and no cost budget in it applies, the upload goes ahead, but it
// warns on stderr why S3 couldn't be read, and that a budget set in the
// store since the mirror was last written, at the time it names, isn't
// enforced on this run. It went ahead saying nothing. A project the
// mirror's cost budget applies to is still refused, and so is one its
// volume quota applies to (round 3, M1): the records are the mirror's too,
// so another machine's uploads since aren't counted against the quota.
//
// The store's bucket is deleted, so its reads fail while the data bucket
// is up.
func TestUpload_ABudgetlessUploadOnTheMirrorsBudgetsWarns(t *testing.T) {
	e := newUploadEmulator(t)
	t.Setenv("AWS_ENDPOINT_URL_PRICING", "http://127.0.0.1:1")
	ctx := context.Background()
	storeBucket := fmt.Sprintf("%s-store", e.bucket)
	_, err := e.s3.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String(storeBucket)})
	require.NoError(t, err)
	store := "s3://" + storeBucket + "/budgets"
	def := budgetStoreHome(t, store)
	cargoconfig.ClearGlobalCache()
	t.Cleanup(cargoconfig.ClearGlobalCache)
	runBudgetStore(t, "set", "capped", "--cost", "1000", "--store", store) // writes the store and its mirror
	runBudgetStore(t, "set", "quota", "--volume", "500", "--store", store)
	info, err := os.Stat(s3MirrorFile(t, def))
	require.NoError(t, err, "the mirror is written")
	written := info.ModTime().UTC().Format("2006-01-02 15:04 UTC")

	out, err := e.s3.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String(storeBucket)})
	require.NoError(t, err)
	for _, o := range out.Contents {
		_, err := e.s3.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(storeBucket), Key: o.Key})
		require.NoError(t, err)
	}
	_, err = e.s3.DeleteBucket(ctx, &s3.DeleteBucketInput{Bucket: aws.String(storeBucket)})
	require.NoError(t, err)

	upload := func(project, prefix string) (string, error) {
		src := writeSourceTree(t, map[string]string{"f.txt": "cargoship-test 1987 the mirror's budgets\n"})
		var stderr bytes.Buffer
		c := NewUploadCmd()
		c.SetArgs([]string{src, "s3://" + e.bucket + "/" + prefix, "--region", testRegion, "--quiet", "--project", project})
		c.SetOut(io.Discard)
		c.SetErr(&stderr)
		c.SilenceUsage = true
		err := c.Execute()
		return stderr.String(), err
	}

	stderr, err := upload("budgetless", "free")
	require.NoError(t, err, "no budget in the mirror applies, so the upload goes ahead: %s", stderr)
	assert.NotEmpty(t, e.keys(t, "free"), "the upload stored its data")
	for _, want := range []string{
		"budget check: the budgets were read from the budget store's local mirror, which may be stale",
		"s3://" + storeBucket + "/budgets/",
		"NoSuchBucket",
		"no cost budget or volume quota in it applies to this upload, so it goes ahead",
		"a budget or quota set in the store since " + written + " isn't enforced on this run",
	} {
		assert.Contains(t, stderr, want)
	}

	stderr, err = upload("capped", "capped")
	require.Error(t, err, "the mirror's cost budget applies: %s", stderr)
	assert.Contains(t, err.Error(), "the cost budget can't be enforced: the budgets were read from the budget store's local mirror")
	assert.NotContains(t, stderr, "so it goes ahead", "a refused upload doesn't say it goes ahead")
	assert.Empty(t, e.keys(t, "capped"), "the refused upload stored nothing")

	stderr, err = upload("quota", "quota")
	require.Error(t, err, "the mirror's volume quota applies: %s", stderr)
	assert.Contains(t, err.Error(), "refusing: the volume quota can't be enforced: the budgets were read from the budget store's local mirror")
	assert.Contains(t, err.Error(), "--ignore-budget")
	assert.NotContains(t, stderr, "so it goes ahead")
	assert.Empty(t, e.keys(t, "quota"), "the refused upload stored nothing")
}
