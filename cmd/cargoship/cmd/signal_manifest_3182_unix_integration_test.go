//go:build integration && unix

package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// landHeldWrite has the write h holds stored, late, as S3 can store a write
// it got and didn't answer.
func landHeldWrite(t *testing.T, h *heldManifestWrite) {
	t.Helper()
	close(h.land)
	select {
	case <-h.landed:
	case <-time.After(60 * time.Second):
		t.Fatal("the held write never landed")
	}
	require.Equal(t, http.StatusOK, h.status, "the held write is stored late")
}

// TestUpload_ASignalAsTheFinalManifestIsWritten pins #3182 for upload: a
// signal that stopped the PUT of the final manifest, which S3 may still
// store, was an ordinary interruption, whose advice can say to `cargoship
// delete` the upload, and a delete before the write landed removed what the
// manifest then names. The error says the manifest may yet be stored, names
// no delete, and the resume it names finishes the upload whether the write
// lands or not.
func TestUpload_ASignalAsTheFinalManifestIsWritten(t *testing.T) {
	for i, tc := range []struct {
		name  string
		lands bool
	}{
		{name: "the write lands after the run", lands: true},
		{name: "the write never lands"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			prefix := fmt.Sprintf("upload-signal-manifest-3182-%d", i)
			files := map[string]string{"a.txt": "cargoship-test a\n", "sub/b.txt": "cargoship-test b\n"}
			src := writeSourceTree(t, files)
			endpoint, h := holdFinalManifestWrite(t, prefix, tc.lands)
			useEndpoint(t, endpoint)

			out, err := interruptRunWhenHeld(t, h.held, func() {}, func() (string, error) {
				return e.upload(t, src, prefix)
			})
			require.Error(t, err, out)
			t.Logf("error: %v", err)
			var stopped *InterruptedError
			require.True(t, errors.As(err, &stopped), "%v", err)
			id := stopped.UploadID
			require.NotEmpty(t, id)
			t.Cleanup(func() { _ = resume.RemoveStateAsAsked(id, io.Discard) })
			assert.Equal(t, ExitInterrupted, ExitCode(err), "%v", err)
			assert.ErrorContains(t, err, "as it wrote its final manifest, which S3 may yet store at s3://"+e.bucket+"/"+
				prefix+"/uploads/"+id+"/")
			assert.NotContains(t, err.Error(), "`cargoship delete`", "a delete removes what the manifest may yet name")
			assert.ErrorContains(t, err, "--resume")
			assert.True(t, resume.StateExists(id), "the resume state is kept: %v", err)

			if tc.lands {
				landHeldWrite(t, h)
			}
			useEndpoint(t, substrateURL)
			out, err = runResumeCmd(t, id)
			require.NoError(t, err, out)
			if tc.lands {
				assert.Contains(t, out, "already completed")
			}
			m, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, prefix, id)
			require.NoError(t, err, "the upload is complete")
			assert.Len(t, m.Files, len(files))
		})
	}
}

// TestSync_ASignalAsTheFinalManifestIsWritten pins #3182 for `cargoship
// sync`: its advice after a signal stopped the final manifest's PUT said
// that running the sync again leaves the upload's objects "until `cargoship
// delete` removes them", though the manifest S3 may yet store names them.
func TestSync_ASignalAsTheFinalManifestIsWritten(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "sync-signal-manifest-3182"
	files := map[string]string{"a.txt": "cargoship-test a\n", "b.txt": "cargoship-test b\n"}
	src := writeSourceTree(t, files)
	endpoint, h := holdFinalManifestWrite(t, prefix, false)
	useEndpoint(t, endpoint)

	out, err := interruptRunWhenHeld(t, h.held, func() {}, func() (string, error) {
		var buf bytes.Buffer
		c := NewSyncCmd()
		c.SetArgs([]string{src, "s3://" + e.bucket + "/" + prefix, "--region", testRegion, "--quiet"})
		c.SetOut(&buf)
		c.SetErr(&buf)
		c.SilenceUsage = true
		err := c.Execute()
		return buf.String(), err
	})
	require.Error(t, err, out)
	t.Logf("error: %v", err)
	var stopped *InterruptedError
	require.True(t, errors.As(err, &stopped), "%v", err)
	id := stopped.UploadID
	t.Cleanup(func() { _ = resume.RemoveStateAsAsked(id, io.Discard) })
	assert.Equal(t, ExitInterrupted, ExitCode(err), "%v", err)
	assert.ErrorContains(t, err, "as it wrote its final manifest, which S3 may yet store at s3://"+e.bucket+"/"+
		prefix+"/uploads/"+id+"/")
	assert.NotContains(t, err.Error(), "`cargoship delete`", "a delete removes what the manifest may yet name")
	assert.ErrorContains(t, err, "`cargoship resume "+id+"`")

	useEndpoint(t, substrateURL)
	out, err = runResumeCmd(t, id)
	require.NoError(t, err, out)
	m, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, prefix, id)
	require.NoError(t, err, "the upload is complete")
	assert.Len(t, m.Files, len(files))
}

