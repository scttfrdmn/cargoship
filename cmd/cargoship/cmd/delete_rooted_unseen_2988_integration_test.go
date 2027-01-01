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
					assertRootedNote2988(t, out, e.bucket, id, tc.partial)
				}

				out, err = runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--yes")
				t.Log(out)
				require.NoError(t, err, out)
				assert.Contains(t, out, "Deletion complete!")
				assert.Empty(t, e.keys(t, "x/uploads/"+id))
				if r.wantNote {
					assertRootedNote2988(t, out, e.bucket, id, tc.partial)
					if !tc.partial {
						result := out[strings.Index(out, "Deletion complete!"):]
						assert.Contains(t, result, "   Rooted roots:     s3://"+e.bucket+"//x/uploads/"+id+"/ isn't listed, as "+
							"S3 refused it; so any objects a release before v0.52.0 stored of the upload there weren't looked "+
							"at, and weren't deleted", "beside the result")
					}
				}
			})
		}
	}
}

// assertRootedNote2988 checks the note a delete of upload id, in bucket,
// with its rooted listing refused, printed in out: where it couldn't look,
// and, #3166 review round 2, only what was checked. With MayPredateV051UploadID
// gone, it said "Nothing of upload X is there", for the ID's shape, which
// nothing checked any more. partial is an interrupted upload's, whose note is
// of the read of a final manifest there.
func assertRootedNote2988(t *testing.T, out, bucket, id string, partial bool) {
	t.Helper()
	at := "   Rooted roots:     s3://" + bucket + "//x/uploads/" + id + "/, where a release before v0.52.0 stored an upload " +
		"to s3://" + bucket + "//x"
	assert.Contains(t, out, at)
	if partial {
		assert.Contains(t, out, at+": S3 refused delete's read of a final manifest of upload "+id+" there, and the "+
			"listing there (")
		assert.Contains(t, out, "). So whether a final manifest of it is there isn't known, and nothing there was deleted")
	} else {
		assert.Contains(t, out, at+", isn't listed: S3 refused it (")
		assert.Contains(t, out, "). So any objects a release before v0.52.0 stored of upload "+id+" there weren't "+
			"looked at, and weren't deleted")
	}
	for _, claim := range []string{"Nothing of upload", "None is there", "nothing of the upload is there", "has the shape",
		"given by hand", "none stores anything"} {
		assert.NotContains(t, out, claim, "the note says only what was checked")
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
