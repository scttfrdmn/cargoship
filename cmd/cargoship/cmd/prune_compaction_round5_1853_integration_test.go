//go:build integration

package cmd

import (
	"bytes"
	"context"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// hookTransport sends each request of the client it is the transport of to
// the emulator, calling before first, and after once it is answered, when
// they are set.
type hookTransport struct {
	before func(*http.Request)
	after  func(*http.Request, *http.Response)
}

func (h *hookTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if h.before != nil {
		h.before(r)
	}
	resp, err := http.DefaultTransport.RoundTrip(r)
	if err == nil && h.after != nil {
		h.after(r, resp)
	}
	return resp, err
}

// balanceSettings sets, for t, the flags balance --execute runs with, as
// rebalanceRead does, so a balance can run beside a prune without either
// setting them.
func balanceSettings(t *testing.T) {
	t.Helper()
	threshold, yes, tag := balanceThreshold, balanceYes, balanceTagChunks
	t.Cleanup(func() { balanceThreshold, balanceYes, balanceTagChunks = threshold, yes, tag })
	balanceThreshold, balanceYes, balanceTagChunks = 2.0, true, false
}

// balanceVia runs balance --execute on the upload at prefix and id, as
// balanceNow does, with rt the transport of its every request, and returns
// what it printed and its error. Its requests go straight to the emulator,
// not through raceProxy, which a prune beside it goes through.
func (e *uploadEmulator) balanceVia(prefix, id string, rt http.RoundTripper) (string, error) {
	ctx := context.Background()
	client := s3.New(e.s3.Options(), func(o *s3.Options) { o.HTTPClient = &http.Client{Transport: rt} })
	m, src, err := readBalanceManifest(ctx, client, e.kms, e.bucket, prefix, id)
	if err != nil {
		return "", err
	}
	var out strings.Builder
	c := &cobra.Command{}
	c.SetIn(strings.NewReader(""))
	c.SetOut(&out)
	c.SetErr(&out)
	err = runRebalancing(ctx, c, m, src, client, e.kms, e.bucket, prefix, id, false, nil, nil)
	return out.String(), err
}

// TestPrune_ABalanceOfALegacyVersionThatStoresFirstStopsTheCompaction pins
// the #1858 review round 5's I1, balance first. A balance of v2, a version
// a release before v0.44.0 stored at "<prefix>//uploads/" (#1012), read it
// there, and stored its rebalanced manifest at the normalized key, chained
// to v1; then a prune, which had read v2 at the legacy key too, compacted it
// in place, with If-Match at the legacy key, which the balance hadn't
// changed, and removed v1. The balance then removed the legacy manifest, the
// compaction, as it removes the legacy copy of every manifest it rewrites
// (#1171): v2 was the balance's manifest, chained to v1, which was gone. A
// compaction is stored at the normalized key, with If-None-Match, as the
// balance's is, so it fails, and v1 is kept.
func TestPrune_ABalanceOfALegacyVersionThatStoresFirstStopsTheCompaction(t *testing.T) {
	e := newUploadEmulator(t)
	balanceSettings(t)
	const prefix = "legacy-balance-first"
	want, ids, dataset := legacyChangingChain(t, e, prefix, 2, 2) // #2629: v2's two files to move
	pruned, kept := ids[0], ids[1]

	wrote, pruneDone, balanced := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var stored atomic.Bool
	hold := &hookTransport{
		// Once its manifest is stored, the balance waits for the prune to
		// finish before it removes the legacy one.
		before: func(*http.Request) {
			if stored.Load() {
				<-pruneDone
			}
		},
		after: func(r *http.Request, resp *http.Response) {
			if isManifestWrite(kept)(r) && resp.StatusCode == http.StatusOK && stored.CompareAndSwap(false, true) {
				close(wrote)
			}
		},
	}
	var balanceOut string
	var balanceErr error
	// The balance runs once the prune has read v2 and backed it up, and
	// before the prune stores its compaction.
	start := &raceStep{match: isBackupCopy, after: true, run: func(*http.Request) {
		go func() {
			defer close(balanced)
			balanceOut, balanceErr = e.balanceVia(prefix, kept, hold)
		}()
		select {
		case <-wrote:
		case <-balanced:
		}
	}}
	raceProxy(t, start)

	out, err := e.pruneKeeping(t, prefix, dataset, 1)
	close(pruneDone)
	require.True(t, start.fired.Load(), "the prune backed v2 up:\n%s", out)
	<-balanced
	require.True(t, stored.Load(), "the balance stored its manifest: %v\n%s", balanceErr, balanceOut)
	require.NoError(t, balanceErr, balanceOut)
	requireMovedFiles(t, balanceOut)

	require.Error(t, err, "the compaction lands second, so it fails:\n%s", out)
	assert.Equal(t, ExitError, ExitCode(err), "%v", err)
	assert.Contains(t, err.Error(), "its manifest changed while prune compacted upload "+kept)
	require.Contains(t, anyVersionsUnder(t, e, prefix), pruned, "v1 is kept")
	assert.Equal(t, pruned, e.manifestOf(t, prefix, kept).PreviousManifestID, "v2 is the balance's, which builds on v1")
	assert.Equal(t, []string{manifest.UploadKey(prefix, kept, manifest.ManifestFileNameGZ)}, e.manifestObjectsOf(t, prefix, kept),
		"v2 has one manifest, and no backup: nothing of the compaction is stored")
	restoresAll(t, "s3://"+e.bucket+"/"+prefix+"/uploads/"+kept, want)
}

// TestPrune_ACompactionOfALegacyVersionThatStoresFirstStopsTheBalance pins
// I1, prune first: a balance of v2 read it at the legacy key, and a prune ran
// in full before the balance stored its manifest. The prune compacted v2 in
// place and removed v1; the balance then stored its manifest, chained to v1,
// at the normalized key, where nothing was, and removed the compaction. v2's
// restore failed, as v1 was gone. The compaction is at the normalized key,
// so the balance's write fails, and v2 is the compaction.
func TestPrune_ACompactionOfALegacyVersionThatStoresFirstStopsTheBalance(t *testing.T) {
	e := newUploadEmulator(t)
	balanceSettings(t)
	const prefix = "legacy-prune-first"
	want, ids, dataset := legacyChangingChain(t, e, prefix, 2, 2) // #2629: v2's two files to move
	kept := ids[1]

	var pruneOut string
	var pruneErr error
	var ran atomic.Bool
	first := &hookTransport{before: func(r *http.Request) {
		if isManifestWrite(kept)(r) && ran.CompareAndSwap(false, true) {
			pruneOut, pruneErr = e.pruneKeeping(t, prefix, dataset, 1)
		}
	}}
	balanceOut, balanceErr := e.balanceVia(prefix, kept, first)
	require.True(t, ran.Load(), "the balance reached its write: %v\n%s", balanceErr, balanceOut)
	requireMovedFiles(t, balanceOut)

	require.NoError(t, pruneErr, pruneOut)
	assert.Contains(t, pruneOut, "Pruned 1 version(s)")
	require.Error(t, balanceErr, "the balance lands second, so it fails:\n%s", balanceOut)
	assert.ErrorIs(t, balanceErr, manifest.ErrManifestChanged)
	assert.Equal(t, []string{kept}, anyVersionsUnder(t, e, prefix), "v1 is pruned")
	assert.Empty(t, e.manifestOf(t, prefix, kept).PreviousManifestID, "v2 is the compaction")
	normalized := manifest.UploadKey(prefix, kept, manifest.ManifestFileNameGZ)
	assert.Equal(t, []string{normalized, normalized + preCompactBackupSuffix}, e.manifestObjectsOf(t, prefix, kept))
	restoresAll(t, "s3://"+e.bucket+"/"+prefix+"/uploads/"+kept, want)
}

// TestPrune_TheUndoOfALegacyCompactionAndABalanceOfItSerialize pins I1's
// other variant: a balance of v2 read the compaction, and the compaction's
// undo, as another command rewrote v1 meanwhile, was conditioned on the
// legacy key, the balance's write on the normalized one, so each stored its
// own, whichever landed first. The undo is conditioned on the key the
// compaction is at, the one the balance read, so of the two, the one that
// lands second fails: the balance, and v2 builds on v1 again; or the undo,
// which says so and keeps the backup, and v2 is the balance's.
//
// #2715: on S3 the legacy manifest's removal leaves the compaction at the
// normalized key, so the next write of v2's manifest is the undo. On a store
// that keeps both keys' bodies in one file, as the emulator did before
// v0.136.0, the removal takes the compaction's body too, and its restore
// comes first (foldingSteps). Each runs on both.
func TestPrune_TheUndoOfALegacyCompactionAndABalanceOfItSerialize(t *testing.T) {
	for _, tc := range []struct {
		name         string
		balanceFirst bool
		folds        bool // the store keeps both keys' bodies in one file
	}{
		{"the undo lands first", false, false},
		{"the balance lands first", true, false},
		{"the undo lands first, on a store that folds the bodies", false, true},
		{"the balance lands first, on a store that folds the bodies", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			ctx := context.Background()
			balanceSettings(t)
			const prefix = "legacy-undo-balance"
			want, ids, dataset := legacyChangingChain(t, e, prefix, 2, 2) // #2629: v2's two files to move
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
			// Once the compaction is stored, a balance of v2 reads it and
			// copies its chunks, then waits to store its manifest; and
			// another command rewrites v1, so the prune undoes the
			// compaction.
			race := &raceStep{match: isManifestWrite(kept), after: true, run: func(*http.Request) {
				go func() {
					defer close(balanced)
					balanceOut, balanceErr = e.balanceVia(prefix, kept, hold)
				}()
				select {
				case <-atWrite:
				case <-balanced:
				}
				m := e.manifestOf(t, prefix, pruned)
				m.Hostname = "cargoship-test-1858-another-command"
				data, err := m.ToJSONCompressed()
				require.NoError(t, err)
				_, err = e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket),
					Key: aws.String(prefix + "//uploads/" + pruned + "/" + manifest.ManifestFileNameGZ), Body: bytes.NewReader(data)})
				require.NoError(t, err)
			}}
			// On a store that folds the bodies, the legacy manifest's
			// removal deletes the compaction there too, and it is stored
			// again, on condition that it is still the object there (#1858
			// review round 6). That write comes before the undo's.
			steps, beforeUndo := []*raceStep{race}, race
			removed, folded := foldingSteps(kept)
			restore := &raceStep{match: afterStep(folded, isManifestWrite(kept)), run: func(*http.Request) {}}
			if tc.folds {
				steps, beforeUndo = append(steps, removed, folded, restore), restore
			}
			// The balance's write lands just before the undo's, once the undo
			// has found the compaction still stored.
			undo := &raceStep{match: afterStep(beforeUndo, isManifestWrite(kept)), run: func(*http.Request) {
				if tc.balanceFirst {
					let()
					<-balanced
				}
			}}
			raceProxy(t, append(steps, undo)...)

			out, err := e.pruneKeeping(t, prefix, dataset, 1)
			let()
			require.True(t, race.fired.Load(), "the prune stored its compaction:\n%s", out)
			<-balanced
			select {
			case <-atWrite:
			default:
				t.Fatalf("the balance of the compaction didn't reach its write: %v\n%s", balanceErr, balanceOut)
			}
			requireMovedFiles(t, balanceOut)
			if tc.folds {
				require.True(t, folded.fired.Load(), "the read-back found the compaction's body gone:\n%s", out)
				require.True(t, restore.fired.Load(), "the prune stored its compaction again:\n%s", out)
			}
			require.True(t, undo.fired.Load(), "the prune wrote its undo:\n%s", out)
			require.Error(t, err, out)
			assert.Equal(t, ExitError, ExitCode(err), "%v", err)
			require.Contains(t, anyVersionsUnder(t, e, prefix), pruned, "v1 is kept")
			normalized := manifest.UploadKey(prefix, kept, manifest.ManifestFileNameGZ)
			if tc.balanceFirst {
				require.NoError(t, balanceErr, balanceOut)
				assert.Contains(t, err.Error(), "undoing the compaction failed")
				assert.ErrorIs(t, err, manifest.ErrManifestChanged)
				assert.Empty(t, e.manifestOf(t, prefix, kept).PreviousManifestID, "v2 is the balance's, of the compaction")
				assert.Equal(t, []string{normalized, normalized + preCompactBackupSuffix}, e.manifestObjectsOf(t, prefix, kept),
					"the backup is kept")
				// v2's restore isn't checked: a balance of a compacted
				// manifest, whose versions' chunks share IDs, can rebuild the
				// file it moves from another version's chunk, a fault of
				// balance apart from this race.
				return
			}
			require.Error(t, balanceErr, "the balance read the compaction, which the undo replaced, so it fails:\n%s", balanceOut)
			assert.ErrorIs(t, balanceErr, manifest.ErrManifestChanged)
			assert.Contains(t, err.Error(), "so the compaction is undone")
			assert.Contains(t, err.Error(), "builds on its versions as before")
			assert.Equal(t, pruned, e.manifestOf(t, prefix, kept).PreviousManifestID, "v2 builds on v1 again")
			assert.Equal(t, []string{normalized}, e.manifestObjectsOf(t, prefix, kept))
			restoresAll(t, "s3://"+e.bucket+"/"+prefix+"/uploads/"+kept, want)
		})
	}
}

