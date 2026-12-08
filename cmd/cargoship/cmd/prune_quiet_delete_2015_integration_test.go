//go:build integration

package cmd

import (
	"encoding/xml"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/dustin/go-humanize"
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
// #2035 review round 3, Low 1: an object under the upload's root at
// "Icon\r" is refused, its refusal read as one of "Icon\n", and it is still
// stored: two errors of one key, so delete counts two keys, not three.
func TestDelete_KeepsTheManifestWhenADeleteIsntConfirmed(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "delete-unconfirmed-2015"
	m, _ := e.uploadChunked(t, prefix)
	require.NotEmpty(t, m.Chunks)
	chunk := manifest.ResolveObjectKey(m.Prefix, m.Bucket, m.Chunks[0].S3Key)
	icon := e.putUnderRoot(t, prefix, m.UploadID, "Icon\r")
	before := e.storedBytes(t, prefix)
	pd := &partialDeleteEndpoint{}
	raceProxy(t, &raceStep{match: isObjectsDelete, every: true, serve: func(w http.ResponseWriter, r *http.Request, _ http.Handler) {
		pd.deleteObjects(w, r, e, map[string]string{chunk: keptQuietly, icon: refusedRaw})
	}})

	out, err := runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/"+prefix+"/uploads/"+m.UploadID, "--region", testRegion, "--yes")
	require.Error(t, err, out)
	assert.Equal(t, ExitError, ExitCode(err), "%v", err)
	assert.Contains(t, out, "⚠️  Deletion incomplete: 2 object(s) could not be deleted")
	assert.ErrorContains(t, err, "deletion incomplete: 2 of ")
	assert.Contains(t, out, chunk+": the answer to its DeleteObjects doesn't list it as deleted, and it is still stored")
	assert.Contains(t, out, icon+": the answer to its DeleteObjects doesn't list it as deleted, and it is still stored")
	assert.Contains(t, out, strings.TrimSuffix(icon, "\r")+"\n: refused by the test proxy", "the refusal as it came is named")
	assert.Contains(t, out, "Space freed:      "+humanize.Bytes(uint64(before-e.storedBytes(t, prefix))), "of what was deleted")
	assert.Contains(t, out, "The manifest was kept")
	assert.NotContains(t, out, "Deletion complete")
	keys := e.keysUnder(t, prefix, m.UploadID)
	assert.Contains(t, keys, chunk)
	assert.Contains(t, keys, manifest.UploadKey(prefix, m.UploadID, manifest.ManifestFileNameGZ), "the manifest is kept")
}

// TestDelete_ARefusalOfAKeyGoneIsNoFailure pins the #2035 review round 3's
// Low 2. The refusal of an object at "Icon\r" under the upload's root read
// as one of "Icon\n", no key sent, and the HEAD of the key sent found it
// gone: every key sent was deleted, but delete said "0 object(s) could not
// be deleted", kept the manifest, and exited 1. It fails only when a key
// sent isn't deleted.
func TestDelete_ARefusalOfAKeyGoneIsNoFailure(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "delete-refused-gone-2015"
	m, _ := e.uploadChunked(t, prefix)
	icon := e.putUnderRoot(t, prefix, m.UploadID, "Icon\r")
	pd := &partialDeleteEndpoint{}
	raceProxy(t, &raceStep{match: isObjectsDelete, every: true, serve: func(w http.ResponseWriter, r *http.Request, _ http.Handler) {
		pd.deleteObjects(w, r, e, map[string]string{icon: goneRefusedRaw})
	}})

	out, err := runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/"+prefix+"/uploads/"+m.UploadID, "--region", testRegion, "--yes")
	require.NoError(t, err, out)
	require.Contains(t, pd.refused, icon, "the proxy refused it")
	assert.Contains(t, out, "✅ Deletion complete!")
	assert.NotContains(t, out, "Deletion incomplete")
	assert.Empty(t, e.keysUnder(t, prefix, m.UploadID), "the upload, its manifest too, is gone")
}

// putUnderRoot stores an object at name under upload id's root, one its
// manifest doesn't name, and returns its key.
func (e *uploadEmulator) putUnderRoot(t *testing.T, prefix, id, name string) string {
	t.Helper()
	key := manifest.UploadKey(prefix, id, name)
	_, err := e.s3.PutObject(t.Context(), &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key),
		Body: strings.NewReader("cargoship-test 2035 an object the manifest doesn't name\n")})
	require.NoError(t, err)
	return key
}
