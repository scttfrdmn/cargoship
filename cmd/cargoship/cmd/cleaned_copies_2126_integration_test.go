//go:build integration

package cmd

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// stored2126 reports whether a HEAD of key finds an object.
func (e *uploadEmulator) stored2126(t *testing.T, key string) bool {
	t.Helper()
	_, err := e.s3.HeadObject(context.Background(), &s3.HeadObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key)})
	if manifest.IsNotFound(err) {
		return false
	}
	require.NoError(t, err, "HEAD %s", key)
	return true
}

// listings2126 counts the LISTs the commands make through listingProxy2126.
type listings2126 struct {
	mu   sync.Mutex
	full map[string]int // by prefix, each LIST that asks for more than one key
}

// listingProxy2126 points the commands (useEndpoint) at a proxy in front of
// the emulator that counts each ListObjectsV2 by its prefix and refuses, with
// 403 AccessDenied, each of a prefix that starts with deny, as S3 refuses a
// role whose s3:ListBucket has an s3:prefix condition on the prefix as typed
// a listing under the prefix cleaned. An empty deny refuses none.
func listingProxy2126(t *testing.T, deny string) *listings2126 {
	t.Helper()
	target, err := url.Parse(substrateURL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	l := &listings2126{full: map[string]int{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if q := r.URL.Query(); r.Method == http.MethodGet && q.Get("list-type") == "2" {
			p := q.Get("prefix")
			if deny != "" && strings.HasPrefix(p, deny) {
				w.Header().Set("Content-Type", "application/xml")
				w.WriteHeader(http.StatusForbidden)
				_, _ = fmt.Fprint(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code><Message>Access Denied</Message></Error>`)
				return
			}
			if q.Get("max-keys") != "1" {
				l.mu.Lock()
				l.full[p]++
				l.mu.Unlock()
			}
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	useEndpoint(t, srv.URL)
	return l
}
