//go:build integration

package cmd

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestPrune_TheLoserOfTwoCompactionsLeavesTheWinnersBackup pins #1905's
// first part. Two prunes compacted v2 at once, and both stored its backup at
// the one key beside it. The first backed v2 up; the second backed it up
// over that, compacted it, and stopped before its check, which may still
// undo the compaction. Another command then rewrote v2, so the first's write
// lost (412), and it removed the backup, the second's: nothing beside the
// compacted v2 said that it may still build on v1. A backup is stored only
// where there is none now, so the second's fails, and it doesn't compact
// v2; the first removes only the backup it stored.
func TestPrune_TheLoserOfTwoCompactionsLeavesTheWinnersBackup(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "two-compactions"
	want, ids, dataset := compactionRaceChain(t, e, prefix, 2)
	pruned, kept := ids[0], ids[1]
	var nested atomic.Bool
	interrupt := interruptCompaction(kept)
	gate := interrupt.match
	interrupt.match = func(r *http.Request) bool { return nested.Load() && gate(r) }
	var secondOut string
	var secondErr error
	// Once the first prune has backed v2 up, and before its compaction
	// lands, the second compacts v2 and stops before its check, and another
	// command rewrites v2.
	second := &raceStep{match: isManifestWrite(kept), run: func(*http.Request) {
		nested.Store(true)
		secondOut, secondErr = e.pruneKeeping(t, prefix, dataset, 1)
		nested.Store(false)
		m := e.manifestOf(t, prefix, kept)
		m.Hostname = "cargoship-test-1905-another-command"
		require.NoError(t, m.UploadToS3(context.Background(), e.s3, true))
	}}
	raceProxy(t, interrupt, second)

	out, err := e.pruneKeeping(t, prefix, dataset, 1)
	require.True(t, second.fired.Load(), "the first prune compacted v2:\n%s", out)
	require.Error(t, secondErr, secondOut)
	require.Error(t, err, out)
	bak := e.backups(t, prefix)
	if e.manifestOf(t, prefix, kept).PreviousManifestID == "" {
		require.Len(t, bak, 1, "v2 is compacted, and its compaction isn't checked, so its backup is beside it:\n"+
			"first: %v\nsecond: %v", err, secondErr)
	}
	assert.Equal(t, ExitError, ExitCode(secondErr), "%v", secondErr)
	assert.Contains(t, secondErr.Error(), "another prune is compacting upload "+kept)
	assert.Contains(t, secondErr.Error(), "manifest.json.gz"+preCompactBackupSuffix)
	assert.Equal(t, ExitError, ExitCode(err), "%v", err)
	assert.Contains(t, err.Error(), "its manifest changed while prune compacted upload "+kept)
	assert.Empty(t, bak, "the first prune removes the backup it stored")
	assert.Equal(t, pruned, e.manifestOf(t, prefix, kept).PreviousManifestID, "v2 builds on v1, as the other command left it")
	require.Contains(t, versionsUnder(t, e, prefix), pruned)
	restoresAll(t, "s3://"+e.bucket+"/"+prefix+"/uploads/"+kept, want)
}

