//go:build integration && unix

package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// heldManifestWrite holds the PUT of an upload's final manifest under a
// prefix until the client gives up on it, as a signal's cancel has it do,
// unanswered. held receives once the write is held. With lands, the write
// is stored once land is closed, as S3 can store a write it got and didn't
// answer, and landed is closed once it is, with status S3's answer.
type heldManifestWrite struct {
	held   chan struct{}
	land   chan struct{}
	landed chan struct{}
	status int
}

// holdFinalManifestWrite is a proxy in front of the emulator that holds the
// write of the final manifest of an upload under prefix (heldManifestWrite).
func holdFinalManifestWrite(t *testing.T, prefix string, lands bool) (string, *heldManifestWrite) {
	t.Helper()
	h := &heldManifestWrite{held: make(chan struct{}, 1), land: make(chan struct{}), landed: make(chan struct{})}
	quit := make(chan struct{}) // the test is done: nothing more to hold
	endpoint := requestProxy(t, func(r *http.Request) bool {
		return r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/"+prefix+"/uploads/") &&
			strings.HasSuffix(r.URL.Path, "/"+manifest.ManifestFileNameGZ)
	}, func(w http.ResponseWriter, r *http.Request, forward http.Handler) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			return
		}
		select {
		case h.held <- struct{}{}:
		default:
		}
		select {
		case <-r.Context().Done(): // the signal's cancel gave up on it
		case <-time.After(60 * time.Second): // nothing did: say so, and store nothing
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		case <-quit:
			return
		}
		if !lands {
			return
		}
		select {
		case <-h.land:
		case <-quit:
			return
		}
		late := r.Clone(context.Background())
		late.Body = io.NopCloser(bytes.NewReader(body))
		rec := httptest.NewRecorder()
		forward.ServeHTTP(rec, late)
		h.status = rec.Code
		close(h.landed)
	})
	// After the proxy's cleanup is registered, so it runs first.
	t.Cleanup(func() { close(quit) })
	return endpoint, h
}

// TestMigrate_ASignalAsTheFinalManifestIsWritten pins #3160: a SIGINT that
// stopped migrate's write of its upload's final manifest, which S3 may still
// store, said to `cargoship delete` the upload, and without --keep-temp
// removed the extracted files and the resume state, so it couldn't be
// resumed. A delete before the write landed removed what the manifest then
// names. The files and the state are kept now, KeepTemp or not, and the way
// on is `cargoship resume`, which deletes nothing, and finishes the upload
// whether the write lands or not.
func TestMigrate_ASignalAsTheFinalManifestIsWritten(t *testing.T) {
	for i, tc := range []struct {
		name  string
		lands bool
	}{
		{name: "the write lands after the run", lands: true},
		{name: "the write never lands"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			key, prefix := "legacy/archive-3160.tar.gz", fmt.Sprintf("migrate-signal-manifest-3160-%d", i)
			files := map[string]string{}
			for n := 0; n < 20; n++ {
				files[fmt.Sprintf("f%02d.txt", n)] = fmt.Sprintf("cargoship-test 3160 %02d\n", n)
			}
			putLegacyArchive(t, e, key, files)
			tempDir := t.TempDir()
			endpoint, h := holdFinalManifestWrite(t, prefix, tc.lands)
			useEndpoint(t, endpoint)

			out, err := interruptRunWhenHeld(t, h.held, func() {}, func() (string, error) {
				r := e.migrateCmd(key, prefix, tempDir)
				return r.out, r.err
			})
			require.Error(t, err, out)
			t.Logf("error: %v", err)
			var stopped *InterruptedError
			require.True(t, errors.As(err, &stopped), "%v", err)
			id := stopped.UploadID
			require.NotEmpty(t, id, "the signal stopped the upload")
			t.Cleanup(func() { _ = resume.RemoveStateAsAsked(id, io.Discard) })
			assert.Equal(t, ExitInterrupted, ExitCode(err), "%v", err)

			assert.ErrorContains(t, err, "as it wrote the final manifest of upload "+id+", which S3 may yet store")
			assert.NotContains(t, err.Error(), "`cargoship delete`", "a delete removes what the manifest may yet name")
			assert.ErrorContains(t, err, "Don't delete the upload")
			assert.ErrorContains(t, err, "Run `cargoship resume "+id+"`")
			assert.ErrorContains(t, err, "the original archive is kept")
			dirs := extractionDirs(t, tempDir)
			require.Len(t, dirs, 1, "the extracted files are kept, without --keep-temp, for the resume")
			assert.ErrorContains(t, err, "Then remove "+dirs[0])
			assert.True(t, resume.StateExists(id), "the resume state is kept: %v", err)

			if tc.lands {
				close(h.land)
				select {
				case <-h.landed:
				case <-time.After(60 * time.Second):
					t.Fatal("the held write never landed")
				}
				require.Equal(t, http.StatusOK, h.status, "the held write is stored late")
			}

			// The way on the error says.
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
