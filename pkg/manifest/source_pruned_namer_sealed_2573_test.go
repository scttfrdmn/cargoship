package manifest

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestManifestStorageGuard_ASealedVersionsUnseenPrunedObjectUnderAnotherKeyIsAKeyChange
// pins #2573's review round 2, R1. A version sealed over plaintext ones that
// names pruned versions' objects as its own data (#2495), none of whose
// samples is seen, leaves that data to be judged as it is read (walk.unseen).
// Read under another KMS key than the seal key, such an object is a change of
// key, as #2559's review (R2) judged it: refused, and read only with both keys
// trusted. #2573 removed that judgement (sealedParentOf) as unreachable after
// #2569; it wasn't, and trusting the seal key alone got the object read.
func TestManifestStorageGuard_ASealedVersionsUnseenPrunedObjectUnderAnotherKeyIsAKeyChange(t *testing.T) {
	ka, kds := sealedK1, sealedK2
	pruned := func(n int) string { return UploadKey("p", "vX", fmt.Sprintf("shard-0/chunk-%d.tar.zst", n)) }
	// v3, sealed under Ka, names four of vX's objects, which no version of
	// the chain is: its three samples are missing, and the fourth is kept,
	// under Kds. v1, below it, is under Ka.
	v3 := chainVersion{id: "v3", encrypted: true, manifest: sealedAt(ka),
		foreign: []string{pruned(0), pruned(1), pruned(2), pruned(3)},
		extra:   map[string]storedObject{pruned(3): sealedAt(kds)}}
	v1 := chainVersion{id: "v1", manifest: sealedAt(ka), data: sealedData(ka), claim: ka.KMSKeyID}
	read := func(t *testing.T, keys []string) (*ManifestStorageGuard, error) {
		t.Helper()
		f, c := buildChain([]chainVersion{v3, v1})
		g := NewManifestStorageGuard(f, "b", "p", "v3").Chain(c).TrustKeys(keys).FailReads()
		_, err := g.GetObject(context.Background(), &s3.GetObjectInput{Bucket: aws.String("b"),
			Key: aws.String(pruned(3))})
		return g, err
	}
	for _, tc := range []struct {
		name string
		keys []string
	}{
		{name: "nothing trusted"},
		{name: "the seal key trusted", keys: []string{ka.KMSKeyID}},
		{name: "the data's key trusted", keys: []string{kds.KMSKeyID}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := read(t, tc.keys)
			require.Error(t, err, "the pruned object under Kds is a change of key from Ka")
			assert.ErrorIs(t, err, ErrManifestKeyNotTrusted)
			var ke *ManifestKeyError
			require.True(t, errors.As(err, &ke), "a key refused: %v", err)
			assert.True(t, ke.keyChange(), "a change of key, which needs both keys trusted: %+v", ke)
			assert.Equal(t, "v3", ke.UploadID)
			assert.Equal(t, ka.KMSKeyID, ke.Key)
			assert.Equal(t, kds.KMSKeyID, ke.Want)
			assert.Equal(t, "v1", ke.Parent)
			assert.Equal(t, "vX", ke.Below)
			assert.Equal(t, pruned(3), ke.DataKey)
			assert.Contains(t, err.Error(), "--trust-manifest-key "+kds.KMSKeyID+" --trust-manifest-key "+ka.KMSKeyID,
				"both keys are named, as both are needed")
		})
	}
	t.Run("both keys trusted", func(t *testing.T) {
		g, err := read(t, []string{ka.KMSKeyID, kds.KMSKeyID})
		require.NoError(t, err)
		assert.NoError(t, g.Err())
		assert.NotEmpty(t, g.Notes(), "the change of key is noted, as trusted on request")
	})
}
