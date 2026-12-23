//go:build integration

package cmd

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestBudgetReconcile_MeasuresADirectUploadStoredBeforeTheFix2052 pins #2095,
// item 1, end to end. A direct upload before #2052 to s3://b/x//y stored its
// manifest at x//y/uploads/<id>/ and its files at x/y/uploads/<id>/files/…,
// under the prefix path.Join cleaned. Reconcile listed x//y's uploads/ alone,
// found the manifest with nothing else, and left the entry unmeasured
// (manifest_only), on every run. It counts the files the manifest records
// there now, and finds the ledger in step, as for an upload stored since the
// fix. #2696: an object planted beside files/ in that root, which no entry
// records, then holds the upload, its entry left as booked: a direct upload
// from v0.31.0 to v0.43.x stored its files there, which a manifest stored
// again over the upload's may not record. Before, it was neither counted
// nor held. One in files/, which a resume's sweep deletes when it can check
// its roots, holds the upload too
// (TestBudgetReconcile_CountsWhatAResumeKeptUnderThePrefixCleaned, #2160).
func TestBudgetReconcile_MeasuresADirectUploadStoredBeforeTheFix2052(t *testing.T) {
	e := newUploadEmulator(t)
	useBudgetStore(t)
	t.Setenv("AWS_ENDPOINT_URL_PRICING", "http://127.0.0.1:1") // the table's prices
	top := fmt.Sprintf("reconcile-2095-%d", time.Now().UnixNano())
	prefix := top + "//y"
	src := writeSourceTree(t, files2052)
	id := e.uploadedIDWith(t, src, prefix, "--force-direct-upload", "--project", "p")
	e.asBeforeTheFix2052(t, prefix, id)

	out, err := reconcileCLI(t, "p", "--apply")
	require.NoError(t, err, out)
	assert.NotContains(t, out, "manifest_only", "reconcile counts the files under the cleaned prefix")
	assert.Contains(t, out, "Unchanged: 1 entries agree with the listing")
	assert.Contains(t, out, "Nothing to change in the accrual ledger, so nothing was written to it.")

	planted := manifest.UploadKey(top+"/y", id, "planted.txt")
	_, err = e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(planted),
		Body: bytes.NewReader([]byte(strings.Repeat("x", 1000)))})
	require.NoError(t, err)
	out, err = reconcileCLI(t, "p", "--apply")
	require.NoError(t, err, out)
	assert.Contains(t, out, "manifest_only", "the planted object holds the upload")
	assert.Contains(t, out, `the upload's root under the prefix cleaned holds "s3://`+e.bucket+"/"+planted+`" beside its files/ directory`)
	assert.Contains(t, out, "Nothing to change in the accrual ledger, so nothing was written to it.", "its entry is left as booked")
}
