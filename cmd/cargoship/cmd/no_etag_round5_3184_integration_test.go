//go:build integration

package cmd

import (
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// etagStrippingProxy3184 fronts the emulator for the commands a test runs
// as a store that gives no ETag in its answer to each request strip is true
// of.
func etagStrippingProxy3184(t *testing.T, strip func(*http.Request) bool) {
	t.Helper()
	target, err := url.Parse(substrateURL)
	require.NoError(t, err)
	rp := httputil.NewSingleHostReverseProxy(target)
	rp.ModifyResponse = func(resp *http.Response) error {
		if strip(resp.Request) {
			resp.Header.Del("ETag")
		}
		return nil
	}
	srv := httptest.NewServer(rp)
	t.Cleanup(srv.Close)
	t.Setenv("AWS_ENDPOINT_URL", srv.URL)
}

// TestPrune_ADryRunOfACompactionOnAStoreThatGivesNoETagExitsAsTheRunDoes
// pins the #3184 review, round 5. A prune compacts a version a release
// before v0.44.0 stored at "<prefix>//uploads/" at the normalized key, and
// then removes the version's manifest at the pre-#1012 key. On a store that
// gives no ETag for that key, on a GET or a HEAD, the removal can't tell
// the key from the compaction, so it keeps it, deletes nothing, and the
// prune exits 1 (round 3). Its dry run made no such check, and exited 0. It
// makes the same one now, with HEADs alone, says what the prune keeps, and
// exits 1 too.
func TestPrune_ADryRunOfACompactionOnAStoreThatGivesNoETagExitsAsTheRunDoes(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "prune-dry-no-etag-3184"
	_, ids, dataset := legacyChain(t, e, prefix, 2)
	kept := ids[1]
	legacy := prefix + "//uploads/" + kept + "/" + manifest.ManifestFileNameGZ
	before := e.keys(t, prefix)
	require.Contains(t, before, legacy)
	etagStrippingProxy3184(t, func(r *http.Request) bool {
		return (r.Method == http.MethodGet || r.Method == http.MethodHead) && strings.HasSuffix(r.URL.Path, "/"+legacy)
	})

	out, err := runOut(t, NewDatasetCmd(), "prune", "s3://"+e.bucket+"/"+prefix, "--dataset-id", dataset,
		"--keep-last", "1", "--dry-run", "--region", testRegion)
	require.Error(t, err, "the dry run: %s", out)
	assert.Equal(t, ExitError, ExitCode(err), "the dry run: %v", err)
	assert.Contains(t, out, "⚠️  If the prune without --dry-run stores the compaction of "+kept+", it keeps the "+
		"pre-#1012 manifest s3://"+e.bucket+"/"+legacy+", deleting nothing, and exits 1")
	assert.Contains(t, out, untold3184)
	assert.Contains(t, out, "Dry run — nothing deleted")
	assert.Equal(t, before, e.keys(t, prefix), "a dry run changes nothing")

	out, err = e.pruneKeeping(t, prefix, dataset, 1)
	require.Error(t, err, "the prune: %s", out)
	assert.Equal(t, ExitError, ExitCode(err), "the prune: %v", err)
	assert.Contains(t, err.Error(), "upload "+kept+" is compacted")
	assert.Contains(t, err.Error(), untold3184)
	e.assertNothingDeleted3184(t, prefix, before)
}
