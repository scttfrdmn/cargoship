//go:build integration

package pipeline

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"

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
func TestManifestWriteFailed_KeepsTheResumeStateWhenNothingIsStored(t *testing.T) {
	f := newModeFixture(t)
	lost := errors.New("read tcp: connection reset by peer")
	other := []byte("cargoship-test #1899 another upload's manifest")
	for _, tc := range []struct {
		name     string
		writeErr error
		taken    bool // the write found another upload's manifest at the key
		plant    bool // another upload's manifest is at the key, for the read-back
		cleanup  bool
		kept     bool
		says     string // the line it prints, or "" for none
	}{
		{name: "refused, 403", writeErr: responseError(http.StatusForbidden, "AccessDenied"), kept: true,
			says: "every file was stored, but the final manifest was not written; resuming the upload writes it"},
		{name: "not stored, read back", writeErr: lost, kept: true,
			says: "every file was stored, but the final manifest was not written; resuming the upload writes it"},
		{name: "refused, cleanup on", writeErr: responseError(http.StatusForbidden, "AccessDenied"), cleanup: true,
			says: "every file was stored, but the final manifest was not written, so the next run uploads every file again"},
		{name: "another upload's, compared by the write", taken: true,
			writeErr: fmt.Errorf("%w: s3://b/k: %w", manifest.ErrManifestExists, responseError(http.StatusPreconditionFailed, "PreconditionFailed"))},
		{name: "another upload's, read back", writeErr: lost, plant: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := saverPipeline(t, f, http.DefaultTransport)
			p.config.CleanupOnFailure = tc.cleanup
			p.haltSavers()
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
				stdout = stdoutOf(t, func() { p.manifestWriteFailed(context.Background(), result, &sent, tc.writeErr) })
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

			_, err := resume.LoadState(p.config.UploadID)
			_, herr := f.plain.HeadObject(f.ctx, &s3.HeadObjectInput{Bucket: aws.String(f.bucket), Key: aws.String(p.partialManifestKeys()[0])})
			if !tc.kept {
				assert.ErrorIs(t, err, resume.ErrStateNotFound, "no local state is kept")
				assert.True(t, manifest.IsNotFound(herr), "no partial manifest is kept: %v", herr)
				return
			}
			assert.NoError(t, err, "the run keeps the local state `cargoship resume` reads")
			assert.NoError(t, herr, "and the partial manifest it resumes from")
		})
	}
}
