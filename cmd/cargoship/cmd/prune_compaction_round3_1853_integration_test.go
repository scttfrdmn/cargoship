//go:build integration

package cmd

import (
	"context"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// isListOf picks a LIST of the keys under root.
func isListOf(root string) func(*http.Request) bool {
	return func(r *http.Request) bool {
		q := r.URL.Query()
		return r.Method == http.MethodGet && q.Get("list-type") == "2" && q.Get("prefix") == root
	}
}

// isBackupMark picks the copy of a .pre-compact.bak onto itself that
// records, in its metadata, that its compaction is checked. #1905: the copy
// that stores the backup replaces the metadata too.
func isBackupMark(r *http.Request) bool {
	src, err := url.PathUnescape(r.Header.Get("X-Amz-Copy-Source"))
	return isBackupCopy(r) && err == nil && strings.HasSuffix(src, preCompactBackupSuffix) &&
		strings.EqualFold(r.Header.Get("X-Amz-Metadata-Directive"), "REPLACE")
}

// isManifestGet picks a GET of upload id's manifest.json.gz.
func isManifestGet(id string) func(*http.Request) bool {
	return func(r *http.Request) bool {
		return r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/uploads/"+id+"/"+manifest.ManifestFileNameGZ)
	}
}

// afterStep picks the requests match picks once step has fired.
func afterStep(step *raceStep, match func(*http.Request) bool) func(*http.Request) bool {
	return func(r *http.Request) bool { return step.fired.Load() && match(r) }
}

// heldRequest is a request raceProxy holds: land sends it on to the
// emulator, once, when the test says, and writeTo answers it as the emulator
// did.
type heldRequest struct {
	r    *http.Request
	next http.Handler
	once sync.Once
	rec  *httptest.ResponseRecorder
}

func (h *heldRequest) land() {
	h.once.Do(func() {
		h.rec = httptest.NewRecorder()
		h.next.ServeHTTP(h.rec, h.r)
	})
}

func (h *heldRequest) writeTo(w http.ResponseWriter) {
	h.land()
	maps.Copy(w.Header(), h.rec.Header())
	w.WriteHeader(h.rec.Code)
	_, _ = w.Write(h.rec.Body.Bytes())
}

// removeManifest deletes every manifest object of upload id under prefix,
// as a prune removes a version it prunes.
func (e *uploadEmulator) removeManifest(t *testing.T, prefix, id string) {
	t.Helper()
	for _, k := range manifest.ManifestObjectKeys(prefix, id) {
		_, err := e.s3.DeleteObject(context.Background(), &s3.DeleteObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(k)})
		require.NoError(t, err)
	}
}

// removeBackups deletes the .pre-compact.bak objects under prefix.
func (e *uploadEmulator) removeBackups(t *testing.T, prefix string) {
	t.Helper()
	for _, k := range e.backups(t, prefix) {
		_, err := e.s3.DeleteObject(context.Background(), &s3.DeleteObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(k)})
		require.NoError(t, err)
	}
}

// balanceOnTheCompaction is a step that balances version pruned once a prune
// has stored its compaction of kept, so the prune's check finds pruned
// rewritten and undoes the compaction. afterStep(it, isManifestWrite(kept))
// then picks the undo's write.
func (e *uploadEmulator) balanceOnTheCompaction(prefix, kept, pruned string, out *string, err *error) *raceStep {
	return &raceStep{match: isManifestWrite(kept), after: true, run: func(*http.Request) {
		*out, *err = e.balanceNow(prefix, pruned)
	}}
}

// interruptCompaction is a step that stops a prune between storing its
// compaction of kept and checking it: S3 refuses the re-read of the
// compacted manifest, and the copy that records on the backup that the
// check is done. The prune leaves kept compacted with its backup beside it,
// as one killed there does.
func interruptCompaction(kept string) *raceStep {
	var written atomic.Bool
	write := isManifestWrite(kept)
	return &raceStep{every: true, status: http.StatusForbidden, match: func(r *http.Request) bool {
		if write(r) {
			written.Store(true)
			return false
		}
		return written.Load() && (isBackupMark(r) || isManifestGet(kept)(r))
	}}
}