// s3ErrorStep is a step that answers the first request match picks with an
// S3 error of status and code, as a store would.
func s3ErrorStep(match func(*http.Request) bool, status int, code string) *raceStep {
	return &raceStep{match: match, serve: func(w http.ResponseWriter, _ *http.Request, _ http.Handler) {
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(status)
		_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>%s</Code>`+
			`<Message>cargoship-test 1905</Message></Error>`, code)
	}}
}

// isBackupStore picks the copy that stores a .pre-compact.bak, not the one
// that records its check (isBackupMark).
func isBackupStore(r *http.Request) bool { return isBackupCopy(r) && !isBackupMark(r) }

// TestPrune_ALeftoverBackupStopsTheCompaction pins what #1905's
// create-only backup does with a backup beside a version that still builds
// on the versions before it: one a prune left that stopped between its
// backup and its compaction, or couldn't remove. The prune doesn't compact
// the version, deletes nothing, and says to delete the backup if no prune is
// running. It wrote its own backup over it.
func TestPrune_ALeftoverBackupStopsTheCompaction(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "leftover-backup"
	want, ids, dataset := compactionRaceChain(t, e, prefix, 2)
	pruned, kept := ids[0], ids[1]
	key := manifest.UploadKey(prefix, kept, manifest.ManifestFileNameGZ)
	_, err := e.s3.CopyObject(context.Background(), &s3.CopyObjectInput{Bucket: aws.String(e.bucket),
		CopySource: aws.String(e.bucket + "/" + key), Key: aws.String(key + preCompactBackupSuffix)})
	require.NoError(t, err)
	before := e.keys(t, prefix)

	out, err := e.pruneKeeping(t, prefix, dataset, 1)
	require.Error(t, err, out)
	assert.Equal(t, ExitError, ExitCode(err), "%v", err)
	assert.Contains(t, err.Error(), "another prune is compacting upload "+kept)
	assert.Contains(t, err.Error(), "If none is running, the backup is left over")
	assert.Contains(t, err.Error(), "s3://"+e.bucket+"/"+key+preCompactBackupSuffix)
	assert.Contains(t, err.Error(), "nothing deleted")
	assert.Equal(t, before, e.keys(t, prefix), "nothing is deleted, and the backup is the one left")
	assert.Equal(t, pruned, e.manifestOf(t, prefix, kept).PreviousManifestID)

	e.removeBackups(t, prefix)
	out, err = e.pruneKeeping(t, prefix, dataset, 1)
	require.NoError(t, err, out)
	assert.Contains(t, out, "Pruned 1 version(s)")
	restoresAll(t, "s3://"+e.bucket+"/"+prefix+"/uploads/"+kept, want)
}

// TestPrune_TheBackupAnAnswerWasLostForIsItsOwn pins that a backup copy
// whose answer was lost, so the SDK sent it again, and the retry found the
// backup the first attempt stored (412), is the prune's own: it records the
// compaction that stored it. The prune compacts, and prunes.
func TestPrune_TheBackupAnAnswerWasLostForIsItsOwn(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "lost-backup-answer"
	want, ids, dataset := compactionRaceChain(t, e, prefix, 2)
	pruned, kept := ids[0], ids[1]
	lost := &raceStep{match: isBackupStore, serve: func(w http.ResponseWriter, r *http.Request, next http.Handler) {
		next.ServeHTTP(httptest.NewRecorder(), r)
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = fmt.Fprint(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>InternalError</Code>`+
			`<Message>cargoship-test 1905</Message></Error>`)
	}}
	retried := &raceStep{match: afterStep(lost, isBackupStore), after: true, run: func(*http.Request) {}}
	raceProxy(t, lost, retried)

	out, err := e.pruneKeeping(t, prefix, dataset, 1)
	require.True(t, retried.fired.Load(), "the copy is sent again:\n%s", out)
	require.NoError(t, err, out)
	assert.Contains(t, out, "Pruned 1 version(s)")
	assert.NotContains(t, versionsUnder(t, e, prefix), pruned)
	restoresAll(t, "s3://"+e.bucket+"/"+prefix+"/uploads/"+kept, want)
}

// TestPrune_AStoreWithoutAConditionalCopyBacksUpAsBefore pins #1905's
// fallback: a store that doesn't implement If-None-Match on a copy
// (NotImplemented) gets the backup copy without it.
func TestPrune_AStoreWithoutAConditionalCopyBacksUpAsBefore(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "no-conditional-copy"
	want, ids, dataset := compactionRaceChain(t, e, prefix, 2)
	kept := ids[1]
	refuse := s3ErrorStep(func(r *http.Request) bool { return isBackupStore(r) && r.Header.Get("If-None-Match") != "" },
		http.StatusNotImplemented, "NotImplemented")
	raceProxy(t, refuse)

	out, err := e.pruneKeeping(t, prefix, dataset, 1)
	require.True(t, refuse.fired.Load(), "the store refused the conditional copy:\n%s", out)
	require.NoError(t, err, out)
	assert.Contains(t, out, "Pruned 1 version(s)")
	bak := e.backups(t, prefix)
	require.Len(t, bak, 1)
	assert.Equal(t, compactionChecked, e.backupHead(t, bak[0]).Metadata[compactionMetaKey])
	restoresAll(t, "s3://"+e.bucket+"/"+prefix+"/uploads/"+kept, want)
}
