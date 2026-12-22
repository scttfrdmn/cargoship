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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// hideSSE2641 routes the commands a test runs through a proxy of the
// emulator that answers a HEAD of key with no SSE headers, as a store that
// reports no encryption answers it.
func hideSSE2641(t *testing.T, key string) {
	t.Helper()
	target, err := url.Parse(substrateURL)
	require.NoError(t, err)
	rp := httputil.NewSingleHostReverseProxy(target)
	rp.ModifyResponse = func(r *http.Response) error {
		if r.Request.Method == http.MethodHead && strings.HasSuffix(r.Request.URL.Path, "/"+key) {
			for h := range r.Header {
				if strings.HasPrefix(strings.ToLower(h), "x-amz-server-side-encryption") {
					r.Header.Del(h)
				}
			}
		}
		return nil
	}
	srv := httptest.NewServer(rp)
	t.Cleanup(srv.Close)
	t.Setenv("AWS_ENDPOINT_URL", srv.URL)
}

// TestBalance_RefusesToStoreAsAManifestStoredUnknown pins the #2641 review,
// round 5, B4: a run a trust flag let a manifest through stores what it
// writes of it as that manifest is stored (balanceStoredAs). A HEAD that
// reports no encryption gave the zero StoredSSE, which stores it as the
// bucket stores objects by default, under the bucket's KMS key here: a
// manifest a read took as genuine only on request, stored as CargoShip
// stores a genuine one, which every read after trusted with no flag.
// --execute refuses it, exit 1, with nothing changed, and a dry run and
// --repair without --execute say it would.
func TestBalance_RefusesToStoreAsAManifestStoredUnknown(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	const prefix = "balance2641unknown"
	files := map[string]string{"old.txt": "cargoship-test 2641 unknown old\n"}
	src := writeSourceTree(t, files)
	store := func(args ...string) string {
		t.Helper()
		known := uploadIDs(e.keys(t, prefix), prefix)
		out, err := e.upload(t, src, prefix, append([]string{"--direct-upload=false", "--shard-count", "4"}, args...)...)
		require.NoError(t, err, out)
		return e.newUploadID(t, prefix, known...)
	}
	parent := store()
	for i := range 12 {
		name := fmt.Sprintf("f%03d.dat", i)
		files[name] = fmt.Sprintf("cargoship-test 2641 unknown %d %s\n", i, time.Now())
		touchFile(t, src, name, files[name], time.Now().Add(-time.Hour))
	}
	child := store("--incremental", "--prev-manifest", e.prevManifestFile(t, prefix, parent))
	// The parent's manifest stored again recording its data under a key it
	// isn't under, which a read refuses, and the flag lets through.
	pm, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, parent)
	require.NoError(t, err)
	pm.Encryption = &manifest.EncryptionMetadata{DataKMSKeyID: e.newKey(t)}
	e.storeOutsideKMS2614(t, pm)
	key := e.newKey(t)
	e.defaultKMS2641(t, key)
	alg, _ := e.manifestSSE2614(t, prefix, child)
	require.NotEqual(t, "aws:kms", alg, "the test needs the manifest stored outside KMS")
	hideSSE2641(t, manifest.UploadKey(prefix, child, manifest.ManifestFileNameGZ))
	before := e.keys(t, prefix)

	for _, args := range [][]string{{"--dry-run", "--threshold", "1.01"}, {"--repair"}} {
		out, err := e.balance(t, prefix, child, nil, append(args, "--trust-plaintext-manifest")...)
		t.Log(out)
		require.Error(t, err, "%v: the run would be refused:\n%s", args, out)
		assert.Equal(t, ExitError, ExitCode(err), "%v", args)
		assert.Contains(t, out, "would be REFUSED", "%v", args)
		assert.Contains(t, out, "S3 reports no encryption for", "%v", args)
	}
	for _, args := range [][]string{{"--execute", "--yes", "--threshold", "1.01"}, {"--repair", "--execute"}} {
		out, err := e.balance(t, prefix, child, nil, append(args, "--trust-plaintext-manifest")...)
		t.Log(out)
		require.Error(t, err, "%v: balance must not store it as the bucket stores objects:\n%s", args, out)
		assert.Equal(t, ExitError, ExitCode(err), "%v", args)
		assert.ErrorContains(t, err, "S3 reports no encryption for", "%v", args)
		assert.Equal(t, before, e.keys(t, prefix), "%v: nothing written or deleted", args)
		after, _ := e.manifestSSE2614(t, prefix, child)
		assert.Equal(t, alg, after, "%v: the manifest is as it was", args)
	}
}