// listOnceCompacted picks a LIST of the keys under root once upload kept's
// compaction is written: the LIST of the check before the deletes, not that
// of the check before prune writes anything (#2438).
func listOnceCompacted(root, kept string) func(*http.Request) bool {
	var written atomic.Bool
	write, list := isManifestWrite(kept), isListOf(root)
	return func(r *http.Request) bool {
		if write(r) {
			written.Store(true)
			return false
		}
		return written.Load() && list(r)
	}
}

// compactAndStop runs a prune of dataset that compacts kept and stops before
// any delete, as S3 refuses the LIST by which it checks the kept versions'
// objects once it has compacted, and removes the compaction's backup: kept
// is self-contained, and nothing beside it says what it built on.
func (e *uploadEmulator) compactAndStop(t *testing.T, prefix, dataset, kept string) {
	t.Helper()
	stop := &raceStep{every: true, status: http.StatusForbidden, match: listOnceCompacted(prefix+"/uploads/"+kept+"/", kept)}
	raceProxy(t, stop)
	out, err := e.pruneKeeping(t, prefix, dataset, 1)
	stop.off.Store(true)
	require.Error(t, err, out)
	require.Empty(t, e.manifestOf(t, prefix, kept).PreviousManifestID, "the prune compacted %s", kept)
	e.removeBackups(t, prefix)
}

// TestPrune_APruneJustBeforeTheUndoKeepsTheVersionItBuildsOn pins the
// #1858 review round 2's I1, variant B. The first prune compacted v2, a
// balance then rewrote v1, and the first prune undid its compaction. Just
// before the undo's write landed, a second prune ran in full, found v2
// self-contained, and removed v1. The undo then landed: v2 built on v1
// again, which was gone, and the first prune said v2 built on its versions
// as before. A version with a .pre-compact.bak builds on the backup's chain
// too, so the second prune keeps v1.
func TestPrune_APruneJustBeforeTheUndoKeepsTheVersionItBuildsOn(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "prune-before-undo"
	want, ids, dataset := compactionRaceChain(t, e, prefix, 2)
	pruned, kept := ids[0], ids[1]
	var balanceOut, secondOut string
	var balanceErr, secondErr error
	balance := e.balanceOnTheCompaction(prefix, kept, pruned, &balanceOut, &balanceErr)
	raceProxy(t, balance, &raceStep{match: afterStep(balance, isManifestWrite(kept)), run: func(*http.Request) {
		secondOut, secondErr = e.pruneKeeping(t, prefix, dataset, 1)
	}})

	out, err := e.pruneKeeping(t, prefix, dataset, 1)
	require.NoError(t, balanceErr, balanceOut)
	require.Error(t, secondErr, "the second prune keeps v1, and exits 1:\n%s", secondOut)
	assert.Equal(t, ExitError, ExitCode(secondErr), "%v", secondErr)
	assert.Contains(t, secondOut, "Nothing to prune")
	assert.Contains(t, secondOut, "Keep: version "+pruned)
	assert.Contains(t, secondOut, "/uploads/"+kept+"/"+manifest.ManifestFileNameGZ+preCompactBackupSuffix)
	require.Contains(t, versionsUnder(t, e, prefix), pruned, "v1 is kept")

	require.Error(t, err, out)
	assert.Contains(t, err.Error(), "so the compaction is undone")
	assert.Equal(t, pruned, e.manifestOf(t, prefix, kept).PreviousManifestID, "v2 builds on v1 again")
	e.requireChunksStored(t, prefix, kept)
	restoresAll(t, "s3://"+e.bucket+"/"+prefix+"/uploads/"+kept, want)
	assert.Empty(t, e.backups(t, prefix), "the undo removes its backup")

	out, err = e.pruneKeeping(t, prefix, dataset, 1)
	require.NoError(t, err, out)
	assert.Contains(t, out, "Pruned 1 version(s)")
	restoresAll(t, "s3://"+e.bucket+"/"+prefix+"/uploads/"+kept, want)
}

