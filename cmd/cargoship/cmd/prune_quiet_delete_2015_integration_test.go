//go:build integration

package cmd

import (
	"io"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestPrune_CountsOnlyTheDeletesItsAnswerConfirms pins #2015. Prune
// deleted with DeleteObjects in Quiet mode, whose answer lists only the keys
// it couldn't delete, so every other key read as deleted. An endpoint that
// answered 200 with an empty body and deleted nothing (an S3-compatible
// store, or a proxy) had prune print "deleted N object(s)" and exit 0, of a
// dataset still stored whole. Its deletes now ask for each key's result,
// and a key the answer doesn't list as deleted isn't counted, is named, and
// fails the prune; the budget store closes none of it.
func TestPrune_CountsOnlyTheDeletesItsAnswerConfirms(t *testing.T) {
	e := newUploadEmulator(t)
	deletionStore(t)
	const prefix = "prune-quiet-2015"
	_, ids, dataset := compactionRaceChain(t, e, prefix, 3, "--project", "p")
	v1, v2 := ids[0], ids[1]
	open1, open2 := openEntriesOf(t, v1), openEntriesOf(t, v2)
	require.NotEmpty(t, open2, "v2's data is billed")

	var answered atomic.Int32
	empty := &raceStep{match: isObjectsDelete, every: true, serve: func(w http.ResponseWriter, r *http.Request, _ http.Handler) {
		answered.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/xml")
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?>` +
			`<DeleteResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"></DeleteResult>`))
	}}
	raceProxy(t, empty)
	stdout, stderr, err := e.pruneSplit(t, prefix, dataset, 1)
	empty.off.Store(true)
	require.NotZero(t, answered.Load(), "prune sent its deletes: %s%s", stdout, stderr)

	require.Error(t, err, "%s%s", stdout, stderr)
	assert.Equal(t, ExitError, ExitCode(err), "%v", err)
	assert.Contains(t, stdout, "⚠️  Prune incomplete: deleted 0 of ", "nothing is counted deleted")
	assert.NotContains(t, stdout, "✅ Pruned")
	manifestKey := manifest.UploadKey(prefix, v1, manifest.ManifestFileNameGZ)
	assert.ErrorContains(t, err, manifestKey, "each key whose delete isn't confirmed is named")
	assert.ErrorContains(t, err, "the answer to its DeleteObjects doesn't list it as deleted")
	assert.ElementsMatch(t, []string{v1, v2, ids[2]}, versionsUnder(t, e, prefix), "every version is still stored")
	assert.NotContains(t, stdout, "Budget store: closed")
	assert.Equal(t, open1, openEntriesOf(t, v1), "the budget store closes nothing of v1")
	assert.Equal(t, open2, openEntriesOf(t, v2), "the budget store closes nothing of v2")
}
