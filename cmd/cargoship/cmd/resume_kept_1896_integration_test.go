//go:build integration

package cmd

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync/atomic"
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
	require.NoError(t, resume.DeleteStateNoting(id, resume.NotesTo(io.Discard)))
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
		// #1957 review round 3: a lifecycle rule can have moved them there.
		assert.Contains(t, out, "its stored objects are all in GLACIER, so the rest is stored in GLACIER. A lifecycle rule "+
			"may have moved them there from the class the upload was started in")
	})

	// #1957 review round 3: a lifecycle rule moves objects only to colder
	// classes, so --storage-class GLACIER can't be the class of an upload
	// whose objects are in STANDARD.
	t.Run("another --storage-class", func(t *testing.T) {
		e := newUploadEmulator(t)
		const prefix = "create-partial-class-1896-another"
		src := interruptedSource(t)
		id := e.partialOnlyUpload(t, src, prefix, func(*pipeline.PipelineConfig) {})
		before := e.keys(t, prefix)
		out, err := e.createUpload(t, src, "--prefix", prefix, "--resume", "--upload-id", id, "--storage-class", "GLACIER")
		require.Error(t, err, out)
		assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
		assert.ErrorContains(t, err, "upload "+id+" was started with --storage-class STANDARD, and --storage-class is GLACIER")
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
		// #1957 review round 3: or a lifecycle rule moved some, and the
		// refusal names the --storage-class that resumes it then.
		assert.ErrorContains(t, err, "stores its objects in GLACIER and STANDARD_IA: it was started with --auto-tier, which "+
			"picks each one's class, or a lifecycle rule moved some of them. If a lifecycle rule moved them, resume it "+
			"with --storage-class STANDARD_IA, or the class the upload was started in, if warmer (a lifecycle rule "+
			"moves objects only to colder classes)")
		assert.ErrorContains(t, err, "`cargoship resume "+id+"` on the host that started it")
		assert.ElementsMatch(t, before, e.keys(t, prefix), "nothing is uploaded")

		out, err = e.createUpload(t, src, "--prefix", prefix, "--resume", "--upload-id", id, "--storage-class", "STANDARD_IA")
		require.NoError(t, err, "run again with the --storage-class it named: %s", out)
		m, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, prefix, id)
		require.NoError(t, err)
		require.Len(t, m.Files, interruptedFiles)
	})

	// #1957 review round 3: the listing counts the upload's data objects
	// only. Its manifests are always STANDARD, so counting its partial
	// manifest made a GLACIER_IR upload's listing STANDARD and GLACIER_IR,
	// which its own --storage-class can't explain.
	t.Run("its partial manifest isn't counted", func(t *testing.T) {
		e := newUploadEmulator(t)
		const prefix = "create-partial-class-1957-manifests"
		src := interruptedSource(t)
		id := e.partialOnlyUpload(t, src, prefix, func(cfg *pipeline.PipelineConfig) { cfg.S3StorageClass = "GLACIER_IR" })
		h, err := e.s3.HeadObject(context.Background(), &s3.HeadObjectInput{Bucket: aws.String(e.bucket),
			Key: aws.String(manifest.UploadKey(prefix, id, manifest.PartialManifestFileNameGZ))})
		require.NoError(t, err, "the partial manifest is there")
		require.Contains(t, []types.StorageClass{"", types.StorageClassStandard}, h.StorageClass, "and in STANDARD")
		require.Equal(t, []cargoconfig.StorageClass{cargoconfig.StorageClassGlacierIR}, keysOf(e.storedByClass(t, prefix)))

		out, err := e.createUpload(t, src, "--prefix", prefix, "--resume", "--upload-id", id, "--storage-class", "GLACIER_IR")
		require.NoError(t, err, out)
		assert.NotContains(t, out, "stored objects", "no class warning")
		assert.NotContains(t, out, "lifecycle rule")
		m, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, prefix, id)
		require.NoError(t, err)
		require.Len(t, m.Files, interruptedFiles)
		assert.Equal(t, []cargoconfig.StorageClass{cargoconfig.StorageClassGlacierIR}, keysOf(e.storedByClass(t, prefix)))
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
		// wasn't checked. #2403 review round 2: and --kms-key-id "" the key,
		// which only the objects show.
		out, err = e.createUpload(t, src, "--prefix", prefix, "--resume", "--upload-id", id, "--storage-class", "GLACIER",
			"--kms-key-id", "")
		require.NoError(t, err, out)
		assert.Contains(t, out, "its storage class couldn't be checked")
		assert.Contains(t, out, "the rest is stored as --kms-key-id says")
		assert.Equal(t, []cargoconfig.StorageClass{cargoconfig.StorageClassGlacier}, keysOf(e.storedByClass(t, prefix)))
	})
}

