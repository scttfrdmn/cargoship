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
// fix; an object in that root that no entry records isn't counted. #2160:
// it is planted beside files/, where a resume's sweep doesn't look. One in
// files/, which the sweep deletes when it can check its roots, holds the
// upload (TestBudgetReconcile_CountsWhatAResumeKeptUnderThePrefixCleaned).
func TestBudgetReconcile_MeasuresADirectUploadStoredBeforeTheFix2052(t *testing.T) {
	e := newUploadEmulator(t)
	useBudgetStore(t)
	t.Setenv("AWS_ENDPOINT_URL_PRICING", "http://127.0.0.1:1") // the table's prices
	top := fmt.Sprintf("reconcile-2095-%d", time.Now().UnixNano())
	prefix := top + "//y"
	src := writeSourceTree(t, files2052)
	id := e.uploadedIDWith(t, src, prefix, "--force-direct-upload", "--project", "p")
	e.asBeforeTheFix2052(t, prefix, id)
	planted := manifest.UploadKey(top+"/y", id, "planted.txt")
	_, err := e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(planted),
		Body: bytes.NewReader([]byte(strings.Repeat("x", 1000)))})
	require.NoError(t, err)

	out, err := reconcileCLI(t, "p", "--apply")
	require.NoError(t, err, out)
	assert.NotContains(t, out, "manifest_only", "reconcile counts the files under the cleaned prefix")
	assert.Contains(t, out, "Unchanged: 1 entries agree with the listing", "the planted object isn't counted")
	assert.Contains(t, out, "Nothing to change in the accrual ledger, so nothing was written to it.")
}
