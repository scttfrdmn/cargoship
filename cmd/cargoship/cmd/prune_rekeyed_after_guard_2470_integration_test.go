//go:build integration

package cmd

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// rekey2470 moves a.txt of upload id to another object, as a balance
// --execute re-keys an entry: it copies the object that holds it to a new
// key, points the file's entry at it, and stores the manifest again. It runs
// in the proxy's handler, so it returns its failure for the test to report.
func rekey2470(e *uploadEmulator, prefix, id string) error {
	ctx := context.Background()
	m, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, id)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(m.Files, func(f manifest.FileEntry) bool { return strings.HasSuffix(f.Path, "a.txt") })
	if i < 0 {
		return fmt.Errorf("upload %s holds no a.txt", id)
	}
	f := &m.Files[i]
	moved := f.S3Key + ".rebalanced"
	if _, err := e.s3.CopyObject(ctx, &s3.CopyObjectInput{Bucket: aws.String(e.bucket),
		Key:        aws.String(manifest.ResolveObjectKey(m.Prefix, m.Bucket, moved)),
		CopySource: aws.String(e.bucket + "/" + manifest.ResolveObjectKey(m.Prefix, m.Bucket, f.S3Key))}); err != nil {
		return err
	}
	f.S3Key = moved
	return m.UploadToS3(ctx, e.s3, true)
}

// TestPrune_RefusesAVersionABalanceRekeyedAfterItsGuard pins #2470. prune
// runs #2432's misbalanced guard over each version it removes or compacts,
// as it listed them, and then compactVersion reads them again to merge
// them. A balance --execute in between re-keyed an entry of v2 the guard had
// judged, and the compaction was built from, and stored, a manifest state
// the guard never saw. The compaction now refuses a version whose manifest
// isn't the one prune listed: the prune fails, says to run it again, and
// stores no compaction and deletes nothing.
func TestPrune_RefusesAVersionABalanceRekeyedAfterItsGuard(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "prune-rekeyed-2470"
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2470 a, v1\n",
		"b.txt": "cargoship-test 2470 b\n"})
	ids := syncedVersions1849(t, e, src, prefix, 3)
	v2, v3 := ids[1], ids[2]
	dataset := e.manifestOf(t, prefix, v3).DatasetID
	require.NotEmpty(t, dataset)

	// The second read of v2's manifest is after the listing the guard
	// judges: balance re-keys v2 before S3 answers it.
	v2Key := "/" + e.bucket + "/" + manifest.UploadKey(prefix, v2, manifest.ManifestFileNameGZ)
	target, err := url.Parse(substrateURL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	var mu sync.Mutex
	reads, rekeyed := 0, false
	var rekeyErr error
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == v2Key {
			mu.Lock()
			reads++
			if reads == 2 && !rekeyed {
				rekeyed = true
				rekeyErr = rekey2470(e, prefix, v2)
			}
			mu.Unlock()
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	useEndpoint(t, srv.URL)

	out, err := e.pruneOut(t, prefix, dataset, "--force")
	mu.Lock()
	require.True(t, rekeyed, "the balance ran between the listing and the compaction: %s", out)
	require.NoError(t, rekeyErr, "the balance")
	mu.Unlock()
	require.Error(t, err, out)
	assert.Contains(t, err.Error(), "its manifest changed while prune compacted upload "+v3)
	assert.Contains(t, err.Error(), "upload "+v2+"'s manifest isn't the one prune checked")
	assert.Equal(t, v2, e.manifestOf(t, prefix, v3).PreviousManifestID, "v3 still builds on v2: no compaction is stored")
	assert.Equal(t, v2, e.manifestOf(t, prefix, v2).UploadID, "v2 isn't deleted")
	for _, k := range e.keys(t, prefix) {
		assert.NotContains(t, k, manifest.CompactionBackupSuffix, "no compaction backup is stored")
	}
}