// transitionTo moves every data object upload id stored under prefix to
// class, as a lifecycle rule does.
func (e *uploadEmulator) transitionTo(t *testing.T, prefix, id string, class types.StorageClass) {
	t.Helper()
	ctx := context.Background()
	base := manifest.UploadKey(prefix, id, "")
	moved := 0
	for _, k := range e.keys(t, prefix) {
		if rel := strings.TrimPrefix(k, base); rel == k || (!strings.HasPrefix(rel, "shard-") && !strings.HasPrefix(rel, "files/")) {
			continue
		}
		obj, err := e.s3.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(k)})
		require.NoError(t, err, k)
		body, err := io.ReadAll(obj.Body)
		_ = obj.Body.Close()
		require.NoError(t, err, k)
		_, err = e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(k),
			Body: bytes.NewReader(body), StorageClass: class})
		require.NoError(t, err, k)
		moved++
	}
	require.Positive(t, moved, "the upload stored data objects to move")
}

// TestCreateUploadResume_ALifecycleMoveIsNotAnotherClass pins #1957 review
// round 3, I1. Without the upload's local state, `create upload --resume`
// judges its class from the classes S3 lists its objects in, and a lifecycle
// rule moves objects to colder ones: CargoShip's own templates move chunks to
// GLACIER_IR at 30 days. So a STANDARD upload that stalled was refused its own
// --storage-class STANDARD once its chunks moved, and one with a chunk moved
// exited 2, blaming --auto-tier. A --storage-class from which lifecycle can
// have moved objects into the listed classes is kept now, with a warning.
func TestCreateUploadResume_ALifecycleMoveIsNotAnotherClass(t *testing.T) {
	t.Run("every stored object moved, with its --storage-class", func(t *testing.T) {
		e := newUploadEmulator(t)
		const prefix = "create-partial-lifecycle-1957"
		src := interruptedSource(t)
		id := e.partialOnlyUpload(t, src, prefix, func(*pipeline.PipelineConfig) {})
		e.transitionTo(t, prefix, id, types.StorageClassGlacierIr)
		moved := e.storedByClass(t, prefix)
		require.Equal(t, []cargoconfig.StorageClass{cargoconfig.StorageClassGlacierIR}, keysOf(moved))

		out, err := e.createUpload(t, src, "--prefix", prefix, "--resume", "--upload-id", id, "--storage-class", "STANDARD")
		require.NoError(t, err, out)
		// Round 4: all of them.
		assert.Contains(t, out, "its stored objects are all in GLACIER_IR, not --storage-class STANDARD: a lifecycle "+
			"rule may have moved them")
		m, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, prefix, id)
		require.NoError(t, err)
		require.Len(t, m.Files, interruptedFiles)
		stored := e.storedByClass(t, prefix)
		assert.Equal(t, moved[cargoconfig.StorageClassGlacierIR], stored[cargoconfig.StorageClassGlacierIR],
			"the moved objects stay as they are")
		assert.Positive(t, stored[cargoconfig.StorageClassStandard].objects, "the rest is stored in STANDARD: %v", stored)
	})

	t.Run("every stored object moved, without --storage-class", func(t *testing.T) {
		e := newUploadEmulator(t)
		const prefix = "create-partial-lifecycle-1957-noflag"
		src := interruptedSource(t)
		id := e.partialOnlyUpload(t, src, prefix, func(*pipeline.PipelineConfig) {})
		e.transitionTo(t, prefix, id, types.StorageClassGlacierIr)

		out, err := e.createUpload(t, src, "--prefix", prefix, "--resume", "--upload-id", id)
		require.NoError(t, err, out)
		assert.Contains(t, out, "its stored objects are all in GLACIER_IR, so the rest is stored in GLACIER_IR. A "+
			"lifecycle rule may have moved them there from the class the upload was started in; if so, pass "+
			"--storage-class naming that class")
		assert.Equal(t, []cargoconfig.StorageClass{cargoconfig.StorageClassGlacierIR}, keysOf(e.storedByClass(t, prefix)))
	})

	t.Run("one object moved, with its --storage-class", func(t *testing.T) {
		e := newUploadEmulator(t)
		const prefix = "create-partial-lifecycle-1957-mixed"
		src := interruptedSource(t)
		id := e.partialOnlyUpload(t, src, prefix, func(*pipeline.PipelineConfig) {})
		// Another chunk, which a lifecycle rule moved.
		_, err := e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(e.bucket),
			Key:          aws.String(manifest.UploadKey(prefix, id, "shard-1/chunk-999.tar.zst")),
			Body:         bytes.NewReader([]byte("cargoship-test a moved chunk")),
			StorageClass: types.StorageClassGlacierIr})
		require.NoError(t, err)

		out, err := e.createUpload(t, src, "--prefix", prefix, "--resume", "--upload-id", id, "--storage-class", "STANDARD")
		require.NoError(t, err, out)
		assert.Contains(t, out, "some of its stored objects are in GLACIER_IR, not --storage-class STANDARD: a lifecycle "+
			"rule may have moved them, or it was started with --auto-tier")
		m, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, prefix, id)
		require.NoError(t, err)
		require.Len(t, m.Files, interruptedFiles)
	})

	// #1957 review round 4 (F1): S3's transitions aren't a line. No rule
	// moves a ONEZONE_IA object to GLACIER_IR, so --storage-class ONEZONE_IA
	// can't explain a GLACIER_IR upload. It was kept, and the rest stored in
	// ONEZONE_IA.
	t.Run("a --storage-class no rule moves objects from into the listed class", func(t *testing.T) {
		e := newUploadEmulator(t)
		const prefix = "create-partial-lifecycle-1957-onezone"
		src := interruptedSource(t)
		id := e.partialOnlyUpload(t, src, prefix, func(cfg *pipeline.PipelineConfig) { cfg.S3StorageClass = "GLACIER_IR" })
		before := e.keys(t, prefix)
		out, err := e.createUpload(t, src, "--prefix", prefix, "--resume", "--upload-id", id, "--storage-class", "ONEZONE_IA")
		require.Error(t, err, out)
		assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
		assert.ErrorContains(t, err, "upload "+id+" was started with --storage-class GLACIER_IR, and --storage-class is ONEZONE_IA")
		assert.ElementsMatch(t, before, e.keys(t, prefix), "nothing is uploaded")
	})

	// And for objects in GLACIER_IR and ONEZONE_IA neither listed class is
	// the one lifecycle moved them from. The refusal named ONEZONE_IA, which
	// can't explain GLACIER_IR; it names the coldest class that moves to
	// both, which resumes it.
	t.Run("two classes neither moves to", func(t *testing.T) {
		e := newUploadEmulator(t)
		const prefix = "create-partial-lifecycle-1957-neither"
		src := interruptedSource(t)
		id := e.partialOnlyUpload(t, src, prefix, func(cfg *pipeline.PipelineConfig) { cfg.S3StorageClass = "GLACIER_IR" })
		_, err := e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(e.bucket),
			Key:          aws.String(manifest.UploadKey(prefix, id, "shard-1/chunk-999.tar.zst")),
			Body:         bytes.NewReader([]byte("cargoship-test a chunk lifecycle moved to ONEZONE_IA")),
			StorageClass: types.StorageClassOnezoneIa})
		require.NoError(t, err)
		before := e.keys(t, prefix)
		out, err := e.createUpload(t, src, "--prefix", prefix, "--resume", "--upload-id", id)
		require.Error(t, err, out)
		assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
		assert.ErrorContains(t, err, "stores its objects in GLACIER_IR and ONEZONE_IA")
		assert.ErrorContains(t, err, "If a lifecycle rule moved them, resume it with --storage-class INTELLIGENT_TIERING "+
			"or a warmer class, the class it was started in")
		assert.ElementsMatch(t, before, e.keys(t, prefix), "nothing is uploaded")

		out, err = e.createUpload(t, src, "--prefix", prefix, "--resume", "--upload-id", id,
			"--storage-class", "INTELLIGENT_TIERING")
		require.NoError(t, err, "run again with the --storage-class it named: %s", out)
		assert.Contains(t, out, "its stored objects are all in GLACIER_IR and ONEZONE_IA, not --storage-class INTELLIGENT_TIERING")
		m, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, prefix, id)
		require.NoError(t, err)
		require.Len(t, m.Files, interruptedFiles)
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
					t.Cleanup(func() { _ = resume.RemoveStateAsAsked(s.UploadID, io.Discard) })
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

