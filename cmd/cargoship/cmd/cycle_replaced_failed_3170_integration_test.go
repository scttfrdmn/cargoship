//go:build integration

package cmd

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/fleet"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// refuseNewUploads3170 is an endpoint in front of the emulator that refuses
// every PUT, and every multipart request, of an upload under prefix but
// known's, AccessDenied, so a cycle stores nothing of its version and fails.
func refuseNewUploads3170(t *testing.T, e *uploadEmulator, prefix string, known ...string) string {
	t.Helper()
	target, err := url.Parse(substrateURL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, "/"+e.bucket), "/")
		if (r.Method == http.MethodPut || r.Method == http.MethodPost) && newUploadIn(prefix, key, known...) != "" {
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code>` +
				`<Message>cargoship-test 3170: refused</Message></Error>`))
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// TestGhostshipRun_AFailedCycleSaysWhatItReplacedInTheCache pins #3170's
// review, round 4 (the syncrun.go:1207 finding): the note of a record of the
// manifest cache a cycle's sound replacement wrote over was joined to the
// cycle's ParentWarning, which only a cycle that succeeded puts in the
// heartbeat. A cycle that replaced a damaged record, then failed at a later
// step, said it nowhere, and the next cycle found nothing to say: the
// replacement went unseen. The cycle here replaces its damaged last scan with
// its count before it writes its version (writerScan.raise), then fails, as
// S3 refuses its upload. Its heartbeat's source warning says so, once, which
// `fleet status --json` shows, and the agent logs it at WARN.
func TestGhostshipRun_AFailedCycleSaysWhatItReplacedInTheCache(t *testing.T) {
	e := newUploadEmulator(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 3170 a\n", "b.txt": "cargoship-test 3170 b\n"})
	cache := filepath.Join(t.TempDir(), "cache")
	prefix := pipeline.WriterPrefix("replaced-3170", "w1")
	cycle := func() (string, error) {
		t.Helper()
		return runGhostship(t, "run", src, "s3://"+e.bucket+"/replaced-3170", "--writer-id", "w1", "--once",
			"--ignore-budget", "--region", testRegion, "--manifest-cache-dir", cache)
	}

	out, err := cycle()
	require.NoError(t, err, out)
	vs := deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 1)
	scans, err := filepath.Glob(filepath.Join(cache, "*.lastscan"))
	require.NoError(t, err)
	require.Len(t, scans, 1, "the first cycle records its count")
	record := scans[0]
	require.NoError(t, os.WriteFile(record, []byte("{"), 0o600)) // this release's record, torn

	touchFile(t, src, "a.txt", "cargoship-test 3170 a, v2\n", time.Now().Add(-time.Hour))
	t.Setenv("AWS_ENDPOINT_URL", refuseNewUploads3170(t, e, prefix, vs[0].UploadID))
	out, err = cycle()
	require.Error(t, err, "S3 refuses the cycle's upload, so it fails:\n%s", out)
	require.Len(t, deletionTestVersions(t, e, prefix), 1, "the cycle stores no version")

	said := "replaced the manifest cache's last scan, " + record + ", which was damaged"
	st, found, err := fleet.ReadWriterStatus(context.Background(), e.s3, e.bucket, prefix)
	require.NoError(t, err)
	require.True(t, found, "the failed cycle writes a heartbeat")
	require.Len(t, st.Sources, 1)
	ss := st.Sources[0]
	assert.False(t, ss.OK, "the cycle failed")
	assert.NotEmpty(t, ss.LastError)
	assert.Equal(t, 1, strings.Count(ss.Warning, said), "the heartbeat says what the cycle replaced, once: %q", ss.Warning)
	status, _, err := runFleetStatus(t, "s3://"+e.bucket+"/replaced-3170", "--json")
	require.NoError(t, err)
	assert.Contains(t, status, jsonText3170(t, said), "and fleet status --json shows it")
	line := logLine1854(out, "manifest cache")
	require.NotEmpty(t, line, "the agent logs it:\n%s", out)
	assert.Contains(t, line, "level=WARN")
	assert.Contains(t, line, record)
}
