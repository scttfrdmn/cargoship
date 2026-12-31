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
			// Round 4, 2: and if it fails, a new upload, once the state the
			// run kept is removed, as a run that found it would resume the
			// upload, and say it already completed.
			assert.Contains(t, err.Error(), "if it fails, the files it names won't restore from this upload, so remove "+
				"its local resume state with `cargoship resume clean "+id+"`, and store the source as a new upload "+
				"with `cargoship upload "+shellArg(src)+" "+shellArg("s3://"+e.bucket+"/"+prefix)+"`: ")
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

// allOutput3154 runs run, a command, and returns all it printed, on
// os.Stdout, os.Stderr and the command's writers, with the error it returned
// as main prints it, as a user sees them.
func allOutput3154(t *testing.T, run func() (string, error)) (string, error) {
	t.Helper()
	var out, stdout string
	var err error
	stderr := captureStderr(t, func() { stdout = captureStdout(t, func() { out, err = run() }) })
	all := stdout + stderr + out
	if err != nil {
		all += "Error: " + err.Error() + "\n"
	}
	return all, err
}

// TestResumes_AFinalManifestStoredWhileTheyRanKeepTheTrustFlags pins the
// #3154 review, rounds 3 and 4, finding 1. The error of a final manifest
// stored at the upload's key while a resume ran names `cargoship verify
// --deep` and `cargoship resume`. A verify without the trust flags the
// resume was given refuses a chain they trust, which reads as "the files
// won't restore". Round 3: the error was returned before resumeFailure
// added them, so both were named bare. Round 4: the command added them to
// the error it returned, while the pipeline's own print of it and upload's
// list of the run's errors named them bare, on stderr first. The pipeline
// builds it with them (PipelineConfig.TrustFlags), so nothing the run
// prints names either command without them.
//
// `cargoship resume` resumes a sync that builds on a version sealed under
// another KMS key (keyMovedSync), so it is given --trust-manifest-key, and
// --trust-plaintext-manifest too, and its new version, should verify fail,
// is the sync's `--force` one, with them. `upload --resume` resumes an
// `upload --incremental` on a plaintext version, given
// --trust-plaintext-manifest.
func TestResumes_AFinalManifestStoredWhileTheyRanKeepTheTrustFlags(t *testing.T) {
	for _, tc := range []struct {
		name string
		run  func(t *testing.T, e *uploadEmulator, prefix string) (id, key, flags string, remedy []string,
			run func() (string, error))
	}{
		{name: "cargoship resume", run: func(t *testing.T, e *uploadEmulator, prefix string) (string, string, string,
			[]string, func() (string, error)) {
			k1, r := keyMovedSync(t, e, prefix)
			flags := " --trust-plaintext-manifest --trust-manifest-key " + shellArg(k1)
			return r.id, manifest.UploadKey(prefix, r.id, manifest.EncryptedManifestFileNameGZ), flags,
				[]string{"`cargoship resume clean " + r.id + "`, and store the source as a full version with `cargoship sync ",
					" " + shellArg("s3://"+e.bucket+"/"+prefix) + " --force --kms-key-id ", " --encrypt-manifest" + flags + "`: "},
				func() (string, error) {
					return runResumeCmd(t, r.id, "--trust-manifest-key", k1, "--trust-plaintext-manifest")
				}
		}},
		{name: "upload --resume", run: func(t *testing.T, e *uploadEmulator, prefix string) (string, string, string,
			[]string, func() (string, error)) {
			u := newInterruptedIncremental(t, e, prefix)
			prev := e.prevManifestFile(t, u.prefix, u.parent)
			return u.id, manifest.UploadKey(prefix, u.id, manifest.ManifestFileNameGZ), " --trust-plaintext-manifest",
				[]string{"`cargoship resume clean " + u.id + "`, and store the source as a new upload with `cargoship " +
					"upload " + shellArg(u.src) + " " + shellArg("s3://"+e.bucket+"/"+prefix) + "`: "},
				func() (string, error) {
					return e.upload(t, u.src, u.prefix, "--resume", "--incremental", "--prev-manifest", prev,
						"--trust-plaintext-manifest")
				}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t) // KMS: skips without the emulator
			prefix := fmt.Sprintf("stored-trust-3154-%d", time.Now().UnixNano())
			id, key, flags, remedy, run := tc.run(t, e, prefix)

			planted := plantAtKey3154(t, e, key, nil, func([]byte) []byte {
				return []byte("cargoship-test 3154: a final manifest another writer stored")
			})
			all, err := allOutput3154(t, run)
			require.Error(t, err, all)
			t.Log(err)
			require.True(t, planted.Load(), "the resume wrote its final manifest")
			var stored *pipeline.ManifestStoredWhileResumingError
			require.True(t, errors.As(err, &stored), "%v\n%s", err, all)
			url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + id
			assert.ErrorContains(t, err, "Check it with `cargoship verify --deep "+url+flags+"`: if that passes, "+
				"`cargoship resume "+id+flags+"` records the upload as complete")
			for _, part := range remedy {
				assert.ErrorContains(t, err, part, "if verify fails")
			}
			for _, command := range []string{"cargoship verify --deep " + url, "cargoship resume " + id} {
				n := strings.Count(all, command)
				assert.GreaterOrEqual(t, n, 2, "%s is named on stderr, and in the error returned", command)
				assert.Equal(t, n, strings.Count(all, command+flags), "%s is named with the trust flags each time:\n%s",
					command, all)
			}
			assert.Equal(t, 1, ExitCode(err), "%v", err)
		})
	}
}