// TestUploadResume_KeepsTheUploadsTags pins #1957 review round 3, I2: the
// --tag values follow the project. An upload started with `--project p --tag
// env=x` and resumed with `upload --resume` was recorded under p, the
// project its state records (#1896), but with the resume's own --tag values,
// none here. It is recorded with env=x now. A --tag that names others exits 2,
// as another --project does, and one that names the upload's own doesn't
// warn that --tag has no effect without --project: the project is the
// state's.
func TestUploadResume_KeepsTheUploadsTags(t *testing.T) {
	tags := map[string]string{"env": "x"}
	started := func(project string) func(*pipeline.PipelineConfig) {
		return func(cfg *pipeline.PipelineConfig) { cfg.ProjectID, cfg.Tags = project, tags }
	}
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"without --tag", nil},
		{"with its own --tag", []string{"--tag", "env=x"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			useBudgetStore(t)
			project := "keep-tags-1957-" + strings.ReplaceAll(tc.name, " ", "-")
			prefix := strings.ReplaceAll(project, "--", "")
			src := interruptedSource(t)
			id := fmt.Sprintf("20261207-%016x", time.Now().UnixNano())
			e.interruptedUploadWith(t, src, prefix, id, started(project))
			runBudgetCmd(t, "set", project, "--cost", "1000")

			out, err := e.upload(t, src, prefix, append([]string{"--resume"}, tc.args...)...)
			require.NoError(t, err, out)
			assert.NotContains(t, out, "--tag has no effect without --project", "the project is the state's")
			e.assertRecordedWhole(t, prefix, id, project)
			recorded := recordedByClass(t, project)
			require.Len(t, recorded, 1, "%v", recorded)
			for _, r := range recorded {
				assert.Equal(t, tags, r.Tags, "the upload's --tag values")
			}
		})
	}

	t.Run("another --tag", func(t *testing.T) {
		e := newUploadEmulator(t)
		const project = "keep-tags-1957-another"
		prefix := project
		src := interruptedSource(t)
		id := fmt.Sprintf("20261207-%016x", time.Now().UnixNano())
		e.interruptedUploadWith(t, src, prefix, id, started(project))
		before := e.keys(t, prefix)
		out, err := e.upload(t, src, prefix, "--resume", "--tag", "env=y")
		require.Error(t, err, out)
		assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
		assert.ErrorContains(t, err, "upload "+id+" was started with --tag env=x, and --tag is env=y; resume it without "+
			"--tag, or with --tag env=x, or use --force-restart to start a new upload")
		assert.ElementsMatch(t, before, e.keys(t, prefix), "nothing is uploaded")
	})
}

