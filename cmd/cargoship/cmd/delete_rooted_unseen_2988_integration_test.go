//go:build integration

package cmd

import (
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// denyRootedReads2988 makes the emulator answer as S3 answers a role whose
// policy covers only b/x/*: each GET and HEAD of a key under /x/ is refused,
// and with listings, each listing of a prefix that starts with "/" too, as
// for a role with no s3:ListBucket there. Listings date every object
// 2026-01-01, as if it was written long ago.
func denyRootedReads2988(t *testing.T, listings bool) {
	t.Helper()
	proxyEndpoint(t, func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			return false
		}
		q, path := r.URL.Query(), r.URL.EscapedPath()
		refuse := strings.Contains(path, "//x/") || strings.Contains(path, "/%2Fx/")
		if q.Has("list-type") {
			refuse = listings && strings.HasPrefix(q.Get("prefix"), "/")
		}
		if !refuse {
			return false
		}
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code>` +
			`<Message>Access Denied</Message></Error>`))
		return true
	})
	staleListingTo(t, os.Getenv("AWS_ENDPOINT_URL"), nil)
	cargoconfig.ClearGlobalCache() // the commands' config is cached with the endpoint
	t.Cleanup(cargoconfig.ClearGlobalCache)
}

// TestDelete_AnUploadWhoseRootedManifestCantBeSeenRefuses pins #2988 review,
// round 3. A completed upload a release before v0.44.0 stored for s3://b//x
// has its final manifest under /x/uploads/<id>/, and a v0.44.0–v0.51.1
// resume left objects of it under x/uploads/<id>/. To a role whose policy
// covers only x/*, S3 refuses the read of that manifest, which is the
// not-found it wraps (manifest.RootedReadRefusedError), and the listing of
// /x/ too. Delete took the upload for one with no manifest, or an interrupted
// one, warned that it couldn't list /x/uploads/<id>/, and deleted what was
// under x/uploads/<id>/: a completed upload's data. Its dry run said "Will
// delete upload with no manifest", which the budget gate's advice took for
// an upload that didn't complete. It refuses, naming where the manifest may
// be and the grants that read it.
func TestDelete_AnUploadWhoseRootedManifestCantBeSeenRefuses(t *testing.T) {
	for _, tc := range []struct {
		name    string
		partial bool // a partial manifest of it under x/uploads/<id>/ too
	}{
		{name: "no manifest under the prefix"},
		{name: "a partial manifest under the prefix", partial: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newVersionedUploadEmulator(t)
			src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2988 a\n", "b.txt": "cargoship-test 2988 b\n"})
			_, err := e.upload(t, src, "x", "--direct-upload=true")
			require.NoError(t, err)
			id := e.newUploadID(t, "x")
			key := manifest.UploadKey("x", id, manifest.ManifestFileNameGZ)
			current := e.objectBody(t, key) // as a v0.44.0+ run records it, "x"
			e.splitUpload(t, "x", id)
			e.rootObject(t, key)
			if tc.partial {
				e.put2141(t, manifest.UploadKey("x", id, manifest.PartialManifestFileNameGZ), current)
			}
			require.NotEmpty(t, e.keys(t, "x/uploads/"+id), "objects of it are under the prefix")
			before := e.bucketState(t, "x")
			denyRootedReads2988(t, true)

			for _, args := range [][]string{{"--dry-run"}, {"--yes"}} {
				out, err := runOut(t, NewDeleteCmd(), append([]string{"s3://" + e.bucket + "/x/uploads/" + id, "--region",
					testRegion}, args...)...)
				t.Log(out)
				require.Error(t, err, "%v: the delete of a completed upload went on:\n%s", args, out)
				t.Log(err)
				assert.Equal(t, ExitError, ExitCode(err), "%v", err)
				assert.NotContains(t, out, "Will delete upload with no manifest", "%v", args)
				assert.NotContains(t, out, "Will delete interrupted upload", "%v", args)
				assert.NotContains(t, out, "Deletion complete!", "%v", args)
				assert.Equal(t, before, e.bucketState(t, "x"), "%v: nothing was deleted", args)
				msg := err.Error()
				assert.Contains(t, msg, "refusing to delete upload "+id+": no final manifest of it is under s3://"+e.bucket+
					"/x, but one may be under s3://"+e.bucket+"//x/uploads/"+id+"/, where a release before v0.44.0 stored an "+
					"upload to s3://"+e.bucket+"//x: S3 refused delete's read there (", "%v", args)
				assert.Contains(t, msg, "and the listing there that would tell failed (", "%v", args)
				assert.Contains(t, msg, "So the upload may be complete, and a version built on it may be there too; "+
					"nothing was deleted. Run delete with a role that may read there: s3:GetObject on arn:aws:s3:::"+e.bucket+
					"//x/uploads/*, and s3:ListBucket on the prefix /x/uploads/"+id+"/", "%v", args)
				assert.False(t, manifest.IsNotFound(err), "%v: it is no not-found: %v", args, err)
			}
		})
	}
}

// TestDelete_AnUploadWithNoManifestGoesOnWhenTheRootedListingShowsNone: the
// refusal of #2988's review, round 3, takes S3's refusal of the read of a
// final manifest under /x/uploads/<id>/ and of the listing there. A role
// that may list there, and finds no final manifest, deletes an upload with
// no manifest as before.
func TestDelete_AnUploadWithNoManifestGoesOnWhenTheRootedListingShowsNone(t *testing.T) {
	e := newVersionedUploadEmulator(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2988 a\n", "b.txt": "cargoship-test 2988 b\n"})
	_, err := e.upload(t, src, "x", "--direct-upload=true")
	require.NoError(t, err)
	id := e.newUploadID(t, "x")
	e.removeManifest(t, "x", id)
	require.NotEmpty(t, e.keys(t, "x/uploads/"+id), "objects of it are under the prefix")
	denyRootedReads2988(t, false)

	url := "s3://" + e.bucket + "/x/uploads/" + id
	out, err := runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--dry-run")
	require.NoError(t, err, out)
	assert.Contains(t, out, "Will delete upload with no manifest: "+id)
	out, err = runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--yes")
	require.NoError(t, err, out)
	assert.Contains(t, out, "Deletion complete!")
	assert.Empty(t, e.keys(t, "x/uploads/"+id))
}
