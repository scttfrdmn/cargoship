//go:build integration && unix

package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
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
			assert.NotContains(t, strings.ReplaceAll(err.Error(), "fix that and run it again", ""), "again",
				"no advice to run the resume again")
			assert.Contains(t, err.Error(), "Check it with `cargoship verify --deep s3://"+e.bucket+"/"+prefix+
				"/uploads/"+id+"`. If that passes, `cargoship resume "+id+"` records the upload as complete.")
			// Rounds 4 to 6: if it fails, past a refused read or a missing
			// flag, a new upload, and the state is removed only once that
			// verifies: a failed verify doesn't prove the upload bad.
			assert.Contains(t, err.Error(), "If it fails, and names a read that was refused (AccessDenied, a KMS denial, "+
				"throttling) or a missing flag, fix that and run it again. If it still fails, or fails any other way, "+
				"the upload isn't proved: store the source as a new upload with `cargoship upload "+shellArg(src)+" "+
				shellArg("s3://"+e.bucket+"/"+prefix)+" --force-restart`. Once that upload verifies, `cargoship resume "+
				"clean "+id+"` removes this one's local state: ")
			assert.NotContains(t, err.Error(), "corrupt", "a failed verify isn't sorted by what it reports")
			assert.Equal(t, 1, ExitCode(err), "%v", err)
			assert.True(t, resume.StateExists(id), "the local state is kept")
			assert.Equal(t, other, string(e.object(t, key)), "the manifest stored is kept")

			// Round 7, 1: another writer's object at the key doesn't verify, and
			// the new upload the error names, run as it prints it, stores the
			// source anew beside the state. Without --force-restart it looked
			// for the state, which in a terminal asks to resume this upload,
			// and a yes said it already completed.
			restored, all := runAdvisedUpload3154(t, e, err.Error(), prefix, id)
			assert.NotContains(t, all, "Detected interrupted upload", "it doesn't look for the state")
			assert.NotContains(t, all, "Resuming upload")
			assert.NotContains(t, all, "already completed")
			out, err = runOut(t, NewVerifyCmd(), "s3://"+e.bucket+"/"+prefix+"/uploads/"+restored, "--deep", "--region",
				testRegion)
			assert.NoError(t, err, "the new upload verifies: %s", out)
			assert.True(t, resume.StateExists(id), "the state is kept until the clean the error names once it does")
		})
	}
}

// runAdvisedUpload3154 runs the `cargoship upload …` that text, the error of
// a final manifest stored while a resume of upload id ran, names, as it
// prints it, with the emulator's region and no budget. It returns the ID of
// the upload it stored under prefix, and all it printed.
func runAdvisedUpload3154(t *testing.T, e *uploadEmulator, text, prefix, id string) (string, string) {
	t.Helper()
	_, after, ok := strings.Cut(text, "`cargoship upload ")
	require.True(t, ok, "it names a new upload: %s", text)
	command, _, _ := strings.Cut(after, "`")
	all, err := allOutput3154(t, func() (string, error) {
		var out bytes.Buffer
		c := NewUploadCmd()
		c.SetArgs(append(shellWords(t, command), "--region", testRegion, "--ignore-budget"))
		c.SetOut(&out)
		c.SetErr(&out)
		c.SilenceUsage = true
		err := c.Execute()
		return out.String(), err
	})
	require.NoError(t, err, "`cargoship upload %s`: %s", command, all)
	var stored []string
	for _, key := range e.keys(t, prefix) {
		_, rest, _ := strings.Cut(key, "/uploads/")
		if up, name, _ := strings.Cut(rest, "/"); up != id && name == manifest.ManifestFileNameGZ {
			stored = append(stored, up)
		}
	}
	require.Len(t, stored, 1, "it stores one new upload: %s", all)
	return stored[0], all
}