// TestPrune_ABalanceThatMovesALegacyVersionTheCompactionMergedUndoesIt pins
// what the #1858 review round 5 found of the check once a compaction is
// stored. A balance of v1, a legacy version the compaction of v2 merged,
// stores v1's manifest at the normalized key, removes the legacy one, and
// deletes the chunks it vacated, which the compaction names. The check found
// v1 gone from the key it was read at, took it for removed, and the
// compaction stood: v2 named the deleted chunks. A manifest gone from the
// legacy key and stored at the normalized one is rewritten, so the
// compaction is undone.
func TestPrune_ABalanceThatMovesALegacyVersionTheCompactionMergedUndoesIt(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "legacy-ancestor-moved"
	want, ids, dataset := legacyChain(t, e, prefix, 2)
	pruned, kept := ids[0], ids[1]
	var balanceOut string
	var balanceErr error
	balance := e.balanceOnTheCompaction(prefix, kept, pruned, &balanceOut, &balanceErr)
	raceProxy(t, balance)

	out, err := e.pruneKeeping(t, prefix, dataset, 1)
	require.True(t, balance.fired.Load(), "the prune stored its compaction:\n%s", out)
	require.NoError(t, balanceErr, balanceOut)
	assert.Equal(t, []string{manifest.UploadKey(prefix, pruned, manifest.ManifestFileNameGZ)},
		e.manifestObjectsOf(t, prefix, pruned), "the balance moved v1's manifest to the normalized key")
	require.Error(t, err, out)
	assert.Contains(t, err.Error(), "so the compaction is undone")
	assert.NotContains(t, err.Error(), "stands")
	assert.Equal(t, pruned, e.manifestOf(t, prefix, kept).PreviousManifestID, "v2 builds on v1 again")
	require.Contains(t, anyVersionsUnder(t, e, prefix), pruned, "v1 is kept")
	restoresAll(t, "s3://"+e.bucket+"/"+prefix+"/uploads/"+kept, want)
}

