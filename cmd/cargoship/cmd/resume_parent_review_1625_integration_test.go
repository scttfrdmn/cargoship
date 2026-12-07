//go:build integration

package cmd

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// parentListsFailAfterData is a proxy in front of the emulator that answers
// every LIST of the parent's uploads/<parent>/ with 503 SlowDown once the new
// upload has stored a data object: the re-list just before the manifest is
// written fails, as a throttled bucket fails it. failed counts the answers.
func parentListsFailAfterData(t *testing.T, e *uploadEmulator, u interruptedIncremental) (string, *atomic.Int32) {
	t.Helper()
	target, err := url.Parse(substrateURL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	data := firstDataWrite(u.prefix, u.root, u.parent)
	var stored atomic.Bool
	failed := &atomic.Int32{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, "/"+e.bucket), "/")
		if data(r, key, "") {
			stored.Store(true)
		}
		if r.Method == http.MethodGet && stored.Load() && strings.Contains(r.URL.Query().Get("prefix"), "uploads/"+u.parent) {
			failed.Add(1)
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>SlowDown</Code>` +
				`<Message>cargoship-test 1625: please reduce your request rate</Message></Error>`))
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv.URL, failed
}

// endpointFor1625 points the commands' S3 clients at u for the rest of the
// test.
func endpointFor1625(t *testing.T, u string) {
	t.Helper()
	t.Setenv("AWS_ENDPOINT_URL", u)
	// The commands cache their S3 client per bucket; a cached one skips u.
	cargoconfig.ClearGlobalCache()
	t.Cleanup(cargoconfig.ClearGlobalCache)
}

// TestResume_KeepsAnUploadWhoseParentCouldntBeChecked pins #1625's review:
// a parent check that couldn't run, a LIST that failed with 503 SlowDown just
// before the manifest's write, was taken as a change of the parent. The
// resume deleted everything the upload had stored, over every run, and its
// local state, so a transient error destroyed a resumable upload. Nothing is
// deleted now, and the upload resumes once the bucket answers.
func TestResume_KeepsAnUploadWhoseParentCouldntBeChecked(t *testing.T) {
	ctx := context.Background()
	e := newUploadEmulator(t)
	u := newInterruptedIncremental(t, e, "resume-parent-1625-503")
	before := e.keys(t, u.prefix+"/uploads/"+u.id)
	proxyURL, failed := parentListsFailAfterData(t, e, u)
	endpointFor1625(t, proxyURL)

	out, err := runResumeCmd(t, u.id)
	require.Positive(t, failed.Load(), "the parent was never listed again after the data: %v\n%s", err, out)
	require.Error(t, err, "a resume whose parent couldn't be checked must not record a version: %s", out)
	assert.ErrorContains(t, err, "couldn't be checked")
	assert.ErrorContains(t, err, "SlowDown")
	assert.ErrorContains(t, err, "`cargoship resume "+u.id+"`", "it names the command that tries again")
	assert.NotContains(t, versionsUnder(t, e, u.prefix), u.id, "no version is recorded")
	after := e.keys(t, u.prefix+"/uploads/"+u.id)
	assert.Subset(t, after, before, "what the earlier runs stored is kept")
	_, serr := resume.LoadState(u.id)
	require.NoError(t, serr, "the local state is kept, so the upload can be resumed")

	endpointFor1625(t, substrateURL)
	out, err = runResumeCmd(t, u.id)
	require.NoError(t, err, "once the bucket answers, the upload resumes: %s", out)
	m, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, u.prefix, u.id)
	require.NoError(t, err)
	assert.Equal(t, u.parent, m.PreviousManifestID)
}

// TestResume_ChecksTheVersionNumberAgainBeforeTheManifest pins #1625's
// review: the check that no other upload took the version number a resume
// records ran once, before the resume uploaded anything. One stored while the
// resume ran got a second version with its number, a fork. The check now runs
// again just before the manifest is written, as the parent's does.
func TestResume_ChecksTheVersionNumberAgainBeforeTheManifest(t *testing.T) {
	ctx := context.Background()
	e := newUploadEmulator(t)
	u := newInterruptedIncremental(t, e, "resume-parent-1625-taken-late")
	taken := fmt.Sprintf("20261205-%016x", time.Now().UnixNano())
	race := newParentRace(t, e, firstDataWrite(u.prefix, u.root, u.parent), func() error {
		// Another version 3 on the same parent, as a concurrent `upload
		// --incremental` would store it.
		m, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, u.prefix, u.parent)
		if err != nil {
			return err
		}
		m.UploadID, m.VersionOrdinal, m.PreviousManifestID = taken, 3, u.parent
		return m.UploadToS3(ctx, e.s3, true)
	})
	endpointFor1625(t, race.url)

	out, err := runResumeCmd(t, u.id)
	require.True(t, race.fired, "the resume never stored a data object: %v\n%s", err, out)
	require.NoError(t, race.actErr)
	require.Error(t, err, "a resume must not record a second version 3, a fork: %s", out)
	assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
	assert.ErrorContains(t, err, taken)
	assert.ErrorContains(t, err, "cargoship delete s3://"+e.bucket+"/"+u.prefix+"/uploads/"+u.id)
	assert.NotContains(t, versionsUnder(t, e, u.prefix), u.id, "no version is recorded")
	_, serr := resume.LoadState(u.id)
	assert.Error(t, serr, "it can't be resumed, so the local state is removed")
}

