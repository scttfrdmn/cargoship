//go:build integration

package cmd

import (
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// headNoETag3184 drops the ETag from resp, the answer to r, when r is a HEAD
// of a manifest: a store that gives one on PUT and GET, and none on HEAD.
func headNoETag3184(r *http.Request, resp *http.Response) {
	if r.Method == http.MethodHead && strings.HasSuffix(r.URL.Path, "/"+manifest.ManifestFileNameGZ) {
		resp.Header.Del("ETag")
	}
}

// foldingNoHeadETag3184 is a transport to a store that folds "//" into "/",
// as one that maps keys onto a filesystem does (collapseKey), so a
// manifest's pre-#1012 key, "<prefix>//uploads/<id>/manifest.json.gz", is
// the manifest itself, and that gives no ETag on a HEAD (headNoETag3184).
type foldingNoHeadETag3184 struct{}

func (foldingNoHeadETag3184) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	collapseKey(r.URL)
	resp, err := http.DefaultTransport.RoundTrip(r)
	if err == nil {
		headNoETag3184(r, resp)
	}
	return resp, err
}

// foldingNoHeadETagProxy3184 fronts the emulator for the commands a test
// runs as a store that folds "//" into "/" for the requests fold says, and
// gives no ETag on a HEAD of the manifest at key. For a compaction, fold
// picks the HEADs and DELETEs pipeline.RemoveLegacyManifests makes of a
// version's pre-#1012 key, which the compaction prune stores at the
// normalized key, key, then is. Its LISTs and GETs go to the key as asked,
// so prune reads the version where a release before v0.44.0 stored it, and
// compacts it from there; and the HEAD prune makes there first, to tell how
// it is stored, gives its ETag, or prune doesn't compact it.
func foldingNoHeadETagProxy3184(t *testing.T, key string, fold func(*http.Request) bool) {
	t.Helper()
	target, err := url.Parse(substrateURL)
	require.NoError(t, err)
	rp := httputil.NewSingleHostReverseProxy(target)
	rp.ModifyResponse = func(resp *http.Response) error {
		if strings.HasSuffix(resp.Request.URL.Path, "/"+key) {
			headNoETag3184(resp.Request, resp)
		}
		return nil
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fold(r) {
			collapseKey(r.URL)
		}
		rp.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("AWS_ENDPOINT_URL", srv.URL)
}

// assertNothingDeleted3184 checks that each of before, the keys under prefix
// before a command ran, is still stored.
func (e *uploadEmulator) assertNothingDeleted3184(t *testing.T, prefix string, before []string) {
	t.Helper()
	after := e.keys(t, prefix)
	for _, k := range before {
		assert.Contains(t, after, k, "nothing is deleted")
	}
}

// untold3184 is what a run says of a pre-#1012 key it keeps as the store
// gave no ETag to tell it from the manifest.
const untold3184 = "so whether it is a copy of that manifest or the manifest itself under another key"

// TestBalance_AStoreThatGivesNoETagOnAHeadKeepsTheManifest pins the #3184
// review, round 3. A copy is current only by ETags given and equal (round
// 2), and a HEAD of current that gave none made every pre-#1012 key a copy
// to delete. The store here gives an ETag on PUT and GET, so the balance
// holds the ETag of the manifest it stored, but none on HEAD, and folds "//"
// into "/": the pre-#1012 key IS the manifest. Deleting it deleted the
// manifest, the restore's If-Match found nothing, and the version had no
// manifest. An empty ETag proves nothing now, either way: the key is kept,
// with the chunks the balance vacated, and the error says why.
func TestBalance_AStoreThatGivesNoETagOnAHeadKeepsTheManifest(t *testing.T) {
	e := newUploadEmulator(t)
	balanceSettings(t)
	const prefix = "no-etag-on-head-3184"
	_, ids, _ := changingChain(t, e, prefix, 2, 2) // #2629: v2's two files to move
	kept := ids[1]
	key := manifest.UploadKey(prefix, kept, manifest.ManifestFileNameGZ)
	before := e.keys(t, prefix)

	out, err := e.balanceVia(prefix, kept, foldingNoHeadETag3184{})
	require.Error(t, err, out)
	requireMovedFiles(t, out)
	assert.Contains(t, err.Error(), "rebalanced, but its pre-#1012 copy is kept, and the chunks this run vacated are "+
		"left in place")
	assert.Contains(t, err.Error(), untold3184)
	e.requireStored(t, key, "the version has its manifest")
	e.assertNothingDeleted3184(t, prefix, before)
}

// TestBalanceRepair_AStoreThatGivesNoETagOnAHeadKeepsTheManifest pins
// round 3 of a repair, and of a rerun, on the store of
// TestBalance_AStoreThatGivesNoETagOnAHeadKeepsTheManifest. The repair
// stored its manifest, and then deleted it at the pre-#1012 key, as did a
// rerun of the version it marked. Both keep it now: the repair fails, as it
// does when it can't remove the copy, and the rerun, which stores nothing,
// warns, and exits 0.
func TestBalanceRepair_AStoreThatGivesNoETagOnAHeadKeepsTheManifest(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "repair-no-etag-on-head-3184"
	_, kept, _ := misbalancedVersion(t, e, prefix, false, func() (map[string]string, []string, string) {
		return compactionRaceChain(t, e, prefix, 2)
	})
	key := manifest.UploadKey(prefix, kept, manifest.ManifestFileNameGZ)
	before := e.keys(t, prefix)

	out, err := e.repairVia(prefix, kept, foldingNoHeadETag3184{}, balanceRepairOptions{execute: true})
	require.Error(t, err, out)
	assert.Contains(t, out, "f000.dat REPAIRED: points back at ", "the repair is stored")
	assert.Contains(t, err.Error(), "a pre-#1012 manifest of "+kept+", which names the chunks the repair moved its "+
		"files out of, is kept")
	assert.Contains(t, err.Error(), untold3184)
	e.requireStored(t, key, "the version has its manifest")
	require.NotNil(t, e.manifestOf(t, prefix, kept).RebalanceCheck, "the repair is stored, and marks the version")
	e.assertNothingDeleted3184(t, prefix, before)

	out, err = e.repairVia(prefix, kept, foldingNoHeadETag3184{}, balanceRepairOptions{execute: true})
	require.NoError(t, err, "the rerun stores nothing: %s", out)
	assert.Contains(t, out, kept+" was checked for the files a balance before v0.52.0 moved")
	assert.Contains(t, out, "⚠️  Kept the pre-#1012 manifest s3://"+e.bucket+"/"+prefix+"//uploads/"+kept+"/"+
		manifest.ManifestFileNameGZ+": the store gave no ETag")
	assert.NotContains(t, out, "Removed the pre-#1012 manifest")
	e.requireStored(t, key, "the version has its manifest")
	e.assertNothingDeleted3184(t, prefix, before)
}

// TestPrune_AStoreThatGivesNoETagOnAHeadKeepsTheCompaction pins round 3 of
// a compaction of a version a release before v0.44.0 stored at
// "<prefix>//uploads/": prune stores the compaction at the normalized key,
// and removes the version's manifest at the pre-#1012 key, where it read
// it. On a store that gives no ETag on a HEAD of the normalized key, and
// folds the pre-#1012 key's HEAD and DELETE into it once the compaction is
// sent there (foldingNoHeadETagProxy3184), it deleted the compaction, the
// restore's If-Match found nothing, and the error said nothing was deleted.
// The key is kept now, the compaction stands, unchecked, and nothing is
// deleted.
func TestPrune_AStoreThatGivesNoETagOnAHeadKeepsTheCompaction(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "prune-no-etag-on-head-3184"
	_, ids, dataset := legacyChain(t, e, prefix, 2)
	kept := ids[1]
	legacy := prefix + "//uploads/" + kept + "/" + manifest.ManifestFileNameGZ
	before := e.keys(t, prefix)
	require.Contains(t, before, legacy)
	normalized := manifest.UploadKey(prefix, kept, manifest.ManifestFileNameGZ)
	var compacted atomic.Bool // the compaction is sent: until then the keys are apart, as prune backs up the legacy one
	foldingNoHeadETagProxy3184(t, normalized, func(r *http.Request) bool {
		if r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/"+normalized) {
			compacted.Store(true)
		}
		return compacted.Load() && (r.Method == http.MethodHead || r.Method == http.MethodDelete) &&
			strings.HasSuffix(r.URL.Path, "/"+legacy)
	})

	out, err := e.pruneKeeping(t, prefix, dataset, 1)
	require.Error(t, err, out)
	assert.Equal(t, ExitError, ExitCode(err), "%v", err)
	assert.Contains(t, err.Error(), "upload "+kept+" is compacted")
	assert.Contains(t, err.Error(), untold3184)
	require.True(t, compacted.Load(), "prune stored the compaction")
	e.requireStored(t, normalized, "the compaction is kept")
	assert.Empty(t, e.manifestOf(t, prefix, kept).PreviousManifestID, "the manifest at the normalized key is the compaction")
	e.assertNothingDeleted3184(t, prefix, before)
}
