//go:build integration

package cmd

import (
	"crypto/rand"
	"net/http"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestBalance_ExecuteRewritesNothingForNoGain pins #2629. When no
// underloaded shard's deficit fitted a file, the plan moved it to any
// underloaded shard smaller than its source, and balance --execute carried
// out whatever the plan did. A one-file upload over four shards had its
// chunk rewritten into another shard and the original deleted, "4.00x →
// 4.00x", and every later run did it again. Three files in one chunk over
// three shards all moved to one other shard, "3.00x → 3.00x". Each run
// re-uploaded the moved bytes and deleted a chunk early. A balance whose
// moves don't lower the imbalance writes nothing now, and one that lowers it
// leaves nothing for the next run to move.
func TestBalance_ExecuteRewritesNothingForNoGain(t *testing.T) {
	body := func(n int) string {
		b := make([]byte, n)
		_, err := rand.Read(b)
		require.NoError(t, err)
		return string(b)
	}
	// balanceRecording runs balance --execute of upload id under prefix and
	// returns what it printed and the writes it sent.
	balanceRecording := func(t *testing.T, e *uploadEmulator, prefix, id string) (string, []string) {
		t.Helper()
		var mu sync.Mutex
		var writes []string
		rt := &hookTransport{before: func(r *http.Request) {
			if r.Method != http.MethodGet && r.Method != http.MethodHead {
				mu.Lock()
				writes = append(writes, r.Method+" "+r.URL.Path)
				mu.Unlock()
			}
		}}
		out, err := e.balanceVia(prefix, id, rt)
		require.NoError(t, err, out)
		mu.Lock()
		defer mu.Unlock()
		return out, writes
	}
	upload := func(t *testing.T, e *uploadEmulator, prefix string, files map[string]string, shards string) string {
		t.Helper()
		_, err := e.upload(t, writeSourceTree(t, files), prefix,
			"--direct-upload=false", "--compression-level", "3", "--shard-count", shards)
		require.NoError(t, err)
		id := uploadIDFromKeys(t, prefix, e.keys(t, prefix))
		require.Len(t, e.manifestOf(t, prefix, id).Chunks, 1, "the files are in one chunk")
		return id
	}

	t.Run("one file over four shards", func(t *testing.T) {
		e := newUploadEmulator(t)
		const prefix = "balance-no-gain-2629-one"
		id := upload(t, e, prefix, map[string]string{"only.dat": body(16 * 1024)}, "4")
		balanceSettings(t) // the default threshold, 2, and --yes
		for run := 1; run <= 2; run++ {
			before := objectsUnder2090(t, e.s3, e.bucket, prefix)
			out, writes := balanceRecording(t, e, prefix, id)
			assert.Contains(t, out, "Files moved:       0\n", "run %d", run)
			assert.Contains(t, out, "💡 No rebalancing possible - moving whole files can't lower the imbalance "+
				"(4.00x max/avg), so nothing is moved\n", "run %d", run)
			assert.Contains(t, out, "✅ Nothing moved, so the manifest is left as it is\n", "run %d", run)
			assert.NotContains(t, out, "Uploading updated manifest", "run %d", run)
			assert.Empty(t, writes, "run %d writes and deletes nothing", run)
			assert.Equal(t, before, objectsUnder2090(t, e.s3, e.bucket, prefix), "run %d changes nothing under the prefix", run)
		}
	})

	t.Run("three files in one chunk over three shards", func(t *testing.T) {
		e := newUploadEmulator(t)
		const prefix = "balance-no-gain-2629-three"
		id := upload(t, e, prefix, map[string]string{
			"a.dat": body(100), "b.dat": body(12000), "c.dat": body(20000),
		}, "3")
		balanceSettings(t)

		// The 20000-byte file is left where it is, or moved to a shard it
		// leaves no larger than its source was: the largest shard is 20000
		// bytes of the 32100, 1.87x.
		out, writes := balanceRecording(t, e, prefix, id)
		assert.Contains(t, out, "Imbalance ratio:   3.00x → 1.87x\n")
		assert.NotEmpty(t, writes, "this balance lowers the imbalance, so it is stored")

		// What it left has nothing to move.
		before := objectsUnder2090(t, e.s3, e.bucket, prefix)
		out, writes = balanceRecording(t, e, prefix, id)
		assert.Contains(t, out, "✅ Nothing moved, so the manifest is left as it is\n")
		assert.Empty(t, writes, "the second run writes and deletes nothing")
		assert.Equal(t, before, objectsUnder2090(t, e.s3, e.bucket, prefix), "nothing under the prefix changes")
	})
}
