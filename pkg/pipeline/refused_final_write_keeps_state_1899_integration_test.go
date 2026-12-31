//go:build integration

package pipeline

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestManifestWriteFailed_KeepsTheResumeStateWhenNothingIsStored pins #1899. A
// run whose every chunk was stored, and whose final manifest's write failed
// with nothing stored at its key, failed, and with cleanup off kept only its
// chunks: no partial manifest and no local state, as the savers halt before
// their first save in a one-chunk run (#1827), and keepResumeState ran only
// when a chunk or the scan failed. `cargoship resume <id>` then said "state
// file not found". It now keeps both, and says no file failed. A run whose
// upload ID another upload's manifest holds keeps nothing: the ID's partial
// manifest and local state are that upload's to keep. The savers halt first
// here, as in that race.
//
// #1917 review: a resumed run keeps them with cleanup on, as `upload --resume`
// has it, since its cleanup keeps what the partial manifest records (#1009).
// The original run's local state is the one `cargoship resume` reads, and the
// partial manifest is saved again with this run's files.
func TestManifestWriteFailed_KeepsTheResumeStateWhenNothingIsStored(t *testing.T) {
	f := newModeFixture(t)
	lost := errors.New("read tcp: connection reset by peer")
	// #3136: a write whose every attempt S3 refused, or that sent none, is
	// the one a read-back of nothing settles as not stored.
	unsent := errors.New("get credentials: the SSO session has expired (cargoship-test #1899)")
	refused := responseError(http.StatusForbidden, "AccessDenied")
	other := []byte("cargoship-test #1899 another upload's manifest")
	const resumes = "every file was stored, but the final manifest was not written; resuming the upload writes it"
	for _, tc := range []struct {
		name     string
		writeErr error
		taken    bool // the write found another upload's manifest at the key
		plant    bool // another upload's manifest is at the key, for the read-back
		cleanup  bool
		resumed  bool // the run resumes an earlier one, whose local state it reads
		kept     bool
		says     string // the line it prints, or "" for none
	}{
		{name: "refused, 403", writeErr: refused, kept: true, says: resumes},
		{name: "sent nothing, read back", writeErr: unsent, kept: true, says: resumes},
		{name: "refused, cleanup on", writeErr: refused, cleanup: true,
			says: "every file was stored, but the final manifest was not written, so the next run uploads them again"},
		{name: "refused, a resumed run with cleanup on", writeErr: refused, cleanup: true, resumed: true, kept: true, says: resumes},
		{name: "another upload's, compared by the write", taken: true,
			writeErr: fmt.Errorf("%w: s3://b/k: %w", manifest.ErrManifestExists, responseError(http.StatusPreconditionFailed, "PreconditionFailed"))},
		{name: "another upload's, read back", writeErr: lost, plant: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := saverPipeline(t, f, http.DefaultTransport)
			p.config.CleanupOnFailure = tc.cleanup
			p.haltSavers()
			var earlier time.Time // when the earlier run saved the state
			if tc.resumed {
				// The state the earlier run saved, which a resumed run
				// continues and saves (#1722). Saved an hour ago, so this
				// run's save shows: the state is on disk either way.
				require.NoError(t, p.saveLocalState())
				earlier = backdateState(t, p.config.UploadID, time.Hour)
				p.config.ResumeMode = true
			}
			final := manifest.UploadKey(p.config.S3Prefix, p.config.UploadID, manifest.ManifestFileNameGZ)
			if tc.plant {
				_, err := f.plain.PutObject(f.ctx, &s3.PutObjectInput{Bucket: aws.String(f.bucket), Key: aws.String(final),
					Body: bytes.NewReader(other)})
				require.NoError(t, err)
			}
			sent := manifest.SentObject{Bucket: f.bucket, Key: final, Body: []byte("cargoship-test #1899 this run's manifest"), Taken: tc.taken}
			result := &Result{Success: true}

			var stdout string
			stderr := captureStderr(t, func() {
				// Each attempt refused, or none sent; the lost ones find
				// another upload's manifest.
				refusedEach := tc.writeErr != lost
				stdout = stdoutOf(t, func() {
					p.manifestWriteFailed(context.Background(), result, &sent, refusedEach, tc.writeErr)
				})
			})
			assert.False(t, result.Success)
			assert.False(t, result.Interrupted, "the run failed; it wasn't interrupted")
			assert.Contains(t, stderr, "Error: the final manifest wasn't written")
			if tc.says == "" {
				assert.NotContains(t, stdout, "Upload incomplete", "it says nothing of a resume of another upload's ID")
			} else {
				assert.Contains(t, stdout, "Upload incomplete: "+tc.says)
				assert.NotContains(t, stdout, "failed files", "no file failed")
			}

			st, err := resume.LoadState(p.config.UploadID)
			_, herr := f.plain.HeadObject(f.ctx, &s3.HeadObjectInput{Bucket: aws.String(f.bucket), Key: aws.String(p.partialManifestKeys()[0])})
			if !tc.kept {
				assert.ErrorIs(t, err, resume.ErrStateNotFound, "no local state is kept")
				assert.True(t, manifest.IsNotFound(herr), "no partial manifest is kept: %v", herr)
				return
			}
			require.NoError(t, err, "the run keeps the local state `cargoship resume` reads")
			if tc.resumed {
				// #1729 review round 3: saved by this run, not only by the
				// earlier one, which the state's being there can't tell.
				assert.True(t, st.LastSave.After(earlier), "the resumed run saves the state it continues: %v, saved %v",
					st.LastSave, earlier)
			}
			require.NoError(t, herr, "and the partial manifest it resumes from")
			partial, err := manifest.DownloadPartialManifestFromS3(f.ctx, f.plain, f.bucket, p.config.S3Prefix, p.config.UploadID)
			require.NoError(t, err)
			require.Len(t, partial.Files, 1)
			assert.Equal(t, "a.txt", partial.Files[0].Path, "the partial manifest records this run's files")
		})
	}
}

