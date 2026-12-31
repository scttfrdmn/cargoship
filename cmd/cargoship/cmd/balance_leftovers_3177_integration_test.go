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

// TestBalance_AnUnansweredManifestWriteSaysWhatItLeaves pins the #3177
// review, round 2. A balance whose manifest write S3 got and didn't answer
// keeps its new chunks (#3160), and leaves chunks no manifest names whichever
// way the write goes: the chunks it vacated, if S3 stores it, as it stopped
// before deleting them, and the new chunks, if S3 doesn't. Round 1 had the
// next balance delete them, which the review dropped: a delete there needs
// what #3112 fences, and a chunk left is only billed. The run deletes
// nothing, and its error says both outcomes, with the count and bytes of
// each, and the root they are under, from what the run wrote and planned.
// Whichever way the write goes, what is left named by no manifest is what
// the error said, and a balance again, the way on, deletes none of it.
func TestBalance_AnUnansweredManifestWriteSaysWhatItLeaves(t *testing.T) {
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
			before := e.keys(t, prefix)
			var vacatedBytes int64
			var chunks []string
			for _, k := range before {
				if strings.Contains(k, "/shard-") {
					chunks = append(chunks, k)
					vacatedBytes += e.sizeOf(t, k)
				}
			}
			require.Len(t, chunks, 1, "one chunk, which the rebalance vacates")
			manifestKey := manifest.UploadKey(prefix, id, manifest.ManifestFileNameGZ)
			late := &lateBalanceManifest{next: http.DefaultTransport, key: manifestKey}
			out, err := e.rebalanceThrough(t, &balanceFaults{next: late}, prefix, id)
			require.Error(t, err, out)
			t.Logf("error: %v", err)
			assertKeptChunksWayOn(t, err)
			newChunks := rebalanceChunks(e.keys(t, prefix))
			require.NotEmpty(t, newChunks)
			var newBytes int64
			for _, k := range newChunks {
				newBytes += e.sizeOf(t, k)
			}
			root := "s3://" + e.bucket + "/" + prefix + "/uploads/" + id + "/"
			assert.ErrorContains(t, err, fmt.Sprintf("This balance deletes nothing, so what it leaves under %s that "+
				"no manifest names, billed, depends on the write: if S3 stores it, the 1 chunk(s) this run vacated "+
				"(%d bytes); if it doesn't, the %d new chunk(s) it wrote (%d bytes)", root, vacatedBytes,
				len(newChunks), newBytes))
			for _, gone := range []string{"Run balance again once", "removes what", "cargoship delete"} {
				assert.NotContains(t, err.Error(), gone, "no cleanup is promised, and no delete advised")
			}
			assert.Subset(t, e.keys(t, prefix), append(chunks, newChunks...), "the run deleted nothing")

			if tc.lands {
				late.land(t)
			}
			left := e.unnamedChunks(t, prefix, id)
			if tc.lands {
				assert.ElementsMatch(t, chunks, left, "what no manifest names is the chunk the run vacated")
			} else {
				assert.ElementsMatch(t, newChunks, left, "what no manifest names is the new chunks")
			}

			// The way on the error says: a balance again, which deletes none
			// of what is left.
			url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + id
			out, err = runOut(t, NewBalanceCmd(), url, "--execute", "--yes", "--region", testRegion)
			require.NoError(t, err, out)
			assert.Subset(t, e.keys(t, prefix), left, "a balance again deletes none of it")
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
