//go:build integration

package cmd

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"regexp"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// manifestContentsRE matches a listing entry of a manifest, final or partial.
var manifestContentsRE = regexp.MustCompile(`(?s)<Contents>\s*<Key>[^<]*/manifest[^/<]*</Key>.*?</Contents>`)

// staleManifests points the CLI at a proxy in front of the emulator whose
// listings date every manifest 2026-01-01, as if the partial manifest had
// been saved long ago, and leave every other object's date as it is.
func staleManifests(t *testing.T) {
	t.Helper()
	target, err := url.Parse(substrateURL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.ModifyResponse = func(resp *http.Response) error {
		if !resp.Request.URL.Query().Has("list-type") {
			return nil
		}
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			return err
		}
		_ = resp.Body.Close()
		body = manifestContentsRE.ReplaceAllFunc(body, func(c []byte) []byte {
			return lastModifiedRE.ReplaceAll(c, []byte("<LastModified>2026-01-01T00:00:00.000Z</LastModified>"))
		})
		resp.Body = io.NopCloser(bytes.NewReader(body))
		resp.ContentLength = int64(len(body))
		resp.Header.Set("Content-Length", strconv.Itoa(len(body)))
		return nil
	}
	srv := httptest.NewServer(proxy)
	t.Cleanup(srv.Close)
	t.Setenv("AWS_ENDPOINT_URL", srv.URL)
}

// TestDelete_RefusesAnInterruptedUploadStillStoringChunks: a running upload
// whose partial manifest saves keep failing (#1160) has an old partial
// manifest, so it looked interrupted once that was interruptedQuietPeriod
// old, and delete removed the chunks it was still storing (#1621 item 5).
// The chunks it stores show it is running, so delete refuses.
func TestDelete_RefusesAnInterruptedUploadStillStoringChunks(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "storing1621"
	m, _ := e.uploadChunked(t, prefix)
	url := e.interruptUpload(t, prefix, m.UploadID) // stores a chunk after the last save
	staleManifests(t)
	before := e.keys(t, prefix)

	out, err := runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--yes")
	require.Error(t, err, out)
	assert.Contains(t, err.Error(), "may still be running")
	assert.Contains(t, err.Error(), "an object under it was written")
	assert.Equal(t, before, e.keys(t, prefix), "nothing may be deleted")

	out, err = runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--dry-run")
	require.Error(t, err, "a dry run of a refused delete exits non-zero (#1464)")
	assert.Contains(t, out, "may still be running")
}
