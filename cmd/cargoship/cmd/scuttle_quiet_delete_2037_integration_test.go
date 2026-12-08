//go:build integration

package cmd

import (
	"io"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestScuttle_CountsOnlyTheDeletesItsAnswersConfirm pins #2037 for scuttle.
// It deleted with DeleteObjects in Quiet mode, whose answer lists only the
// keys it couldn't delete, so every other key read as deleted. An endpoint
// that answered 200 with an empty body and deleted nothing (#2015's shape)
// had scuttle print "Scuttle complete!", count every object deleted and
// the whole listing freed, and exit 0, of a prefix still stored whole. Its
// deletes now ask for each key's result, as delete's do (#2035): a key the
// answer doesn't list as deleted is HEADed, and one still stored isn't
// counted, is named, and fails the scuttle, which says it may still be
// stored and billed; the budget store closes none of it.
func TestScuttle_CountsOnlyTheDeletesItsAnswersConfirm(t *testing.T) {
	e := newUploadEmulator(t)
	deletionStore(t)
	const prefix = "scuttle-quiet-2037"
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2037 scuttle\n"})
	id := e.uploadedIDWith(t, src, prefix, "--project", "p")
	open := openEntriesOf(t, id)
	require.NotEmpty(t, open, "the upload is billed")
	before := e.storedBytes(t, prefix)
	require.NotZero(t, before)

	var answered atomic.Int32
	empty := &raceStep{match: isObjectsDelete, every: true, serve: func(w http.ResponseWriter, r *http.Request, _ http.Handler) {
		answered.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/xml")
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?>` +
			`<DeleteResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"></DeleteResult>`))
	}}
	raceProxy(t, empty)
	out, err := runOut(t, NewScuttleCmd(), "--bucket", e.bucket, "--prefix", prefix, "--force", "--region", testRegion)
	empty.off.Store(true)
	require.NotZero(t, answered.Load(), "scuttle sent its deletes: %s", out)

	require.Error(t, err, out)
	assert.Equal(t, ExitError, ExitCode(err), "%v", err)
	assert.Contains(t, out, "⚠️  Scuttle incomplete!")
	assert.NotContains(t, out, "Scuttle complete")
	assert.Contains(t, out, "Objects deleted:  0 objects", "nothing is counted deleted")
	assert.Contains(t, out, "Space freed:      0 B", "nothing is counted freed")
	assert.Contains(t, out, "the answer to its DeleteObjects doesn't list it as deleted, and it is still stored",
		"each key whose delete isn't confirmed is named")
	assert.Contains(t, out, "may still be stored and billed")
	assert.Equal(t, before, e.storedBytes(t, prefix), "everything is still stored")
	assert.NotContains(t, out, "Budget store: closed")
	assert.Equal(t, open, openEntriesOf(t, id), "the budget store closes nothing")
}