// TestCreateUploadResume_AFinalManifestStoredWhileItRanWithNoLocalState
// pins the #3154 review, rounds 3 and 4, finding 2. `create upload
// --resume` on a host with no local state resumes from the partial
// manifest. When every file was stored, it sends no PUT of data, only the
// final manifest's, and when a final manifest is stored at the key just
// before that, its error named `cargoship resume <id>` once verify passes,
// which found no state. Round 3 saved the state for it, so an `upload
// --resume` then found it, and said the upload "already completed", even
// once verify failed. The run leaves the host as it found it, with no
// state: the one its savers saved, which race the final write (haltSavers,
// #1827), is removed, and one they didn't save stays unsaved. The error
// names no resume: once verify passes, nothing more needs running, and if
// it fails, a new upload.
func TestCreateUploadResume_AFinalManifestStoredWhileItRanWithNoLocalState(t *testing.T) {
	for _, tc := range []struct {
		name  string
		saved bool
	}{
		{"its savers saved the state", true},
		{"its savers lost to the final write", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			src := interruptedSource(t)
			prefix := fmt.Sprintf("stored-no-state-3154-%d", time.Now().UnixNano())
			id := fmt.Sprintf("20261231-%016x", time.Now().UnixNano())
			e.interruptedUploadWith(t, src, prefix, id, func(*pipeline.PipelineConfig) {})
			key := manifest.UploadKey(prefix, id, manifest.ManifestFileNameGZ)
			url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + id

			// A resume stores every file, and S3 refuses its final manifest's
			// write, so its partial manifest records them all. The write is
			// kept, to store later, as S3 stores a write it got late.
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

			// Another host, with no local state. The earlier write lands
			// just before this run's, by when the run's savers saved its
			// state, or didn't.
			require.NoError(t, resume.DeleteState(id))
			planted := plantAtKey3154(t, e, key, func() {
				switch {
				case !tc.saved:
					assert.NoError(t, resume.DeleteState(id))
				case !resume.StateExists(id):
					assert.NoError(t, resume.SaveState(&resume.UploadState{UploadID: id, Bucket: e.bucket, Prefix: prefix,
						SourceDir: src}))
				}
			}, func([]byte) []byte { return earlier })
			all, err := allOutput3154(t, func() (string, error) {
				return e.createUpload(t, src, "--prefix", prefix, "--resume", "--upload-id", id)
			})
			require.Error(t, err, all)
			t.Log(err)
			require.True(t, planted.Load(), "the resume wrote its final manifest")
			var stored *pipeline.ManifestStoredWhileResumingError
			require.True(t, errors.As(err, &stored), "%v\n%s", err, all)
			assert.ErrorContains(t, err, "It is kept, and this run deletes nothing in S3. This host had no local resume "+
				"state of the upload, and the run leaves none. This run sent no PUT of a data object.")
			assert.ErrorContains(t, err, "Check it with `cargoship verify --deep "+url+"`: if that passes, the upload "+
				"is complete as stored, and nothing more needs running; if it fails, the files it names won't restore "+
				"from this upload, so store the source as a new upload with `cargoship upload "+shellArg(src)+" "+
				shellArg("s3://"+e.bucket+"/"+prefix)+"`: ")
			assert.NotContains(t, all, "cargoship resume", "no resume, which would find no state")
			assert.False(t, resume.StateExists(id), "the run leaves no state on a host that had none")

			// Verify passes, and nothing more needs running. An `upload
			// --resume` finds nothing to resume, so it doesn't say the upload
			// completed: it starts a new one.
			useEndpoint(t, substrateURL)
			out, err = runOut(t, NewVerifyCmd(), url, "--deep", "--region", testRegion)
			require.NoError(t, err, out)
			out, err = e.upload(t, src, prefix, "--resume")
			require.NoError(t, err, out)
			assert.NotContains(t, out, "already completed")
			assert.Contains(t, out, "--resume: no interrupted upload of")
		})
	}
}
