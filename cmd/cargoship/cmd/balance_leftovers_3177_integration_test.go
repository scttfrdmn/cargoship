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
	require.Equal(t, http.StatusOK, l.send(t), "the held write is stored late")
}

// send sends the write l held on to S3, and returns S3's status.
func (l *lateBalanceManifest) send(t *testing.T) int {
	t.Helper()
	held := l.write(t)
	resp, err := l.next.RoundTrip(held)
	require.NoError(t, err)
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	return resp.StatusCode
}

// write is the write l held.
func (l *lateBalanceManifest) write(t *testing.T) *http.Request {
	t.Helper()
	l.mu.Lock()
	defer l.mu.Unlock()
	require.NotNil(t, l.held, "the balance must have sent its manifest's write")
	return l.held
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
//
// Round 3, 1: a balance again is the way on at once only when the write
// was conditional on the manifest the run read, as S3 then refuses it once
// that balance has stored its own, so it can't name the chunks that one
// deleted. A plain write, as a store that gave no ETag for the read made,
// may land over it, so the error said to wait until it can't land first.
// #3150 makes none: such a read refuses the balance before it writes
// anything, and the test of it says so. Round 3, 2: what the run vacated is said as what the delete after a
// stored manifest would remove, so a chunk another upload names, as a
// version a prune compacted does, isn't said to be named by none.
func TestBalance_AnUnansweredManifestWriteSaysWhatItLeaves(t *testing.T) {
	for i, tc := range []struct {
		name  string
		lands bool
		// landsAfter has the write land once a balance again has stored its
		// manifest.
		landsAfter bool
		plain      bool // the read gives no ETag, so the balance is refused (#3150)
		shared     bool // another upload names the chunk the run vacates
	}{
		{name: "the write lands after the run", lands: true},
		{name: "the write never lands"},
		{name: "the write lands after a balance again", landsAfter: true},
		{name: "a read with no ETag", plain: true},
		{name: "another upload names the chunk the run vacates", lands: true, shared: true},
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
			if tc.shared {
				shareChunks3177(t, e, prefix, id)
			}
			manifestKey := manifest.UploadKey(prefix, id, manifest.ManifestFileNameGZ)
			late := &lateBalanceManifest{next: http.DefaultTransport, key: manifestKey}
			out, err := e.rebalanceThrough(t, &balanceFaults{next: late, noReadETag: tc.plain}, prefix, id)
			require.Error(t, err, out)
			t.Logf("error: %v", err)
			if tc.plain {
				// #3150: a read that gave no ETag leaves the write nothing to
				// be on condition of, so the balance is refused before it
				// writes anything, and no plain write is sent to land late.
				assert.ErrorContains(t, err, "refusing to balance "+id+", so nothing was changed")
				assert.ErrorContains(t, err, "the store gave no ETag for it when it was read")
				late.mu.Lock()
				assert.Nil(t, late.held, "no manifest write is sent")
				late.mu.Unlock()
				assert.Equal(t, before, e.keys(t, prefix), "nothing is written")
				return
			}
			assertKeptChunksWayOn(t, err)
			newChunks := rebalanceChunks(e.keys(t, prefix))
			require.NotEmpty(t, newChunks)
			var newBytes int64
			for _, k := range newChunks {
				newBytes += e.sizeOf(t, k)
			}
			root := "s3://" + e.bucket + "/" + prefix + "/uploads/" + id + "/"
			vacated := fmt.Sprintf("the 1 chunk(s) this run vacated that no other upload names (%d bytes)",
				vacatedBytes)
			if tc.shared {
				vacated = "none: another upload names, or may own, each chunk this run vacated"
			}
			assert.ErrorContains(t, err, fmt.Sprintf("This balance deletes nothing, so what it leaves under %s that "+
				"no manifest names, billed, depends on the write: if S3 stores it, %s; if it doesn't, the %d new "+
				"chunk(s) it wrote (%d bytes)", root, vacated, len(newChunks), newBytes))
			for _, gone := range []string{"removes what", "cargoship delete"} {
				assert.NotContains(t, err.Error(), gone, "no cleanup is promised, and no delete advised")
			}
			conditional := "Run balance again to rebalance the upload from the manifest stored then: this write " +
				"was conditional on the manifest this run read"
			assert.NotEmpty(t, late.write(t).Header.Get("If-Match"), "the write is conditional")
			assert.ErrorContains(t, err, conditional)
			assert.NotContains(t, err.Error(), "Run balance again once", "nor is the wait a plain write needs")
			assert.Subset(t, e.keys(t, prefix), append(chunks, newChunks...), "the run deleted nothing")

			if tc.lands {
				late.land(t)
			}
			left := e.unnamedChunks(t, prefix, id)
			switch {
			case tc.shared:
				assert.ElementsMatch(t, chunks, left, "the manifest stored names the chunk the run vacated no more")
				assert.Contains(t, e.chunksNamedBy(t, prefix, sharedID3177), chunks[0], "but another upload does")
				left = nil
			case tc.lands:
				assert.ElementsMatch(t, chunks, left, "what no manifest names is the chunk the run vacated")
			default:
				assert.ElementsMatch(t, newChunks, left, "what no manifest names is the new chunks")
			}

			// The way on the error says: a balance again, which deletes none
			// of what is left.
			url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + id
			out, err = runOut(t, NewBalanceCmd(), url, "--execute", "--yes", "--region", testRegion)
			require.NoError(t, err, out)
			if tc.landsAfter {
				assert.Equal(t, http.StatusPreconditionFailed, late.send(t),
					"S3 refuses the conditional write once a balance again has stored its manifest")
			}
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

// sharedID3177 is the upload shareChunks3177 stores.
const sharedID3177 = "20261231-3177000000000000"

// shareChunks3177 stores, under prefix, the manifest of another upload,
// sharedID3177, that names each chunk of upload id at its key, as a version
// a prune compacted names its pruned ancestors' chunks.
func shareChunks3177(t *testing.T, e *uploadEmulator, prefix, id string) {
	t.Helper()
	m, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, prefix, id)
	require.NoError(t, err)
	for i := range m.Chunks {
		m.Chunks[i].S3Key = manifest.ResolveObjectKey(m.Prefix, m.Bucket, m.Chunks[i].S3Key)
	}
	for i := range m.Files {
		if m.Files[i].S3Key != "" {
			m.Files[i].S3Key = manifest.ResolveObjectKey(m.Prefix, m.Bucket, m.Files[i].S3Key)
		}
	}
	m.UploadID = sharedID3177
	require.NoError(t, m.UploadToS3(context.Background(), e.s3, true))
}

// chunksNamedBy returns the keys of the chunks the stored manifest of upload
// id under prefix names.
func (e *uploadEmulator) chunksNamedBy(t *testing.T, prefix, id string) []string {
	t.Helper()
	m, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, prefix, id)
	require.NoError(t, err)
	keys := make([]string, 0, len(m.Chunks))
	for _, c := range m.Chunks {
		keys = append(keys, manifest.ResolveObjectKey(m.Prefix, m.Bucket, c.S3Key))
	}
	return keys
}
