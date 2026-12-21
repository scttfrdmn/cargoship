//go:build integration

package cmd

import (
	"context"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestBalance_ALostWriteOfALegacyUploadKeepsALaterBalancesManifest pins the
// #1981 review's F1. Balance B of an upload a release before v0.44.0 stored
// at "<prefix>//uploads/" (#1012) stores its manifest, and the response is
// lost; read back, the manifest is B's own, or one another command built on
// it. Balance D reads that, and stores its own while B removes the legacy
// copy, then deletes the chunks it vacated. B's read-back then finds D's
// manifest, and B stored the one it had read back over it with a plain
// write: the manifest named chunks D had deleted, and both exited 0. A lost
// response leaves B no ETag of its own, so the restore was a plain write
// whether or not another command had changed the manifest. Now it is on
// condition that the manifest is still the one B read back, so D's stands,
// and B fails, saying so.
func TestBalance_ALostWriteOfALegacyUploadKeepsALaterBalancesManifest(t *testing.T) {
	for _, tc := range []struct {
		name     string
		versions int  // of the chain; the last is balanced
		changed  bool // another command moves files out of one of B's new chunks first
		// sizes are the sizes of the files, each later version changing
		// all but the last (sizedChain): one half the size of the others,
		// so B leaves D files to move (#2629), the smaller and a larger in
		// one new chunk. Files of one size B spreads one to a shard, which
		// D can't improve on.
		sizes []int
	}{
		{name: "the read-back is this run's manifest", versions: 2, sizes: []int{8 << 10, 16 << 10, 16 << 10, 16 << 10}},
		// One version, so B writes more than one new chunk, and one is
		// still named once the files of another are moved.
		{name: "the read-back is another command's manifest", versions: 1, changed: true, sizes: []int{8 << 10, 16 << 10, 16 << 10}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			prefix := "legacy-lost-restore-1981"
			if tc.changed {
				prefix += "-changed"
			}
			want, ids, _ := legacySizedChain(t, e, prefix, tc.versions, tc.sizes)
			kept := ids[len(ids)-1]

			atWrite, removed, second := make(chan struct{}), make(chan struct{}), make(chan struct{})
			var reached atomic.Bool
			// D waits at its write until B has deleted the legacy manifest.
			holdD := &hookTransport{before: func(r *http.Request) {
				if isManifestWrite(kept)(r) && reached.CompareAndSwap(false, true) {
					close(atWrite)
					<-removed
				}
			}}
			var dOut string
			var dErr error
			f := &balanceFaults{manifestKey: manifest.UploadKey(prefix, kept, manifest.ManifestFileNameGZ), loseManifest: true}
			f.afterLostManifest = func() {
				f.loseManifest = false // only B's own write is lost
				if tc.changed {
					e.moveFilesOutOfANewChunk(t, prefix, kept)
				}
				balanceThreshold = 1.0 // D has files left to move
				go func() {
					defer close(second)
					dOut, dErr = e.balanceVia(prefix, kept, holdD)
				}()
				select {
				case <-atWrite:
				case <-second:
				}
			}
			var deleted atomic.Bool
			f.next = &hookTransport{after: func(r *http.Request, _ *http.Response) {
				if r.Method == http.MethodDelete && strings.HasSuffix(r.URL.Path, "/uploads/"+kept+"/"+manifest.ManifestFileNameGZ) &&
					deleted.CompareAndSwap(false, true) {
					// B has deleted the legacy manifest: D stores its own,
					// and deletes the chunks it vacates, before B reads its
					// own back.
					close(removed)
					<-second
				}
			}}

			out, err := e.rebalanceWith(t, context.Background(), f, prefix, kept, 1)
			require.True(t, reached.Load(), "D reached its write: %v\n%s", dErr, dOut)
			require.True(t, deleted.Load(), "B deleted the legacy manifest: %v\n%s", err, out)
			require.NoError(t, dErr, dOut)
			require.Contains(t, dOut, "vacated chunk(s)", "D vacated chunks")
			assert.Contains(t, out, "the response to its write was lost")

			e.requireChunksStored(t, prefix, kept)
			restoresAll(t, "s3://"+e.bucket+"/"+prefix+"/uploads/"+kept, want)
			require.Error(t, err, "B's read-back isn't stored again over D's manifest:\n%s", out)
			assert.ErrorIs(t, err, manifest.ErrManifestChanged)
			assert.Contains(t, err.Error(), "so that command's manifest is kept, not this run's")
		})
	}
}
