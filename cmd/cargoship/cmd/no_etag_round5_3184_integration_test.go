//go:build integration

package cmd

import (
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"testing"

	"github.com/stretchr/testify/require"
)

// etagStrippingProxy3184 fronts the emulator for the commands a test runs
// as a store that gives no ETag in its answer to each request strip is true
// of.
func etagStrippingProxy3184(t *testing.T, strip func(*http.Request) bool) {
	t.Helper()
	target, err := url.Parse(substrateURL)
	require.NoError(t, err)
	rp := httputil.NewSingleHostReverseProxy(target)
	rp.ModifyResponse = func(resp *http.Response) error {
		if strip(resp.Request) {
			resp.Header.Del("ETag")
		}
		return nil
	}
	srv := httptest.NewServer(rp)
	t.Cleanup(srv.Close)
	t.Setenv("AWS_ENDPOINT_URL", srv.URL)
}
