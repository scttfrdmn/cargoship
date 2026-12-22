//go:build integration

package cmd

import (
	"fmt"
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

// TestVerify_ChecksTheMergedFilesOfAChainOnlyWithDeep pins #2689 review
// round 6. Round 5 had verify without --deep download and check each file
// a prune before v0.52.0 merged into a version, so it charged a GET and the
// egress of each, failed on one in GLACIER or DEEP_ARCHIVE, or on a passing
// error, and read through the raw client, not the storage guard. verify and
// verify --quick read no data now, as in v0.54.0, and say how many such
// files the dataset holds; --deep checks them, on the chain's merged view.
// The head of the fixture, v3, is built on v2, the version the prune
// compacted, which names v1's data.bin: given other bytes, of its size,
// --deep fails and names it, and an archived one is reported as archived.
func TestVerify_ChecksTheMergedFilesOfAChainOnlyWithDeep(t *testing.T) {
	const note = "ℹ️  Merged files: 1 file a prune before v0.52.0 merged into this dataset from an older upload is " +
		"checked against its recorded SHA-256 when it is read, and verify --deep checks it now"
	setup := func(t *testing.T) (e *uploadEmulator, url, victim string) {
		t.Helper()
		e = newUploadEmulator(t)
		prefix, ids := e.replayCleanedCompacted2689(t)
		victim = "archives/dataset/uploads/" + ids[0] + "/files/data.bin"
		e.putObject(t, victim, strings.Repeat("x", len(e.object(t, victim))))
		return e, "s3://" + e.bucket + "/" + prefix + "/uploads/" + ids[2], victim
	}

	t.Run("wrong bytes", func(t *testing.T) {
		e, url, victim := setup(t)
		gets := mergedGets2689(t, e.bucket, victim, false)
		for _, args := range [][]string{{url}, {url, "--quick"}} {
			out, err := runOut(t, NewVerifyCmd(), append(args, "--region", testRegion)...)
			require.NoError(t, err, "verify %v reads no data:\n%s", args[1:], out)
			assert.Contains(t, out, note)
			assert.Zero(t, gets.Load(), "verify %v read the merged file", args[1:])
		}

		out, err := runOut(t, NewVerifyCmd(), url, "--deep", "--region", testRegion)
		require.Error(t, err, out)
		assert.Contains(t, out, "data.bin CORRUPTED: stored bytes do not match the per-file checksum")
		assert.NotContains(t, out, note, "--deep checks them")
		assert.Positive(t, gets.Load(), "--deep read the merged file")
	})

	t.Run("archived", func(t *testing.T) {
		e, url, victim := setup(t)
		gets := mergedGets2689(t, e.bucket, victim, true)
		out, err := runOut(t, NewVerifyCmd(), url, "--region", testRegion)
		require.NoError(t, err, out)
		assert.Contains(t, out, note)
		assert.Zero(t, gets.Load(), "verify read the merged file")

		out, err = runOut(t, NewVerifyCmd(), url, "--deep", "--region", testRegion)
		require.Error(t, err, out)
		assert.Contains(t, out, "data.bin ARCHIVED")
		assert.Contains(t, out, "can't be read until they are restored")
		assert.NotContains(t, out, "CORRUPTED")
	})
}