// TestPrune_APruneThatListedTheCompactionKeepsWhatItsUndoBuildsOn pins the
// #1858 review round 2's I1, variant A. A second prune listed the versions
// while the first had v2 compacted, and planned to remove v1. The first's
// undo then landed, before the second's deletes. The second listed the
// versions again, compared only which they were, and removed v1, which v2
// built on again.
func TestPrune_APruneThatListedTheCompactionKeepsWhatItsUndoBuildsOn(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "prune-listed-compaction"
	want, ids, dataset := compactionRaceChain(t, e, prefix, 2)
	pruned, kept := ids[0], ids[1]
	var balanceOut, secondOut string
	var balanceErr, secondErr error
	var held atomic.Pointer[heldRequest]
	balance := e.balanceOnTheCompaction(prefix, kept, pruned, &balanceOut, &balanceErr)
	raceProxy(t, balance,
		// The undo lands once the second prune has planned, as it lists
		// what it would delete.
		&raceStep{run: func(*http.Request) { held.Load().land() }, match: func(r *http.Request) bool {
			return held.Load() != nil && isListOf(prefix+"/uploads/"+pruned+"/")(r)
		}},
		&raceStep{match: afterStep(balance, isManifestWrite(kept)), serve: func(w http.ResponseWriter, r *http.Request, next http.Handler) {
			h := &heldRequest{r: r, next: next}
			held.Store(h)
			secondOut, secondErr = e.pruneKeeping(t, prefix, dataset, 1)
			h.writeTo(w)
		}})

	out, err := e.pruneKeeping(t, prefix, dataset, 1)
	require.NoError(t, balanceErr, balanceOut)
	t.Logf("second prune: %v\n%s", secondErr, secondOut)
	require.Contains(t, versionsUnder(t, e, prefix), pruned, "v1 is kept")
	require.Error(t, err, out)
	assert.Contains(t, err.Error(), "so the compaction is undone")
	assert.Equal(t, pruned, e.manifestOf(t, prefix, kept).PreviousManifestID, "v2 builds on v1 again")
	e.requireChunksStored(t, prefix, kept)
	restoresAll(t, "s3://"+e.bucket+"/"+prefix+"/uploads/"+kept, want)
}

// TestPrune_KeepsWhatAnInterruptedCompactionsBackupBuildsOn pins the
// backup's chain in the plan: a prune stopped between storing its
// compaction of v2 and checking it may have been about to undo it, so a
// second prune keeps v1, says why and what to do, and prunes it once the
// backup is gone. It removed v1, and the undo, had it landed, chained v2 to
// a version that was gone.
func TestPrune_KeepsWhatAnInterruptedCompactionsBackupBuildsOn(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "interrupted-compaction"
	want, ids, dataset := compactionRaceChain(t, e, prefix, 2)
	pruned, kept := ids[0], ids[1]
	original := e.manifestOf(t, prefix, kept)
	interrupt := interruptCompaction(kept)
	raceProxy(t, interrupt)
	out, err := e.pruneKeeping(t, prefix, dataset, 1)
	interrupt.off.Store(true)
	require.Error(t, err, out)
	bak := e.backups(t, prefix)
	require.Len(t, bak, 1)

	out, err = e.pruneKeeping(t, prefix, dataset, 1)
	require.Error(t, err, out)
	assert.Equal(t, ExitError, ExitCode(err), "%v", err)
	assert.Contains(t, out, "Nothing to prune")
	assert.Contains(t, out, "Keep: version "+pruned)
	assert.Contains(t, out, "s3://"+e.bucket+"/"+bak[0])
	assert.Contains(t, out, "record on the backup that its compaction is checked") // #2665 review, round 6
	assert.Contains(t, out, "was a compaction when prune read it")                 // round 7
	assert.Contains(t, out, "store the backup at s3://"+e.bucket+"/"+strings.TrimSuffix(bak[0], preCompactBackupSuffix)+" again")
	assert.Contains(t, out, "so delete the backup")
	require.Contains(t, versionsUnder(t, e, prefix), pruned, "v1 is kept")

	// The undo the stopped prune may have been about to store.
	require.NoError(t, original.UploadToS3(context.Background(), e.s3, true))
	restoresAll(t, "s3://"+e.bucket+"/"+prefix+"/uploads/"+kept, want)

	e.removeBackups(t, prefix)
	out, err = e.pruneKeeping(t, prefix, dataset, 1)
	require.NoError(t, err, out)
	assert.Contains(t, out, "Pruned 1 version(s)")
	restoresAll(t, "s3://"+e.bucket+"/"+prefix+"/uploads/"+kept, want)
}

