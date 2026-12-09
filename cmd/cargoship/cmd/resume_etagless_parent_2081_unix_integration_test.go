//go:build integration && unix

package cmd

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestResume_AParentRewrittenOnAStoreWhoseListingsGiveNoETags pins #2081.
// On a store whose listings give no ETags, as some S3-compatible stores, and
// proxies in front of S3, don't give them, an `upload --incremental` saved a
// snapshot of the version it builds on that held "" for its manifest, and a
// resume compared that with its own listing's "". A rewrite of the parent's
// manifest between the interruption and the resume, as a `dataset prune`
// compaction or a `balance --execute` makes, wasn't seen: the resume
// recorded the version on a manifest nothing judged. The snapshot now holds
// the ETag the upload's HEAD of the manifest gave, and the resume HEADs it
// again: a rewrite of another size or of its size is refused, as one of a
// store that lists ETags is, and an unchanged parent is no rewrite. #2101
// review: a role that may neither read nor HEAD the manifest has its size
// and the time it was listed as last modified held instead, so a rewrite
// of its size is refused too, and an unchanged parent isn't.
func TestResume_AParentRewrittenOnAStoreWhoseListingsGiveNoETags(t *testing.T) {
	compact := func(t *testing.T, e *uploadEmulator, v twoVersions, _ string) {
		for _, pc := range parentChanges {
			if strings.Contains(pc.name, "manifest is rewritten") {
				require.NoError(t, pc.act(t, e, v.prefix, v.parent)())
				return
			}
		}
		require.FailNow(t, "no parentChanges row rewrites the manifest")
	}
	atItsSize := func(t *testing.T, e *uploadEmulator, _ twoVersions, key string) { atItsSize2081(t, e, key) }
	for i, c := range []struct {
		name    string
		denied  bool // the role may neither read nor HEAD the parent's manifest
		rewrite func(t *testing.T, e *uploadEmulator, v twoVersions, key string)
	}{
		{"unchanged", false, nil},
		{"rewritten, as a prune compacts it", false, compact},
		{"rewritten at its size", false, atItsSize},
		{"read denied, unchanged", true, nil},
		{"read denied, rewritten at its size", true, atItsSize},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			v := newTwoVersions(t, e, fmt.Sprintf("resume-etagless-2081-%d", i))
			rewriteVersion(t, v.src, "v3")
			prev := e.prevManifestFile(t, v.prefix, v.parent)
			key := manifest.UploadKey(v.prefix, v.parent, manifest.ManifestFileNameGZ)
			strip, stripped := newETagStripper2014(t, substrateURL, "/"+e.bucket+"/"+key, "")
			endpoint := strip
			if c.denied {
				endpoint = denyingReads2081(t, strip, e.bucket, manifest.ManifestObjectKeys(v.prefix, v.parent))
			}
			id := e.interruptedUploadCmdVia(t, endpoint, v.src, v.prefix, "--incremental", "--prev-manifest", prev,
				"--direct-upload=false")
			require.Positive(t, stripped.Load(), "the store's listings gave no ETags")
			snap, err := resume.LoadParentSnapshot(id)
			require.NoError(t, err)
			require.NotNil(t, snap, "the upload saved a snapshot of its parent")
			require.Contains(t, snap.Objects, key)
			require.Empty(t, snap.Objects[key], "the listing gave no ETag of the parent's manifest")
			if c.denied {
				require.Contains(t, snap.Unlisted, key)
				require.Empty(t, snap.Unlisted[key].ETag, "no read or HEAD of the parent's manifest gave an ETag")
			}
			if c.rewrite != nil {
				c.rewrite(t, e, v, key)
			}
			before := e.keys(t, v.prefix+"/uploads/"+id)

			t.Setenv("AWS_ENDPOINT_URL", endpoint)
			cargoconfig.ClearGlobalCache()
			t.Cleanup(cargoconfig.ClearGlobalCache)
			resumeCmd := func() (string, error) { return runResumeCmd(t, id) }
			if c.denied {
				// `cargoship resume` reads the parent's manifest to work out
				// again what the upload stores; `upload --resume` takes the
				// --prev-manifest file, as for a role that may not read it.
				resumeCmd = func() (string, error) {
					return e.upload(t, v.src, v.prefix, "--resume", "--incremental", "--prev-manifest", prev,
						"--direct-upload=false")
				}
			}
			out, err := resumeCmd()
			if c.rewrite == nil {
				require.NoError(t, err, "a listing without ETags is no rewrite: %s", out)
				assert.Contains(t, versionsUnder(t, e, v.prefix), id, "the version is recorded")
				assert.NotContains(t, out, "can't be told from it", "a HEAD, or the time listed, tells the manifest unchanged")
				return
			}
			require.Error(t, err, "a resume must not record a version on a parent rewritten since the upload started: %s", out)
			var changed *parentChangedError
			assert.True(t, errors.As(err, &changed), "%v", err)
			assert.ErrorContains(t, err, v.parent)
			assert.ErrorContains(t, err, "was rewritten")
			assert.NotContains(t, versionsUnder(t, e, v.prefix), id, "no version is recorded")
			assert.ElementsMatch(t, before, e.keys(t, v.prefix+"/uploads/"+id), "nothing is uploaded or deleted")
		})
	}
}

// denyingReads2081 is a proxy in front of upstream that answers a GET or a
// HEAD of each of keys in bucket with a 403 AccessDenied, as S3 answers a
// role that may neither read nor HEAD them, and forwards everything else.
func denyingReads2081(t *testing.T, upstream, bucket string, keys []string) string {
	t.Helper()
	target, err := url.Parse(upstream)
	require.NoError(t, err)
	paths := make([]string, len(keys))
	for i, k := range keys {
		paths[i] = "/" + bucket + "/" + k
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if (r.Method == http.MethodGet || r.Method == http.MethodHead) && slices.Contains(paths, r.URL.Path) {
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusForbidden)
			if r.Method == http.MethodGet {
				_, _ = fmt.Fprint(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code><Message>Access Denied</Message></Error>`)
			}
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}
