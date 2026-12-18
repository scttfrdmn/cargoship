//go:build integration

package cmd

import (
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// refuseListings2521 puts a proxy in front of the endpoint the CLI uses,
// which answers each listing refuse picks, by its prefix, with 403
// AccessDenied.
func refuseListings2521(t *testing.T, refuse func(prefix string) bool) {
	t.Helper()
	target, err := url.Parse(os.Getenv("AWS_ENDPOINT_URL"))
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if q := r.URL.Query(); q.Has("list-type") && refuse(q.Get("prefix")) {
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code>` +
				`<Message>cargoship-test 2521: the listing is refused</Message></Error>`))
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("AWS_ENDPOINT_URL", srv.URL)
}

// TestDelete_NamesTheCopyOfAnInterruptedUploadItDeletes pins #2521. A copy of
// an interrupted upload under another upload ID has a partial manifest that
// records the original's ID, which --allow-relocated doesn't re-key, as it
// re-keys a final manifest. Delete of the copy, with --allow-relocated,
// deletes only the copy's own objects, but its summary said "Will delete
// interrupted upload: <the original's ID>", where the user checks what is
// deleted, and so did a failure that stopped it before it deleted anything
// (the #2567 review): a user it sent to fix the access to an upload's
// objects was sent to the original's. Each names the copy, and the upload
// its partial manifest records, which the delete doesn't touch.
func TestDelete_NamesTheCopyOfAnInterruptedUploadItDeletes(t *testing.T) {
	const copyID = "20261217-2521000000c0ffee"
	// copyOf stores an interrupted upload under prefix and a copy of it
	// under copyID, and returns the original's ID and both roots.
	copyOf := func(t *testing.T, e *uploadEmulator, prefix string) (id, orig, copied string) {
		t.Helper()
		m, _ := e.uploadChunked(t, prefix)
		e.interruptUpload(t, prefix, m.UploadID)
		orig, copied = prefix+"/uploads/"+m.UploadID, prefix+"/uploads/"+copyID
		for _, k := range e.keys(t, orig) {
			e.put2141(t, copied+strings.TrimPrefix(k, orig), e.objectBody(t, k))
		}
		require.NotEmpty(t, e.keys(t, copied))
		staleListing(t, nil)
		return m.UploadID, orig, copied
	}
	named := func(id string) string {
		return copyID + " (its partial manifest was copied or moved from upload " + id + ", which is not touched)"
	}

	t.Run("the summary", func(t *testing.T) {
		e := newUploadEmulator(t)
		id, orig, copied := copyOf(t, e, "delete-relocated-partial-2521")
		before := e.keys(t, orig)

		url := "s3://" + e.bucket + "/" + copied
		for _, args := range [][]string{{"--dry-run"}, {"--yes"}} {
			out, err := runOut(t, NewDeleteCmd(), append([]string{url, "--region", testRegion, "--allow-relocated"}, args...)...)
			require.NoError(t, err, "%v:\n%s", args, out)
			assert.Contains(t, out, "\n⚠️  Will delete interrupted upload: "+named(id)+"\n", "%v", args)
			assert.NotContains(t, out, "Will delete interrupted upload: "+id, "%v", args)
		}
		assert.Empty(t, e.keys(t, copied), "the copy's objects are deleted")
		assert.Equal(t, before, e.keys(t, orig), "the original's are left")
	})

	// The listing of the copy's objects, delete's second of the copy's root
	// (the first finds its partial manifest), fails.
	// delete.go has three more such failures; none makes a request for a
	// copy's partial manifest, whose files are the original's, under the
	// original's root (see the PR).
	t.Run("a listing that fails", func(t *testing.T) {
		e := newUploadEmulator(t)
		id, orig, copied := copyOf(t, e, "delete-relocated-partial-2521-refused")
		var mu sync.Mutex
		seen := 0
		refuseListings2521(t, func(prefix string) bool {
			mu.Lock()
			defer mu.Unlock()
			if prefix != copied+"/" {
				return false
			}
			seen++
			return seen > 1
		})
		before, copies := e.keys(t, orig), e.keys(t, copied)

		out, err := runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/"+copied, "--region", testRegion, "--allow-relocated",
			"--yes")
		require.Error(t, err, out)
		assert.ErrorContains(t, err, "unable to list the objects of upload "+named(id)+", so nothing was deleted: ")
		assert.NotContains(t, err.Error(), "upload "+id+", so nothing was deleted")
		assert.Equal(t, copies, e.keys(t, copied), "nothing of the copy's is deleted")
		assert.Equal(t, before, e.keys(t, orig), "nor of the original's")
	})
}