// TestRunOneSync_ASIGTERMAsTheFinalManifestIsWritten pins #3182 for a
// ghostship cycle. The agent's SIGTERM stopped the cycle's PUT of its final
// manifest, which S3 may still store, and the cycle took it for an ordinary
// interruption: its error said the next cycle backs the changes up again,
// and that the upload is listed for `cargoship delete`. A writer whose role
// can't read its manifests didn't record the version as one that may be
// stored, so when the write landed, the next cycle stored the change again,
// as a second version. The cycle now says the manifest may yet be stored,
// names no delete, and records the version: the next cycle builds on it if
// the write landed, and stores the change once if it never does.
func TestRunOneSync_ASIGTERMAsTheFinalManifestIsWritten(t *testing.T) {
	for _, tc := range []struct {
		name  string
		lands bool
	}{
		{name: "the write lands after the cycle", lands: true},
		{name: "the write never lands"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			ctx := context.Background()
			want := map[string]string{"a.txt": "cargoship-test a\n", "b.txt": "cargoship-test b\n"}
			src := writeSourceTree(t, want)
			p := fleetCycleParams(t, e, src, fleetRoleS3(e.s3, "writers/w1", nil))
			first, err := runOneSync(ctx, p)
			require.NoError(t, err)
			v1 := first.Result.UploadID
			want["a.txt"] = "cargoship-test a, changed\n"
			touchFile(t, src, "a.txt", want["a.txt"], time.Now().Add(-time.Hour))

			endpoint, h := holdFinalManifestWrite(t, p.prefix, tc.lands)
			held := p
			held.s3Client = writeOnlyOver(e, endpoint, p.prefix)
			runCtx, caught, stop := notifyContext(ctx)
			defer stop()
			written := make(chan time.Time, 1)
			go func() {
				select {
				case <-h.held:
					written <- time.Now()
					_ = syscall.Kill(syscall.Getpid(), syscall.SIGTERM)
				case <-runCtx.Done():
				}
			}()
			res, err := runOneSync(runCtx, held)
			require.Equal(t, syscall.SIGTERM, caught(), "the SIGTERM stopped the cycle")
			stop()
			require.Error(t, err)
			t.Log(err)
			require.NotNil(t, res)
			require.NotNil(t, res.Result)
			v2 := res.Result.UploadID
			require.NotEqual(t, v1, v2)
			t.Cleanup(func() { _ = resume.RemoveStateAsAsked(v2, io.Discard) })
			var stopped *cycleInterruptedError
			require.True(t, errors.As(err, &stopped), "%v", err)
			assert.ErrorIs(t, err, context.Canceled, "a --once run it stopped exits 143")
			assert.ErrorContains(t, err, "as it wrote its final manifest, which S3 may yet store at s3://"+e.bucket+"/"+
				p.prefix+"/uploads/"+v2+"/")
			assert.NotContains(t, err.Error(), "cargoship delete", "a delete removes what the manifest may yet name")
			assert.NotContains(t, err.Error(), "backs up the changes again as a new upload")
			assert.ErrorContains(t, err, "the next cycle lists s3://"+e.bucket+"/"+p.prefix+"/uploads/"+v2+"/",
				"the version is recorded for the next cycle to look for")
			// The #3177 review, round 2, 6: the state records when the cycle
			// ended, after the write began, and the agent times its 15 minutes
			// from then, as the error says, not from the last save before it.
			s, serr := resume.LoadStateSummary(v2)
			require.NoError(t, serr)
			var at time.Time
			select {
			case at = <-written:
			default:
			}
			require.False(t, at.IsZero(), "the write was held")
			assert.False(t, s.ManifestMayLandAt.Before(at), "recorded at the cycle's end (%v), not before the write "+
				"(%v)", s.ManifestMayLandAt, at)
			n := len(deletionTestVersions(t, e, p.prefix))

			if tc.lands {
				landHeldWrite(t, h)
			}
			next, err := runOneSync(ctx, p)
			require.NoError(t, err)
			t.Logf("pending note: %s; parent warning: %s", next.PendingNote, next.ParentWarning)
			if tc.lands {
				assert.True(t, next.NoChanges, "the next cycle builds on the version stored, which has the change")
				assert.Equal(t, v2, next.PrevUploadID)
				assert.Len(t, deletionTestVersions(t, e, p.prefix), n+1, "no second version of the change")
			} else {
				assert.False(t, next.NoChanges, "the change isn't stored")
				assert.Equal(t, v1, next.PrevUploadID)
				assert.Len(t, deletionTestVersions(t, e, p.prefix), n+1, "the change is stored once")
			}
			assertDatasetRestores(t, e, p.prefix, want)
		})
	}
}
