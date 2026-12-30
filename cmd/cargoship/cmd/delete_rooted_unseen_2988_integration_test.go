//go:build integration

package cmd

import (
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/fleet"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// denyRootedReads2988 makes the emulator answer as S3 answers a role whose
// policy covers only b/x/*: each GET and HEAD of a key under /x/ is refused,
// and with listings, each listing of a prefix that starts with "/" too, as
// for a role with no s3:ListBucket there. Listings date every object
// 2026-01-01, as if it was written long ago.
func denyRootedReads2988(t *testing.T, listings bool) {
	t.Helper()
	denyReadsBy2988(t, func(path string) bool {
		return strings.Contains(path, "//x/") || strings.Contains(path, "/%2Fx/")
	}, func(prefix string) bool { return listings && strings.HasPrefix(prefix, "/") })
}

// denyReadsBy2988 is denyRootedReads2988 with each GET and HEAD of an
// escaped path for which get reports true refused, and each listing of a
// prefix for which list does.
func denyReadsBy2988(t *testing.T, get, list func(string) bool) {
	t.Helper()
	proxyEndpoint(t, func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			return false
		}
		q := r.URL.Query()
		refuse := get(r.URL.EscapedPath())
		if q.Has("list-type") {
			refuse = list(q.Get("prefix"))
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

// mintedReads2988 makes the emulator answer each GET and HEAD of a key, and
// each listing of the objects, as S3 answers a role with the s3:GetObject
// and s3:ListBucket statements of the writer policy pkg/fleet mints for
// bucket and the data prefix x (fleet.WriterIAMPolicy), so the test follows
// the policy's shape as it is minted. Every other request goes through, as
// for a role that adds what a delete takes.
func mintedReads2988(t *testing.T, bucket string) {
	t.Helper()
	doc, err := fleet.WriterIAMPolicy(fleet.WriterPolicyOptions{Bucket: bucket, DataPrefix: "x"})
	require.NoError(t, err)
	var policy struct {
		Statement []struct {
			Effect    string
			Action    []string
			Resource  json.RawMessage
			Condition map[string]map[string][]string
		}
	}
	require.NoError(t, json.Unmarshal([]byte(doc), &policy), doc)
	// glob is an IAM pattern: "*" matches any run of characters, "/" too.
	glob := func(pattern, s string) bool {
		re := "^" + strings.ReplaceAll(regexp.QuoteMeta(pattern), `\*`, ".*") + "$"
		return regexp.MustCompile(re).MatchString(s)
	}
	allowed := func(action string, ok func(resources []string, cond map[string]map[string][]string) bool) bool {
		allow := false
		for _, st := range policy.Statement {
			if !slices.Contains(st.Action, action) {
				continue
			}
			var rs []string
			if json.Unmarshal(st.Resource, &rs) != nil {
				var r string
				require.NoError(t, json.Unmarshal(st.Resource, &r))
				rs = []string{r}
			}
			if !ok(rs, st.Condition) {
				continue
			}
			if st.Effect == "Deny" {
				return false
			}
			allow = true
		}
		return allow
	}
	bucketARN := "arn:aws:s3:::" + bucket
	var read, listed int
	t.Cleanup(func() {
		// Both statements were taken at their word: neither went unread.
		assert.Positive(t, read, "no GET or HEAD of a key was judged by the policy")
		assert.Positive(t, listed, "no listing was judged by the policy")
	})
	denyReadsBy2988(t, func(path string) bool {
		key, ok := strings.CutPrefix(path, "/"+bucket+"/")
		if !ok || key == "" {
			return false // a request of the bucket's, not of a key's
		}
		key, err := url.PathUnescape(key)
		require.NoError(t, err)
		read++
		return !allowed("s3:GetObject", func(rs []string, _ map[string]map[string][]string) bool {
			for _, r := range rs {
				if glob(r, bucketARN+"/"+key) {
					return true
				}
			}
			return false
		})
	}, func(prefix string) bool {
		listed++
		return !allowed("s3:ListBucket", func(rs []string, cond map[string]map[string][]string) bool {
			if len(rs) != 1 || rs[0] != bucketARN {
				return false
			}
			like, ok := cond["StringLike"]["s3:prefix"]
			if !ok {
				return len(cond) == 0
			}
			for _, l := range like {
				if glob(l, prefix) {
					return true
				}
			}
			return false
		})
	})
}

// legacyUploadID2988 is an upload ID as every release before v0.51.0 made
// one, with 8 hex digits, dated before v0.44.0.
const legacyUploadID2988 = "20261120-0a1b2c3d"

// legacyRootedUpload2988 stores what a completed upload a release before
// v0.44.0 stored for s3://b//x, with ID legacyUploadID2988, leaves when a
// v0.44.0–v0.51.1 resume of it stored objects under x/uploads/<id>/: its
// final manifest under /x/uploads/<id>/, and its objects under
// x/uploads/<id>/; and with partial, a partial manifest of it there too, as
// a resume saves one. Nothing else is stored under x/uploads/.
func legacyRootedUpload2988(t *testing.T, e *uploadEmulator, partial bool) {
	t.Helper()
	legacyRootedUploadAt2988(t, e, partial, "/"+manifest.UploadKey("x", legacyUploadID2988, manifest.ManifestFileNameGZ), "/x")
}

// legacyRootedUploadAt2988 is legacyRootedUpload2988 with the final manifest
// at key, recording the prefix recorded.
func legacyRootedUploadAt2988(t *testing.T, e *uploadEmulator, partial bool, key, recorded string) {
	t.Helper()
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2988 a\n", "b.txt": "cargoship-test 2988 b\n"})
	_, err := e.upload(t, src, "x", "--direct-upload=true")
	require.NoError(t, err)
	id := e.newUploadID(t, "x")
	m := e.manifestOf(t, "x", id)
	e.copyUploadAs(t, "x", id, legacyUploadID2988)
	e.removeManifest(t, "x", legacyUploadID2988)
	e.deleteKeys(t, e.keys(t, "x/uploads/"+id)...)
	m.UploadID = legacyUploadID2988
	if partial {
		body, err := m.ToJSONCompressed()
		require.NoError(t, err)
		e.put2141(t, manifest.UploadKey("x", legacyUploadID2988, manifest.PartialManifestFileNameGZ), body)
	}
	m.Prefix = recorded
	body, err := m.ToJSONCompressed()
	require.NoError(t, err)
	e.put2141(t, key, body)
	require.NotEmpty(t, e.keys(t, "x/uploads/"+legacyUploadID2988), "objects of it are under the prefix")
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
//
// Round 4: on what says it may be there. No version under x/uploads/ says
// so, as the upload is the dataset's only one; its ID does, as only a
// release before v0.51.0 made one that ends in 8 hex digits, and only such a
// release began an upload that stored anything under /x/uploads/<id>/.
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
			legacyRootedUpload2988(t, e, tc.partial)
			id := legacyUploadID2988
			before, rooted := e.bucketState(t, "x"), e.keys(t, "/x/uploads/"+id)
			var granted atomic.Bool // #2994: the grants the refusal names
			denyReadsBy2988(t, func(path string) bool {
				return !granted.Load() && (strings.Contains(path, "//x/") || strings.Contains(path, "/%2Fx/"))
			}, func(prefix string) bool { return !granted.Load() && strings.HasPrefix(prefix, "/") })

			for _, args := range [][]string{{"--dry-run"}, {"--yes"}} {
				out, err := runOut(t, NewDeleteCmd(), append([]string{"s3://" + e.bucket + "/x/uploads/" + id, "--region",
					testRegion}, args...)...)
				t.Log(out)
				require.Error(t, err, "%v: the delete of a completed upload went on:\n%s", args, out)
				t.Log(err)
				assert.Equal(t, ExitError, ExitCode(err), "%v", err)
				// The plan's lines, which the refusal quotes since #2994.
				assert.NotContains(t, out, "⚠️  Will delete upload with no manifest", "%v", args)
				assert.NotContains(t, out, "⚠️  Will delete interrupted upload", "%v", args)
				assert.NotContains(t, out, "Deletion complete!", "%v", args)
				assert.Equal(t, before, e.bucketState(t, "x"), "%v: nothing was deleted", args)
				assert.Equal(t, rooted, e.keys(t, "/x/uploads/"+id), "%v", args)
				msg := err.Error()
				assert.Contains(t, msg, "refusing to delete upload "+id+": no final manifest of it is under s3://"+e.bucket+
					"/x, but one may be under s3://"+e.bucket+"//x/uploads/"+id+"/, where a release before v0.44.0 stored an "+
					"upload to s3://"+e.bucket+"//x: S3 refused delete's read there (", "%v", args)
				assert.Contains(t, msg, "and the listing there that would tell failed (", "%v", args)
				assert.Contains(t, msg, "It may be there, as its ID, "+id+", may be one a release before v0.51.0 made "+
					"(each since makes one that ends in 16 hex digits); if it is, the upload is complete, and a version "+
					"built on it may be there too. Nothing was deleted. Run delete with a role that may read there: "+
					"s3:GetObject on arn:aws:s3:::"+e.bucket+"//x/uploads/*, and s3:ListBucket on the prefix /x/uploads/"+
					id+"/. Run it as a dry run first (--dry-run). If it says `Will delete upload: "+id+"`, it read the "+
					"upload's final manifest there: the upload is complete", "%v", args)
				assert.False(t, manifest.IsNotFound(err), "%v: it is no not-found: %v", args, err)
			}

			// #2994: with those grants, a delete reads the upload's final
			// manifest there, and plans the delete of the completed upload,
			// which nothing refuses. The dry run the refusal says to run
			// first says so, as the refusal says it will, and deletes nothing.
			granted.Store(true)
			out, err := runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/x/uploads/"+id, "--region", testRegion, "--dry-run")
			t.Log(out)
			require.NoError(t, err, "with the read granted, the dry run plans the delete")
			assert.Contains(t, out, "\n⚠️  Will delete upload: "+id+"\n")
			assert.NotContains(t, out, "Will delete upload with no manifest")
			assert.NotContains(t, out, "Will delete interrupted upload")
			assert.Equal(t, before, e.bucketState(t, "x"), "the dry run deleted nothing")
			assert.Equal(t, rooted, e.keys(t, "/x/uploads/"+id))
		})
	}
}

