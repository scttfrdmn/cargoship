//go:build integration

package cmd

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
)

// mergedGets2689 fronts the emulator and counts the GETs of key, the
// object of a file a prune merged into a version. With frozen, it answers
// each as S3 answers a GET of an object in GLACIER that isn't restored.
func mergedGets2689(t *testing.T, bucket, key string, frozen bool) *atomic.Int64 {
	t.Helper()
	target, err := url.Parse(substrateURL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	var gets atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/"+bucket+"/"+key {
			gets.Add(1)
			if frozen {
				w.Header().Set("Content-Type", "application/xml")
				w.WriteHeader(http.StatusForbidden)
				_, _ = fmt.Fprint(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>InvalidObjectState</Code>`+
					`<Message>The operation is not valid for the object's storage class</Message>`+
					`<StorageClass>GLACIER</StorageClass><RequestId>cargoship-test-2689</RequestId></Error>`)
				return
			}
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	useEndpoint(t, srv.URL)
	return &gets
}