// TestResume_ASnapshotItCantUse pins #1625's review: a parent snapshot that
// can't be read, or that is of another version, failed every resume of the
// upload the same way, with nothing to do about it but --force-restart. It
// is now taken as no snapshot: the resume warns, and checks the version as
// it is now.
func TestResume_ASnapshotItCantUse(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name  string
		write func(t *testing.T, id string)
		want  string
	}{
		{"a corrupt file", func(t *testing.T, id string) {
			dir, err := resume.GetStateDir()
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(filepath.Join(dir, id+resume.ParentSnapshotExtension), []byte("{not json"), 0o600))
		}, "can't be read"},
		{"another version's", func(t *testing.T, id string) {
			require.NoError(t, resume.SaveParentSnapshot(id, &resume.ParentSnapshot{UploadID: "20260101-0000000000000000",
				Objects: map[string]string{"x": "y"}}))
		}, "is of upload 20260101-0000000000000000"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			u := newInterruptedIncremental(t, e, "resume-parent-1625-badsnap-"+strings.ReplaceAll(tc.name, " ", "-"))
			tc.write(t, u.id)

			out, err := runResumeCmd(t, u.id)
			require.NoError(t, err, "a snapshot the resume can't use is no snapshot: %s", out)
			assert.Contains(t, out, tc.want, "the resume says why it doesn't use the snapshot")
			assert.Contains(t, out, "a rewrite of it before this resume isn't seen; one from now until the manifest is written is")
			m, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, u.prefix, u.id)
			require.NoError(t, err)
			assert.Equal(t, u.parent, m.PreviousManifestID)
		})
	}
}

// TestResume_AVersionWhoseDatasetCantBeDetermined pins #1625's review: the
// check that no other upload took a resume's version number passed over a
// manifest whose dataset couldn't be determined (a legacy chain with a
// missing ancestor) without a word, where numbering a new version falls back
// to its own upload ID (manifest.NextVersion). It now does the same, and says
// that such a manifest could hold the number.
func TestResume_AVersionWhoseDatasetCantBeDetermined(t *testing.T) {
	ctx := context.Background()
	e := newUploadEmulator(t)
	u := newInterruptedIncremental(t, e, "resume-parent-1625-legacy")
	legacy := fmt.Sprintf("20261205-%016x", time.Now().UnixNano())
	m, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, u.prefix, u.parent)
	require.NoError(t, err)
	m.UploadID, m.VersionOrdinal, m.DatasetID, m.PreviousManifestID = legacy, 3, "", "20260101-0000000000000000"
	require.NoError(t, m.UploadToS3(ctx, e.s3, true))

	out, err := runResumeCmd(t, u.id)
	require.NoError(t, err, out)
	assert.Contains(t, out, legacy, "the resume names the manifest it couldn't place")
	assert.Contains(t, out, "dataset can't be determined")
}