// backdateState rewrites upload id's local resume state as last saved by
// ago, and returns that time. resume.SaveState stamps LastSave with the time
// of the save, so the file is written here.
func backdateState(t *testing.T, id string, by time.Duration) time.Time {
	t.Helper()
	st, err := resume.LoadState(id)
	require.NoError(t, err)
	st.LastSave = time.Now().Add(-by)
	data, err := json.MarshalIndent(st, "", "  ")
	require.NoError(t, err)
	dir, err := resume.GetStateDir()
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, id+resume.StateFileExtension), data, 0o600))
	back, err := resume.LoadState(id)
	require.NoError(t, err)
	return back.LastSave
}

// TestKeepResumeState_SavesOnACancelledContext pins the #1917 review's nit.
// waitForCompletion and manifestWriteFailed send a run whose context is
// cancelled to markInterrupted, which saves on a context the cancel didn't
// end (saveInterruptedState). A cancel that lands after their check reached
// keepResumeState, whose save of the partial manifest then failed on the
// cancelled context, so a resume had only the last periodic save.
func TestKeepResumeState_SavesOnACancelledContext(t *testing.T) {
	f := newModeFixture(t)
	p := saverPipeline(t, f, http.DefaultTransport)
	p.haltSavers()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	var stdout string
	stderr := captureStderr(t, func() { stdout = stdoutOf(t, func() { p.keepResumeState(ctx, true) }) })
	assert.NotContains(t, stdout+stderr, "failed to save the partial manifest") // #2420: a warning is on stderr
	partial, err := manifest.DownloadPartialManifestFromS3(f.ctx, f.plain, f.bucket, p.config.S3Prefix, p.config.UploadID)
	require.NoError(t, err, "the partial manifest is saved")
	require.Len(t, partial.Files, 1)
	assert.Equal(t, "a.txt", partial.Files[0].Path)
	_, err = resume.LoadState(p.config.UploadID)
	assert.NoError(t, err, "and the local state")
}

// TestKeepResumeState_SaysWhatTheNextRunUploads pins the #1917 review's nit on
// the line a failed chunk's run prints. With cleanup on, the run deletes what
// it stored and keeps no state, so the next run uploads all of this run's
// files again, not only the failed ones the line named.
func TestKeepResumeState_SaysWhatTheNextRunUploads(t *testing.T) {
	f := newModeFixture(t)
	for _, tc := range []struct {
		name    string
		cleanup bool
		says    string
	}{
		{name: "cleanup off", says: "the final manifest was not written, so the next run uploads the failed files again"},
		{name: "cleanup on", cleanup: true, says: "the final manifest was not written, so the next run uploads this run's files again"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := saverPipeline(t, f, http.DefaultTransport)
			p.config.CleanupOnFailure = tc.cleanup
			p.haltSavers()
			stdout := stdoutOf(t, func() { p.keepResumeState(context.Background(), false) })
			assert.Contains(t, stdout, "Upload incomplete: "+tc.says)
		})
	}
}