// TestPrune_DeletesNothingWhileAnotherCompactionMayBeUndone pins the
// backup's chain in the check before any delete. The prune planned to
// compact v2; another then compacted it and stopped before its check, which
// may undo it. The prune found v2 self-contained, recompacted it, and
// removed v1. It now leaves a version another prune compacted as it is,
// and deletes nothing while that compaction's backup builds on a version it
// removes.
func TestPrune_DeletesNothingWhileAnotherCompactionMayBeUndone(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "another-compaction"
	want, ids, dataset := compactionRaceChain(t, e, prefix, 2)
	pruned, kept := ids[0], ids[1]
	original := e.manifestOf(t, prefix, kept)
	var nested atomic.Bool
	interrupt := interruptCompaction(kept)
	gate := interrupt.match
	interrupt.match = func(r *http.Request) bool { return nested.Load() && gate(r) }
	var firstOut string
	var firstErr error
	raceProxy(t, interrupt, &raceStep{match: isListOf(prefix + "/uploads/" + pruned + "/"), after: true, run: func(*http.Request) {
		nested.Store(true)
		defer nested.Store(false)
		firstOut, firstErr = e.pruneKeeping(t, prefix, dataset, 1)
	}})

	out, err := e.pruneKeeping(t, prefix, dataset, 1)
	require.Error(t, firstErr, firstOut)
	require.Error(t, err, out)
	assert.Equal(t, ExitError, ExitCode(err), "%v", err)
	assert.Contains(t, err.Error(), "refusing to delete anything")
	assert.Contains(t, err.Error(), "may still be undone")
	assert.Contains(t, err.Error(), "/uploads/"+kept+"/"+manifest.ManifestFileNameGZ+preCompactBackupSuffix)
	require.Contains(t, versionsUnder(t, e, prefix), pruned, "v1 is kept")

	require.NoError(t, original.UploadToS3(context.Background(), e.s3, true))
	restoresAll(t, "s3://"+e.bucket+"/"+prefix+"/uploads/"+kept, want)
}

// TestPrune_DeletesNothingWhenAKeptVersionBuildsOnAPrunedOneAgain pins the
// second line of defense: a kept version found self-contained when prune
// planned builds on a version it removes by the check before any delete
// (another command stored its manifest from before a compaction again, as
// an undo does, and no backup says so). The check compared only which
// versions there were, and prune removed v1.
func TestPrune_DeletesNothingWhenAKeptVersionBuildsOnAPrunedOneAgain(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "builds-on-pruned"
	want, ids, dataset := compactionRaceChain(t, e, prefix, 2)
	pruned, kept := ids[0], ids[1]
	original := e.manifestOf(t, prefix, kept)
	e.compactAndStop(t, prefix, dataset, kept)
	raceProxy(t, &raceStep{match: isListOf(prefix + "/uploads/" + pruned + "/"), after: true, run: func(*http.Request) {
		require.NoError(t, original.UploadToS3(context.Background(), e.s3, true))
	}})

	out, err := e.pruneKeeping(t, prefix, dataset, 1)
	require.Error(t, err, out)
	assert.Equal(t, ExitError, ExitCode(err), "%v", err)
	assert.Contains(t, err.Error(), "refusing to delete anything")
	assert.Contains(t, err.Error(), "version "+kept+", which this prune keeps, builds on version "+pruned+", which it removes")
	require.Contains(t, versionsUnder(t, e, prefix), pruned, "v1 is kept")
	restoresAll(t, "s3://"+e.bucket+"/"+prefix+"/uploads/"+kept, want)
}

