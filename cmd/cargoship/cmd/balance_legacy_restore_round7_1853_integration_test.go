//go:build integration

package cmd

import (
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestBalance_TwoBalancesOfALegacyUploadKeepTheSecondsManifest pins the
// #1858 review round 7's I1. A balance, B, of an upload a release before
// v0.44.0 stored at "<prefix>//uploads/" (#1012) stores its manifest at the
// normalized key, and RemoveLegacyManifests then HEADs it, deletes the
// legacy manifest, reads it back, and stores it again when it doesn't read
// back as it. A second balance, B2, read B's manifest and stored its own,
// with If-Match, between B's HEAD and its read-back, and deleted the chunks
// it vacated. B's restore, a plain write, then stored B's manifest over
// B2's: it named chunks B2 had deleted. The restore is on condition that
// B's manifest is still the object there, so B2's stands, and B keeps the
// chunks it vacated and fails.
func TestBalance_TwoBalancesOfALegacyUploadKeepTheSecondsManifest(t *testing.T) {
	e := newUploadEmulator(t)
	balanceSettings(t)
	const prefix = "legacy-two-balances"
	want, ids, _ := legacyChain(t, e, prefix, 2)
	kept := ids[1]

	atWrite, removed, second := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var reached atomic.Bool
	// B2 reads B's manifest, and waits at its write until B has deleted the
	// legacy manifest.
	hold2 := &hookTransport{before: func(r *http.Request) {
		if isManifestWrite(kept)(r) && reached.CompareAndSwap(false, true) {
			close(atWrite)
			<-removed
		}
	}}
	var secondOut string
	var secondErr error
	var stored, deleted atomic.Bool
	hold := &hookTransport{after: func(r *http.Request, resp *http.Response) {
		switch {
		case isManifestWrite(kept)(r) && resp.StatusCode == http.StatusOK && stored.CompareAndSwap(false, true):
			// B's manifest is stored.
			balanceThreshold = 1.0 // B2 has the files left to move
			go func() {
				defer close(second)
				secondOut, secondErr = e.balanceVia(prefix, kept, hold2)
			}()
			select {
			case <-atWrite:
			case <-second:
			}
		case r.Method == http.MethodDelete && strings.HasSuffix(r.URL.Path, "/uploads/"+kept+"/"+manifest.ManifestFileNameGZ) &&
			deleted.CompareAndSwap(false, true):
			// B has deleted the legacy manifest: B2 stores its own, and
			// deletes the chunks it vacates, before B reads its own back.
			close(removed)
			<-second
		}
	}}

	out, err := e.balanceVia(prefix, kept, hold)
	require.True(t, stored.Load(), "B stored its manifest: %v\n%s", err, out)
	require.True(t, reached.Load(), "B2 reached its write: %v\n%s", secondErr, secondOut)
	require.True(t, deleted.Load(), "B deleted the legacy manifest: %v\n%s", err, out)
	require.NoError(t, secondErr, secondOut)
	require.Contains(t, secondOut, "Deleted 1 of 1 vacated chunk(s)", "B2 vacated a chunk B's manifest names")

	e.requireChunksStored(t, prefix, kept)
	restoresAll(t, "s3://"+e.bucket+"/"+prefix+"/uploads/"+kept, want)
	require.Error(t, err, "B's manifest isn't stored again over B2's:\n%s", out)
	assert.ErrorIs(t, err, manifest.ErrManifestChanged)
	assert.Contains(t, out, "left the")
	assert.Contains(t, err.Error(), "so that command's manifest is kept, not this run's")
}
