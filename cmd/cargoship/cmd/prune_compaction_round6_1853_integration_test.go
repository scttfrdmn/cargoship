//go:build integration

package cmd

import (
	"context"
	"net/http"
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

// TestPrune_ABalanceDuringTheLegacyRemovalIsntOverwritten pins the #1858
// review round 6's I1. Once a compaction of a legacy version is stored at the
// normalized key, RemoveLegacyManifests HEADs that key, deletes the legacy
// manifest, reads the normalized key back, and stores the compaction again
// when it doesn't read back as it. A balance of v2 that read the compaction
// stored its manifest, on condition that the compaction was still there,
// between the HEAD and the read-back: on any store the read-back then
// differs, and the restore, a plain write, stored the compaction over the
// balance's manifest. The balance's new chunks were named by nothing, and
// the compaction named the chunks the balance deleted. The restore is on
// condition that the compaction is still the object there, so the balance's
// manifest stands, and the compaction is unchecked; the error doesn't say to
// store the backup over it.
func TestPrune_ABalanceDuringTheLegacyRemovalIsntOverwritten(t *testing.T) {
	e := newUploadEmulator(t)
	balanceSettings(t)
	const prefix = "legacy-removal-balance"
	_, ids, dataset := legacyChangingChain(t, e, prefix, 2, 2) // #2629: v2's two files to move
	pruned, kept := ids[0], ids[1]

	atWrite, release, balanced := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var reached, released sync.Once
	let := func() { released.Do(func() { close(release) }) }
	hold := &hookTransport{before: func(r *http.Request) {
		if isManifestWrite(kept)(r) {
			reached.Do(func() { close(atWrite) })
			<-release
		}
	}}
	var balanceOut string
	var balanceErr error
	// Once the compaction is stored, a balance of v2 reads it, copies its
	// chunks, and waits to store its manifest.
	race := &raceStep{match: isManifestWrite(kept), after: true, run: func(*http.Request) {
		go func() {
			defer close(balanced)
			balanceOut, balanceErr = e.balanceVia(prefix, kept, hold)
		}()
		select {
		case <-atWrite:
		case <-balanced:
		}
	}}
	// Its write lands, and it finishes, once prune has deleted the legacy
	// manifest, before prune reads the normalized key back.
	removed := &raceStep{after: true, run: func(*http.Request) {
		let()
		<-balanced
	}, match: func(r *http.Request) bool {
		return r.Method == http.MethodDelete && strings.HasSuffix(r.URL.Path, "/uploads/"+kept+"/"+manifest.ManifestFileNameGZ)
	}}
	raceProxy(t, race, removed)

	out, err := e.pruneKeeping(t, prefix, dataset, 1)
	let()
	require.True(t, race.fired.Load(), "the prune stored its compaction:\n%s", out)
	<-balanced
	require.True(t, removed.fired.Load(), "the prune deleted the legacy manifest:\n%s", out)
	require.NoError(t, balanceErr, balanceOut)

	m := e.manifestOf(t, prefix, kept)
	var rebalanced bool
	stored := e.keys(t, prefix)
	for _, c := range m.Chunks {
		rebalanced = rebalanced || strings.Contains(c.S3Key, "/chunk-rebalance-")
		// A chunk of v1 or v2 the balance didn't vacate is at the legacy key
		// still (#1105).
		key := manifest.ResolveObjectKey(m.Prefix, m.Bucket, c.S3Key)
		legacy, _ := manifest.LegacySlashedKey(prefix, key)
		assert.True(t, slices.Contains(stored, key) || slices.Contains(stored, legacy),
			"chunk %s, which v2 names, is stored: %v", c.S3Key, stored)
	}
	assert.True(t, rebalanced, "v2's manifest is the balance's, which names its new chunk")

	require.Error(t, err, "the compaction isn't stored again over the balance's manifest:\n%s", out)
	assert.Equal(t, ExitError, ExitCode(err), "%v", err)
	assert.ErrorIs(t, err, manifest.ErrManifestChanged)
	assert.Contains(t, err.Error(), "so that command's manifest is kept, not the compaction. Don't store the backup")
	assert.NotContains(t, err.Error(), "store that backup at", "the backup would name what the balance deleted")
	// #1858 review round 7, N3: and what to do when the check fails.
	assert.Contains(t, err.Error(), "If it reports a file CORRUPTED")
	assert.Contains(t, err.Error(), "upload them again from their source") // #3169
	assert.NotContains(t, err.Error(), "repaired")
	assert.Len(t, e.backups(t, prefix), 1, "the compaction is unchecked, so its backup is kept")
	require.Contains(t, anyVersionsUnder(t, e, prefix), pruned, "v1 is kept")
}

// isLegacyManifestDelete picks prune's DELETE of upload id's manifest at the
// legacy key, once its compaction is stored.
func isLegacyManifestDelete(id string) func(*http.Request) bool {
	return func(r *http.Request) bool {
		return r.Method == http.MethodDelete && strings.HasSuffix(r.URL.Path, "/uploads/"+id+"/"+manifest.ManifestFileNameGZ)
	}
}

// TestPrune_AFailedRestoreAfterTheLegacyRemovalDoesntSayToStoreTheBackup pins
// the #1858 review round 7's N1. As in the round 6 race, a balance stored its
// manifest between RemoveLegacyManifests' HEAD and its read-back, and the
// restore got 412; then its read-back of the object there failed (S3 refused
// it here; on a store that keeps both keys' bodies in one file, deleting the
// legacy key took that object's body). Whether another command's manifest is
// there couldn't be told, and the error, compactionUnchecked's, said to store
// the backup at v2's key again, over the balance's manifest. No failure of
// that restore says to store the backup over v2.
func TestPrune_AFailedRestoreAfterTheLegacyRemovalDoesntSayToStoreTheBackup(t *testing.T) {
	e := newUploadEmulator(t)
	balanceSettings(t)
	const prefix = "legacy-removal-unread"
	_, ids, dataset := legacyChangingChain(t, e, prefix, 2, 2) // #2629: v2's two files to move
	pruned, kept := ids[0], ids[1]

	atWrite, release, balanced := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var reached, released sync.Once
	let := func() { released.Do(func() { close(release) }) }
	hold := &hookTransport{before: func(r *http.Request) {
		if isManifestWrite(kept)(r) {
			reached.Do(func() { close(atWrite) })
			<-release
		}
	}}
	var balanceOut string
	var balanceErr error
	race := &raceStep{match: isManifestWrite(kept), after: true, run: func(*http.Request) {
		go func() {
			defer close(balanced)
			balanceOut, balanceErr = e.balanceVia(prefix, kept, hold)
		}()
		select {
		case <-atWrite:
		case <-balanced:
		}
	}}
	removed := &raceStep{match: isLegacyManifestDelete(kept), after: true, run: func(*http.Request) {
		let()
		<-balanced
	}}
	restore := &raceStep{match: afterStep(removed, isManifestWrite(kept)), after: true, run: func(*http.Request) {}}
	unread := &raceStep{match: afterStep(restore, isManifestGet(kept)), status: http.StatusForbidden}
	raceProxy(t, race, removed, restore, unread)

	out, err := e.pruneKeeping(t, prefix, dataset, 1)
	let()
	require.True(t, race.fired.Load(), "the prune stored its compaction:\n%s", out)
	<-balanced
	require.NoError(t, balanceErr, balanceOut)
	requireMovedFiles(t, balanceOut)
	require.True(t, unread.fired.Load(), "the restore's read-back was refused:\n%s", out)

	require.Error(t, err, out)
	assert.Equal(t, ExitError, ExitCode(err), "%v", err)
	assert.NotErrorIs(t, err, manifest.ErrManifestChanged)
	assert.NotContains(t, err.Error(), "store that backup at", "the balance's manifest may be there")
	assert.Contains(t, err.Error(), "what is at s3://"+e.bucket+"/"+manifest.UploadKey(prefix, kept, manifest.ManifestFileNameGZ)+
		" now can't be told")
	assert.Contains(t, err.Error(), "Don't store the backup")
	assert.Len(t, e.backups(t, prefix), 1, "the backup is kept")
	require.Contains(t, anyVersionsUnder(t, e, prefix), pruned, "v1 is kept")
	assert.NotEmpty(t, balanceOut)
}

// TestPrune_AManifestDeletedDuringTheLegacyRemovalIsSaidToBe pins the #1858
// review round 7's N2: another command deleted v2's manifest between
// RemoveLegacyManifests' HEAD and its read-back, so the restore, If-Match,
// got 404. The error said another command had stored a manifest of v2 there,
// which was kept.
func TestPrune_AManifestDeletedDuringTheLegacyRemovalIsSaidToBe(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "legacy-removal-deleted"
	_, ids, dataset := legacyChain(t, e, prefix, 2)
	pruned, kept := ids[0], ids[1]
	current := manifest.UploadKey(prefix, kept, manifest.ManifestFileNameGZ)
	removed := &raceStep{match: isLegacyManifestDelete(kept), after: true, run: func(*http.Request) {
		_, err := e.s3.DeleteObject(context.Background(), &s3.DeleteObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(current)})
		require.NoError(t, err)
	}}
	raceProxy(t, removed)

	out, err := e.pruneKeeping(t, prefix, dataset, 1)
	require.True(t, removed.fired.Load(), "the prune deleted the legacy manifest:\n%s", out)
	require.Error(t, err, out)
	assert.Equal(t, ExitError, ExitCode(err), "%v", err)
	assert.ErrorIs(t, err, manifest.ErrManifestChanged)
	assert.Contains(t, err.Error(), "its manifest s3://"+e.bucket+"/"+current+" was deleted")
	assert.NotContains(t, err.Error(), "stored a manifest of it")
	assert.NotContains(t, err.Error(), "store that backup at")
	require.Contains(t, anyVersionsUnder(t, e, prefix), pruned, "v1 is kept")
}
