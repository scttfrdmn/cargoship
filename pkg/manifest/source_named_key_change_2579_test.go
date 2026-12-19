package manifest

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestManifestStorageGuard_ASealedVersionsDataOfAnotherUploadUnderAnotherKeyIsAKeyChange
// pins #2579. A version sealed under Ka over a plaintext one names data under
// another upload's root, as a version prune compacted names its pruned
// ancestors' objects (#2495), and one of those objects is under Kds. That
// data isn't the version's own (#2507 review, I1), and a change of key below
// a version sealed over plaintext ones needs both keys trusted (#2515). It
// was judged so only when none of the version's samples was seen (#2573
// review round 2, R1). With the samples seen, it was refused as the sealed
// version's own data under another key, which trusting Ka alone got past,
// with a note. Now each is a change of key, refused unless both keys are
// trusted, and the refusal names both. Data under Ka reads as before.
func TestManifestStorageGuard_ASealedVersionsDataOfAnotherUploadUnderAnotherKeyIsAKeyChange(t *testing.T) {
	ka, kds := sealedK1, sealedK2
	pruned := func(n int) string { return UploadKey("p", "vX", fmt.Sprintf("shard-0/chunk-%d.tar.zst", n)) }
	v1 := chainVersion{id: "v1", manifest: sealedAt(ka), data: sealedData(ka), claim: ka.KMSKeyID}
	// sealed is v3, sealed under Ka, naming four of vX's objects, which no
	// version of the chain is: its three samples stored as samples (missing
	// when nil), and the fourth as fourth.
	sealed := func(samples *ObjectEncryption, fourth ObjectEncryption) chainVersion {
		extra := map[string]storedObject{pruned(3): sealedAt(fourth)}
		if samples != nil {
			for n := range 3 {
				extra[pruned(n)] = sealedAt(*samples)
			}
		}
		return chainVersion{id: "v3", encrypted: true, manifest: sealedAt(ka),
			foreign: []string{pruned(0), pruned(1), pruned(2), pruned(3)}, extra: extra}
	}
	read := func(t *testing.T, chain []chainVersion, key string, keys []string) (*ManifestStorageGuard, error) {
		t.Helper()
		f, c := buildChain(chain)
		g := NewManifestStorageGuard(f, "b", "p", "v3").Chain(c).TrustKeys(keys).FailReads()
		_, err := g.GetObject(context.Background(), &s3.GetObjectInput{Bucket: aws.String("b"), Key: aws.String(key)})
		return g, err
	}
	assertKeyChange := func(t *testing.T, err error, data string) {
		t.Helper()
		require.Error(t, err, "data of another upload under Kds is a change of key from Ka")
		assert.ErrorIs(t, err, ErrManifestKeyNotTrusted)
		var ke *ManifestKeyError
		require.True(t, errors.As(err, &ke), "a key refused: %v", err)
		assert.True(t, ke.keyChange(), "a change of key, which needs both keys trusted: %+v", ke)
		assert.Equal(t, "v3", ke.UploadID)
		assert.Equal(t, ka.KMSKeyID, ke.Key)
		assert.Equal(t, kds.KMSKeyID, ke.Want)
		assert.Equal(t, "v1", ke.Parent)
		assert.Equal(t, "vX", ke.Below)
		assert.Equal(t, data, ke.DataKey)
		assert.Contains(t, err.Error(), "--trust-manifest-key "+kds.KMSKeyID+" --trust-manifest-key "+ka.KMSKeyID,
			"both keys are named, as both are needed")
	}
	for _, tc := range []struct {
		name    string
		samples *ObjectEncryption
		reads   []string
		first   string // the object the refusal names
	}{
		{name: "its samples seen, under Ka", samples: &ka, reads: []string{pruned(3)}, first: pruned(3)},
		{name: "its samples seen, under Kds", samples: &kds, reads: []string{pruned(0), pruned(3)}, first: pruned(0)},
		{name: "its samples missing", reads: []string{pruned(3)}, first: pruned(3)},
	} {
		chain := []chainVersion{sealed(tc.samples, kds), v1}
		for _, key := range tc.reads {
			for _, trust := range []struct {
				name string
				keys []string
			}{
				{name: "nothing trusted"},
				{name: "the seal key trusted", keys: []string{ka.KMSKeyID}},
				{name: "the data's key trusted", keys: []string{kds.KMSKeyID}},
			} {
				t.Run(tc.name+", "+trust.name+", "+key, func(t *testing.T) {
					_, err := read(t, chain, key, trust.keys)
					assertKeyChange(t, err, tc.first)
				})
			}
			t.Run(tc.name+", both keys trusted, "+key, func(t *testing.T) {
				g, err := read(t, chain, key, []string{ka.KMSKeyID, kds.KMSKeyID})
				require.NoError(t, err)
				require.NoError(t, g.Err())
				notes := strings.Join(g.Notes(), "\n")
				assert.Contains(t, notes, "--trust-manifest-key "+kds.KMSKeyID+" and "+ka.KMSKeyID,
					"the change of key is noted, as trusted on request")
			})
		}
		if tc.samples != nil && *tc.samples == kds {
			t.Run(tc.name+", plain verify", func(t *testing.T) {
				f, c := buildChain(chain)
				err := NewManifestStorageGuard(f, "b", "p", "v3").Chain(c).TrustKeys([]string{ka.KMSKeyID}).
					CheckHead(context.Background())
				assertKeyChange(t, err, pruned(0))
				f, c = buildChain(chain)
				require.NoError(t, NewManifestStorageGuard(f, "b", "p", "v3").Chain(c).
					TrustKeys([]string{ka.KMSKeyID, kds.KMSKeyID}).CheckHead(context.Background()))
			})
		}
	}
	t.Run("the same key: its data under Ka reads with nothing trusted", func(t *testing.T) {
		chain := []chainVersion{sealed(&ka, ka), v1}
		for _, key := range []string{pruned(0), pruned(3)} {
			g, err := read(t, chain, key, nil)
			require.NoError(t, err, key)
			require.NoError(t, g.Err())
			assert.Empty(t, g.Notes())
		}
		f, c := buildChain(chain)
		require.NoError(t, NewManifestStorageGuard(f, "b", "p", "v3").Chain(c).CheckHead(context.Background()))
	})
}