// TestPrune_DeletesNothingWhenAKeptVersionChangesWhileItIsChecked pins that
// a kept self-contained version is the manifest the check before any delete
// listed, once it has found no backup beside it: an undo between that
// listing and the backup's read removes the backup, and only the manifest
// then says the version builds on a version prune removes.
func TestPrune_DeletesNothingWhenAKeptVersionChangesWhileItIsChecked(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "changed-while-checked"
	want, ids, dataset := compactionRaceChain(t, e, prefix, 2)
	pruned, kept := ids[0], ids[1]
	original := e.manifestOf(t, prefix, kept)
	e.compactAndStop(t, prefix, dataset, kept)
	// The LIST of v1's objects comes between the plan and the check again.
	list := &raceStep{match: isListOf(prefix + "/uploads/" + pruned + "/"), run: func(*http.Request) {}}
	raceProxy(t, list, &raceStep{match: afterStep(list, isBackupRead(kept)), run: func(*http.Request) {
		require.NoError(t, original.UploadToS3(context.Background(), e.s3, true))
	}})

	out, err := e.pruneKeeping(t, prefix, dataset, 1)
	require.Error(t, err, out)
	assert.Equal(t, ExitError, ExitCode(err), "%v", err)
	assert.Contains(t, err.Error(), "refusing to delete anything")
	assert.Contains(t, err.Error(), "the manifest of version "+kept+", which this prune keeps, changed while prune checked it")
	require.Contains(t, versionsUnder(t, e, prefix), pruned, "v1 is kept")
	restoresAll(t, "s3://"+e.bucket+"/"+prefix+"/uploads/"+kept, want)
}

// TestPrune_TheUndoSaysWhenAVersionItBuildsOnIsGone pins the undo's check
// once it is stored: a command that didn't see the compaction's backup (a
// prune of an earlier release) removed v1 just before the undo's write
// landed. v2 then built on a version that was gone, and the prune said it
// built on its versions as before, and removed the backup.
//
// #1905: the prune holds the compaction still, the only manifest that names
// what v1 stored. When every object it names is stored, it stores it again,
// on condition that the undo is still there, so v2 restores, and its backup
// records that it stands. It said a restore of v2 couldn't get past v1. When
// one isn't stored, as when the command removed v1's objects too, it says
// that, as before, and which.
func TestPrune_TheUndoSaysWhenAVersionItBuildsOnIsGone(t *testing.T) {
	const another = "cargoship-test-1905-another-command"
	for _, tc := range []struct {
		name    string
		objects bool // v1's objects are removed too
		rewrite bool // another command rewrites the undo once it is stored
	}{
		{name: "its manifest alone"},
		{name: "with the objects it stored", objects: true},
		{name: "and the undo rewritten", rewrite: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			prefix := "undo-onto-gone"
			want, ids, dataset := compactionRaceChain(t, e, prefix, 2)
			pruned, kept := ids[0], ids[1]
			var balanceOut string
			var balanceErr error
			var gone []string
			balance := e.balanceOnTheCompaction(prefix, kept, pruned, &balanceOut, &balanceErr)
			remove := &raceStep{match: afterStep(balance, isManifestWrite(kept)), run: func(*http.Request) {
				e.removeManifest(t, prefix, pruned)
				if !tc.objects {
					return
				}
				gone = e.keysUnder(t, prefix, pruned)
				for _, k := range gone {
					_, err := e.s3.DeleteObject(context.Background(), &s3.DeleteObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(k)})
					require.NoError(t, err)
				}
			}}
			// Once the undo is stored, prune HEADs v1 again.
			rewrite := &raceStep{match: afterStep(remove, isManifestHead(pruned)), run: func(*http.Request) {
				if tc.rewrite {
					m := e.manifestOf(t, prefix, kept)
					m.Hostname = another
					require.NoError(t, m.UploadToS3(context.Background(), e.s3, true))
				}
			}}
			raceProxy(t, balance, remove, rewrite)

			out, err := e.pruneKeeping(t, prefix, dataset, 1)
			require.NoError(t, balanceErr, balanceOut)
			require.Error(t, err, out)
			assert.Equal(t, ExitError, ExitCode(err), "%v", err)
			assert.Contains(t, err.Error(), "so the compaction is undone, but version "+pruned+", which upload "+kept+
				" builds on again, was removed meanwhile")
			assert.NotContains(t, err.Error(), "as before")
			assert.Contains(t, err.Error(), "Nothing is deleted")
			require.True(t, rewrite.fired.Load(), "prune checked v1 once the undo was stored: %v", err)
			bak := e.backups(t, prefix)
			require.Len(t, bak, 1, "the backup is kept")
			if tc.rewrite {
				m := e.manifestOf(t, prefix, kept)
				assert.Equal(t, another, m.Hostname, "the other command's manifest stays")
				assert.Equal(t, pruned, m.PreviousManifestID)
				assert.Contains(t, err.Error(), "can't get past version "+pruned)
				assert.Contains(t, err.Error(), "storing it again failed")
				assert.ErrorContains(t, err, manifest.ErrManifestChanged.Error())
				return
			}
			if !tc.objects {
				assert.Empty(t, e.manifestOf(t, prefix, kept).PreviousManifestID, "the compaction is stored again: %v", err)
				assert.Contains(t, err.Error(), "so the compaction is stored again: every object it names is stored")
				assert.NotContains(t, err.Error(), "can't get past")
				assert.Equal(t, compactionChecked, e.backupHead(t, bak[0]).Metadata[compactionMetaKey],
					"its backup records that it stands")
				restoresAll(t, "s3://"+e.bucket+"/"+prefix+"/uploads/"+kept, want)
				return
			}
			require.NotEmpty(t, gone)
			assert.Equal(t, pruned, e.manifestOf(t, prefix, kept).PreviousManifestID, "the undo stays")
			assert.Contains(t, err.Error(), "can't get past version "+pruned)
			assert.Contains(t, err.Error(), "s3://"+e.bucket+"/"+bak[0])
			assert.Contains(t, err.Error(), "version "+kept+" names 1 data object(s) that aren't stored")
			assert.NotEqual(t, compactionChecked, e.backupHead(t, bak[0]).Metadata[compactionMetaKey],
				"the backup, the version as it was, doesn't record a check")
		})
	}
}

