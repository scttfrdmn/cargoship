//go:build integration

package cmd

import (
	"encoding/xml"
	"fmt"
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

	var answered, sent atomic.Int32
	empty := &raceStep{match: isObjectsDelete, every: true, serve: func(w http.ResponseWriter, r *http.Request, _ http.Handler) {
		answered.Add(1)
		var req struct {
			Objects []struct{} `xml:"Object"`
		}
		if err := xml.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		sent.Add(int32(len(req.Objects)))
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
	// #2035 review, E5: of each key its deletes sent.
	assert.Contains(t, stdout, fmt.Sprintf("⚠️  Prune incomplete: deleted 0 of %d object(s)", sent.Load()),
		"nothing is counted deleted")
	assert.NotContains(t, stdout, "✅ Pruned")
	manifestKey := manifest.UploadKey(prefix, v1, manifest.ManifestFileNameGZ)
	assert.ErrorContains(t, err, manifestKey, "each key whose delete isn't confirmed is named")
	assert.ErrorContains(t, err, "the answer to its DeleteObjects doesn't list it as deleted")
	assert.ElementsMatch(t, []string{v1, v2, ids[2]}, versionsUnder(t, e, prefix), "every version is still stored")
	assert.NotContains(t, stdout, "Budget store: closed")
	assert.Equal(t, open1, openEntriesOf(t, v1), "the budget store closes nothing of v1")
	assert.Equal(t, open2, openEntriesOf(t, v2), "the budget store closes nothing of v2")
}

// TestDelete_KeepsTheManifestWhenADeleteIsntConfirmed pins #2015 for
// delete (#2035 review, Low). The answer to a DeleteObjects that left one of
// an upload's chunks lists it neither deleted nor refused, and a HEAD finds
// it still stored: its delete isn't confirmed. delete names it, keeps the
// upload's manifest, so a delete run again finds what is left, and exits 1.
func TestDelete_KeepsTheManifestWhenADeleteIsntConfirmed(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "delete-unconfirmed-2015"
	m, _ := e.uploadChunked(t, prefix)
	require.NotEmpty(t, m.Chunks)
	chunk := manifest.ResolveObjectKey(m.Prefix, m.Bucket, m.Chunks[0].S3Key)
	pd := &partialDeleteEndpoint{}
	raceProxy(t, &raceStep{match: isObjectsDelete, every: true, serve: func(w http.ResponseWriter, r *http.Request, _ http.Handler) {
		pd.deleteObjects(w, r, e, map[string]string{chunk: keptQuietly})
	}})

	out, err := runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/"+prefix+"/uploads/"+m.UploadID, "--region", testRegion, "--yes")
	require.Error(t, err, out)
	assert.Equal(t, ExitError, ExitCode(err), "%v", err)
	assert.Contains(t, out, "⚠️  Deletion incomplete: 1 object(s) could not be deleted")
	assert.Contains(t, out, chunk+": the answer to its DeleteObjects doesn't list it as deleted, and it is still stored")
	assert.Contains(t, out, "The manifest was kept")
	assert.NotContains(t, out, "Deletion complete")
	keys := e.keysUnder(t, prefix, m.UploadID)
	assert.Contains(t, keys, chunk)
	assert.Contains(t, keys, manifest.UploadKey(prefix, m.UploadID, manifest.ManifestFileNameGZ), "the manifest is kept")
}
