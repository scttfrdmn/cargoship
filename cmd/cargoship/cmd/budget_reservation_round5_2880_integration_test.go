//go:build integration

package cmd

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// #2880 review, round 5: a resume that found its upload completed, once its
// gate had reserved it, returned with its hold storing, as the stored part
// or the reservation its interrupted run left made it, and left a 7-day
// reservation that counted the upload a second time and said to resume it
// again. And a ghostship cycle that failed after its run stored data put
// what its hold said in its CostNote, which the agent doesn't log for a
// failed cycle, so the operator never learned the reservation stays.

// gatedUpload is e.upload with the budget gate: `cargoship upload src
// s3://bucket/prefix` with args, and its output.
func gatedUpload(t *testing.T, e *uploadEmulator, src, prefix string, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	c := NewUploadCmd()
	c.SetArgs(append([]string{src, "s3://" + e.bucket + "/" + prefix, "--region", testRegion, "--quiet"}, args...))
	c.SetOut(&out)
	c.SetErr(&out)
	c.SilenceUsage = true
	err := c.Execute()
	return out.String(), err
}

func TestCompletedResumes_SettleTheirReservations(t *testing.T) {
	for i, c := range []struct {
		name string
		// heads is how many HEADs of the final manifest answer 404, so the
		// pipeline, not the command's own check, finds the upload completed.
		heads int
		run   func(t *testing.T, e *uploadEmulator, src, prefix, id string) (string, error)
	}{
		{"cargoship resume, whose check finds it completed", 0, func(t *testing.T, _ *uploadEmulator, _, _, id string) (string, error) {
			return runResumeCmd(t, id)
		}},
		{"cargoship resume, completed after its check", 1, func(t *testing.T, _ *uploadEmulator, _, _, id string) (string, error) {
			return runResumeCmd(t, id)
		}},
		{"upload --resume, completed after its check", 2, func(t *testing.T, e *uploadEmulator, src, prefix, _ string) (string, error) {
			return gatedUpload(t, e, src, prefix, "--resume", "--direct-upload=false")
		}},
		{"create upload --resume, completed after its check", 2, func(t *testing.T, e *uploadEmulator, src, prefix, id string) (string, error) {
			return e.createUpload(t, src, "--prefix", prefix, "--resume", "--upload-id", id)
		}},
	} {
		for _, recorded := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, recorded %v", c.name, recorded), func(t *testing.T) {
				e := newUploadEmulator(t)
				useBudgetStore(t)
				prefix := fmt.Sprintf("completed-resume-2880-r5-%d-%v", i, recorded)
				if recorded {
					runBudgetCmd(t, "set", "--global", "--cost", "1000")
				}
				// Another run completes the upload, and records it when a
				// budget store exists then. This machine keeps the state of
				// the interrupted run, which stored part of it.
				src, id := completedWithLeftState(t, e, prefix)
				if !recorded {
					runBudgetCmd(t, "set", "--global", "--cost", "1000")
				}
				require.Len(t, ledgerEntriesOf(t, id), map[bool]int{true: 1, false: 0}[recorded])
				require.Empty(t, heldUploads(t, storeOf(t)))
				if c.heads > 0 {
					proxyURL, _ := manifestHeads(t, e, prefix, id, http.StatusNotFound, c.heads)
					endpointFor1625(t, proxyURL)
				}

				out, err := c.run(t, e, src, prefix, id)
				t.Log(out)
				require.NoError(t, err, out)
				require.Contains(t, out, "Upload "+id+" already completed")
				assert.NotContains(t, out, "Resuming the upload records it", "a completed upload has nothing to resume")
				entries := len(ledgerEntriesOf(t, id))
				if recorded || c.heads == 0 {
					// A record counts it: the other run's, or, for one the
					// command's own check found, this one's (#1934).
					assert.Equal(t, 1, entries, "recorded once")
					assert.Empty(t, heldUploads(t, storeOf(t)), "so its reservation goes")
					return
				}
				assert.Zero(t, entries)
				assert.Equal(t, []string{id}, heldUploads(t, storeOf(t)), "no record counts it, so it stays")
				assert.Contains(t, out, "upload "+id+" is complete, but no record counts it")
				assert.Contains(t, out, "--adopt --apply` records it, and then `cargoship budget release "+id+"`")
				assert.Contains(t, out, "--adopt` is a dry run of its record, which writes nothing: check that it reports "+
					"upload "+id+" `adopted`", "#3013: its dry run first")
			})
		}
	}
}

func TestGhostshipCycles_AFailedCycleSaysItsReservationStays(t *testing.T) {
	e := newUploadEmulator(t)
	useBudgetStore(t)
	runBudgetCmd(t, "set", "resv5", "--cost", "1000")
	mgr, err := loadCostManager(context.Background())
	require.NoError(t, err)
	abs, err := filepath.Abs(budgetSource(t))
	require.NoError(t, err)
	// The final manifest's write is refused: the cycle stores its chunks,
	// then its pipeline returns the failure in its result's Errors.
	refused := s3.NewFromConfig(aws.Config{Region: testRegion, BaseEndpoint: aws.String(refusingProxy(t, func(r *http.Request) bool {
		return r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/"+manifest.ManifestFileNameGZ)
	})), Credentials: credentials.NewStaticCredentialsProvider("test", "test", "")}, func(o *s3.Options) { o.UsePathStyle = true })
	p := syncRunParams{s3Client: refused, bucket: e.bucket, prefix: fmt.Sprintf("writers/resv5-%d", time.Now().UnixNano()),
		sourcePath: abs, region: testRegion, writerID: "resv5", projectID: "resv5", storageClass: "STANDARD", shardCount: 2,
		shardStrategy: "round-robin", costMgr: mgr}
	res, err := runOneSync(context.Background(), p)
	require.Error(t, err)
	require.NotNil(t, res, "the pipeline returned no error of its own: the failure is its result's")
	require.NotNil(t, res.Result)
	require.NotEmpty(t, res.Result.Errors)
	held := heldUploads(t, storeOf(t))
	require.Len(t, held, 1, "the cycle stored data no record counts")
	// The agent logs a failed cycle's error, and not its CostNote.
	assert.Contains(t, err.Error(), "budget check: upload "+held[0]+" stored data that no record counts")
	assert.Contains(t, err.Error(), "`cargoship resume "+held[0]+"` there, with the agent stopped, finishes the cycle") // #2988
	assert.Contains(t, err.Error(), "`cargoship budget release "+held[0]+"` removes the reservation")
	assert.NotContains(t, res.CostNote, "stored data that no record counts", "said once, with the failure")
}
