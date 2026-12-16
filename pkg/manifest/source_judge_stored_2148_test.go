package manifest

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// gettingFakeS3 is storageFakeS3 counting GetObject requests.
type gettingFakeS3 struct {
	*storageFakeS3
	gets atomic.Int32
}

func (f *gettingFakeS3) GetObject(ctx context.Context, in *s3.GetObjectInput, opts ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	f.gets.Add(1)
	return f.storageFakeS3.GetObject(ctx, in, opts...)
}

// TestManifestStorageGuard_JudgeStored pins #2148: the guard judges an object
// by how its HEAD says it is stored as a read of it would, and records the
// verdict once. With FailReads, a read of an object it refused fails with
// that refusal and sends no request: a restore doesn't retrieve such an
// object from Glacier, so S3 couldn't serve it.
func TestManifestStorageGuard_JudgeStored(t *testing.T) {
	const (
		prefix = "p"
		id     = "20261215-aaaa"
		key    = "arn:aws:kms:us-west-2:111122223333:key/data"
	)
	kms := ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: key}
	sses3 := ObjectEncryption{Algorithm: "AES256"}
	recent := kmsManifestsSince.Add(72 * time.Hour)
	chunk := UploadKey(prefix, id, "shard-0/chunk-0.tar.zst")
	plain := UploadKey(prefix, id, ManifestFileNameGZ)

	tests := []struct {
		name      string
		objects   map[string]storedObject
		trust     bool
		wantRefus bool
		wantNote  string
	}{
		{name: "a manifest stored without the data's key is refused",
			objects: map[string]storedObject{chunk: {kms, recent}, plain: {sses3, recent}}, wantRefus: true},
		{name: "a manifest stored under the data's key isn't",
			objects: map[string]storedObject{chunk: {kms, recent}, plain: {kms, recent}}},
		{name: "trusted on request",
			objects: map[string]storedObject{chunk: {kms, recent}, plain: {sses3, recent}}, trust: true, wantNote: "trusted on request"},
		{name: "data outside KMS shows nothing of a plaintext manifest",
			objects: map[string]storedObject{chunk: {sses3, recent}, plain: {sses3, recent}}},
	}
	for _, tc := range tests {
		for _, failReads := range []bool{false, true} {
			t.Run(tc.name, func(t *testing.T) {
				ctx := context.Background()
				f := &gettingFakeS3{storageFakeS3: &storageFakeS3{objects: tc.objects}}
				g := NewManifestStorageGuard(f, "b", prefix, id).Trust(tc.trust)
				if failReads {
					g.FailReads()
				}
				stored := tc.objects[chunk]
				err := g.JudgeStored(ctx, chunk, stored.enc, stored.written)
				assert.Zero(t, f.gets.Load(), "the judgement reads no data")
				out, rerr := g.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("b"), Key: aws.String(chunk)})
				if tc.wantNote == "" {
					assert.Empty(t, g.Notes())
				} else {
					require.Len(t, g.Notes(), 1, "noted once, by the judgement, not again by the read")
					assert.Contains(t, g.Notes()[0], tc.wantNote)
				}
				if !tc.wantRefus {
					require.NoError(t, err)
					require.NoError(t, rerr)
					require.NotNil(t, out)
					assert.EqualValues(t, 1, f.gets.Load(), "the read goes ahead")
					assert.NoError(t, g.Err())
					return
				}
				require.Error(t, err)
				assert.ErrorIs(t, err, ErrManifestDowngrade)
				refused := g.Err()
				require.Error(t, refused)
				joined, ok := refused.(interface{ Unwrap() []error })
				require.True(t, ok)
				assert.Len(t, joined.Unwrap(), 1, "refused once, by the judgement, not again by the read")
				if failReads {
					require.Error(t, rerr, "a read of a refused object fails")
					assert.Equal(t, err, rerr, "with the judgement's refusal")
					assert.Nil(t, out)
					assert.Zero(t, f.gets.Load(), "and sends no request: the object wasn't retrieved")
					return
				}
				require.NoError(t, rerr, "without FailReads the read goes ahead, as verify --deep's does")
				assert.EqualValues(t, 1, f.gets.Load())
			})
		}
	}
}
