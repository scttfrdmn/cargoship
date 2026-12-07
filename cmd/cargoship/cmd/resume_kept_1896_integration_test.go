//go:build integration

package cmd

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// partialOnlyUpload is an upload of src under prefix interrupted as
// interruptedUploadWith leaves it, with its local resume state removed, as on
// another host: only its partial manifest and its objects in S3 record it.
func (e *uploadEmulator) partialOnlyUpload(t *testing.T, src, prefix string, set func(*pipeline.PipelineConfig)) string {
	t.Helper()
	id := fmt.Sprintf("20261207-%016x", time.Now().UnixNano())
	e.interruptedUploadWith(t, src, prefix, id, set)
	require.NoError(t, resume.DeleteState(id))
	require.False(t, resume.StateExists(id))
	return id
}

// denyingListOf is a proxy in front of the emulator that refuses, with 403
// AccessDenied, a ListObjectsV2 of exactly prefix, and forwards everything
// else.
func denyingListOf(t *testing.T, prefix string) string {
	t.Helper()
	target, err := url.Parse(substrateURL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if q := r.URL.Query(); r.Method == http.MethodGet && q.Get("list-type") == "2" && q.Get("prefix") == prefix {
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusForbidden)
			_, _ = fmt.Fprint(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code><Message>Access Denied</Message></Error>`)
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// TestCreateUploadResume_FromThePartialManifestKeepsTheClass pins #1896's
// first item: a `create upload --resume` that finds the upload by its partial
// manifest alone, with no local resume state (another host), took
// --storage-class's class, STANDARD by default, since no manifest records
// one. The rest of a GLACIER upload went to STANDARD. It now lists what the
// upload stored and keeps the class its objects are in; objects in more than
// one class are an --auto-tier upload's, which create upload can't resume. A
// listing that fails stops the resume unless --storage-class names the class.
func TestCreateUploadResume_FromThePartialManifestKeepsTheClass(t *testing.T) {
	glacier := func(cfg *pipeline.PipelineConfig) { cfg.S3StorageClass = "GLACIER" }

	t.Run("the class its objects are in", func(t *testing.T) {
		e := newUploadEmulator(t)
		const prefix = "create-partial-class-1896"
		src := interruptedSource(t)
		id := e.partialOnlyUpload(t, src, prefix, glacier)
		out, err := e.createUpload(t, src, "--prefix", prefix, "--resume", "--upload-id", id)
		require.NoError(t, err, out)
		m, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, prefix, id)
		require.NoError(t, err)
		require.Len(t, m.Files, interruptedFiles)
		stored := e.storedByClass(t, prefix)
		assert.Equal(t, []cargoconfig.StorageClass{cargoconfig.StorageClassGlacier}, keysOf(stored),
			"every object in the class the upload's stored objects are in: %v", stored)
	})

	t.Run("another --storage-class", func(t *testing.T) {
		e := newUploadEmulator(t)
		const prefix = "create-partial-class-1896-another"
		src := interruptedSource(t)
		id := e.partialOnlyUpload(t, src, prefix, glacier)
		before := e.keys(t, prefix)
		out, err := e.createUpload(t, src, "--prefix", prefix, "--resume", "--upload-id", id, "--storage-class", "STANDARD")
		require.Error(t, err, out)
		assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
		assert.ErrorContains(t, err, "upload "+id+" was started with --storage-class GLACIER, and --storage-class is STANDARD")
		assert.ErrorContains(t, err, "or run it without --resume to start a new upload")
		assert.ElementsMatch(t, before, e.keys(t, prefix), "nothing is uploaded")
	})

	t.Run("objects in two classes", func(t *testing.T) {
		e := newUploadEmulator(t)
		const prefix = "create-partial-class-1896-tiered"
		src := interruptedSource(t)
		id := e.partialOnlyUpload(t, src, prefix, glacier)
		// As an --auto-tier upload stores them: another chunk in another class.
		_, err := e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(e.bucket),
			Key:          aws.String(manifest.UploadKey(prefix, id, "shard-1/chunk-999.tar.zst")),
			Body:         bytes.NewReader([]byte("cargoship-test another class")),
			StorageClass: types.StorageClassStandardIa})
		require.NoError(t, err)
		before := e.keys(t, prefix)
		out, err := e.createUpload(t, src, "--prefix", prefix, "--resume", "--upload-id", id)
		require.Error(t, err, out)
		assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
		assert.ErrorContains(t, err, "stores its objects in GLACIER and STANDARD_IA, so it was started with --auto-tier")
		assert.ErrorContains(t, err, "`cargoship resume "+id+"` on the host that started it")
		assert.ElementsMatch(t, before, e.keys(t, prefix), "nothing is uploaded")
	})

	t.Run("a listing that fails", func(t *testing.T) {
		e := newUploadEmulator(t)
		const prefix = "create-partial-class-1896-denied"
		src := interruptedSource(t)
		id := e.partialOnlyUpload(t, src, prefix, glacier)
		useEndpoint(t, denyingListOf(t, manifest.UploadKey(prefix, id, "")))
		before := e.keys(t, prefix)

		out, err := e.createUpload(t, src, "--prefix", prefix, "--resume", "--upload-id", id)
		require.Error(t, err, out)
		assert.Equal(t, ExitError, ExitCode(err), "%v", err)
		assert.ErrorContains(t, err, "couldn't be listed to find the storage class it was started in")
		assert.ErrorContains(t, err, "Pass --storage-class CLASS")
		assert.ElementsMatch(t, before, e.keys(t, prefix), "nothing is uploaded")

		// --storage-class names it, so the resume goes on, and says the class
		// wasn't checked.
		out, err = e.createUpload(t, src, "--prefix", prefix, "--resume", "--upload-id", id, "--storage-class", "GLACIER")
		require.NoError(t, err, out)
		assert.Contains(t, out, "couldn't be checked")
		assert.Equal(t, []cargoconfig.StorageClass{cargoconfig.StorageClassGlacier}, keysOf(e.storedByClass(t, prefix)))
	})
}

// TestCreateUploadResume_RecordsTheUploadsTags pins #1896's second item:
// `cargoship resume` records an upload's --tag values with its cost (#1607),
// and `create upload --resume`, which resumes with the state's settings
// (#1740), recorded none.
func TestCreateUploadResume_RecordsTheUploadsTags(t *testing.T) {
	e := newUploadEmulator(t)
	useBudgetStore(t)
	const prefix, project = "create-resume-tags-1896", "create-resume-tags-1896"
	src := interruptedSource(t)
	id := fmt.Sprintf("20261207-%016x", time.Now().UnixNano())
	tags := map[string]string{"team": "cargoship-test"}
	e.interruptedUploadWith(t, src, prefix, id, func(cfg *pipeline.PipelineConfig) {
		cfg.ProjectID, cfg.Tags = project, tags
	})
	runBudgetCmd(t, "set", project, "--cost", "1000")

	out, err := e.createUpload(t, src, "--prefix", prefix, "--resume", "--project", project)
	require.NoError(t, err, out)
	recorded := recordedByClass(t, project)
	require.Len(t, recorded, 1, "%v", recorded)
	for _, r := range recorded {
		assert.Equal(t, tags, r.Tags, "the upload's --tag values")
	}
}

// TestResumes_KeepTheProject pins #1896's project: a resume recorded the
// upload's cost under its own --project, or none, not the one the upload was
// started under. An upload's cost is recorded once, by the run that completes
// it, so the whole of it went to another budget, or to none. `create upload`
// didn't record its --project in the resume state, so even `cargoship
// resume`, which takes the state's, recorded none. A resume now
// keeps the project the state records, and a --project that names another
// exits 2.
func TestResumes_KeepTheProject(t *testing.T) {
	started := func(project string) func(*pipeline.PipelineConfig) {
		return func(cfg *pipeline.PipelineConfig) { cfg.ProjectID = project }
	}

	for _, tc := range []struct {
		name   string
		resume func(t *testing.T, e *uploadEmulator, src, prefix string, args ...string) (string, error)
	}{
		{"upload --resume", func(t *testing.T, e *uploadEmulator, src, prefix string, args ...string) (string, error) {
			return e.upload(t, src, prefix, append([]string{"--resume"}, args...)...)
		}},
		{"create upload --resume", func(t *testing.T, e *uploadEmulator, src, prefix string, args ...string) (string, error) {
			return e.createUpload(t, append([]string{src, "--prefix", prefix, "--resume"}, args...)...)
		}},
	} {
		t.Run(tc.name+", without --project", func(t *testing.T) {
			e := newUploadEmulator(t)
			useBudgetStore(t)
			project := "keep-project-1896-" + strings.Fields(tc.name)[0]
			prefix := project
			src := interruptedSource(t)
			id := fmt.Sprintf("20261207-%016x", time.Now().UnixNano())
			e.interruptedUploadWith(t, src, prefix, id, started(project))
			runBudgetCmd(t, "set", project, "--cost", "1000")
			out, err := tc.resume(t, e, src, prefix)
			require.NoError(t, err, out)
			e.assertRecordedWhole(t, prefix, id, project)
		})

		t.Run(tc.name+", another --project", func(t *testing.T) {
			e := newUploadEmulator(t)
			project := "keep-project-1896-other-" + strings.Fields(tc.name)[0]
			prefix := project
			src := interruptedSource(t)
			id := fmt.Sprintf("20261207-%016x", time.Now().UnixNano())
			e.interruptedUploadWith(t, src, prefix, id, started(project))
			before := e.keys(t, prefix)
			out, err := tc.resume(t, e, src, prefix, "--project", "another")
			require.Error(t, err, out)
			assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
			assert.ErrorContains(t, err, "upload "+id+" was started with --project "+project+", and --project is another")
			assert.ElementsMatch(t, before, e.keys(t, prefix), "nothing is uploaded")
		})
	}

	// create upload records its --project in the state, so `cargoship
	// resume` of a run that stopped records under it.
	for _, tc := range []struct {
		name string
		// stopped runs the command with --project project, stops it once it
		// has stored a chunk, and returns its upload ID.
		stopped func(t *testing.T, e *uploadEmulator, src, prefix, project string) string
	}{
		{"create upload", func(t *testing.T, e *uploadEmulator, src, prefix, project string) string {
			// create upload stops on no signal (it runs on its own context),
			// so its third chunk's PUT is refused, and --no-cleanup keeps
			// what it stored and its state, as a killed run leaves them.
			useEndpoint(t, chunkProxy(t, func(w http.ResponseWriter, r *http.Request) bool {
				if !strings.Contains(r.URL.Path, "/chunk-2") {
					return false
				}
				w.Header().Set("Content-Type", "application/xml")
				w.WriteHeader(http.StatusForbidden)
				_, _ = fmt.Fprint(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code><Message>Access Denied</Message></Error>`)
				return true
			}))
			out, err := e.createUpload(t, src, "--prefix", prefix, "--project", project, "--no-cleanup")
			require.Error(t, err, out)
			useEndpoint(t, substrateURL)
			states, _, err := resume.ListStates()
			require.NoError(t, err)
			for _, s := range states {
				if s.Bucket == e.bucket && s.Prefix == prefix {
					t.Cleanup(func() { _ = resume.DeleteState(s.UploadID) })
					return s.UploadID
				}
			}
			t.Fatalf("the stopped run left no resume state: %s", out)
			return ""
		}},
	} {
		t.Run("cargoship resume of a stopped "+tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			useBudgetStore(t)
			project := "keep-project-1896-" + strings.ReplaceAll(tc.name, " ", "-")
			prefix := project
			src := interruptedSource(t)
			runBudgetCmd(t, "set", project, "--cost", "1000")
			id := tc.stopped(t, e, src, prefix, project)
			state, err := resume.LoadState(id)
			require.NoError(t, err)
			require.NotNil(t, state.Settings)
			assert.Equal(t, project, state.Settings.ProjectID, "the state records the run's --project")

			out, err := runResumeCmd(t, id)
			require.NoError(t, err, out)
			e.assertRecordedWhole(t, prefix, id, project)
		})
	}
}
