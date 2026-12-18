//go:build integration

package cmd

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// denyRootedGets2543 makes the emulator answer as S3 answers a role with
// s3:ListBucket on the bucket and s3:GetObject on b/x/* only: every GET and
// HEAD of a key under /x/ is refused, and the listings, /x/ too, go through.
func denyRootedGets2543(t *testing.T) {
	t.Helper()
	proxyEndpoint(t, func(w http.ResponseWriter, r *http.Request) bool {
		path := r.URL.EscapedPath()
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			return false
		}
		if !strings.Contains(path, "//x/") && !strings.Contains(path, "/%2Fx/") {
			return false
		}
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code>` +
			`<Message>Access Denied</Message></Error>`))
		return true
	})
	cargoconfig.ClearGlobalCache() // the commands' config is cached with the endpoint
	t.Cleanup(cargoconfig.ClearGlobalCache)
}

// TestDelete_ADependentUnderTheRootedPrefixWhoseReadIsRefusedRefuses pins
// #2543. The guard of a delete lists the versions a release before v0.44.0
// stored under /x/uploads/ that may build on the upload deleted (#2141), and
// reads each. S3's refusal of that read is the not-found it wraps, as a read
// by URL reports it (manifest.RootedReadRefusedError), so the guard took the
// version for one that isn't there: the delete of the upload it builds on
// went on, said "Deletion complete!", exited 0, and stranded it. A version
// the guard can't read is unreadable, which refuses the delete (#919).
func TestDelete_ADependentUnderTheRootedPrefixWhoseReadIsRefusedRefuses(t *testing.T) {
	e := newVersionedUploadEmulator(t)
	const prefix = "x"
	src := writeSourceTree(t, map[string]string{"old.txt": "cargoship-test 2543 old\n"})
	out, err := e.upload(t, src, prefix)
	require.NoError(t, err, out)
	v1 := e.newUploadID(t, prefix)
	touchFile(t, src, "new.txt", "cargoship-test 2543 new\n", time.Now().Add(-time.Hour))
	out, err = e.upload(t, src, prefix, "--incremental", "--prev-manifest", e.prevManifestFile(t, prefix, v1))
	require.NoError(t, err, out)
	v2 := e.newUploadID(t, prefix, v1)

	// v1 records "/x", its objects moved to x/uploads/<v1>/, so the guard
	// lists /x/uploads/ (rootedListingTrigger). v2, built on it, is where a
	// release before v0.44.0 stored it: all of it under /x/uploads/<v2>/.
	e.unrootUpload(t, prefix, v1)
	e.rootUpload(t, prefix, v2)
	e.rootObject(t, prefix+"/uploads/"+v2+"/"+manifest.ManifestFileNameGZ)
	require.Empty(t, e.keys(t, prefix+"/uploads/"+v2), "nothing of v2 is at the current location")
	before := e.bucketState(t, prefix)
	denyRootedGets2543(t)

	out, err = runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/"+prefix+"/uploads/"+v1, "--region", testRegion, "--yes")
	t.Log(out)
	require.Error(t, err, "the delete of the version v2 builds on went on:\n%s", out)
	t.Log(err)
	assert.NotContains(t, out, "Deletion complete!")
	assert.Contains(t, err.Error(), "could not be read")
	assert.Contains(t, err.Error(), v2, "it names the version it can't read")
	// #2545: and of /x//uploads/<v2>/, where a sync before v0.44.0 to
	// s3://b//x/ stored one.
	assert.Contains(t, err.Error(), "S3 refused the reads of s3://"+e.bucket+"//x/uploads/"+v2+"/ and s3://"+e.bucket+
		"//x//uploads/"+v2+"/")
	assert.Equal(t, before, e.bucketState(t, prefix), "nothing was deleted")
}

// TestDelete_AnUploadUnderTheRootedPrefixWhoseReadIsRefusedRefuses is the
// audit of #2543 for the read of the upload deleted itself: by its URL,
// with RootedLocation, whose refusal there is a not-found too. Delete then
// looks for a partial manifest and for the objects of an upload with no
// manifest, and refuses one with objects under /x/uploads/<id>/ (#2472), so
// nothing is deleted. That passes on ee58872e0 as well.
//
// The refusal said the upload "has no manifest" and named a removal by hand,
// key by key, of an upload whose manifest is there, and which versions may
// build on. It says S3 refused the read of that manifest, and how to read it
// (round 3 of the #2529 review): reached with nothing of the upload under
// x/uploads/<id>/ (notStoredError), and with an object there too
// (probeRootedOrphan).
//
// #2549 (N2, N3): with an object there too, the refusal said "delete
// couldn't read it" of a read S3 refused, as the probe wasn't given the
// read's error, and the load had printed "No manifest: upload … saved none"
// before the refusal said where its manifest is.
func TestDelete_AnUploadUnderTheRootedPrefixWhoseReadIsRefusedRefuses(t *testing.T) {
	for _, tc := range []struct {
		name    string
		current bool // an object of the upload under x/uploads/<id>/ too
		refused string
	}{
		{name: "all of it under the rooted prefix", refused: "S3 refused delete's read there ("},
		{name: "an object of it under the prefix too", current: true, refused: "S3 refused delete's read there ("},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newVersionedUploadEmulator(t)
			const prefix = "x"
			src := writeSourceTree(t, map[string]string{"old.txt": "cargoship-test 2543 old\n"})
			out, err := e.upload(t, src, prefix)
			require.NoError(t, err, out)
			v1 := e.newUploadID(t, prefix)
			e.rootUpload(t, prefix, v1)
			key := prefix + "/uploads/" + v1 + "/" + manifest.ManifestFileNameGZ
			e.rootObject(t, key)
			if tc.current {
				e.put2141(t, prefix+"/uploads/"+v1+"/shard-0/stray.bin", []byte("cargoship-test 2543 stray\n"))
			}
			before := e.bucketState(t, prefix)
			denyRootedGets2543(t)

			for _, args := range [][]string{{"--yes"}, {"--yes", "--allow-unreadable", "--allow-dependents"}} {
				out, err = runOut(t, NewDeleteCmd(), append([]string{"s3://" + e.bucket + "/" + prefix + "/uploads/" + v1,
					"--region", testRegion}, args...)...)
				t.Log(out)
				require.Error(t, err, "%v: the delete went on:\n%s", args, out)
				t.Log(err)
				assert.NotContains(t, out, "Deletion complete!", "%v", args)
				assert.Equal(t, before, e.bucketState(t, prefix), "%v: nothing was deleted", args)
				msg := err.Error()
				assert.Contains(t, msg, "refusing to delete upload "+v1+": its manifest is at s3://"+e.bucket+"//"+key+
					", where a release before v0.44.0 stored an upload to s3://"+e.bucket+"//x, and "+tc.refused, "%v", args)
				assert.Contains(t, msg, "So the upload is there, and a version built on it may be there too; nothing "+
					"was deleted. Run delete with a role that may read there: s3:GetObject on arn:aws:s3:::"+e.bucket+
					"//x/uploads/*", "%v", args)
				assert.NotContains(t, msg, "it has no manifest", "%v: it has one", args)
				assert.NotContains(t, msg, "To remove them by hand", "%v: that removes a complete upload", args)
				assert.NotContains(t, out, "No manifest: upload "+v1, "%v: nor is it said to have none before", args)
			}
		})
	}
}