// TestPrune_TheGuardReadsTheVersionsAsTheyAreBeforeTheDeletes pins that the
// check of the kept versions' objects reads them as listed just before the
// deletes, not as planned: v3, rewritten meanwhile to name a chunk that isn't
// stored, stops the prune.
func TestPrune_TheGuardReadsTheVersionsAsTheyAreBeforeTheDeletes(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "guard-reads-after"
	_, ids, dataset := compactionRaceChain(t, e, prefix, 3)
	var gone string
	raceProxy(t, &raceStep{match: isListOf(prefix + "/uploads/" + ids[0] + "/"), after: true, run: func(*http.Request) {
		m := e.manifestOf(t, prefix, ids[2])
		require.NotEmpty(t, m.Chunks)
		was := m.Chunks[0].S3Key
		require.Contains(t, was, "chunk-")
		now := strings.Replace(was, "chunk-", "chunk-gone-", 1)
		m.Chunks[0].S3Key = now
		for i := range m.Files {
			if m.Files[i].S3Key == was {
				m.Files[i].S3Key = now
			}
		}
		gone = manifest.ResolveObjectKey(m.Prefix, m.Bucket, now)
		require.NoError(t, m.UploadToS3(context.Background(), e.s3, true))
	}})

	out, err := e.pruneKeeping(t, prefix, dataset, 2)
	require.Error(t, err, out)
	assert.Equal(t, ExitError, ExitCode(err), "%v", err)
	assert.Contains(t, err.Error(), "refusing to delete anything")
	assert.Contains(t, err.Error(), "version "+ids[2]+" names 1 data object(s) that aren't stored")
	assert.Contains(t, err.Error(), "s3://"+e.bucket+"/"+gone)
	require.Contains(t, versionsUnder(t, e, prefix), ids[0], "v1 is kept")
}

