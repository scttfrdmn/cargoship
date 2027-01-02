//go:build integration

package cmd

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestSync_AnUnreadableManifestThatLaterVersionsBuildOn pins #1849's review
// round 2, I1. The way said a manifest that can't be repaired "can be
// removed by hand, which gives up its version". When a later version builds
// on it, the removal gives that one up too: its chain no longer resolves.
// The next sync was refused on that broken chain, and the `cargoship
// delete` the way named was refused while the later version built on the
// upload. The way now names the later versions, says the next sync is
// refused on their chain and that a full version clears it, and says to
// delete newest first. Each step is followed here, as the way says.
func TestSync_AnUnreadableManifestThatLaterVersionsBuildOn(t *testing.T) {
	e := newUploadEmulator(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1849 r2 a\n", "b.txt": "cargoship-test 1849 r2 b\n"})
	const prefix = "unreadable-dependents-1849"
	require.NoError(t, e.sync(t, src, prefix))
	v1 := syncUploadIDs(t, e, prefix)
	require.Len(t, v1, 1)
	touchFile(t, src, "a.txt", "cargoship-test 1849 r2 a, v2\n", time.Now().Add(-time.Hour))
	require.NoError(t, e.sync(t, src, prefix))
	v2 := e.newUploadID(t, prefix, v1[0])
	m2, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, prefix, v2)
	require.NoError(t, err)
	require.Equal(t, v1[0], m2.PreviousManifestID, "v2 builds on v1")
	key := damageManifest1849(t, e, prefix, v1[0])

	err = e.sync(t, src, prefix)
	require.Error(t, err)
	t.Log(err)
	msg := err.Error()
	assert.Contains(t, msg, "which gives up its version and every later version that builds on it, since none of "+
		"them restores without it: removing upload "+v1[0]+"'s gives up upload "+v2+".")
	assert.NotContains(t, msg, "which gives up its version;", "the removal doesn't give up its version alone")
	assert.Contains(t, msg, "The next sync to this prefix is then refused on the broken chain of those versions, "+
		"and names a full version, which clears it.")
	assert.Contains(t, msg, "`cargoship delete s3://"+e.bucket+"/"+prefix+"/uploads/<upload-id>` removes the rest "+
		"of an upload's objects, found by listing them, and refuses one that a later version builds on: delete the "+
		"versions given up first, in the order named, or pass --allow-dependents")

	// The way, step by step: the removal breaks v2's chain, and the next
	// sync is refused on it and names a full version.
	removeObject1849(t, e, key)
	err = e.sync(t, src, prefix)
	require.Error(t, err, "v2's chain runs through the removed manifest")
	t.Log(err)
	assert.Contains(t, err.Error(), v1[0])
	assert.Contains(t, err.Error(), "--force")
	require.NoError(t, e.sync(t, src, prefix, "--force"))
	require.NoError(t, e.sync(t, src, prefix), "the full version clears it")

	// Delete refuses the damaged upload while v2 builds on it, and newest
	// first removes both. The damaged upload has no manifest now, so delete
	// waits until nothing under it was written for a while (#1563); its
	// objects are minutes old here, not the days such a manifest has been
	// there, so the listing reports them older.
	staleListing(t, nil)
	require.NotEmpty(t, e.keysUnder(t, prefix, v1[0]), "the damaged upload's data is there to delete")
	require.NotEmpty(t, e.keysUnder(t, prefix, v2))
	del := func(id string) (string, error) {
		return runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/"+prefix+"/uploads/"+id, "--region", testRegion, "--yes")
	}
	out, err := del(v1[0])
	require.Error(t, err, out)
	assert.Contains(t, err.Error(), v2)
	assert.Contains(t, err.Error(), "--allow-dependents")
	out, err = del(v2)
	require.NoError(t, err, out)
	out, err = del(v1[0])
	require.NoError(t, err, out)
	assert.Empty(t, e.keysUnder(t, prefix, v1[0]), "the damaged upload's objects are gone")
	assert.Empty(t, e.keysUnder(t, prefix, v2), "and so are the later version's")
}

