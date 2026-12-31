//go:build integration && unix

package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestResumes_AFinalManifestStoredWhileTheyRan pins the #3154 review, round
// 2, for each command that resumes an upload. A final manifest stored at the
// upload's key while the resume ran, by a write S3 stored late, another run
// of the upload or another writer, makes the resume's create-only write
// fail. The pipeline's error says that one was stored and is kept, what the
// run sent, and verify --deep before `cargoship resume` records the upload as
// complete (pipeline.ManifestStoredWhileResumingError). `cargoship resume`
// added "fix the cause and run `cargoship resume <id>` again", and upload
// --resume and create upload --resume said only "pipeline completed with 1
// errors". Each returns the error as it is, exit 1, and keeps its local
// state and the manifest stored.
func TestResumes_AFinalManifestStoredWhileTheyRan(t *testing.T) {
	for _, tc := range []struct {
		name string
		run  func(t *testing.T, e *uploadEmulator, src, prefix, id string) (string, error)
	}{
		{name: "cargoship resume", run: func(t *testing.T, _ *uploadEmulator, _, _, id string) (string, error) {
			return runResumeCmd(t, id)
		}},
		{name: "upload --resume", run: func(t *testing.T, e *uploadEmulator, src, prefix, _ string) (string, error) {
			return e.upload(t, src, prefix, "--resume")
		}},
		{name: "create upload --resume", run: func(t *testing.T, e *uploadEmulator, src, prefix, id string) (string, error) {
			return e.createUpload(t, src, "--prefix", prefix, "--resume", "--upload-id", id)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			src := interruptedSource(t)
			prefix := fmt.Sprintf("stored-while-resuming-3154-%d", time.Now().UnixNano())
			id := fmt.Sprintf("20261231-%016x", time.Now().UnixNano())
			e.interruptedUploadWith(t, src, prefix, id, func(*pipeline.PipelineConfig) {})
			key := manifest.UploadKey(prefix, id, manifest.ManifestFileNameGZ)
			const other = "cargoship-test 3154: a final manifest another writer stored"
			var planted atomic.Bool
			useEndpoint(t, requestProxy(t, func(r *http.Request) bool {
				return r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/"+key)
			}, func(w http.ResponseWriter, r *http.Request, forward http.Handler) {
				if planted.CompareAndSwap(false, true) {
					// It lands just before the resume's own write.
					_, _ = e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(e.bucket),
						Key: aws.String(key), Body: bytes.NewReader([]byte(other))})
				}
				forward.ServeHTTP(w, r)
			}))

			out, err := tc.run(t, e, src, prefix, id)
			require.Error(t, err, out)
			t.Log(err)
			require.True(t, planted.Load(), "the resume wrote its final manifest")
			var stored *pipeline.ManifestStoredWhileResumingError
			require.True(t, errors.As(err, &stored), "%v\n%s", err, out)
			assert.Equal(t, stored.Error(), err.Error(), "returned as it is, with no advice of the command's")
			assert.NotContains(t, err.Error(), "again", "no advice to run the resume again")
			assert.Contains(t, err.Error(), "Check it with `cargoship verify --deep s3://"+e.bucket+"/"+prefix+
				"/uploads/"+id+"`: if that passes, `cargoship resume "+id+"` records the upload as complete")
			assert.Equal(t, 1, ExitCode(err), "%v", err)
			assert.True(t, resume.StateExists(id), "the local state is kept")
			assert.Equal(t, other, string(e.object(t, key)), "the manifest stored is kept")
		})
	}
}
