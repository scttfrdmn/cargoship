//go:build integration

package cmd

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// putDenyingEndpoint points the CLI at a proxy in front of the emulator that
// answers every PUT of an object whose path ends in suffix with the 403
// AccessDenied S3 returns, and counts them.
func putDenyingEndpoint(t *testing.T, suffix string) *atomic.Int64 {
	t.Helper()
	target, err := url.Parse(substrateURL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	var denied atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, suffix) {
			denied.Add(1)
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code>` +
				`<Message>Access Denied</Message></Error>`))
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("AWS_ENDPOINT_URL", srv.URL)
	return &denied
}

// TestUpload_FailedDirectUploadLeavesNothing pins #1338. A failed (not
// interrupted) direct upload deleted nothing: the direct uploader never
// tracked its keys, so cleanup found none and returned before it added the
// partial manifest. Every stored file object and the partial manifest stayed
// in S3, billed, with no final manifest for `delete` to find, while the local
// resume state was deleted.
func TestUpload_FailedDirectUploadLeavesNothing(t *testing.T) {
	e := newUploadEmulator(t)
	files := map[string]string{}
	for i := 1; i <= 6; i++ {
		files[fmt.Sprintf("f%d.txt", i)] = fmt.Sprintf("cargoship-test direct cleanup %d\n", i)
	}
	src := writeSourceTree(t, files)
	const prefix = "direct-failed-cleanup"
	denied := putDenyingEndpoint(t, "/files/f6.txt")

	_, err := e.upload(t, src, prefix, "--force-direct-upload")
	require.Error(t, err, "a direct upload with a refused PUT must fail")
	require.Positive(t, denied.Load(), "f6.txt's PUT must have been refused")
	assert.Empty(t, e.keys(t, prefix), "a failed direct upload must leave nothing under uploads/<id>/")
}
