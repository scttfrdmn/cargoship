//go:build integration

package cmd

import (
	"context"
	"net/http"
	"os"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestBalance_ExecuteStoresNothingWhenNothingMoves pins #2542. Balance
// --execute of a version whose shards were already balanced said "No
// rebalancing needed", then "Uploading updated manifest", and stored the
// manifest it had read, unchanged. Of a version a release before v0.44.0
// stored at "<prefix>//uploads/" (#1012), it stored the manifest at the
// normalized key and removed the legacy one (#1171). Each such run was a
// write and a delete for nothing, and a prune it overlapped refused, as
// its manifest had changed (#2525). It stores nothing now, and says so.
func TestBalance_ExecuteStoresNothingWhenNothingMoves(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		name := "at the normalized key"
		if legacy {
			name = "at the legacy key"
		}
		t.Run(name, func(t *testing.T) {
			e := newUploadEmulator(t)
			const prefix = "balance-nothing-moved-2542"
			var ids []string
			if legacy {
				_, ids, _ = legacyChain(t, e, prefix, 2)
			} else {
				_, ids, _ = compactionRaceChain(t, e, prefix, 2)
			}
			id := ids[len(ids)-1]
			balanceSettings(t)
			balanceThreshold = 10 // the version is balanced at this threshold
			before := objectsUnder2090(t, e.s3, e.bucket, prefix)
			manifests := e.manifestObjectsOf(t, prefix, id)
			require.NotEmpty(t, manifests)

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
			assert.Contains(t, out, "No rebalancing needed - shards are already balanced")
			assert.Contains(t, out, "✅ Nothing moved, so the manifest is left as it is\n")
			assert.NotContains(t, out, "Uploading updated manifest")
			mu.Lock()
			assert.Empty(t, writes, "the balance writes and deletes nothing")
			mu.Unlock()
			assert.Equal(t, manifests, e.manifestObjectsOf(t, prefix, id), "the manifest stays at its key")
			assert.Equal(t, before, objectsUnder2090(t, e.s3, e.bucket, prefix), "nothing under the prefix changes")
		})
	}

	// A SIGINT that stopped such a balance is said, and exits 130, as it is
	// when the balance moved something (#1994): here, delivered before it
	// began.
	t.Run("signalled", func(t *testing.T) {
		e := newUploadEmulator(t)
		const prefix = "balance-nothing-moved-2542-signalled"
		_, ids, _ := compactionRaceChain(t, e, prefix, 2)
		id := ids[len(ids)-1]
		balanceSettings(t)
		balanceThreshold = 10
		prev := signalHandler
		t.Cleanup(func() { signalHandler = prev })
		signalHandler = func(parent context.Context) (context.Context, func() os.Signal, func()) {
			ctx, cancel := context.WithCancel(parent)
			cancel()
			return ctx, func() os.Signal { return os.Interrupt }, func() {}
		}
		before := objectsUnder2090(t, e.s3, e.bucket, prefix)

		out, err := e.balanceVia(prefix, id, &hookTransport{})
		require.Error(t, err, out)
		assert.Equal(t, ExitInterrupted, ExitCode(err), "%v", err)
		assert.EqualError(t, err, "balance of "+id+" interrupted by SIGINT before it wrote anything, so the upload "+
			"is as it was: context canceled")
		assert.NotContains(t, out, "Nothing moved")
		assert.Equal(t, before, objectsUnder2090(t, e.s3, e.bucket, prefix), "nothing under the prefix changes")
	})

	// The #2565 review: one delivered as the handler is stopped, after the
	// run's last look at it (signalAtStop), is said too. The run looked
	// before it stopped the handler, so the deferred stop took it, and the
	// run exited 0 saying nothing of it (the #2002 review's shape).
	t.Run("signalled as its handler is stopped", func(t *testing.T) {
		e := newUploadEmulator(t)
		const prefix = "balance-nothing-moved-2542-at-stop"
		_, ids, _ := compactionRaceChain(t, e, prefix, 2)
		id := ids[len(ids)-1]
		balanceSettings(t)
		balanceThreshold = 10
		signalAtStop(t, os.Interrupt)
		before := objectsUnder2090(t, e.s3, e.bucket, prefix)

		out, err := e.balanceVia(prefix, id, &hookTransport{})
		require.Error(t, err, out)
		assert.Equal(t, ExitInterrupted, ExitCode(err), "%v", err)
		assert.EqualError(t, err, "balance of "+id+" interrupted by SIGINT before it wrote anything, so the upload "+
			"is as it was: context canceled")
		assert.Equal(t, before, objectsUnder2090(t, e.s3, e.bucket, prefix), "nothing under the prefix changes")
	})
}
