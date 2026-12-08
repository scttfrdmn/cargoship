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

	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// frozenGetProxy fronts the emulator, which doesn't model archive retrieval,
// and answers each GET of the seeded chunk as S3 answers one of an archived
// object that isn't restored: 403 InvalidObjectState, naming the object's
// storage class and, for INTELLIGENT_TIERING, its access tier. It counts the
// RestoreObject requests it is sent, each a billed retrieval.
func frozenGetProxy(t *testing.T, class s3types.StorageClass, tier string) (string, *atomic.Int64) {
	t.Helper()
	target, err := url.Parse(substrateURL)
	require.NoError(t, err)
	rp := httputil.NewSingleHostReverseProxy(target)
	var restores atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Query().Has("restore"):
			restores.Add(1)
			w.WriteHeader(http.StatusAccepted)
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/shard-0/chunk-0.tar.zst"):
			accessTier := ""
			if tier != "" {
				accessTier = "<AccessTier>" + tier + "</AccessTier>"
			}
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusForbidden)
			_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?>`+
				`<Error><Code>InvalidObjectState</Code><Message>The operation is not valid for the object's storage class</Message>`+
				`<StorageClass>%s</StorageClass>%s<RequestId>cargoship-test-2047</RequestId></Error>`, class, accessTier)
		default:
			rp.ServeHTTP(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv.URL, &restores
}

// TestDownload_AFrozenChunkSaysToRestoreItFirst pins #2047 (#1621 item 7).
// download has no Glacier pre-flight, so a file in an archived chunk fails
// at the chunk's GET: loudly, and nothing is spent. But its reason was S3's
// raw InvalidObjectState, under "restore failed", and nothing said that
// cargoship restore thaws the chunk. The reason now names the chunk's
// storage class, or its INTELLIGENT_TIERING tier, and says to run cargoship
// restore first; the error says "download".
func TestDownload_AFrozenChunkSaysToRestoreItFirst(t *testing.T) {
	for _, c := range []struct {
		class s3types.StorageClass
		tier  string
		want  []string
	}{
		{s3types.StorageClassGlacier, "", []string{"the GLACIER storage class"}},
		{s3types.StorageClassDeepArchive, "", []string{"the DEEP_ARCHIVE storage class"}},
		{s3types.StorageClassIntelligentTiering, string(s3types.IntelligentTieringAccessTierArchiveAccess),
			[]string{"INTELLIGENT_TIERING, in its Archive Access tier", "back to the Frequent Access tier"}},
	} {
		t.Run(string(c.class), func(t *testing.T) {
			s3URL, filePath := seedFrozenArchiveIn(t, c.class)
			proxy, restores := frozenGetProxy(t, c.class, c.tier)
			t.Setenv("AWS_ENDPOINT_URL", proxy)
			t.Setenv("AWS_ACCESS_KEY_ID", "test")
			t.Setenv("AWS_SECRET_ACCESS_KEY", "test")

			out, err := runOut(t, NewDownloadCmd(), s3URL, t.TempDir(), "--files", filePath, "--region", testRegion)
			require.Error(t, err, "the file's chunk is archived:\n%s", out)
			msg := err.Error()
			assert.Contains(t, msg, "download failed: 0 of 1 file(s) downloaded")
			assert.NotContains(t, msg, "restore failed")
			for _, w := range c.want {
				assert.Contains(t, msg, w)
			}
			assert.Contains(t, msg, "can't be read until it is restored")
			assert.Contains(t, msg, "run cargoship restore first")
			assert.NotContains(t, msg, "operation error S3", "S3's raw error is replaced by what to do")
			assert.Zero(t, restores.Load(), "download requests no retrieval")
		})
	}
}
