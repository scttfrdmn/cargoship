//go:build integration && unix

package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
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

// plantAtKey3154 has the emulator, through a proxy, store body at key just
// before the first write of key, the final manifest's, reaches it, once
// before, when it isn't nil, has run, and reports whether it did.
func plantAtKey3154(t *testing.T, e *uploadEmulator, key string, before func(),
	body func(sent []byte) []byte) *atomic.Bool {
	t.Helper()
	var planted atomic.Bool
	useEndpoint(t, requestProxy(t, func(r *http.Request) bool {
		return r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/"+key)
	}, func(w http.ResponseWriter, r *http.Request, forward http.Handler) {
		sent, err := io.ReadAll(r.Body)
		_ = r.Body.Close()
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(sent))
		if planted.CompareAndSwap(false, true) {
			if before != nil {
				before()
			}
			in := &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key),
				Body: bytes.NewReader(body(sent)), ContentType: aws.String(r.Header.Get("Content-Type"))}
			if enc := r.Header.Get("Content-Encoding"); enc != "" {
				in.ContentEncoding = aws.String(enc)
			}
			_, perr := e.s3.PutObject(context.Background(), in)
			assert.NoError(t, perr)
		}
		forward.ServeHTTP(w, r)
	}))
	return &planted
}

// TestResume_AFinalManifestStoredWhileItRanKeepsTheTrustFlags pins the
// #3154 review, round 3, finding 1. The error of a final manifest stored at
// the upload's key while a resume ran names `cargoship verify --deep` and
// `cargoship resume`, and was returned before resumeFailure added the trust
// flags the resume was given, so both were named bare. A verify without
// them refuses a chain the resume was told to trust, which reads as "the
// files won't restore". Both commands repeat them now. The sync stopped here
// builds on a version sealed under another KMS key (keyMovedSync), so its
// resume is given --trust-manifest-key, and --trust-plaintext-manifest too.
func TestResume_AFinalManifestStoredWhileItRanKeepsTheTrustFlags(t *testing.T) {
	e := newUploadEmulator(t) // KMS: skips without the emulator
	prefix := fmt.Sprintf("stored-trust-3154-%d", time.Now().UnixNano())
	k1, r := keyMovedSync(t, e, prefix)

	key := manifest.UploadKey(prefix, r.id, manifest.EncryptedManifestFileNameGZ)
	planted := plantAtKey3154(t, e, key, nil, func([]byte) []byte {
		return []byte("cargoship-test 3154: a final manifest another writer stored")
	})
	out, err := runResumeCmd(t, r.id, "--trust-manifest-key", k1, "--trust-plaintext-manifest")
	require.Error(t, err, out)
	t.Log(err)
	require.True(t, planted.Load(), "the resume wrote its final manifest")
	var stored *pipeline.ManifestStoredWhileResumingError
	require.True(t, errors.As(err, &stored), "%v\n%s", err, out)
	flags := " --trust-plaintext-manifest --trust-manifest-key " + shellArg(k1)
	assert.ErrorContains(t, err, "Check it with `cargoship verify --deep s3://"+e.bucket+"/"+prefix+"/uploads/"+r.id+
		flags+"`: if that passes, `cargoship resume "+r.id+flags+"` records the upload as complete")
	assert.Equal(t, 1, ExitCode(err), "%v", err)
}

// TestCreateUploadResume_AFinalManifestStoredWhileItRanWithNoLocalState
// pins the #3154 review, round 3, finding 2. `create upload --resume` on a
// host with no local state resumes from the partial manifest. When every
// file was stored, it sends no PUT of data, only the final manifest's, and
// when a final manifest is stored at the key just before that, its error
// names `cargoship resume <id>` once verify passes. Only a run that found
// nothing at the key saved the local state, so that command said "failed to
// load upload state". The run saves it, and deletes nothing, so the
// command it names records the upload as complete.
func TestCreateUploadResume_AFinalManifestStoredWhileItRanWithNoLocalState(t *testing.T) {
	e := newUploadEmulator(t)
	src := interruptedSource(t)
	prefix := fmt.Sprintf("stored-no-state-3154-%d", time.Now().UnixNano())
	id := fmt.Sprintf("20261231-%016x", time.Now().UnixNano())
	e.interruptedUploadWith(t, src, prefix, id, func(*pipeline.PipelineConfig) {})
	key := manifest.UploadKey(prefix, id, manifest.ManifestFileNameGZ)
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + id

	// A resume stores every file, and S3 refuses its final manifest's write,
	// so its partial manifest records them all. The write is kept, to store
	// later, as S3 stores a write it got late.
	var earlier []byte
	useEndpoint(t, requestProxy(t, func(r *http.Request) bool {
		return r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/"+key)
	}, func(w http.ResponseWriter, r *http.Request, _ http.Handler) {
		earlier, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, "<Error><Code>AccessDenied</Code><Message>cargoship-test 3154</Message></Error>")
	}))
	out, err := runResumeCmd(t, id)
	require.Error(t, err, out)
	require.NotContains(t, e.keys(t, prefix), key, "no final manifest is stored")
	require.NotEmpty(t, earlier)

	// Another host, with no local state. The earlier write lands just
	// before this run's. This run's savers save the state it starts once it
	// skips a stored chunk, which races the final write (haltSavers, #1827):
	// what they saved is removed just before that write, as when they lost.
	require.NoError(t, resume.DeleteState(id))
	planted := plantAtKey3154(t, e, key, func() { assert.NoError(t, resume.DeleteState(id)) },
		func([]byte) []byte { return earlier })
	out, err = e.createUpload(t, src, "--prefix", prefix, "--resume", "--upload-id", id)
	require.Error(t, err, out)
	t.Log(err)
	require.True(t, planted.Load(), "the resume wrote its final manifest")
	var stored *pipeline.ManifestStoredWhileResumingError
	require.True(t, errors.As(err, &stored), "%v\n%s", err, out)
	assert.ErrorContains(t, err, "This run sent no PUT of a data object.")
	assert.ErrorContains(t, err, "Check it with `cargoship verify --deep "+url+"`: if that passes, `cargoship "+
		"resume "+id+"` records the upload as complete")
	assert.True(t, resume.StateExists(id), "the run saves the local state the command it names reads")

	// The way the error names: verify, then resume, which records the
	// upload as complete.
	useEndpoint(t, substrateURL)
	out, err = runOut(t, NewVerifyCmd(), url, "--deep", "--region", testRegion)
	require.NoError(t, err, out)
	out, err = runResumeCmd(t, id)
	require.NoError(t, err, "the resume the error names records the upload as complete: %s", out)
	assert.Contains(t, out, "already completed")
	assert.Equal(t, 0, ExitCode(err))
}