// TestDelete_ARootedManifestUnderTheSlashRootThatCantBeSeenRefuses pins the
// case the #2988 review, round 3, left open. A sync before v0.44.0 to
// s3://b//x/ stored the upload's final manifest under /x//uploads/<id>/. S3
// refuses the read under /x/uploads/, which the read looks under first, so
// it doesn't take the one under /x//uploads/ that S3 let it read
// (manifest.RootedReadRefusedError); the listing of /x/uploads/<id>/ shows
// none there, and the listing of /x//uploads/<id>/, which would show the
// one there, fails. Its ID says it may be there, as the ID of every upload
// such a release began does.
func TestDelete_ARootedManifestUnderTheSlashRootThatCantBeSeenRefuses(t *testing.T) {
	e := newVersionedUploadEmulator(t)
	id := legacyUploadID2988
	legacyRootedUploadAt2988(t, e, false, "/x//uploads/"+id+"/"+manifest.ManifestFileNameGZ, "/x/")
	before := e.bucketState(t, "x")
	denyReadsBy2988(t, func(path string) bool {
		return strings.Contains(path, "//x/uploads/") || strings.Contains(path, "/%2Fx/uploads/")
	}, func(prefix string) bool { return strings.HasPrefix(prefix, "/x//") })

	out, err := runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/x/uploads/"+id, "--region", testRegion, "--dry-run")
	t.Log(out)
	require.Error(t, err, "the delete of a completed upload went on:\n%s", out)
	t.Log(err)
	assert.NotContains(t, out, "⚠️  Will delete upload with no manifest")
	assert.Equal(t, before, e.bucketState(t, "x"))
	assert.Contains(t, err.Error(), "refusing to delete upload "+id+": no final manifest of it is under s3://"+e.bucket+
		"/x, but one may be under s3://"+e.bucket+"//x//uploads/"+id+"/, where a sync before v0.44.0 stored one to s3://"+
		e.bucket+"//x/: S3 refused delete's read of s3://"+e.bucket+"//x/uploads/"+id+"/, which it reads first, so it "+
		"didn't take the one there (")
	assert.Contains(t, err.Error(), "It may be there, as its ID, "+id+", may be one a release before v0.51.0 made")
	assert.Contains(t, err.Error(), "s3:GetObject on arn:aws:s3:::"+e.bucket+"//x/uploads/* and arn:aws:s3:::"+e.bucket+
		"//x//uploads/*, and s3:ListBucket on the prefix /x//uploads/"+id+"/")
}

