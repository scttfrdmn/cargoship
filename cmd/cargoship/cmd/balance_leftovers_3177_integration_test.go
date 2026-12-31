//go:build integration

package cmd

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// lateBalanceManifest answers a balance's write of the manifest at key with
// a reset connection, unforwarded, and keeps the request, so land can store
// it later, as S3 can store a write it got and didn't answer.
type lateBalanceManifest struct {
	next http.RoundTripper
	key  string

	mu   sync.Mutex
	held *http.Request
}

func (l *lateBalanceManifest) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method != http.MethodPut || !strings.HasSuffix(r.URL.Path, "/"+l.key) {
		return l.next.RoundTrip(r)
	}
	body, err := io.ReadAll(r.Body)
	_ = r.Body.Close()
	if err != nil {
		return nil, err
	}
	late := r.Clone(context.Background())
	late.Body = io.NopCloser(bytes.NewReader(body))
	l.mu.Lock()
	if l.held == nil {
		l.held = late
	}
	l.mu.Unlock()
	return nil, errInjected
}

// land stores the write l held.
func (l *lateBalanceManifest) land(t *testing.T) {
	t.Helper()
	l.mu.Lock()
	held := l.held
	l.mu.Unlock()
	require.NotNil(t, held, "the balance must have sent its manifest's write")
	resp, err := l.next.RoundTrip(held)
	require.NoError(t, err)
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode, "the held write is stored late")
}

// TestBalance_RunAgainRemovesWhatAnUnansweredManifestWriteLeft pins the #3177
// review: a balance whose manifest write S3 got and didn't answer keeps its
// new chunks (#3160), and said to run balance again. That left chunks no
// manifest names, billed for good: the new chunks, if S3 never stored the
// write, since the next balance numbers its own above a fresh offset; the
// chunks it vacated, if S3 stored it, since the run stopped before it
// deleted them. A balance --execute removes them now, once nothing under the
// upload's root has been written for orphanQuietPeriod, and the upload
// restores.
func TestBalance_RunAgainRemovesWhatAnUnansweredManifestWriteLeft(t *testing.T) {
	for i, tc := range []struct {
		name  string
		lands bool
	}{
		{name: "the write lands after the run", lands: true},
		{name: "the write never lands"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			// Two files over four shards are one chunk, which the rebalance
			// vacates.
			const files = 2
			prefix, id := balanceUpload(t, e, fmt.Sprintf("leftovers-3177-%d", i), files, 16*1024, 4, "STANDARD")
			manifestKey := manifest.UploadKey(prefix, id, manifest.ManifestFileNameGZ)
			late := &lateBalanceManifest{next: http.DefaultTransport, key: manifestKey}
			out, err := e.rebalanceThrough(t, &balanceFaults{next: late}, prefix, id)
			require.Error(t, err, out)
			t.Logf("error: %v", err)
			assertKeptChunksWayOn(t, err)
			root := "s3://" + e.bucket + "/" + prefix + "/uploads/" + id + "/"
			assert.ErrorContains(t, err, "Run balance again once nothing under "+root+" has been written for 15 minutes")
			newChunks := rebalanceChunks(e.keys(t, prefix))
			require.NotEmpty(t, newChunks)
			if tc.lands {
				late.land(t)
			}
			left := e.unnamedChunks(t, prefix, id)
			require.NotEmpty(t, left, "the run leaves chunks no manifest names, or this tests nothing")
			if tc.lands {
				for _, key := range left {
					assert.NotContains(t, key, "/chunk-rebalance-", "what the stored manifest doesn't name is what it vacated")
				}
			} else {
				assert.ElementsMatch(t, newChunks, left)
			}
			url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + id

			// Within the quiet period nothing is removed: another balance
			// may be writing its chunks there.
			out, err = runOut(t, NewBalanceCmd(), url, "--execute", "--yes", "--region", testRegion)
			require.NoError(t, err, out)
			assert.Contains(t, out, "in place: something there was written")
			assert.ElementsMatch(t, left, e.unnamedChunks(t, prefix, id))

			// The way on the error says: once the quiet period has passed,
			// by S3's clock, a balance again removes them.
			staleListing(t, nil)
			cargoconfig.ClearGlobalCache()
			out, err = runOut(t, NewBalanceCmd(), url, "--execute", "--yes", "--region", testRegion)
			require.NoError(t, err, out)
			assert.Contains(t, out, fmt.Sprintf("🧹 Removed %d of the %d chunk(s) earlier balances left under %s",
				len(left), len(left), root))
			useEndpoint(t, substrateURL)
			cargoconfig.ClearGlobalCache()
			assert.Empty(t, e.unnamedChunks(t, prefix, id))
			e.requireChunksStored(t, prefix, id)

			dest := t.TempDir()
			out, err = runOut(t, NewRestoreCmd(), url, dest, "--region", testRegion, "--all")
			require.NoError(t, err, out)
			restored, err := os.ReadDir(dest)
			require.NoError(t, err)
			n := 0
			for _, d := range restored {
				if !d.IsDir() && filepath.Ext(d.Name()) == ".dat" {
					n++
				}
			}
			assert.Equal(t, files, n, "the upload restores")
		})
	}
}
