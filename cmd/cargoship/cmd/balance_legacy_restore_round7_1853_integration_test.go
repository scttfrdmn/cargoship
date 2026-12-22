//go:build integration

package cmd

import (
	"context"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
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
	// #2629: v2 changes three files, one of them half the size of the
	// others. B moves them, the smaller and one larger to one shard, and B2
	// has those two left to move, out of that shard's chunk: three of one
	// size B spreads one to a shard, which B2 can't improve on.
	want, ids, _ := legacySizedChain(t, e, prefix, 2, []int{8 << 10, 16 << 10, 16 << 10, 16 << 10})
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
	// #1858 review round 8's nit 2: nothing names the chunks B vacated now,
	// so the warning says they are billed, lists them, and says when they
	// can go.
	assert.Contains(t, out, "No manifest of this upload names them now that its pre-#1012 copy is removed")
	assert.NotContains(t, out, "may still name them")
	assert.Contains(t, out, "\n  s3://"+e.bucket+"/")
}

// TestBalance_AManifestDeletedDuringTheLegacyRemovalIsSaidToBe pins the
// #1858 review round 8's nit 1. Another command, such as delete, removed the
// upload's manifest while balance removed its pre-#1012 copy: the restore's
// If-Match found nothing there (404), and the error said another command had
// stored a manifest, which is kept.
func TestBalance_AManifestDeletedDuringTheLegacyRemovalIsSaidToBe(t *testing.T) {
	e := newUploadEmulator(t)
	balanceSettings(t)
	const prefix = "legacy-balance-deleted"
	_, ids, _ := legacyChangingChain(t, e, prefix, 2, 2) // #2629: v2's two files to move
	kept := ids[1]
	current := manifest.UploadKey(prefix, kept, manifest.ManifestFileNameGZ)
	var deleted atomic.Bool
	var derr error
	hold := &hookTransport{after: func(r *http.Request, _ *http.Response) {
		if r.Method == http.MethodDelete && strings.HasSuffix(r.URL.Path, "/uploads/"+kept+"/"+manifest.ManifestFileNameGZ) &&
			deleted.CompareAndSwap(false, true) {
			_, derr = e.s3.DeleteObject(context.Background(), &s3.DeleteObjectInput{
				Bucket: aws.String(e.bucket), Key: aws.String(current)})
		}
	}}

	out, err := e.balanceVia(prefix, kept, hold)
	require.True(t, deleted.Load(), "balance deleted the legacy manifest: %v\n%s", err, out)
	require.NoError(t, derr)
	require.Error(t, err, out)
	requireMovedFiles(t, out)
	assert.ErrorIs(t, err, manifest.ErrManifestChanged)
	assert.Contains(t, err.Error(), "s3://"+e.bucket+"/"+current+", was deleted while this run removed its pre-#1012 copy")
	assert.NotContains(t, err.Error(), "stored a manifest of")
	assert.Contains(t, out, "No manifest of this upload names them now")
}

// TestBalance_ALegacyUploadBalancesAlone: with nothing beside it, a balance of
// an upload a release before v0.44.0 stored at "<prefix>//uploads/" removes the
// legacy manifest, and its own manifest stands and restores (#1171). The
// store folds the two keys' bodies (bodyFoldingStore: the emulator did
// before v0.136.0, #2715), so the removal takes the manifest too, and the
// restore stores it again: on condition that it is the one this run stored
// (#1858 review round 7), not the one it read, which it replaced.
func TestBalance_ALegacyUploadBalancesAlone(t *testing.T) {
	e := newUploadEmulator(t)
	balanceSettings(t)
	const prefix = "legacy-balance-alone"
	want, ids, _ := legacyChangingChain(t, e, prefix, 2, 2) // #2629: v2's two files to move
	kept := ids[1]

	fold := &bodyFoldingStore{next: http.DefaultTransport}
	out, err := e.balanceVia(prefix, kept, fold)
	require.True(t, fold.folded.Load(), "the manifest's read-back found its body gone with the legacy copy's: %v\n%s", err, out)
	require.NoError(t, err, out)
	requireMovedFiles(t, out)
	assert.Contains(t, out, "Removed the pre-#1012 manifest")
	e.requireChunksStored(t, prefix, kept)
	restoresAll(t, "s3://"+e.bucket+"/"+prefix+"/uploads/"+kept, want)
}