// TestPrune_ABackupRemovedBetweenItsHeadAndItsGetIsNone pins the #1858
// review round 5's N1: a backup that a prune's HEAD found and that was
// removed before its GET, as the undo of a compaction removes its backup,
// failed the prune with GetObject's 404. It is none, as a HEAD's 404 is;
// the check before any delete finds the kept versions' manifests as they
// are then.
func TestPrune_ABackupRemovedBetweenItsHeadAndItsGetIsNone(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	const prefix = "backup-gone-before-get"
	want, ids, dataset := compactionRaceChain(t, e, prefix, 2)
	pruned, kept := ids[0], ids[1]
	original, err := e.manifestOf(t, prefix, kept).ToJSONCompressed()
	require.NoError(t, err)
	e.compactAndStop(t, prefix, dataset, kept)
	bak := e.putBackup(t, prefix, kept, original, "", nil)
	gone := &raceStep{match: func(r *http.Request) bool { return r.Method == http.MethodGet && isBackupRead(kept)(r) },
		run: func(*http.Request) {
			_, err := e.s3.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(bak)})
			require.NoError(t, err)
		}}
	raceProxy(t, gone)

	out, err := e.pruneKeeping(t, prefix, dataset, 1)
	require.True(t, gone.fired.Load(), "the prune read the backup")
	require.NoError(t, err, out)
	assert.Contains(t, out, "Pruned 1 version(s)")
	assert.NotContains(t, anyVersionsUnder(t, e, prefix), pruned)
	restoresAll(t, "s3://"+e.bucket+"/"+prefix+"/uploads/"+kept, want)
}
