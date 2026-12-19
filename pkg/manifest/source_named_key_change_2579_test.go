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
		// #2589 review, n4: vX isn't a version of the chain, below the
		// version v3 builds on.
		assert.Contains(t, err.Error(), "the data of upload vX, which it names under that upload's root, is stored")
		assert.NotContains(t, err.Error(), "below the version it builds on")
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

// TestManifestStorageGuard_ASealedVersionsDataOfAnotherUploadKeepsItsBoundaries
// pins the boundaries of #2579 (#2589 review, n3), so that a change to
// sealedParentOf doesn't move them silently. A version sealed under Ka that
// builds on none, naming vX's objects under Kds, has nothing below it to
// show a second key: the seal key alone reads it, with a note, its samples
// seen or not. A sealed version's own data under Kds is #2421's: the seal
// key alone reads it, with a note, whatever it builds on. A version sealed
// over a sealed one, naming vX's objects under Kds, is a change of key, as
// one over a plaintext version is.
func TestManifestStorageGuard_ASealedVersionsDataOfAnotherUploadKeepsItsBoundaries(t *testing.T) {
	ka, kds := sealedK1, sealedK2
	pruned := func(n int) string { return UploadKey("p", "vX", fmt.Sprintf("shard-0/chunk-%d.tar.zst", n)) }
	v1 := chainVersion{id: "v1", manifest: sealedAt(ka), data: sealedData(ka), claim: ka.KMSKeyID}
	v2 := chainVersion{id: "v2", encrypted: true, manifest: sealedAt(ka), data: sealedData(ka)}
	// named is v3, sealed under Ka, naming four of vX's objects: its three
	// samples stored as samples (missing when nil), and the fourth under Kds.
	named := func(samples *ObjectEncryption) chainVersion {
		extra := map[string]storedObject{pruned(3): sealedAt(kds)}
		if samples != nil {
			for n := range 3 {
				extra[pruned(n)] = sealedAt(*samples)
			}
		}
		return chainVersion{id: "v3", encrypted: true, manifest: sealedAt(ka),
			foreign: []string{pruned(0), pruned(1), pruned(2), pruned(3)}, extra: extra}
	}
	own := chainVersion{id: "v3", encrypted: true, manifest: sealedAt(ka), data: sealedData(kds)}
	read := func(t *testing.T, chain []chainVersion, key string, keys ...string) (*ManifestStorageGuard, error) {
		t.Helper()
		f, c := buildChain(chain)
		g := NewManifestStorageGuard(f, "b", "p", "v3").Chain(c).TrustKeys(keys).FailReads()
		_, err := g.GetObject(context.Background(), &s3.GetObjectInput{Bucket: aws.String("b"), Key: aws.String(key)})
		return g, err
	}
	// sealKeyAlone asserts that a read of key through chain is refused for
	// the seal key alone, and reads with it trusted, with a note.
	sealKeyAlone := func(t *testing.T, chain []chainVersion, key string) {
		t.Helper()
		for _, keys := range [][]string{nil, {kds.KMSKeyID}} {
			_, err := read(t, chain, key, keys...)
			require.Error(t, err, "%v trusted", keys)
			assert.ErrorIs(t, err, ErrManifestKeyNotTrusted)
			var ke *ManifestKeyError
			require.True(t, errors.As(err, &ke), "%v", err)
			assert.False(t, ke.keyChange(), "the seal key alone gets past it: %+v", ke)
			assert.Equal(t, ka.KMSKeyID, ke.Key)
		}
		g, err := read(t, chain, key, ka.KMSKeyID)
		require.NoError(t, err)
		require.NoError(t, g.Err())
		assert.Contains(t, strings.Join(g.Notes(), "\n"), "trusted on request (--trust-manifest-key "+ka.KMSKeyID)
	}

	for _, samples := range []struct {
		name string
		enc  *ObjectEncryption
	}{{"its samples under Ka", &ka}, {"its samples under Kds", &kds}, {"its samples missing", nil}} {
		t.Run("builds on none, "+samples.name, func(t *testing.T) {
			sealKeyAlone(t, []chainVersion{named(samples.enc)}, pruned(3))
		})
		t.Run("over a sealed version, "+samples.name, func(t *testing.T) {
			chain := []chainVersion{named(samples.enc), v2}
			for _, keys := range [][]string{nil, {ka.KMSKeyID}, {kds.KMSKeyID}} {
				_, err := read(t, chain, pruned(3), keys...)
				var ke *ManifestKeyError
				require.True(t, errors.As(err, &ke), "%v trusted: %v", keys, err)
				assert.True(t, ke.keyChange(), "a change of key, which needs both keys trusted: %+v", ke)
				assert.Equal(t, "v2", ke.Parent)
				assert.Equal(t, "vX", ke.Below)
			}
			g, err := read(t, chain, pruned(3), ka.KMSKeyID, kds.KMSKeyID)
			require.NoError(t, err)
			require.NoError(t, g.Err())
		})
	}
	for _, tc := range []struct {
		name  string
		chain []chainVersion
	}{
		{name: "over a plaintext version", chain: []chainVersion{own, v1}},
		{name: "building on none", chain: []chainVersion{own}},
		{name: "over a sealed version", chain: []chainVersion{own, v2}},
	} {
		t.Run("its own data under Kds, "+tc.name, func(t *testing.T) {
			sealKeyAlone(t, tc.chain, chunkOf("v3"))
		})
	}
}
