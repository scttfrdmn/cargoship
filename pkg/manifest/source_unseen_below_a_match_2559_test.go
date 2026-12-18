package manifest

import (
	"context"
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// samplesGone2559 is plaintext version id under k with four chunks, the
// first three the ones the guard samples (ownSamples) and gone, deleted by
// someone who may delete objects in the bucket, and its last, kept: the one
// a read reads. It returns that one's key. gone deletes the three from f.
func samplesGone2559(id string, k ObjectEncryption) (v chainVersion, kept string, gone func(f *storageFakeS3)) {
	c := func(n string) string { return UploadKey("p", id, "shard-0/chunk-"+n+".tar.zst") }
	kept = c("3")
	v = chainVersion{id: id, manifest: sealedAt(k), data: sealedData(k), claim: k.KMSKeyID,
		foreign: []string{c("1"), c("2"), kept}, extra: map[string]storedObject{kept: sealedAt(k)}}
	return v, kept, func(f *storageFakeS3) { delete(f.objects, chunkOf(id)) }
}

// TestManifestStorageGuard_CheckHeadJoinsAnOlderVersionsHiddenPartFlat pins
// the #2559 review's M1. An older version sealed over a plaintext one, whose
// walk below reached a refusal and left a version unchecked beside it
// (#2541), was returned by sealedOverPlaintextVerdict as a join of the two,
// within CheckHead's: verify lays out each part of that join that isn't a
// refusal on a line of its own (#2527), and printed the unchecked one as
// part of the refusal. Each is now a part of CheckHead's join of its own.
func TestManifestStorageGuard_CheckHeadJoinsAnOlderVersionsHiddenPartFlat(t *testing.T) {
	k := sealedK1
	chain := []chainVersion{
		{id: "v5", encrypted: true, manifest: sealedAt(k), data: sealedData(k)},
		{id: "v4", encrypted: true, manifest: sealedAt(k), data: sealedData(k)},
		{id: "v3", manifest: sealedAt(k), data: sealedData(k), claim: k.KMSKeyID},
		{id: "v2", manifest: sealedAt(sealedK3), data: sealedData(sealedK3), claim: sealedK3.KMSKeyID},
	}
	f, c := buildChain(chain)
	f.headErr = map[string]error{chunkOf("v3"): failedHEADs2541[0].err}
	err := NewManifestStorageGuard(f, "b", "p", "v5").Chain(c).CheckHead(context.Background())
	require.Error(t, err)
	joined, ok := err.(interface{ Unwrap() []error })
	require.True(t, ok, "a join: %v", err)
	var refusal *ManifestKeyError
	var unchecked *ManifestUncheckedError
	for _, part := range joined.Unwrap() {
		assert.NotEqual(t, "*errors.joinError", fmt.Sprintf("%T", part), "no join within the join: %v", part)
		switch e := part.(type) {
		case *ManifestKeyError:
			refusal = e
		case *ManifestUncheckedError:
			unchecked = e
		}
	}
	require.NotNil(t, refusal, "v4's refusal, for v2's key: %v", err)
	assert.Equal(t, "v4", refusal.UploadID)
	require.NotNil(t, unchecked, "v4's walk left v3 unchecked: %v", err)
	assert.Equal(t, "v3", unchecked.Below)
}

// TestManifestStorageGuard_CheckHeadSaysAHEADRefusedOfASealedVersionsOwnDataWasntChecked
// pins the #2559 review's round 2, M3. Since #2515 a sealed version's walk
// goes on past data under the seal key, to the versions below it. CheckHead
// returned nil when data was found, so plain verify said nothing of a
// version whose HEAD S3 refused, as it does a missing object for a caller
// without s3:ListBucket: "not checked", which the docs say it reports, wasn't
// said. It returns that HEAD's refusal now: of the sealed version's own data,
// which is judged as it is read. A missing object is named by Missing, and
// data was found, so that is still nil, not "no data object it looked for
// was found". A version below whose data isn't seen leaves the sealed
// version unchecked (#2569), which CheckHead returns as a read refuses it.
func TestManifestStorageGuard_CheckHeadSaysAHEADRefusedOfASealedVersionsOwnDataWasntChecked(t *testing.T) {
	ka, kds := sealedK1, sealedK2
	forbidden := sdkHeadError(http.StatusForbidden, "Forbidden", "Forbidden")
	sealed := func(id string, k ObjectEncryption) chainVersion {
		return chainVersion{id: id, encrypted: true, manifest: sealedAt(k), data: sealedData(k)}
	}
	plain := func(id string, k ObjectEncryption) chainVersion {
		return chainVersion{id: id, manifest: sealedAt(k), data: sealedData(k), claim: k.KMSKeyID}
	}
	overAMatch := []chainVersion{sealed("v3", ka), plain("v2", ka)}
	belowAMatch := []chainVersion{sealed("v3", ka), plain("v2", ka), plain("v1", kds)}
	overASealed := []chainVersion{sealed("v3", ka), plain("v2", ka), sealed("v1", ka)}
	for _, tc := range []struct {
		name   string
		chain  []chainVersion
		denied string   // the object whose HEAD S3 refuses
		gone   []string // the objects deleted
		// refused: CheckHead returns the refusal of denied's HEAD; nil
		// otherwise. below: the version below left unseen (#2569).
		refused bool
		below   string
	}{
		{name: "its own, over a match, refused", chain: overAMatch, denied: chunkOf("v3"), refused: true},
		{name: "its own, over a match, missing", chain: overAMatch, gone: []string{chunkOf("v3")}},
		{name: "its own, over a version sealed under the seal key, refused", chain: overASealed, denied: chunkOf("v3"),
			refused: true},
		{name: "its own, over a version sealed under the seal key, missing", chain: overASealed,
			gone: []string{chunkOf("v3")}},
		{name: "below a match, refused", chain: belowAMatch, denied: chunkOf("v1"), below: "v1"},
		{name: "below a match, missing", chain: belowAMatch, gone: []string{chunkOf("v1")}, below: "v1"},
		{name: "over a version sealed under the seal key, missing", chain: overASealed, gone: []string{chunkOf("v2")},
			below: "v2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, c := buildChain(tc.chain)
			for _, k := range tc.gone {
				delete(f.objects, k)
			}
			if tc.denied != "" {
				f.headErr = map[string]error{tc.denied: forbidden}
			}
			g := NewManifestStorageGuard(f, "b", "p", tc.chain[0].id).Chain(c)
			err := g.CheckHead(context.Background())
			assert.Equal(t, tc.gone, g.Missing(), "each object found missing is named")
			switch {
			case tc.below != "":
				assertUnseenBelow2569(t, err, "v3", tc.below)
			case !tc.refused:
				require.NoError(t, err, "data was found, and what is missing is named by Missing")
			default:
				require.Error(t, err, "the HEAD of %s that S3 refused", tc.denied)
				assert.ErrorIs(t, err, forbidden)
				assert.True(t, IsAccessDenied(err), "verify's \"not checked\" with no retry hint: %v", err)
				assert.NotErrorIs(t, err, ErrDataObjectMissing, "data was found")
			}
		})
	}
}
