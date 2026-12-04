package manifest

import (
	"context"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// tieringArchivedDownloader answers GetObject for every key as S3 does for an
// INTELLIGENT_TIERING object in its Deep Archive Access tier: 403
// InvalidObjectState naming the class and the access tier.
type tieringArchivedDownloader struct{ fakeDownloader }

func (tieringArchivedDownloader) GetObject(context.Context, *s3.GetObjectInput, ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	return nil, &types.InvalidObjectState{
		Message:      aws.String("The operation is not valid for the object's access tier"),
		StorageClass: types.StorageClassIntelligentTiering,
		AccessTier:   types.IntelligentTieringAccessTierDeepArchiveAccess,
	}
}

// TestDeepVerify_IntelligentTieringArchiveTierHint pins #1434's hint: a chunk
// in an INTELLIGENT_TIERING archive tier was reported as "in the
// INTELLIGENT_TIERING storage class", which reads as a readable class, with
// the advice that cargoship restore requests the retrieval, which it didn't
// for this class. The detail now names the access tier, and says the restore
// moves the object back to the Frequent Access tier, since it has no restored
// copy that expires.
func TestDeepVerify_IntelligentTieringArchiveTierHint(t *testing.T) {
	a := []byte("cargoship-test 1434 tiering")
	m := &Manifest{
		Version: ManifestVersion, Bucket: "bkt", Prefix: "pfx", CompressionType: "zstd", ChecksumAlgorithm: ChecksumAlgorithmSHA256,
		Chunks: []ChunkEntry{{ID: 0, S3Key: "uploads/u/shard-0/chunk-0.tar.zst", Checksum: sha256hex(a)}},
		Files:  []FileEntry{{Path: "a.txt", S3Key: "uploads/u/shard-0/chunk-0.tar.zst", Size: int64(len(a)), Checksum: sha256hex(a)}},
	}
	dv := NewDeepVerifier(m, tieringArchivedDownloader{fakeDownloader{objects: map[string][]byte{}}})

	chunks, err := dv.VerifyChunks(context.Background())
	require.NoError(t, err)
	require.Len(t, chunks.Chunks, 1)
	assert.Equal(t, ChunkVerifyArchived, chunks.Chunks[0].Status)
	detail := chunks.Chunks[0].Err
	assert.Contains(t, detail, "INTELLIGENT_TIERING")
	assert.Contains(t, detail, "Deep Archive Access tier", "the detail must say the object is in an archive tier")
	assert.Contains(t, detail, "Frequent Access", "and that the restore brings it back, not a copy")
}