// TestUploadResume_AFinalManifestStoredWhileItRanKeysOnTheStatesCycle pins
// the #3154 review, round 7, 2. `upload --resume` of a sync's or a
// ghostship cycle's interrupted state doesn't apply the state's settings, so
// the run's SyncCycle was "", and the error of a final manifest stored at
// the key gave an upload's advice: a ghostship cycle's named `cargoship
// resume`, which the agent needs none of, and a sync's a new upload, which
// isn't a version of the dataset. The cycle it keys on is the one the
// state records. Round 8, 1: as the run started. With no saved progress in
// S3 (#1439), the resume starts over under the upload's ID, and saves a
// new state over the cycle's, which records the run's "": round 7 read
// that one as the error was built, and gave an upload's advice again.
func TestUploadResume_AFinalManifestStoredWhileItRanKeysOnTheStatesCycle(t *testing.T) {
	for _, tc := range []struct {
		name, cycle string
		lost        bool // the partial manifest is gone from S3, so the resume starts over
	}{
		{"a sync's state", resume.CycleSync, false},
		{"a ghostship cycle's state", resume.CycleGhostship, false},
		{"a ghostship cycle's state, with no saved progress in S3", resume.CycleGhostship, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			src := interruptedSource(t)
			prefix := fmt.Sprintf("stored-cycle-3154-%d", time.Now().UnixNano())
			id := fmt.Sprintf("20261231-%016x", time.Now().UnixNano())
			e.interruptedUploadWith(t, src, prefix, id, func(c *pipeline.PipelineConfig) { c.SyncCycle = tc.cycle })
			st, err := resume.LoadState(id)
			require.NoError(t, err)
			require.Equal(t, tc.cycle, st.Settings.Cycle, "the state records its cycle")
			if tc.lost {
				_, err = e.s3.DeleteObject(context.Background(), &s3.DeleteObjectInput{Bucket: aws.String(e.bucket),
					Key: aws.String(manifest.UploadKey(prefix, id, manifest.PartialManifestFileNameGZ))})
				require.NoError(t, err)
			}
			key := manifest.UploadKey(prefix, id, manifest.ManifestFileNameGZ)
			planted := plantAtKey3154(t, e, key, nil, func([]byte) []byte {
				return []byte("cargoship-test 3154: a final manifest another writer stored")
			})

			all, err := allOutput3154(t, func() (string, error) { return e.upload(t, src, prefix, "--resume") })
			require.Error(t, err, all)
			t.Log(err)
			require.True(t, planted.Load(), "the resume wrote its final manifest")
			var stored *pipeline.ManifestStoredWhileResumingError
			require.True(t, errors.As(err, &stored), "%v\n%s", err, all)
			if tc.lost {
				require.Contains(t, all, "No saved progress for "+id+" in S3", "the resume starts over")
				over, lerr := resume.LoadState(id)
				require.NoError(t, lerr)
				require.Empty(t, over.Settings.Cycle, "and saves a new state over the cycle's, as #1439's start-over does")
			}
			assert.Equal(t, tc.cycle, stored.Cycle, "the cycle the state records")
			assert.True(t, stored.Local)
			dest := shellArg(src) + " " + shellArg("s3://"+e.bucket+"/"+prefix)
			switch tc.cycle {
			case resume.CycleSync:
				assert.ErrorContains(t, err, "If that passes, `cargoship resume "+id+"` records the upload as complete.")
				assert.ErrorContains(t, err, "the upload isn't proved: store the source as a full version with "+
					"`cargoship sync "+dest+" --force`. Once that version verifies, `cargoship resume clean "+id+
					"` removes this one's local state: ")
				assert.NotContains(t, err.Error(), "cargoship upload", "a new upload is no version of the dataset")
			case resume.CycleGhostship:
				assert.NotContains(t, err.Error(), "cargoship resume", "the agent goes on by itself")
				assert.ErrorContains(t, err, "If that passes, nothing more needs running, and the agent goes on.")
				assert.ErrorContains(t, err, "no command yet stores the dataset afresh in a way the agent follows (#3198)")
			}
			assert.Equal(t, 1, ExitCode(err), "%v", err)
			assert.True(t, resume.StateExists(id), "the local state is kept")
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

// refused3154 is how the error of a final manifest stored while a resume
// ran goes on from a failed verify (the #3154 review, round 6): a refused
// read or a missing flag to fix, then, if it still fails, a new upload.
const refused3154 = "If it fails, and names a read that was refused (AccessDenied, a KMS denial, throttling) or a " +
	"missing flag, fix that and run it again. If it still fails, or fails any other way, the upload isn't proved: "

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
				[]string{"the upload isn't proved: store the source as a full version with `cargoship sync ",
					" " + shellArg("s3://"+e.bucket+"/"+prefix) + " --force --kms-key-id ", " --encrypt-manifest" + flags +
						"`. Once that version verifies, `cargoship resume clean " + r.id + "` removes this one's local state: "},
				func() (string, error) {
					return runResumeCmd(t, r.id, "--trust-manifest-key", k1, "--trust-plaintext-manifest")
				}
		}},
		{name: "upload --resume", run: func(t *testing.T, e *uploadEmulator, prefix string) (string, string, string,
			[]string, func() (string, error)) {
			u := newInterruptedIncremental(t, e, prefix)
			prev := e.prevManifestFile(t, u.prefix, u.parent)
			return u.id, manifest.UploadKey(prefix, u.id, manifest.ManifestFileNameGZ), " --trust-plaintext-manifest",
				[]string{"the upload isn't proved: store the source as a new upload with `cargoship upload " +
					shellArg(u.src) + " " + shellArg("s3://"+e.bucket+"/"+prefix) + " --force-restart`. Once that upload " +
					"verifies, `cargoship resume clean " + u.id + "` removes this one's local state: "},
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
			assert.ErrorContains(t, err, "Check it with `cargoship verify --deep "+url+flags+"`. If that passes, "+
				"`cargoship resume "+id+flags+"` records the upload as complete.")
			for _, part := range remedy {
				assert.ErrorContains(t, err, part, "if verify still fails")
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
// pins the #3154 review, rounds 3 to 5, finding 2. `create upload --resume`
// on a host with no local state resumes from the partial manifest. When
// every file was stored, it sends no PUT of data, only the final
// manifest's, and when a final manifest is stored at the key just before
// that, its error named `cargoship resume <id>` once verify passes, which
// found no state. Round 3 saved a state for it, and round 4 removed the one
// the run's savers saved, by the upload's ID. The run deletes no state, and
// saves none but what its savers save, which race the final write
// (haltSavers, #1827). What the error names to run is by the state there as
// it is built:
//   - the savers saved it: verify, then the `cargoship resume <id>` that
//     reads it, which records the upload as complete;
//   - they lost: verify, and nothing more, with no `cargoship resume`;
//   - it can't be told, as the state directory can't be read: as with one.
func TestCreateUploadResume_AFinalManifestStoredWhileItRanWithNoLocalState(t *testing.T) {
	for _, tc := range []struct {
		name   string
		before func(t *testing.T, id string, save func())
		local  bool
	}{
		{"its savers saved the state", func(_ *testing.T, id string, save func()) {
			if !resume.StateExists(id) {
				save()
			}
		}, true},
		{"its savers lost to the final write", func(t *testing.T, id string, _ func()) {
			assert.NoError(t, resume.DeleteStateNoting(id, resume.NotesTo(io.Discard)))
		}, false},
		{"the state directory can't be read", func(t *testing.T, id string, _ func()) {
			assert.NoError(t, resume.DeleteStateNoting(id, resume.NotesTo(io.Discard)))
			dir, err := resume.GetStateDir()
			require.NoError(t, err)
			require.NoError(t, os.Chmod(dir, 0))
			t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if os.Geteuid() == 0 {
				t.Skip("needs a directory its owner can't read: not as root")
			}
			e := newUploadEmulator(t)
			src := interruptedSource(t)
			prefix := fmt.Sprintf("stored-no-state-3154-%d", time.Now().UnixNano())
			id := fmt.Sprintf("20261231-%016x", time.Now().UnixNano())
			e.interruptedUploadWith(t, src, prefix, id, func(*pipeline.PipelineConfig) {})
			key := manifest.UploadKey(prefix, id, manifest.ManifestFileNameGZ)
			url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + id
			dest := shellArg(src) + " " + shellArg("s3://"+e.bucket+"/"+prefix)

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
			// just before this run's.
			require.NoError(t, resume.DeleteStateNoting(id, resume.NotesTo(io.Discard)))
			planted := plantAtKey3154(t, e, key, func() {
				tc.before(t, id, func() {
					assert.NoError(t, resume.SaveState(&resume.UploadState{UploadID: id, Bucket: e.bucket, Prefix: prefix,
						SourceDir: src, Settings: &resume.UploadSettings{}}))
				})
			}, func([]byte) []byte { return earlier })
			all, err := allOutput3154(t, func() (string, error) {
				return e.createUpload(t, src, "--prefix", prefix, "--resume", "--upload-id", id)
			})
			dir, derr := resume.GetStateDir()
			require.NoError(t, derr)
			require.NoError(t, os.Chmod(dir, 0o700))
			require.Error(t, err, all)
			t.Log(err)
			require.True(t, planted.Load(), "the resume wrote its final manifest")
			var stored *pipeline.ManifestStoredWhileResumingError
			require.True(t, errors.As(err, &stored), "%v\n%s", err, all)
			assert.Equal(t, tc.local, stored.Local, "the state there, or one that can't be told of")
			assert.ErrorContains(t, err, "It is kept, and this run deletes nothing.")
			assert.ErrorContains(t, err, "This run sent no PUT of a data object.")
			if tc.local {
				assert.ErrorContains(t, err, "Check it with `cargoship verify --deep "+url+"`. If that passes, "+
					"`cargoship resume "+id+"` records the upload as complete. "+refused3154+"store the source as a "+
					"new upload with `cargoship upload "+dest+" --force-restart`. Once that upload verifies, "+
					"`cargoship resume clean "+id+"` removes this one's local state: ")
			} else {
				assert.ErrorContains(t, err, "This host has no local resume state of the upload.")
				assert.ErrorContains(t, err, "Check it with `cargoship verify --deep "+url+"`. If that passes, the "+
					"upload is complete as stored, and nothing more needs running. "+refused3154+"store the source as "+
					"a new upload with `cargoship upload "+dest+"`: ")
				assert.NotContains(t, all, "cargoship resume", "no resume, which would find no state")
			}
			assert.Equal(t, tc.name == "its savers saved the state", resume.StateExists(id),
				"the state is as the savers left it")

			// The way the error names: verify passes, and with a state, the
			// resume it names records the upload as complete.
			useEndpoint(t, substrateURL)
			out, err = runOut(t, NewVerifyCmd(), url, "--deep", "--region", testRegion)
			require.NoError(t, err, out)
			if resume.StateExists(id) {
				out, err = runResumeCmd(t, id)
				require.NoError(t, err, "the resume the error names records the upload as complete: %s", out)
				assert.Contains(t, out, "already completed")
			}
		})
	}
}