// TestPrune_AVersionRemovedWhileAnotherIsntKnownKeepsTheBackup pins the
// order of the compaction's check: with one version it merges removed
// meanwhile, a check of another that fails, or one rewritten, leaves the
// compaction unchecked, its backup kept, rather than standing.
func TestPrune_AVersionRemovedWhileAnotherIsntKnownKeepsTheBackup(t *testing.T) {
	for _, tc := range []struct {
		name string
		deny bool
		want string
	}{
		{"and the check of another fails", true, "check s3://"},
		{"and another rewritten", false, " was rewritten, and version "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			prefix := "removed-and-unknown"
			want, ids, dataset := compactionRaceChain(t, e, prefix, 3)
			write := &raceStep{match: isManifestWrite(ids[2]), after: true, run: func(*http.Request) {
				e.removeManifest(t, prefix, ids[0])
				if tc.deny {
					return
				}
				m := e.manifestOf(t, prefix, ids[1])
				m.Hostname = "cargoship-test-1858-another-command"
				require.NoError(t, m.UploadToS3(context.Background(), e.s3, true))
			}}
			deny := &raceStep{status: http.StatusForbidden, match: afterStep(write, func(r *http.Request) bool {
				return tc.deny && isManifestHead(ids[1])(r)
			})}
			raceProxy(t, write, deny)

			out, err := e.pruneKeeping(t, prefix, dataset, 1)
			require.Error(t, err, out)
			assert.Equal(t, ExitError, ExitCode(err), "%v", err)
			assert.Contains(t, err.Error(), tc.want)
			if !tc.deny {
				assert.Contains(t, err.Error(), "version "+ids[1]+" was rewritten, and version "+ids[0]+" removed")
			}
			assert.Contains(t, err.Error(), "the compaction and its backup")
			assert.NotContains(t, err.Error(), "so the compaction stands")
			assert.NotContains(t, err.Error(), "undone")
			assert.Empty(t, e.manifestOf(t, prefix, ids[2]).PreviousManifestID, "the compaction is kept")
			e.requireBackupPending(t, prefix)
			restoresAll(t, "s3://"+e.bucket+"/"+prefix+"/uploads/"+ids[2], want)
		})
	}
}

// TestPrune_AFailedListInTheGuardDeletesNothing pins that each check of the
// kept versions' objects fails closed: S3 refuses its LIST, so whether each
// is stored can't be told, and prune deletes nothing. Refused for the check
// before prune writes anything (#2438), it compacts nothing either; refused
// once it has compacted, the compaction stands, checked, and a prune run
// again deletes what it didn't.
func TestPrune_AFailedListInTheGuardDeletesNothing(t *testing.T) {
	for _, once := range []bool{false, true} {
		name := "before it writes anything"
		if once {
			name = "once it has compacted"
		}
		t.Run(name, func(t *testing.T) {
			e := newUploadEmulator(t)
			prefix := "guard-list-fails"
			if once {
				prefix += "-compacted"
			}
			want, ids, dataset := compactionRaceChain(t, e, prefix, 2)
			pruned, kept := ids[0], ids[1]
			before := e.keys(t, prefix)
			match := isListOf(prefix + "/uploads/" + kept + "/")
			if once {
				match = listOnceCompacted(prefix+"/uploads/"+kept+"/", kept)
			}
			stop := &raceStep{every: true, status: http.StatusForbidden, match: match}
			raceProxy(t, stop)

			out, err := e.pruneKeeping(t, prefix, dataset, 1)
			stop.off.Store(true)
			require.Error(t, err, out)
			assert.Equal(t, ExitError, ExitCode(err), "%v", err)
			assert.Contains(t, err.Error(), "whether every object the kept versions name is stored can't be told")
			after := e.keys(t, prefix)
			for _, k := range before {
				assert.Contains(t, after, k, "nothing is deleted")
			}
			require.Contains(t, versionsUnder(t, e, prefix), pruned)
			if once {
				assert.Empty(t, e.manifestOf(t, prefix, kept).PreviousManifestID, "the compaction stands")
			} else {
				assert.Equal(t, before, after, "nor written")
				assert.Equal(t, pruned, e.manifestOf(t, prefix, kept).PreviousManifestID, "it isn't compacted")
			}

			out, err = e.pruneKeeping(t, prefix, dataset, 1)
			require.NoError(t, err, out)
			assert.Contains(t, out, "Pruned 1 version(s)")
			restoresAll(t, "s3://"+e.bucket+"/"+prefix+"/uploads/"+kept, want)
		})
	}
}

