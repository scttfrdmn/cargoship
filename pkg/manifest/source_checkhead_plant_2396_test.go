package manifest

import (
	"context"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestManifestStorageGuard_CheckHeadJudgesAnOlderEncryptedVersionOverAPlaintextOne
// pins #2396 item 3. Plain verify (CheckHead) judged the HEAD as a read
// does, and each older version only by its link to the version it builds
// on, which for an encrypted version over a plaintext one judges nothing.
// So someone who may seal under K2 could plant v2 under K2 over a genuine
// plaintext v1, naming no data, and v3 under K2 over it: v3's link to v2
// matched, and plain verify passed what restore and verify --deep refuse.
// An older encrypted version that builds on a plaintext one is now judged as
// the HEAD would be, against the data at and below the version it builds on.
func TestManifestStorageGuard_CheckHeadJudgesAnOlderEncryptedVersionOverAPlaintextOne(t *testing.T) {
	plaintextV1 := chainVersion{id: "v1", manifest: sealedAt(sealedK1), data: sealedData(sealedK1), claim: sealedK1.KMSKeyID}
	for _, tc := range []struct {
		name  string
		chain []chainVersion
		// refused is the version refused, "" for none.
		refused string
	}{
		{name: "v3 and v2 planted under K2 over a genuine plaintext v1",
			chain: []chainVersion{{id: "v3", encrypted: true, manifest: sealedAt(sealedK2)},
				{id: "v2", encrypted: true, manifest: sealedAt(sealedK2)}, plaintextV1},
			refused: "v2"},
		{name: "the dataset encrypted from v2 on, under its key",
			chain: []chainVersion{{id: "v3", encrypted: true, manifest: sealedAt(sealedK1), data: sealedData(sealedK1)},
				{id: "v2", encrypted: true, manifest: sealedAt(sealedK1), data: sealedData(sealedK1)}, plaintextV1}},
		{name: "the same, v2 naming no data of its own",
			chain: []chainVersion{{id: "v3", encrypted: true, manifest: sealedAt(sealedK1), data: sealedData(sealedK1)},
				{id: "v2", encrypted: true, manifest: sealedAt(sealedK1)}, plaintextV1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, c := buildChain(tc.chain)
			err := NewManifestStorageGuard(f, "b", "p", "v3").Chain(c).CheckHead(context.Background())

			// A restore of v1's data, as the read refuses it or serves it.
			rf, rc := buildChain(tc.chain)
			rg := NewManifestStorageGuard(rf, "b", "p", "v3").Chain(rc).FailReads()
			_, readErr := rg.GetObject(context.Background(), &s3.GetObjectInput{Bucket: aws.String("b"),
				Key: aws.String(chunkOf("v1"))})

			if tc.refused == "" {
				require.NoError(t, err)
				require.NoError(t, readErr, "a restore reads it too")
				return
			}
			require.Error(t, readErr, "the test tests nothing unless a restore refuses it")
			assert.ErrorIs(t, rg.Err(), ErrManifestKeyNotTrusted)
			var ke *ManifestKeyError
			require.ErrorAs(t, err, &ke, "plain verify refuses what a restore refuses")
			assert.Equal(t, tc.refused, ke.UploadID)
			assert.ErrorIs(t, err, ErrManifestKeyNotTrusted)
			assert.ErrorIs(t, err, ErrManifestDowngrade, "verify says --deep refuses it")
		})
	}
}

// TestManifestStorageGuard_CheckHeadRefusesAnUnsealedVersionOnce pins #2493
// review nit 1. An encrypted version read without learning the key it is
// sealed under is refused by its link (sealedLinkVerdict), and, as it builds
// on a plaintext version, was judged again as the HEAD is, which returns the
// same refusal: plain verify printed it twice.
func TestManifestStorageGuard_CheckHeadRefusesAnUnsealedVersionOnce(t *testing.T) {
	f, c := buildChain([]chainVersion{
		{id: "v3", encrypted: true, manifest: sealedAt(sealedK1), data: sealedData(sealedK1)},
		{id: "v2", encrypted: true, manifest: sealedAt(sealedK1), data: sealedData(sealedK1), unsealed: true},
		{id: "v1", manifest: sealedAt(sealedK1), data: sealedData(sealedK1), claim: sealedK1.KMSKeyID},
	})
	err := NewManifestStorageGuard(f, "b", "p", "v3").Chain(c).CheckHead(context.Background())
	var ke *ManifestKeyError
	require.ErrorAs(t, err, &ke)
	assert.Equal(t, 1, strings.Count(err.Error(), "upload v2's encrypted manifest s3://"), "%v", err)
}
