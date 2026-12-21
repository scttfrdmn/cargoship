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
// It is only the shape of a balance, for a refusal test: a version it
// re-keys doesn't restore (the copy's checksum isn't what the manifest
// records), so no test asserts a restore after it; balanceVia runs a real
// one.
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
// them. A balance --execute in between re-keyed an entry of a version the
// guard had judged, and the compaction was built from, and stored, a
// manifest state the guard never saw. The compaction now refuses a version
// whose manifest isn't the one prune listed: the prune fails, says to run it
// again, and stores no compaction and deletes nothing. The #2525 review: the
// compacted version itself is compared too (T1), and so is a version a
// release before v0.44.0 stored at "<prefix>//uploads/" (#1012), which a
// balance moves to the normalized key, removing the one prune listed (G1):
// the compaction read it at another key, and didn't compare it.
func TestPrune_RefusesAVersionABalanceRekeyedAfterItsGuard(t *testing.T) {
	for _, tc := range []struct {
		name string
		// at is the index in the chain of the version re-keyed: 1, an
		// ancestor of the compacted version, or 2, that version itself.
		at     int
		legacy bool
	}{
		{name: "an ancestor", at: 1},
		{name: "the compacted version", at: 2},
		{name: "a legacy ancestor, balanced", at: 1, legacy: true},
		{name: "the legacy compacted version, balanced", at: 2, legacy: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			prefix := fmt.Sprintf("prune-rekeyed-2470-%d", tc.at)
			var ids []string
			var dataset string
			rekey := func(id string) (string, error) { return "", rekey2470(e, prefix, id) }
			if tc.legacy {
				prefix += "-legacy"
				balanceSettings(t)
				_, ids, dataset = legacyChangingChain(t, e, prefix, 3, 2) // #2629: two files to move
				rekey = func(id string) (string, error) { return e.balanceVia(prefix, id, http.DefaultTransport) }
			} else {
				src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2470 a, v1\n",
					"b.txt": "cargoship-test 2470 b\n"})
				ids = syncedVersions1849(t, e, src, prefix, 3)
				dataset = e.manifestOf(t, prefix, ids[2]).DatasetID
			}
			require.NotEmpty(t, dataset)
			v1, v2, v3, changed := ids[0], ids[1], ids[2], ids[tc.at]

			// The second read of the version's manifest at its normalized
			// key is after the listing the guard judges: it is re-keyed
			// before S3 answers it. A legacy version's listing read found
			// nothing there, and read it at the legacy key.
			at := "/" + e.bucket + "/" + manifest.UploadKey(prefix, changed, manifest.ManifestFileNameGZ)
			target, err := url.Parse(substrateURL)
			require.NoError(t, err)
			proxy := httputil.NewSingleHostReverseProxy(target)
			var mu sync.Mutex
			reads, rekeyed := 0, false
			var rekeyOut string
			var rekeyErr error
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet && r.URL.Path == at {
					mu.Lock()
					reads++
					if reads == 2 && !rekeyed {
						rekeyed = true
						rekeyOut, rekeyErr = rekey(changed)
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
			require.NoError(t, rekeyErr, "the balance: %s", rekeyOut)
			mu.Unlock()
			if tc.legacy {
				requireMovedFiles(t, rekeyOut)
				require.Contains(t, rekeyOut, "Removed the pre-#1012 manifest", "the balance moved the manifest")
			}
			require.Error(t, err, out)
			if changed == v3 {
				assert.Contains(t, err.Error(), "its manifest changed while prune compacted upload "+v3)
			} else {
				assert.Contains(t, err.Error(), "the manifest of version "+v2+", which compacting upload "+v3+
					" merges, changed after prune checked it")
			}
			assert.Contains(t, err.Error(), "upload "+changed+"'s manifest isn't the one prune checked")
			assert.Equal(t, v2, e.manifestOf(t, prefix, v3).PreviousManifestID, "v3 still builds on v2: no compaction is stored")
			assert.Equal(t, v2, e.manifestOf(t, prefix, v2).UploadID, "v2 isn't deleted")
			assert.Equal(t, v1, e.manifestOf(t, prefix, v1).UploadID, "v1 isn't deleted")
			for _, k := range e.keys(t, prefix) {
				assert.NotContains(t, k, manifest.CompactionBackupSuffix, "no compaction backup is stored")
			}
		})
	}
}