// TestRunOneSync_AnUnreadableManifestThatLaterVersionsBuildOn is I1 for a
// ghostship cycle, whose refusal names the same removal. #3167: once the
// manifest is removed, the next cycle finds the version the later ones build
// on gone (judgeBrokenChain), and uploads a full version with a warning that
// names their broken chain, as the way now says; before, it was refused
// until a sync --force.
func TestRunOneSync_AnUnreadableManifestThatLaterVersionsBuildOn(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1849 r2 a\n", "b.txt": "cargoship-test 1849 r2 b\n"})
	p := fleetCycleParams(t, e, src, e.s3)
	p.manifestCache = nil
	first, err := runOneSync(ctx, p)
	require.NoError(t, err)
	touchFile(t, src, "a.txt", "cargoship-test 1849 r2 a, v2\n", time.Now().Add(-time.Hour))
	second, err := runOneSync(ctx, p)
	require.NoError(t, err)
	key := damageManifest1849(t, e, p.prefix, first.Result.UploadID)

	touchFile(t, src, "b.txt", "cargoship-test 1849 r2 b, v3\n", time.Now().Add(-time.Hour))
	_, err = runOneSync(ctx, p)
	require.Error(t, err)
	t.Log(err)
	assert.Contains(t, err.Error(), "removing upload "+first.Result.UploadID+"'s gives up upload "+second.Result.UploadID+".")
	assert.Contains(t, err.Error(), "The next cycle of this writer then finds the version those build on gone, and "+
		"uploads a full version, with a warning that names their broken chain.")
	assert.NotContains(t, err.Error(), "is then refused on the broken chain")

	removeObject1849(t, e, key)
	res, err := runOneSync(ctx, p)
	require.NoError(t, err, "the second version's chain runs through the removed manifest, which is gone")
	assert.Equal(t, manifest.SyncTypeFull, res.SyncType, "the cycle uploads a full version")
	assert.Empty(t, res.PrevUploadID)
	assert.Contains(t, res.ParentWarning, "chains through upload "+first.Result.UploadID+", whose manifest is no "+
		"longer in")
	touchFile(t, src, "a.txt", "cargoship-test 1849 r2 a, v4\n", time.Now().Add(-time.Hour))
	res, err = runOneSync(ctx, p)
	require.NoError(t, err, "the full version clears it")
	assert.Equal(t, deltaSourceS3, res.DeltaSource)
	assert.Empty(t, res.ParentWarning)
}

// TestSync_AManifestANewerCargoshipWroteIsNotToBeRemoved pins a nit of
// #1849's review round 2: a manifest that needs a newer cargoship, by its
// required_features, got the way for a damaged one, whose last resort is to
// remove it. It isn't damaged; the way for it is that newer cargoship.
func TestSync_AManifestANewerCargoshipWroteIsNotToBeRemoved(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1849 r2 newer\n"})
	const prefix = "unreadable-newer-1849"
	require.NoError(t, e.sync(t, src, prefix))
	ids := syncUploadIDs(t, e, prefix)
	require.Len(t, ids, 1)
	m, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, ids[0])
	require.NoError(t, err)
	m.RequiredFeatures = append(m.RequiredFeatures, "cargoship-test-1849-future")
	require.NoError(t, m.UploadToS3(ctx, e.s3, true))

	err = e.sync(t, src, prefix)
	require.Error(t, err)
	t.Log(err)
	msg := err.Error()
	assert.ErrorIs(t, err, manifest.ErrNeedsNewerCargoship)
	// #3166 review round 9: the way on, to upgrade, is the listing's, once.
	assert.Contains(t, msg, "A newer cargoship wrote the manifest of upload "+ids[0]+". It isn't damaged, so don't "+
		"remove it")
	assert.Equal(t, 1, strings.Count(msg, floor.NewerWayOn), "the way on, once: %s", msg)
	assert.NotContains(t, msg, "removed by hand")
	assert.NotContains(t, msg, "cargoship delete")
	assert.NotContains(t, msg, "--force")
}

// deniedManifestReads is a proxy in front of the emulator that answers each
// GET of a final manifest under prefix with S3's 403 AccessDenied, as a
// write-only role gets it, and counts them.
func deniedManifestReads(t *testing.T, e *uploadEmulator, prefix string) (string, *atomic.Int32) {
	t.Helper()
	target, err := url.Parse(substrateURL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	under := "/" + e.bucket + "/" + manifest.UploadsPrefix(prefix)
	var denied atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, under) &&
			strings.HasSuffix(r.URL.Path, "/"+manifest.ManifestFileNameGZ) {
			denied.Add(1)
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code>` +
				`<Message>cargoship-test 1849 r2 denied</Message></Error>`))
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv.URL, &denied
}

// TestSync_AListingWhoseEveryReadIsDenied pins a nit of #1849's review
// round 2 (mutant Y2): a sync whose every manifest read S3 denies gets the
// way past unreadable manifests, and no --force. Only a ghostship cycle has
// a cache to stand in for a denial; sync lists the manifests on every run,
// so a full version doesn't get it past one either.
func TestSync_AListingWhoseEveryReadIsDenied(t *testing.T) {
	e := newUploadEmulator(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1849 r2 denied\n"})
	const prefix = "unreadable-denied-1849"
	require.NoError(t, e.sync(t, src, prefix))
	proxy, denied := deniedManifestReads(t, e, prefix)
	t.Setenv("AWS_ENDPOINT_URL", proxy)

	err := e.sync(t, src, prefix)
	require.Error(t, err)
	t.Log(err)
	require.Positive(t, denied.Load(), "the sync must have tried to read a manifest")
	assert.True(t, isAccessDenied(err), "every read was denied: %v", err)
	assert.Contains(t, err.Error(), "A full version doesn't get past this: every sync to this prefix lists the "+
		"manifests under s3://"+e.bucket+"/"+prefix+"/uploads/")
	assert.NotContains(t, err.Error(), "--force")
}
