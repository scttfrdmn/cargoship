//go:build integration

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/access"
)

// TestVerify_ChecksEveryURL pins #1646: verify A B verified A alone and
// exited on A's result, so the user believed B was verified too.
func TestVerify_ChecksEveryURL(t *testing.T) {
	e := newUploadEmulator(t)
	upload := func(prefix, name string) string {
		t.Helper()
		src := writeSourceTree(t, map[string]string{name: "cargoship-test 1646 " + name + "\n"})
		out, err := e.upload(t, src, prefix)
		require.NoError(t, err, out)
		return "s3://" + e.bucket + "/" + prefix + "/uploads/" + uploadIDFromKeys(t, prefix, e.keys(t, prefix))
	}
	a := upload("each-a", "a.txt")
	b := upload("each-b", "b.txt")
	missing := "s3://" + e.bucket + "/each-b/uploads/20261206-nosuch00"
	downloaded := func(url string) string { return "Downloading manifest: " + url + "/" }

	run := func(args ...string) (string, error) {
		t.Helper()
		return runOut(t, NewVerifyCmd(), append(args, "--region", testRegion)...)
	}

	t.Run("both pass", func(t *testing.T) {
		out, err := run(a, b)
		require.NoError(t, err, out)
		assert.Contains(t, out, downloaded(a))
		assert.Contains(t, out, downloaded(b))
		assert.Equal(t, 2, strings.Count(out, "✅ Validation: PASS"), out)
	})
	t.Run("both pass, --deep", func(t *testing.T) {
		out, err := run(a, b, "--deep")
		require.NoError(t, err, out)
		assert.Contains(t, out, downloaded(a))
		assert.Contains(t, out, downloaded(b))
	})
	t.Run("the second fails", func(t *testing.T) {
		logs := captureSlog(t)
		out, err := run(a, missing)
		require.Error(t, err, out)
		assert.Equal(t, ExitError, ExitCode(err), "%v", err)
		assert.Contains(t, out, downloaded(missing))
		assert.Contains(t, logs.String(), `msg="1 of 2 uploads failed verification" targets=`+missing)
	})
	t.Run("the first fails, and the second is still checked", func(t *testing.T) {
		out, err := run(missing, a)
		require.Error(t, err, out)
		assert.Equal(t, ExitError, ExitCode(err), "%v", err)
		assert.Contains(t, out, downloaded(a))
		assert.Contains(t, out, "✅ Validation: PASS")
	})
	for _, tt := range []struct {
		name string
		args []string
		want string
	}{
		{"a malformed URL, the second", []string{a, "s3://" + e.bucket + "/each-b/no-uploads-segment"}, "/uploads/"},
		{"a flag that disagrees with one URL", []string{a, b, "--prefix", "each-a"}, `--prefix "each-a" disagrees with ` + b},
	} {
		t.Run(tt.name+" is refused before any is checked", func(t *testing.T) {
			out, err := run(tt.args...)
			require.Error(t, err, out)
			assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
			assert.Contains(t, err.Error(), tt.want)
			assert.NotContains(t, out, "Downloading manifest")
		})
	}
}

// TestAccessCheck_ChecksEveryURL pins #1646: access-check A B reported on A
// alone, and a --bucket that named another bucket replaced the URL's.
func TestAccessCheck_ChecksEveryURL(t *testing.T) {
	e := newUploadEmulator(t)
	other := e.bucket + "-other"
	_, err := e.s3.CreateBucket(context.Background(), &s3.CreateBucketInput{Bucket: aws.String(other)})
	require.NoError(t, err)
	dropBucketAtCleanup(t, e.s3, other)
	first, second := "s3://"+e.bucket+"/p", "s3://"+other+"/q"

	// run returns stdout alone, so the JSON can be decoded.
	run := func(args ...string) (string, string, error) {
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

	t.Run("json, a report per URL", func(t *testing.T) {
		out, errOut, err := run(first, second, "--format", "json")
		require.NoError(t, err, errOut)
		var reports []access.Report // #1774 review: one array
		require.NoError(t, json.Unmarshal([]byte(out), &reports), out)
		var got []string
		for _, r := range reports {
			got = append(got, "s3://"+r.Bucket+"/"+r.Prefix)
		}
		assert.Equal(t, []string{first, second}, got)
	})
	t.Run("table, a report per URL", func(t *testing.T) {
		out, errOut, err := run(first, second)
		require.NoError(t, err, errOut)
		assert.Contains(t, out, "Access-control posture — "+first+"\n")
		assert.Contains(t, out, "Access-control posture — "+second+"\n")
	})
	for _, tt := range []struct {
		name string
		args []string
		want string
	}{
		{"a malformed URL, the second", []string{first, "http://" + other}, "invalid S3 URL"},
		{"a --bucket that disagrees with the URL", []string{first, "--bucket", other}, `--bucket "` + other + `" disagrees with ` + first},
		{"a --prefix that disagrees with one URL", []string{first, second, "--prefix", "p"}, `--prefix "p" disagrees with ` + second},
	} {
		t.Run(tt.name+" is refused before any is checked", func(t *testing.T) {
			out, errOut, err := run(tt.args...)
			require.Error(t, err, errOut)
			assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
			assert.Contains(t, err.Error(), tt.want)
			assert.NotContains(t, out, "Access-control posture")
		})
	}
}