// TestDelete_AModernUploadUnderARoleScopedToItsPrefixDeletesAsBefore pins
// the #2988 review, round 4, 1. Round 3 refused the delete of every
// interrupted upload, and every one with no manifest, by a role whose
// s3:GetObject covers only x/* and whose s3:ListBucket only the prefix x/,
// the shape pkg/fleet's WriterIAMPolicy mints: S3 refuses it the read of
// /x/uploads/<id>/manifest.json.gz and the listing there, for every upload,
// and no flag overrode the refusal. An upload a release since v0.51.0 began,
// in a dataset only such releases wrote, has nothing there, so it is
// deleted as v0.55.0 deleted it, and the dry run notes, with no warning,
// where it couldn't look: the advice on a left reservation stops at any
// warning, and would stop for every such upload. The role's reads are the
// policy pkg/fleet mints, as it is minted (mintedReads2988), and the same
// written by hand; a role that may list the bucket finds nothing there, and
// notes nothing.
func TestDelete_AModernUploadUnderARoleScopedToItsPrefixDeletesAsBefore(t *testing.T) {
	type role struct {
		name     string
		reads    func(t *testing.T, e *uploadEmulator)
		wantNote bool // S3 refuses the listing under /x/uploads/<id>/
	}
	roles := []role{
		{"the writer policy pkg/fleet mints", func(t *testing.T, e *uploadEmulator) { mintedReads2988(t, e.bucket) }, true},
		{"s3:GetObject on x/*, s3:ListBucket on the prefix x/", func(t *testing.T, _ *uploadEmulator) {
			denyRootedReads2988(t, true)
		}, true},
		{"s3:GetObject on x/*, s3:ListBucket on the bucket", func(t *testing.T, _ *uploadEmulator) {
			denyRootedReads2988(t, false)
		}, false},
	}
	for _, r := range roles {
		for _, tc := range []struct {
			name, header string
			partial      bool // interrupted, as v0.55.0 leaves it: a partial manifest under x/uploads/<id>/
		}{
			{name: "interrupted", header: "Will delete interrupted upload: ", partial: true},
			{name: "no manifest", header: "Will delete upload with no manifest: "},
		} {
			t.Run(r.name+"/"+tc.name, func(t *testing.T) {
				e := newVersionedUploadEmulator(t)
				src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2988 a\n", "b.txt": "cargoship-test 2988 b\n"})
				_, err := e.upload(t, src, "x", "--direct-upload=true")
				require.NoError(t, err)
				id := e.newUploadID(t, "x")
				require.False(t, manifest.MayPredateV051UploadID(id), id)
				final := manifest.UploadKey("x", id, manifest.ManifestFileNameGZ)
				body := e.objectBody(t, final)
				e.removeManifest(t, "x", id)
				if tc.partial {
					e.put2141(t, manifest.UploadKey("x", id, manifest.PartialManifestFileNameGZ), body)
				}
				r.reads(t, e)

				url := "s3://" + e.bucket + "/x/uploads/" + id
				out, err := runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--dry-run")
				t.Log(out)
				require.NoError(t, err, out)
				assert.Contains(t, out, "⚠️  "+tc.header+id)
				assert.Equal(t, 1, strings.Count(out, "⚠️"), "no warning but its header:\n%s", out)
				if !r.wantNote {
					assert.NotContains(t, out, "Rooted roots:", "the listing there shows nothing of it")
				} else {
					assert.Contains(t, out, "   Rooted roots:     s3://"+e.bucket+"//x/uploads/"+id+"/, where a release "+
						"before v0.52.0 stored an upload to s3://"+e.bucket+"//x")
					assert.Contains(t, out, "its ID has the shape each release since v0.51.0 makes (16 hex digits after its "+
						"date), and none stores anything of an upload there; nor does a manifest under s3://"+e.bucket+"/x "+
						"record the prefix \"/x\" or a format a release before v0.51.0 wrote")
				}

				out, err = runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--yes")
				t.Log(out)
				require.NoError(t, err, out)
				assert.Contains(t, out, "Deletion complete!")
				assert.Empty(t, e.keys(t, "x/uploads/"+id))
			})
		}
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
