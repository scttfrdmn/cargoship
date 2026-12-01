//go:build integration

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/fleet"
)

// deleteFailingProxy fronts the emulator and answers every DeleteObjects call
// with a per-key AccessDenied for the first key in the request, the way S3
// reports a key it could not delete (Object Lock, a bucket policy). Every other
// request goes to the emulator. It points the CLI at itself for this test and
// returns a function reporting every key a DeleteObjects call named.
func deleteFailingProxy(t *testing.T) func() []string {
	t.Helper()
	var mu sync.Mutex
	var requested []string
	target, err := url.Parse(substrateURL)
	require.NoError(t, err)
	rp := httputil.NewSingleHostReverseProxy(target)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || !r.URL.Query().Has("delete") {
			rp.ServeHTTP(w, r)
			return
		}
		body, _ := io.ReadAll(r.Body)
		var req struct {
			Objects []struct {
				Key string `xml:"Key"`
			} `xml:"Object"`
		}
		if err := xml.Unmarshal(body, &req); err != nil || len(req.Objects) == 0 {
			http.Error(w, "bad delete request", http.StatusBadRequest)
			return
		}
		mu.Lock()
		for _, o := range req.Objects {
			requested = append(requested, o.Key)
		}
		mu.Unlock()
		w.Header().Set("Content-Type", "application/xml")
		_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?>`+
			`<DeleteResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Error><Key>%s</Key>`+
			`<Code>AccessDenied</Code><Message>Access Denied</Message></Error></DeleteResult>`,
			html.EscapeString(req.Objects[0].Key))
	}))
	t.Cleanup(srv.Close)
	t.Setenv("AWS_ENDPOINT_URL", srv.URL)
	return func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), requested...)
	}
}

// runRootCaptured runs the root command with args and returns everything it
// printed (stdout and the command's writers) and its error.
func runRootCaptured(t *testing.T, stdin string, args ...string) (string, error) {
	t.Helper()
	var buf bytes.Buffer
	var err error
	out := captureStdout(t, func() {
		root := NewRootCmd(&buf)
		root.SetArgs(args)
		root.SetErr(&buf)
		root.SetIn(strings.NewReader(stdin))
		err = root.Execute()
	})
	return out + buf.String(), err
}

// TestDelete_PartialFailureIsNotSuccess pins #1029: delete printed "Deletion
// complete!" and exited 0 when S3 refused some keys, so automation took a
// half-deleted upload for a deleted one.
func TestDelete_PartialFailureIsNotSuccess(t *testing.T) {
	e := newUploadEmulator(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test partial delete a\n", "b.txt": "cargoship-test partial delete b\n"})
	out, err := e.upload(t, src, "partial-delete")
	require.NoError(t, err, out)
	id := uploadIDFromKeys(t, "partial-delete", e.keys(t, "partial-delete"))

	requested := deleteFailingProxy(t)
	out, err = runRootCaptured(t, "", "delete", "--bucket", e.bucket, "--prefix", "partial-delete", "--upload-id", id, "--yes")
	require.Error(t, err, "a delete S3 partly refused exited 0:\n%s", out)
	assert.Equal(t, ExitError, ExitCode(err))
	assert.NotContains(t, out, "Deletion complete!")
	assert.Contains(t, out, "incomplete")
	// A data object failed, so the manifest is kept for a re-run to find.
	for _, k := range requested() {
		assert.NotContains(t, k, "/manifest", "delete removed the manifest %s although a data object failed", k)
	}
}

// TestScuttle_PartialFailureIsNotSuccess is #1029 for scuttle.
func TestScuttle_PartialFailureIsNotSuccess(t *testing.T) {
	e := newUploadEmulator(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test partial scuttle a\n"})
	out, err := e.upload(t, src, "partial-scuttle")
	require.NoError(t, err, out)

	deleteFailingProxy(t)
	out, err = runRootCaptured(t, "", "scuttle", "--bucket", e.bucket, "--prefix", "partial-scuttle", "--force")
	require.Error(t, err, "a scuttle S3 partly refused exited 0:\n%s", out)
	assert.Equal(t, ExitError, ExitCode(err))
	assert.NotContains(t, out, "Scuttle complete!")
	assert.Contains(t, out, "incomplete")
}

// TestFleetLockStatus_MPURuleMustCoverTheFleet pins #1029: lock-status
// reported lifecycle-mpu OK for any enabled AbortIncompleteMultipartUpload
// rule, so a rule covering only archives/ passed while the writers' multipart
// uploads under <base>/writers/ were never aborted. Lifecycle APIs need the
// emulator.
func TestFleetLockStatus_MPURuleMustCoverTheFleet(t *testing.T) {
	e := newUploadEmulator(t)
	put := func(prefix string) {
		t.Helper()
		_, err := e.s3.PutBucketLifecycleConfiguration(context.Background(), &s3.PutBucketLifecycleConfigurationInput{
			Bucket: aws.String(e.bucket),
			LifecycleConfiguration: &types.BucketLifecycleConfiguration{Rules: []types.LifecycleRule{{
				ID: aws.String("abort-mpu"), Status: types.ExpirationStatusEnabled,
				Filter:                         &types.LifecycleRuleFilter{Prefix: aws.String(prefix)},
				AbortIncompleteMultipartUpload: &types.AbortIncompleteMultipartUpload{DaysAfterInitiation: aws.Int32(7)},
			}}},
		})
		require.NoError(t, err)
	}
	mpu := func() fleet.ImmutabilityFinding {
		t.Helper()
		var out bytes.Buffer
		c := NewFleetCmd()
		c.SetArgs([]string{"lock-status", "s3://" + e.bucket + "/nas", "--json", "--region", testRegion})
		c.SetOut(&out)
		c.SetErr(&bytes.Buffer{})
		c.SilenceUsage = true // as the root command does
		// The emulator bucket has no versioning, so lock-status exits 1 on
		// that CRITICAL finding (#1308); the report is still on stdout.
		if err := c.Execute(); err != nil {
			require.Equal(t, ExitError, ExitCode(err), "%v\n%s", err, out.String())
		}
		var r fleet.ImmutabilityReport
		require.NoError(t, json.Unmarshal(out.Bytes(), &r), out.String())
		for _, f := range r.Findings {
			if f.Check == "lifecycle-mpu" {
				return f
			}
		}
		t.Fatalf("no lifecycle-mpu finding: %s", out.String())
		return fleet.ImmutabilityFinding{}
	}

	put("archives/")
	assert.NotEqual(t, fleet.SevOK, mpu().Severity, "a rule covering only archives/ passed for a fleet at nas/")
	put("nas/")
	assert.Equal(t, fleet.SevOK, mpu().Severity, "a rule covering the fleet base must pass")
	put("")
	assert.Equal(t, fleet.SevOK, mpu().Severity, "a whole-bucket rule must pass")
}
