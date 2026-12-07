package manifest

import (
	"bytes"
	"context"
	"io"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// bodyGetter answers GetObject with body and its ETag.
type bodyGetter struct {
	body []byte
	etag string
}

func (g bodyGetter) GetObject(context.Context, *s3.GetObjectInput, ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	return &s3.GetObjectOutput{Body: io.NopCloser(bytes.NewReader(g.body)), ETag: aws.String(g.etag)}, nil
}

// TestSentObjectStored_RecordsTheETagOfItsBytes pins #1843's review round 2
// (N1): a read-back that finds the bytes a write sent records the object's
// ETag, as the write itself does when its response arrives, so the write
// has a Stamp. One that finds other bytes records nothing.
func TestSentObjectStored_RecordsTheETagOfItsBytes(t *testing.T) {
	const etag = `"cargoship-test-1830-etag"`
	sent := SentObject{Bucket: "b", Key: "p/uploads/u/" + ManifestFileNameGZ, Body: []byte("cargoship-test manifest")}
	ours, err := sent.Stored(context.Background(), bodyGetter{body: sent.Body, etag: etag})
	require.NoError(t, err)
	require.True(t, ours)
	st, ok := sent.Stamp()
	require.True(t, ok, "a manifest read back as this write's has a stamp")
	assert.Equal(t, ObjectStamp{Key: sent.Key, Size: int64(len(sent.Body)), ETag: etag}, st)

	other := SentObject{Bucket: "b", Key: sent.Key, Body: []byte("cargoship-test another manifest")}
	ours, err = other.Stored(context.Background(), bodyGetter{body: sent.Body, etag: etag})
	require.NoError(t, err)
	require.False(t, ours)
	_, ok = other.Stamp()
	assert.False(t, ok, "another write's object isn't this one's")
}
