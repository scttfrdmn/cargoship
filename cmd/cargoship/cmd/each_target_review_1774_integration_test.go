//go:build integration

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/access"
)

// captureSlog sends the default logger to a buffer for the test, as the root
// sends it to the command's stderr, and returns the buffer.
func captureSlog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

// runAccessCheck runs access-check with args, and returns its stdout, its
// stderr and its error.
func runAccessCheck(t *testing.T, args ...string) (string, string, error) {
	t.Helper()
	var errOut bytes.Buffer
	c := NewAccessCheckCmd()
	c.SetArgs(append(args, "--region", testRegion))
	c.SetOut(&errOut)
	c.SetErr(&errOut)
	c.SilenceUsage, c.SilenceErrors = true, true
	var err error
	out := captureStdout(t, func() { err = c.Execute() })
	return out, errOut.String(), err
}

// TestAccessCheck_JSONIsOneDocument pins the #1774 review: with several URLs
// and --format json, access-check wrote one JSON object per URL, one after
// another, which isn't one JSON document. It now writes one array. With one
// URL it still writes the one object.
func TestAccessCheck_JSONIsOneDocument(t *testing.T) {
	e := newUploadEmulator(t)
	other := e.bucket + "-other"
	_, err := e.s3.CreateBucket(context.Background(), &s3.CreateBucketInput{Bucket: aws.String(other)})
	require.NoError(t, err)
	dropBucketAtCleanup(t, e.s3, other)
	first, second := "s3://"+e.bucket+"/p", "s3://"+other+"/q"

	t.Run("several URLs, one array", func(t *testing.T) {
		out, errOut, err := runAccessCheck(t, first, second, "--format", "json")
		require.NoError(t, err, errOut)
		var reports []access.Report
		require.NoError(t, json.Unmarshal([]byte(out), &reports), "stdout is one JSON array:\n%s", out)
		var got []string
		for _, r := range reports {
			got = append(got, "s3://"+r.Bucket+"/"+r.Prefix)
		}
		assert.Equal(t, []string{first, second}, got)
	})
	// #1792: the shape follows the URLs given, not the count after a repeat
	// is dropped, so a script that passes a list gets an array whatever is
	// in it. The same URL twice was one object.
	t.Run("one URL given twice, an array of one", func(t *testing.T) {
		out, errOut, err := runAccessCheck(t, first, first, "--format", "json")
		require.NoError(t, err, errOut)
		var reports []access.Report
		require.NoError(t, json.Unmarshal([]byte(out), &reports), "stdout is one JSON array:\n%s", out)
		require.Len(t, reports, 1, "a URL given twice is checked once")
		assert.Equal(t, e.bucket, reports[0].Bucket)
	})
	t.Run("one URL, one object", func(t *testing.T) {
		out, errOut, err := runAccessCheck(t, first, "--format", "json")
		require.NoError(t, err, errOut)
		var r access.Report
		require.NoError(t, json.Unmarshal([]byte(out), &r), "stdout is one JSON object:\n%s", out)
		assert.Equal(t, e.bucket, r.Bucket)
	})
}

// TestEachTarget_OneTargetIsCheckedOnce pins the #1774 review: verify A A
// verified A twice, and access-check A A reported on it twice. A target
// given more than once is checked once, with one warning that names it.
func TestEachTarget_OneTargetIsCheckedOnce(t *testing.T) {
	e := newUploadEmulator(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1774 a\n"})
	out, err := e.upload(t, src, "once-a")
	require.NoError(t, err, out)
	a := "s3://" + e.bucket + "/once-a/uploads/" + uploadIDFromKeys(t, "once-a", e.keys(t, "once-a"))

	t.Run("verify", func(t *testing.T) {
		logs := captureSlog(t)
		out, err := runOut(t, NewVerifyCmd(), a, a, "--region", testRegion)
		require.NoError(t, err, out)
		assert.Equal(t, 1, strings.Count(out, "Downloading manifest: "+a+"/"), out)
		assert.Equal(t, 1, strings.Count(logs.String(), "given more than once"), logs.String())
		assert.Contains(t, logs.String(), a)
	})
	t.Run("access-check", func(t *testing.T) {
		logs := captureSlog(t)
		bucketURL := "s3://" + e.bucket + "/p"
		out, errOut, err := runAccessCheck(t, bucketURL, bucketURL)
		require.NoError(t, err, errOut)
		assert.Equal(t, 1, strings.Count(out, "Access-control posture — "+bucketURL+"\n"), out)
		assert.Equal(t, 1, strings.Count(logs.String(), "given more than once"), logs.String())
	})
}

// TestEachTarget_ErrorsAreLoggedAsOneTargetsIs pins the #1774 review: with
// several URLs, each failure was an "Error: URL: ..." line on stderr, while
// one URL's failure goes through the logger, as every command's error does.
// Each failure, and the count of them, now goes through the logger too.
func TestEachTarget_ErrorsAreLoggedAsOneTargetsIs(t *testing.T) {
	e := newUploadEmulator(t)
	missing1 := "s3://" + e.bucket + "/gone/uploads/20261206-nosuch01"
	missing2 := "s3://" + e.bucket + "/gone/uploads/20261206-nosuch02"
	logs := captureSlog(t)
	out, err := runOut(t, NewVerifyCmd(), missing1, missing2, "--region", testRegion)
	require.Error(t, err, out)
	assert.True(t, IsSilent(err), "each failure is logged once, so main logs none again")
	// The root silences cobra's own "Error:" line; this command, run alone,
	// doesn't, so only the per-target lines are looked for.
	assert.NotContains(t, out, "Error: s3://", "no line of another format")
	assert.Contains(t, logs.String(), "level=ERROR")
	assert.Contains(t, logs.String(), "target="+missing1)
	assert.Contains(t, logs.String(), "target="+missing2)
	assert.Contains(t, logs.String(), "2 of 2 uploads failed verification")
}