// TestPrune_TheGuardListsEachKeptUploadOncePerCheck pins the cost the help states
// for each check of the kept versions' objects: one LIST per 1,000 objects
// under each upload they are in. It also listed each upload's legacy root
// ("<prefix>//uploads/<id>/", #1012), which only a release before v0.44.0
// given the prefix with a trailing slash stored objects in. There are two
// checks, the one before prune writes anything (#2438) and the one before
// it deletes, so the kept upload is listed twice, once for each.
func TestPrune_TheGuardListsEachKeptUploadOncePerCheck(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "guard-lists-once"
	_, ids, dataset := compactionRaceChain(t, e, prefix, 2)
	pruned, kept := ids[0], ids[1]
	var legacy, normalized atomic.Int32
	raceProxy(t, &raceStep{every: true, run: func(*http.Request) {}, match: func(r *http.Request) bool {
		switch {
		case isListOf(prefix + "//uploads/" + kept + "/")(r):
			legacy.Add(1)
		case isListOf(prefix + "/uploads/" + kept + "/")(r):
			normalized.Add(1)
		}
		return false
	}})

	out, err := e.pruneKeeping(t, prefix, dataset, 1)
	require.NoError(t, err, out)
	require.NotContains(t, versionsUnder(t, e, prefix), pruned)
	assert.Equal(t, int32(2), normalized.Load(), "each guard lists the kept upload once")
	assert.Zero(t, legacy.Load(), "and not its legacy root, which no version here stored anything in")
}

// TestPrune_PrunesWhenItCantMarkItsOwnBackup pins that a prune's own
// compaction, which it checked, doesn't stop its deletes when S3 refuses
// the copy that records the check on the backup: it says so, and prunes.
// A backup that doesn't record its check stops every other prune.
func TestPrune_PrunesWhenItCantMarkItsOwnBackup(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "unmarked-own-backup"
	want, ids, dataset := compactionRaceChain(t, e, prefix, 2)
	pruned, kept := ids[0], ids[1]
	deny := &raceStep{every: true, status: http.StatusForbidden, match: isBackupMark}
	raceProxy(t, deny)

	out, err := e.pruneKeeping(t, prefix, dataset, 1)
	deny.off.Store(true)
	require.NoError(t, err, out)
	assert.Contains(t, out, "couldn't record on s3://"+e.bucket+"/"+prefix+"/uploads/"+kept+"/")
	assert.Contains(t, out, "Pruned 1 version(s)")
	require.NotContains(t, versionsUnder(t, e, prefix), pruned)
	restoresAll(t, "s3://"+e.bucket+"/"+prefix+"/uploads/"+kept, want)
}

// TestPrune_KeepsWhatTheBackupsOfAChainBuildOn pins that the backup's chain
// is followed through the backup of each self-contained version on it: with
// v2 and v3 each compacted by a prune that stopped before its check, v3's
// backup builds on v2, and v2's on v1. A prune keeps both.
func TestPrune_KeepsWhatTheBackupsOfAChainBuildOn(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "chain-of-backups"
	want, ids, dataset := compactionRaceChain(t, e, prefix, 3)
	for i, keep := range []int{2, 1} {
		interrupt := interruptCompaction(ids[i+1])
		raceProxy(t, interrupt)
		out, err := e.pruneKeeping(t, prefix, dataset, keep)
		interrupt.off.Store(true)
		require.Error(t, err, out)
		require.Empty(t, e.manifestOf(t, prefix, ids[i+1]).PreviousManifestID, "%s is compacted", ids[i+1])
	}
	require.Len(t, e.backups(t, prefix), 2)

	out, err := e.pruneKeeping(t, prefix, dataset, 1)
	require.Error(t, err, out)
	assert.Equal(t, ExitError, ExitCode(err), "%v", err)
	assert.Contains(t, out, "Keep: version "+ids[1])
	assert.Contains(t, out, "Keep: version "+ids[0])
	assert.Contains(t, out, "Nothing to prune")
	require.Subset(t, versionsUnder(t, e, prefix), ids)
	restoresAll(t, "s3://"+e.bucket+"/"+prefix+"/uploads/"+ids[2], want)
}
