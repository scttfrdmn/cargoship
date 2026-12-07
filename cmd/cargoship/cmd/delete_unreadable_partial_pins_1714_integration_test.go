//go:build integration

package cmd

import (
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// corruptPartialUpload leaves an interrupted upload under prefix whose
// partial manifest is corrupt, with the chunks the run stored, and returns
// its ID and URL.
func (e *uploadEmulator) corruptPartialUpload(t *testing.T, prefix string) (id, u string) {
	t.Helper()
	m, _ := e.uploadChunked(t, prefix)
	u = e.interruptUpload(t, prefix, m.UploadID)
	e.putObject(t, prefix+"/uploads/"+m.UploadID+"/"+manifest.PartialManifestFileNameGZ, "cargoship-test 1714 not a manifest")
	return m.UploadID, u
}

// TestDelete_AllowUnreadableKeepsTheQuietPeriod pins #1731's review: an
// interrupted upload whose partial manifest can't be read is deleted with
// --allow-unreadable, but only once it has stopped, as one whose partial
// manifest can be read is (#1534). A corrupt partial manifest written just
// now may be a running upload's next save, so the delete, its dry run
// included, is refused.
func TestDelete_AllowUnreadableKeepsTheQuietPeriod(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "unreadable-quiet-1714"
	id, u := e.corruptPartialUpload(t, prefix)
	before := e.keysUnder(t, prefix, id)

	out, err := runOut(t, NewDeleteCmd(), u, "--region", testRegion, "--dry-run", "--allow-unreadable")
	require.Error(t, err, "a dry run of a delete that would be refused fails:\n%s", out)
	assert.Contains(t, out, "This delete would be REFUSED")
	assert.Contains(t, out, "its partial manifest was saved", "the quiet period refuses it:\n%s", out)

	out, err = runOut(t, NewDeleteCmd(), u, "--region", testRegion, "--yes", "--allow-unreadable")
	require.Error(t, err, "the delete is refused:\n%s", out)
	assert.ErrorContains(t, err, "may still be running")
	assert.Equal(t, before, e.keysUnder(t, prefix, id), "nothing is deleted")
}

// TestDelete_AnUnreadablePartialSaysWhatItDeletes pins #1731's review: what
// delete shows of an interrupted upload whose partial manifest can't be read.
// It says that what the upload holds isn't known, so every object under its
// uploads/<id>/ is deleted. It shows no file counts or sizes, no "Created"
// line for the date the manifest doesn't give, and no "Not in manifest" line,
// since no object is named by it.
func TestDelete_AnUnreadablePartialSaysWhatItDeletes(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "unreadable-display-1714"
	id, u := e.corruptPartialUpload(t, prefix)
	staleListing(t, nil) // it stopped long ago

	out, err := runOut(t, NewDeleteCmd(), u, "--region", testRegion, "--dry-run", "--allow-unreadable")
	require.NoError(t, err, out)
	assert.Contains(t, out, "its partial manifest can't be read")
	assert.Contains(t, out, "Partial manifest: can't be read, so what the upload holds isn't known: every object under "+
		"uploads/"+id+"/ is deleted")
	assert.NotContains(t, out, "Files:", "no file count from a manifest that wasn't read")
	assert.NotContains(t, out, "Created:", "no date from a manifest that wasn't read")
	assert.NotContains(t, out, "Not in manifest:", "every object is deleted, none as unnamed")
	for _, k := range e.keysUnder(t, prefix, id) {
		assert.Contains(t, out, k, "the dry run lists each object it deletes")
	}
}

// TestDelete_APartialManifestGoneWhenReadIsNotUnreadable pins #1731's
// review: a partial manifest that is listed but gone when delete reads it
// (the upload resumed and completed, or another delete ran) isn't one that
// can't be read (loadInterruptedUpload's IsNotFound case). --allow-unreadable
// doesn't delete every object under the upload then: the not-found goes on to
// the no-manifest path, which sees the manifest listed and asks for delete to
// be run again, and nothing is deleted.
func TestDelete_APartialManifestGoneWhenReadIsNotUnreadable(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "partial-gone-1714"
	m, _ := e.uploadChunked(t, prefix)
	u := e.interruptUpload(t, prefix, m.UploadID)
	before := e.keysUnder(t, prefix, m.UploadID)
	staleListing(t, nil)
	partialGoneOnRead(t, e.bucket, prefix+"/uploads/"+m.UploadID+"/")

	out, err := runOut(t, NewDeleteCmd(), u, "--region", testRegion, "--yes", "--allow-unreadable")
	require.Error(t, err, "delete took a partial manifest gone when read for an unreadable one:\n%s", out)
	t.Log(err)
	assert.ErrorContains(t, err, "run delete again")
	assert.NotContains(t, out, "every object under", "it isn't deleted as an unreadable one")
	assert.Equal(t, before, e.keysUnder(t, prefix, m.UploadID), "nothing is deleted")
}

// partialGoneOnRead points the CLI at a proxy in front of the current
// endpoint that answers a GET of a partial manifest under root, in bucket,
// with NoSuchKey, as if it were deleted after the listing that found it.
func partialGoneOnRead(t *testing.T, bucket, root string) {
	t.Helper()
	target, err := url.Parse(os.Getenv("AWS_ENDPOINT_URL"))
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := strings.TrimPrefix(r.URL.Path, "/"+bucket+"/")
		if r.Method == http.MethodGet && strings.HasPrefix(key, root) && isPartialManifestName(strings.TrimPrefix(key, root)) {
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>NoSuchKey</Code><Message>cargoship-test 1714 gone</Message></Error>`))
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("AWS_ENDPOINT_URL", srv.URL)
}
