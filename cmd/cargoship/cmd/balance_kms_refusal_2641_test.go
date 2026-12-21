package cmd

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// headAnswers2641 is a manifest.S3ObjectReader that answers a HEAD of each key
// in it, NotFound for any other, and no GET.
type headAnswers2641 map[string]*s3.HeadObjectOutput

// HeadObject returns the HEAD of in.Key.
func (h headAnswers2641) HeadObject(_ context.Context, in *s3.HeadObjectInput, _ ...func(*s3.Options)) (*s3.HeadObjectOutput,
	error) {
	if out, ok := h[aws.ToString(in.Key)]; ok {
		return out, nil
	}
	return nil, &types.NotFound{}
}

// GetObject fails: the guard's DataKey reads no object.
func (h headAnswers2641) GetObject(context.Context, *s3.GetObjectInput, ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	return nil, errors.New("headAnswers2641 serves no GET")
}

// TestBalanceKMSRefusal_DataUnderKMSWithNoKeyID pins the #2641 review,
// round 3. With --trust-plaintext-manifest, --repair --execute went through
// whenever S3 reported the version's data under SSE-KMS with no key ID, and
// stored the repaired manifest as its content records: with no SSE, or under
// another key, over data under KMS. S3 reports the AWS managed key so, which
// passes only for a manifest that records it; --execute still refuses it.
func TestBalanceKMSRefusal_DataUnderKMSWithNoKeyID(t *testing.T) {
	const id = "20261201-aaaaaaaaaaaaaaaa"
	chunk := manifest.UploadKey("p", id, "shard-0/chunk-0.tar.zst")
	at := manifest.UploadKey("p", id, manifest.ManifestFileNameGZ)
	written := time.Now().Add(-time.Hour)
	heads := headAnswers2641{
		at:    {LastModified: aws.Time(written)},
		chunk: {ServerSideEncryption: types.ServerSideEncryptionAwsKms, LastModified: aws.Time(written.Add(-time.Minute))},
	}
	for _, tc := range []struct {
		name, records   string
		repair, refused bool
	}{
		{"--repair --execute, a manifest that records no key", "", true, true},
		{"--repair --execute, one that records another key", "arn:aws:kms:us-west-2:111122223333:key/one", true, true},
		{"--repair --execute, one that records the AWS managed key", awsManagedS3Key, true, false},
		{"--repair --execute, one that records it by its alias ARN", "arn:aws:kms:us-west-2:111122223333:alias/aws/s3",
			true, false},
		{"--execute, one that records the AWS managed key", awsManagedS3Key, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := &manifest.Manifest{UploadID: id, Prefix: "p", Chunks: []manifest.ChunkEntry{{S3Key: chunk}}}
			if tc.records != "" {
				m.Encryption = &manifest.EncryptionMetadata{DataKMSKeyID: tc.records}
			}
			srcs := map[string]manifest.ManifestSource{id: {Bucket: "b", Key: at}}
			g := manifest.NewManifestStorageGuard(heads, "b", "p", id).Trust(true).
				Chain(manifest.NewReadChain("p", []*manifest.Manifest{m}, srcs))
			object, enc, err := g.DataKey(context.Background())
			require.NoError(t, err)
			require.Equal(t, chunk, object, "the guard finds the data under KMS")
			require.Empty(t, enc.KMSKeyID, "with no key ID")

			err = balanceKMSRefusal(context.Background(), g, nil, "b", m, tc.repair)
			if !tc.refused {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.ErrorIs(t, err, manifest.ErrManifestDowngrade)
		})
	}
}
