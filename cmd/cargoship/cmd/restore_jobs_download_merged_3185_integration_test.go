//go:build integration

package cmd

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/restore"
)

// mergedProxy3185 sits in front of the emulator. It denies each listing
// under deny, as S3 denies one to a caller without s3:ListBucket there, so
// the fixture's merged data.bin is refused (#2689). It runs onHead once, at
// the first HEAD of an object, and answers every request for an object
// whose key ends in missing with 404, as S3 does for one that is gone.
type mergedProxy3185 struct {
	once    sync.Once
	onHead  func()
	missing string
}

func newMergedProxy3185(t *testing.T, deny string, p *mergedProxy3185) {
	t.Helper()
	target, err := url.Parse(substrateURL)
	require.NoError(t, err)
	rp := httputil.NewSingleHostReverseProxy(target)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		switch {
		case r.Method == http.MethodGet && q.Get("list-type") == "2" && strings.HasPrefix(q.Get("prefix"), deny):
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code>` +
				`<Message>Access Denied</Message></Error>`))
			return
		case p.missing != "" && strings.HasSuffix(r.URL.Path, p.missing):
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusNotFound)
			if r.Method != http.MethodHead {
				_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>NoSuchKey</Code>` +
					`<Message>The specified key does not exist.</Message></Error>`))
			}
			return
		case r.Method == http.MethodHead && p.onHead != nil:
			p.once.Do(p.onHead)
		}
		rp.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	useEndpoint(t, srv.URL)
}

// TestRestoreJobsDownload_DecidesReadyByTheWritesMergedRefusals_3185 pins
// round 8 of #3185: whether a download's job stays ready, after files a
// prune before v0.52.0 merged into the version are refused (#2689 review
// round 12, 2), comes from the write's own result, as its ready text's
// count does since round 7. Round 7 took the merged files the decision
// accepts from those the download expected to write. So data.bin, kept
// by --skip-existing when the download judged its reads and deleted while
// its HEADs ran, which the write refuses as merged, had a refusal the
// decision didn't accept: the job was saved failed, and its retrieval was
// to be paid for again. main kept it ready. A real failure beside it still
// fails the job.
func TestRestoreJobsDownload_DecidesReadyByTheWritesMergedRefusals_3185(t *testing.T) {
	for _, tc := range []struct {
		name     string
		keptGone bool   // data.bin is there, kept by --skip-existing, and deleted at the first HEAD
		missing  string // a file whose object is gone, a failure no retry mends
		ready    bool
	}{
		{name: "kept, then gone, and refused as merged", keptGone: true, ready: true},
		{name: "and a file whose object is gone", keptGone: true, missing: "more.txt"},
		{name: "only the merged file refused", ready: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("XDG_DATA_HOME", t.TempDir())
			e := newUploadEmulator(t)
			prefix, ids := e.replayCleanedCompacted2689(t)
			raw, err := os.ReadFile(filepath.Join(cleanedCompacted2689, "fixture.json"))
			require.NoError(t, err)
			var fx struct {
				Files []struct {
					ManifestPath string `json:"manifest_path"`
				} `json:"files"`
			}
			require.NoError(t, json.Unmarshal(raw, &fx))
			var paths []string
			for _, f := range fx.Files {
				paths = append(paths, f.ManifestPath)
			}
			require.Len(t, paths, 3)
			dest := t.TempDir()
			gone := filepath.Join(dest, "data.bin")
			p := &mergedProxy3185{missing: tc.missing}
			if tc.keptGone {
				require.NoError(t, os.WriteFile(gone, []byte("cargoship-test 3185"), 0o600))
				p.onHead = func() { _ = os.Remove(gone) }
			}
			newMergedProxy3185(t, "archives/dataset/uploads/", p)
			store, err := restore.NewDefaultStore()
			require.NoError(t, err)
			job := &restore.Job{ID: "f8e7d6c5b4a39281", Status: restore.JobStatusReady,
				S3URL: "s3://" + e.bucket + "/" + prefix + "/uploads/" + ids[2], OutputDir: dest, Prefix: prefix,
				UploadID: ids[2], Region: testRegion, Bucket: e.bucket, Tier: "Standard", RestoreDays: 1,
				Selection: restore.SelectionCriteria{FilePaths: paths}, SkipExisting: tc.keptGone, CreatedAt: time.Now()}
			require.NoError(t, store.Save(job))

			out, err := runOut(t, newRestoreJobsDownloadCmd(), job.ID)
			require.Error(t, err, out)
			assert.ErrorContains(t, err, "data.bin: can't read the files of upload "+ids[0], "data.bin is refused as merged")
			if tc.keptGone {
				assert.NoFileExists(t, gone, "data.bin was gone by the write")
			}
			_, job = onlyJob(t)
			if !tc.ready {
				assert.Equal(t, restore.JobStatusFailed, job.Status, "a failure no retry mends fails the job: %v", err)
				assert.NotContains(t, err.Error(), "so the job stays ready")
				return
			}
			assert.Equal(t, restore.JobStatusReady, job.Status, "the job stays ready for data.bin: %s\n%v", job.Error, err)
			assert.ErrorContains(t, err, "1 file(s) a prune before v0.52.0 merged into the version were refused, each for "+
				"the reason given, and only they failed, so the job stays ready", "counting what the write refused")
		})
	}
}
