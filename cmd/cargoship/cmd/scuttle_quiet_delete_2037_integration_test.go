//go:build integration

package cmd

import (
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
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

// answerDeleted is a key a DeleteObjects answer lists as deleted.
var answerDeleted = regexp.MustCompile(`(?s)<Deleted><Key>([^<]*)</Key>.*?</Deleted>`)

// TestScuttle_ShowsNoErrorOfAKeyItConfirmed pins the #2089 review for
// scuttle's report. It counted the keys it sent and didn't confirm
// (manifest.UnconfirmedCount), but printed its first 10 error lines from
// every error DeleteConfirmed reported. A refusal whose key XML misread,
// "Icon\n" for "Icon\r" (#2035 review, M1), names no key sent: the key sent
// is HEADed, and one S3 no longer stores is deleted. So scuttle said
// "⚠️  Error: ...Icon\n: Access Denied" above "Scuttle complete!", of a key
// it had deleted. Its lines are now those of the keys it counts.
func TestScuttle_ShowsNoErrorOfAKeyItConfirmed(t *testing.T) {
	e := newUploadEmulator(t)
	deletionStore(t)
	const prefix = "scuttle-misread-2089"
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2089 scuttle\n"})
	e.uploadedIDWith(t, src, prefix, "--project", "p")
	require.NotZero(t, e.storedBytes(t, prefix))

	// The emulator deletes each key, and its answer's first deleted key is
	// turned into a refusal of that key as a misread names it: with an LF
	// after it, a key not sent.
	var misread atomic.Pointer[string]
	step := &raceStep{match: isObjectsDelete, every: true, serve: func(w http.ResponseWriter, r *http.Request, next http.Handler) {
		rec := httptest.NewRecorder()
		next.ServeHTTP(rec, r)
		body := rec.Body.Bytes()
		if m := answerDeleted.FindSubmatchIndex(body); rec.Code == http.StatusOK && m != nil && misread.Load() == nil {
			key := string(body[m[2]:m[3]])
			misread.Store(&key)
			body = slices.Concat(body[:m[0]], []byte("<Error><Key>"+key+"\n</Key><Code>AccessDenied</Code>"+
				"<Message>Access Denied</Message></Error>"), body[m[1]:])
		}
		for k, vs := range rec.Header() {
			if k != "Content-Length" {
				w.Header()[k] = vs
			}
		}
		w.WriteHeader(rec.Code)
		_, _ = w.Write(body)
	}}
	raceProxy(t, step)
	out, err := runOut(t, NewScuttleCmd(), "--bucket", e.bucket, "--prefix", prefix, "--force", "--region", testRegion)
	step.off.Store(true)
	require.NotNil(t, misread.Load(), "an answer refused a key as misread: %s", out)

	require.NoError(t, err, out)
	assert.Contains(t, out, "✅ Scuttle complete!")
	assert.NotContains(t, out, "Error:", "no line names the misread refusal")
	assert.NotContains(t, out, "Access Denied")
	assert.NotContains(t, out, "Errors:", "no key is counted left")
	assert.Zero(t, e.storedBytes(t, prefix), "everything is deleted")
}