// TestCreateUploadResume_RecordsItsProjectInTheState pins #1957 review round
// 3's nit: `create upload --resume --project Q` of an upload whose state
// records no project gated and recorded the upload under Q, but saved the
// state with none: ApplyUploadSettings put the state's "" back. A resume of
// that state then took its own --project, or none. The state the resume
// saves records Q now. The resume is stopped by refusing its second chunk
// PUT under --no-cleanup, which keeps the state.
func TestCreateUploadResume_RecordsItsProjectInTheState(t *testing.T) {
	e := newUploadEmulator(t)
	useBudgetStore(t)
	const prefix, project = "create-resume-project-state-1957", "create-resume-project-state-1957"
	src := interruptedSource(t)
	id := fmt.Sprintf("20261207-%016x", time.Now().UnixNano())
	e.interruptedUploadWith(t, src, prefix, id, func(*pipeline.PipelineConfig) {})
	state, err := resume.LoadState(id)
	require.NoError(t, err)
	require.NotNil(t, state.Settings)
	require.Empty(t, state.Settings.ProjectID, "the interrupted upload records no project")
	runBudgetCmd(t, "set", project, "--cost", "1000")

	var puts atomic.Int64
	useEndpoint(t, chunkProxy(t, func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodPut || puts.Add(1) == 1 {
			return false
		}
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusForbidden)
		_, _ = fmt.Fprint(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code><Message>Access Denied</Message></Error>`)
		return true
	}))
	out, err := e.createUpload(t, src, "--prefix", prefix, "--resume", "--upload-id", id, "--project", project, "--no-cleanup")
	require.Error(t, err, out)
	require.GreaterOrEqual(t, puts.Load(), int64(2), "the resume stored a chunk, and was refused the next: %s", out)
	useEndpoint(t, substrateURL)

	state, err = resume.LoadState(id)
	require.NoError(t, err, out)
	require.NotNil(t, state.Settings)
	assert.Equal(t, project, state.Settings.ProjectID, "the state the resume saved records its --project")
}

// TestResumes_RecordAFoundCompletedUploadWithItsTags pins #1957 review round
// 3 for a resume that finds its upload completed (#1934). An upload whose
// final manifest's response was lost records nothing, and the resume that
// finds it stored records it, under the project its state records. It took
// the resume's --tag values, though: none without --project, and a --tag
// that names others, which the resume then refuses, recorded those. The
// record takes the upload's own now, as a resume that completes it does.
func TestResumes_RecordAFoundCompletedUploadWithItsTags(t *testing.T) {
	tagged := func(t *testing.T, e *uploadEmulator, src, prefix string) (string, error) {
		return e.upload(t, src, prefix, "--project", "p", "--tag", "env=x")
	}
	for _, tc := range []struct {
		name   string
		first  func(t *testing.T, e *uploadEmulator, src, prefix string) (string, error)
		resume func(t *testing.T, e *uploadEmulator, src, prefix, id string) (string, error)
		want   map[string]string
		exit   int // the resume's exit code
	}{
		{name: "upload --resume", first: tagged, want: map[string]string{"env": "x"},
			resume: func(t *testing.T, e *uploadEmulator, src, prefix, _ string) (string, error) {
				return e.upload(t, src, prefix, "--resume")
			}},
		{name: "create upload --resume", first: tagged, want: map[string]string{"env": "x"},
			resume: func(t *testing.T, e *uploadEmulator, src, prefix, id string) (string, error) {
				return e.createUpload(t, src, "--prefix", prefix, "--resume", "--upload-id", id)
			}},
		{name: "cargoship resume", first: tagged, want: map[string]string{"env": "x"},
			resume: func(t *testing.T, _ *uploadEmulator, _, _, id string) (string, error) {
				return runResumeCmd(t, id)
			}},
		{name: "upload --resume with another --tag", exit: ExitUsage,
			first: func(t *testing.T, e *uploadEmulator, src, prefix string) (string, error) {
				return e.upload(t, src, prefix, "--project", "p")
			},
			resume: func(t *testing.T, e *uploadEmulator, src, prefix, _ string) (string, error) {
				return e.upload(t, src, prefix, "--resume", "--project", "p", "--tag", "env=y")
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			useBudgetStore(t)
			runBudgetCmd(t, "set", "p", "--volume", "1")
			src := writeSourceTree(t, lostCostFiles)
			prefix := fmt.Sprintf("lost-cost-tags-1957-%d", time.Now().UnixNano())
			id := e.loseUploadsManifestResponse(t, src, prefix, tc.first)

			out, err := tc.resume(t, e, src, prefix, id)
			if tc.exit != 0 {
				require.Error(t, err, out)
				assert.Equal(t, tc.exit, ExitCode(err), "%v", err)
				assert.ErrorContains(t, err, "was started with no --tag, and --tag is env=y")
			} else {
				require.NoError(t, err, out)
				require.Contains(t, out, "already completed", "the resume must have found the upload stored")
			}
			e.assertRecordedOnce(t, prefix, id, "p", cargoconfig.StorageClassStandard, lostCostBytes(lostCostFiles))
			recorded := recordedByClass(t, "p")
			require.Len(t, recorded, 1, "%v", recorded)
			for _, r := range recorded {
				assert.Equal(t, tc.want, r.Tags, "the --tag values the upload was started with")
			}
		})
	}
}

// TestCreateUploadResume_TagsFollowTheProjectItKeeps pins #1957 review round
// 4, Low 5. A state that records no project takes the resume's --project,
// and its tags are the run's, as resumeTags keeps them: create upload takes
// no --tag, so none. ApplyUploadSettings put the state's tags back, so an
// upload started with --tag and no --project was recorded under Q with them.
func TestCreateUploadResume_TagsFollowTheProjectItKeeps(t *testing.T) {
	e := newUploadEmulator(t)
	useBudgetStore(t)
	const prefix, project = "create-resume-tags-1957-r4", "create-resume-tags-1957-r4"
	src := interruptedSource(t)
	id := fmt.Sprintf("20261207-%016x", time.Now().UnixNano())
	e.interruptedUploadWith(t, src, prefix, id, func(cfg *pipeline.PipelineConfig) {
		cfg.Tags = map[string]string{"env": "x"} // --tag with no --project, which labelled nothing
	})
	state, err := resume.LoadState(id)
	require.NoError(t, err)
	require.NotNil(t, state.Settings)
	require.Empty(t, state.Settings.ProjectID)
	require.Equal(t, map[string]string{"env": "x"}, state.Settings.Tags, "the state records the tags")
	runBudgetCmd(t, "set", project, "--cost", "1000")

	out, err := e.createUpload(t, src, "--prefix", prefix, "--resume", "--upload-id", id, "--project", project)
	require.NoError(t, err, out)
	recorded := recordedByClass(t, project)
	require.Len(t, recorded, 1, "%v", recorded)
	for _, r := range recorded {
		assert.Empty(t, r.Tags, "the run's tags, which create upload takes none of")
	}
}

// TestUploadResume_ACompletedFindWarnsOfTagsWithoutProject pins #1957 review
// round 4's nit: an `upload --resume --tag` with no project that finds its
// upload completed returned before #1044's warning that --tag has no effect
// without --project, though it records the upload (#1934).
func TestUploadResume_ACompletedFindWarnsOfTagsWithoutProject(t *testing.T) {
	for _, marked := range []bool{false, true} {
		t.Run(fmt.Sprintf("marked completed %v", marked), func(t *testing.T) {
			e := newUploadEmulator(t)
			useBudgetStore(t)
			src := writeSourceTree(t, lostCostFiles)
			prefix := fmt.Sprintf("lost-cost-tagwarn-1957-%d", time.Now().UnixNano())
			id := e.loseUploadsManifestResponse(t, src, prefix,
				func(t *testing.T, e *uploadEmulator, src, prefix string) (string, error) {
					return e.upload(t, src, prefix)
				})
			if marked {
				require.NoError(t, resume.MarkCompleted(id))
			}
			out, err := e.upload(t, src, prefix, "--resume", "--tag", "env=x")
			require.NoError(t, err, out)
			require.Contains(t, out, "already completed", "the resume must have found the upload stored")
			assert.Contains(t, out, "--tag has no effect without --project")
		})
	}

	// The record is the state's project's, so a --tag that names its tags
	// labels it, with no --project. #1957 nit (MW1): on both returns; the
	// marked one was judged by --project alone unseen.
	for _, marked := range []bool{false, true} {
		t.Run(fmt.Sprintf("a state that records a project, marked completed %v", marked), func(t *testing.T) {
			e := newUploadEmulator(t)
			useBudgetStore(t)
			src := writeSourceTree(t, lostCostFiles)
			prefix := fmt.Sprintf("lost-cost-tagwarn-1957-p-%d", time.Now().UnixNano())
			id := e.loseUploadsManifestResponse(t, src, prefix,
				func(t *testing.T, e *uploadEmulator, src, prefix string) (string, error) {
					return e.upload(t, src, prefix, "--project", "p", "--tag", "env=x")
				})
			if marked {
				require.NoError(t, resume.MarkCompleted(id))
			}
			out, err := e.upload(t, src, prefix, "--resume", "--tag", "env=x")
			require.NoError(t, err, out)
			require.Contains(t, out, "already completed", "the resume must have found the upload stored")
			assert.NotContains(t, out, "--tag has no effect without --project")
		})
	}

	// And a state that records none is recorded under the resume's
	// --project, which its --tag labels. #1957 nit (MW2): a recordedProject
	// that ignored --project went unseen.
	for _, marked := range []bool{false, true} {
		t.Run(fmt.Sprintf("--project, marked completed %v", marked), func(t *testing.T) {
			e := newUploadEmulator(t)
			useBudgetStore(t)
			src := writeSourceTree(t, lostCostFiles)
			prefix := fmt.Sprintf("lost-cost-tagwarn-1957-q-%d", time.Now().UnixNano())
			id := e.loseUploadsManifestResponse(t, src, prefix,
				func(t *testing.T, e *uploadEmulator, src, prefix string) (string, error) {
					return e.upload(t, src, prefix)
				})
			if marked {
				require.NoError(t, resume.MarkCompleted(id))
			}
			out, err := e.upload(t, src, prefix, "--resume", "--project", "q", "--tag", "env=x")
			require.NoError(t, err, out)
			require.Contains(t, out, "already completed", "the resume must have found the upload stored")
			assert.NotContains(t, out, "--tag has no effect without --project")
		})
	}
}
