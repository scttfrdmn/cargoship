//go:build integration

package cmd

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// conditionalWritesUnsupported is what a command says of a store that
// doesn't support conditional writes (#3138).
const conditionalWritesUnsupported = "this S3-compatible store doesn't support conditional writes " +
	"(If-None-Match / If-Match), which CargoShip requires so that two writers can't silently overwrite a manifest"

// withoutConditionalWrites fronts the emulator, for the commands the test
// runs from here on, as an S3-compatible store that doesn't implement
// conditional writes: it answers 501 NotImplemented to every request with
// If-Match or If-None-Match, and passes every other one on.
func withoutConditionalWrites(t *testing.T) *raceStep {
	t.Helper()
	refuse := notImplementedEvery(func(r *http.Request) bool {
		return r.Header.Get("If-Match") != "" || r.Header.Get("If-None-Match") != ""
	})
	raceProxy(t, refuse)
	return refuse
}

// notImplementedEvery is a step that answers every request match picks 501
// NotImplemented, as a store that doesn't implement what it asks for does,
// and records in fired that it has.
func notImplementedEvery(match func(*http.Request) bool) *raceStep {
	refuse := &raceStep{match: match, every: true}
	refuse.serve = func(w http.ResponseWriter, _ *http.Request, _ http.Handler) {
		refuse.fired.Store(true)
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusNotImplemented)
		_, _ = fmt.Fprint(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>NotImplemented</Code>`+
			`<Message>cargoship-test 3138</Message></Error>`)
	}
	return refuse
}

// storedManifestETag is the ETag of the stored final manifest of upload id under
// prefix.
func (e *uploadEmulator) storedManifestETag(t *testing.T, prefix, id string) string {
	t.Helper()
	out, err := e.s3.HeadObject(context.Background(), &s3.HeadObjectInput{Bucket: aws.String(e.bucket),
		Key: aws.String(manifest.UploadKey(prefix, id, manifest.ManifestFileNameGZ))})
	require.NoError(t, err)
	return aws.ToString(out.ETag)
}

// TestUpload_AStoreWithoutConditionalWritesFailsClosed pins #3138 for the
// final manifest (CreateOnly). The store answered its If-None-Match write
// NotImplemented, and it was sent again as a plain write, which replaced
// whatever manifest was at the key. The upload now fails, naming the
// store's missing feature, exits 1, and stores no manifest.
func TestUpload_AStoreWithoutConditionalWritesFailsClosed(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "no-conditional-upload"
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 3138 a", "b.txt": "cargoship-test 3138 b"})
	refuse := withoutConditionalWrites(t)

	out, err := e.upload(t, src, prefix, "--direct-upload=false")
	require.True(t, refuse.fired.Load(), "the store refused a conditional write:\n%s", out)
	for _, k := range e.keys(t, prefix) {
		assert.False(t, strings.HasSuffix(k, "/"+manifest.ManifestFileNameGZ), "no final manifest is stored: %s", k)
	}
	require.Error(t, err, out)
	assert.Equal(t, ExitError, ExitCode(err), "%v", err)
	assert.Contains(t, err.Error()+out, conditionalWritesUnsupported)
}

// TestBalance_AStoreWithoutConditionalWritesFailsClosed pins #3138 for an
// IfUnchanged rewrite. The store answered balance's If-Match write
// NotImplemented, and it was sent again as a plain write, so of two
// balances from one read the last one's manifest won, and the other's new
// chunks, or the chunks it then deleted, were named wrongly. The balance
// now fails, naming the store's missing feature, exits 1, leaves the
// manifest as it was, and deletes no vacated chunk.
func TestBalance_AStoreWithoutConditionalWritesFailsClosed(t *testing.T) {
	e := newUploadEmulator(t)
	prefix, id := balanceUpload(t, e, "no-conditional-balance", 2, 16*1024, 4, "STANDARD")
	was := e.storedManifestETag(t, prefix, id)
	before := e.keys(t, prefix)
	refuse := withoutConditionalWrites(t)

	out, err := e.balance(t, prefix, id, nil, "--execute", "--yes")
	require.True(t, refuse.fired.Load(), "the store refused a conditional write:\n%s", out)
	assert.Equal(t, was, e.storedManifestETag(t, prefix, id), "the manifest is as it was")
	after := e.keys(t, prefix)
	for _, k := range before {
		assert.Contains(t, after, k, "no vacated chunk is deleted")
	}
	require.Error(t, err, out)
	assert.Equal(t, ExitError, ExitCode(err), "%v", err)
	assert.Contains(t, err.Error(), conditionalWritesUnsupported)
}

// TestPrune_AStoreWithoutConditionalWritesFailsClosed pins #3138 for a
// prune on such a store, whose backup copy and compaction were each sent
// again as a plain write. It now stops at the backup, exits 1, and compacts
// and deletes nothing.
func TestPrune_AStoreWithoutConditionalWritesFailsClosed(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "no-conditional-prune"
	want, ids, dataset := compactionRaceChain(t, e, prefix, 2)
	pruned, kept := ids[0], ids[1]
	before := e.keys(t, prefix)
	refuse := withoutConditionalWrites(t)

	out, err := e.pruneKeeping(t, prefix, dataset, 1)
	require.True(t, refuse.fired.Load(), "the store refused a conditional write:\n%s", out)
	assert.Equal(t, before, e.keys(t, prefix), "nothing is deleted, and no backup is left")
	assert.Equal(t, pruned, e.manifestOf(t, prefix, kept).PreviousManifestID, "the version isn't compacted")
	require.Error(t, err, out)
	assert.Equal(t, ExitError, ExitCode(err), "%v", err)
	assert.Contains(t, err.Error(), conditionalWritesUnsupported)
	restoresAll(t, "s3://"+e.bucket+"/"+prefix+"/uploads/"+kept, want)
}

// TestPrune_AStoreWithoutIfMatchKeepsTheBackup pins the #3146 review's first
// finding, as round 3 settles it. A store that takes If-None-Match, on the
// backup copy too, but answers If-Match 501 stored the backup, and then
// refused the compaction's If-Match write. The backup stayed, with no word
// of it, and the next prune refused the version as another prune's. Round 1
// removed it; round 2 removed it once a read found the manifest as prune read
// it. But the 501 answers only the write's last attempt, and an earlier one,
// whose answer was lost, can still land after any read. So the backup is
// kept, and the error says the manifest was as read, and how to tell, once
// no attempt can land, whether the backup marks a compaction. Followed, the
// advice has the backup deleted, and a prune once the store takes If-Match
// compacts the version.
func TestPrune_AStoreWithoutIfMatchKeepsTheBackup(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "no-if-match-prune"
	want, ids, dataset := compactionRaceChain(t, e, prefix, 2)
	pruned, kept := ids[0], ids[1]
	before := e.keys(t, prefix)
	refuse := notImplementedEvery(func(r *http.Request) bool { return r.Header.Get("If-Match") != "" })
	raceProxy(t, refuse)

	out, err := e.pruneKeeping(t, prefix, dataset, 1)
	require.True(t, refuse.fired.Load(), "the store refused the compaction's If-Match write:\n%s", out)
	backups := e.backups(t, prefix)
	require.Len(t, backups, 1, "the backup is kept: an attempt of the write can still land")
	after := e.keys(t, prefix)
	for _, k := range before {
		assert.Contains(t, after, k, "nothing is deleted")
	}
	assert.Equal(t, pruned, e.manifestOf(t, prefix, kept).PreviousManifestID, "the version isn't compacted")
	require.Error(t, err, out)
	assert.Equal(t, ExitError, ExitCode(err), "%v", err)
	assert.Contains(t, err.Error(), conditionalWritesUnsupported)
	assert.Contains(t, err.Error(), "was still the manifest it read")
	assert.Contains(t, err.Error(), "so that no attempt the store hasn't answered can still land")
	// #3162: the manifest prune read, by its ETag, builds on the version
	// before it, and the backup then marks no compaction.
	read := etagCheck3162(e.bucket, manifest.UploadKey(prefix, kept, manifest.ManifestFileNameGZ),
		e.manifestETag3162(t, prefix, kept))
	assert.Contains(t, err.Error(), "built on the version before it when prune read it (it records a "+
		"previous_manifest_id). Check whether it is still that object: "+read+". If it matches, the backup marks no compaction: "+
		"delete it")
	assert.Contains(t, err.Error(), "Or it may be the compaction this prune sent")
	assertNoManifestParse3162(t, err.Error())
	restoresAll(t, "s3://"+e.bucket+"/"+prefix+"/uploads/"+kept, want)

	// The advice, followed: the version's manifest is the one prune read,
	// which builds on the version before it, so the backup is deleted.
	require.Contains(t, read, e.manifestETag3162(t, prefix, kept))
	require.NotEmpty(t, e.manifestOf(t, prefix, kept).PreviousManifestID)
	_, derr := e.s3.DeleteObject(context.Background(), &s3.DeleteObjectInput{Bucket: aws.String(e.bucket),
		Key: aws.String(backups[0])})
	require.NoError(t, derr)
	refuse.off.Store(true) // the store takes If-Match now
	out, err = e.pruneKeeping(t, prefix, dataset, 1)
	require.NoError(t, err, "with the backup deleted, the next prune compacts:\n%s", out)
	assert.Contains(t, out, "Pruned 1 version(s)")
	restoresAll(t, "s3://"+e.bucket+"/"+prefix+"/uploads/"+kept, want)
}

// TestUpload_AStoreWithoutConditionalWritesStoresNothingWhenItCantReadBack
// pins the #3146 review's second finding, for a writer whose read-back of
// its final manifest is denied (AccessDenied), as a write-only role's is. The
// store answered the conditional write 501, and a plain write followed it.
// Nothing is stored now, and the error names the store's missing feature.
// Whether the run then counts as failed or as unconfirmed is #3136's: until
// it counts a 501 as refused, the denied read-back leaves it unconfirmed. So
// this asserts only what holds either way.
func TestUpload_AStoreWithoutConditionalWritesStoresNothingWhenItCantReadBack(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "no-conditional-upload-no-read"
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 3146 a", "b.txt": "cargoship-test 3146 b"})
	refuse := notImplementedEvery(func(r *http.Request) bool {
		return r.Header.Get("If-Match") != "" || r.Header.Get("If-None-Match") != ""
	})
	denied := &raceStep{match: func(r *http.Request) bool {
		return r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/"+manifest.ManifestFileNameGZ)
	}, status: http.StatusForbidden, every: true}
	raceProxy(t, refuse, denied)

	out, err := e.upload(t, src, prefix, "--direct-upload=false")
	require.True(t, refuse.fired.Load(), "the store refused a conditional write:\n%s", out)
	for _, k := range e.keys(t, prefix) {
		assert.False(t, strings.HasSuffix(k, "/"+manifest.ManifestFileNameGZ), "no final manifest is stored: %s", k)
	}
	require.Error(t, err, out)
	assert.NotEqual(t, ExitOK, ExitCode(err), "%v", err)
	assert.Contains(t, err.Error()+out, conditionalWritesUnsupported)
}
