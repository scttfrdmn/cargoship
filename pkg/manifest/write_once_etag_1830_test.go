package manifest

import (
	"context"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRecordSent_RecordsTheStoredObject pins #1830's record of a manifest
// write: the key, size and ETag of the object stored, so a writer that
// can't read its manifests can tell from a listing that one was replaced in
// place. The ETag is the one S3 returned to the write that stored it, or to
// the read-back that found the object this write's (#1515). A write that
// failed records none.
func TestRecordSent_RecordsTheStoredObject(t *testing.T) {
	ctx := context.Background()
	m := &Manifest{UploadID: "20261206-0123456789abcdef", Bucket: "b", Prefix: "p", Version: "2.0"}
	for _, c := range []struct {
		name   string
		status int
		code   string
		opts   []WriteOption
	}{
		{name: "plain write"},
		{name: "conditional write", opts: []WriteOption{CreateOnly()}},
	} {
		var sent SentObject
		store := &conditionalStore{status: c.status, code: c.code}
		require.NoError(t, m.UploadToS3(ctx, storeClient(t, store), true, append(c.opts, RecordSent(&sent))...), c.name)
		stamp, ok := sent.Stamp()
		require.True(t, ok, c.name)
		assert.Equal(t, ObjectStamp{Key: UploadKey("p", m.UploadID, ManifestFileNameGZ), Size: int64(len(sent.Body)),
			ETag: `"cargoship-test"`}, stamp, c.name)
		assert.NotZero(t, stamp.Size, c.name)
	}

	store := &condObjectStore{objects: map[string][]byte{}, getETag: `"cargoship-test-read-back"`}
	var sent SentObject
	require.NoError(t, m.UploadToS3(ctx, lossyStoreClient(t, store), true, CreateOnly(), RecordSent(&sent)))
	stamp, ok := sent.Stamp()
	require.True(t, ok)
	assert.Equal(t, `"cargoship-test-read-back"`, stamp.ETag, "the response to the PUT that stored it was lost")

	for _, refused := range []*conditionalStore{
		{status: http.StatusPreconditionFailed, code: "PreconditionFailed"},
		{status: http.StatusNotImplemented, code: "NotImplemented"}, // #3138: a store without conditional writes
	} {
		sent = SentObject{}
		require.Error(t, m.UploadToS3(ctx, storeClient(t, refused), true, CreateOnly(), RecordSent(&sent)), refused.code)
		_, ok = sent.Stamp()
		assert.False(t, ok, "a write that failed stored nothing it can vouch for (%s)", refused.code)
	}
}
