package manifest

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestManifestStorageGuard_DataStoredAgainUnderANewKeyInPlaceIsAKeyChange
// pins B1 of PR #2585's security review, probe G1. A version whose manifest
// records OLD, and is stored under it, its data stored again in place under
// NEW after it (aws s3 cp --sse aws:kms --sse-kms-key-id NEW, or S3 Batch
// Operations), with v3 sealed under NEW over it, is #2575's change of key:
// both keys are the dataset's, and it reads with both trusted, as recovery.md
// says, and --trust-plaintext-manifest for v1's own check, which refuses its
// manifest stored under another key than its data, as it did. #2562 took that data as stored over, under a key its manifest neither
// records nor is stored under, and left v3 unchecked whatever is trusted, and
// a writer under NEW refused it with OLD trusted. The rule is for a manifest
// that records no key: one that records a key is judged by it.
func TestManifestStorageGuard_DataStoredAgainUnderANewKeyInPlaceIsAKeyChange(t *testing.T) {
	knew, kold := sealedK1, sealedK2
	v1 := chainVersion{id: "v1", manifest: sealedAt(kold), data: &storedObject{knew, junkAt2562}, claim: kold.KMSKeyID}
	chain := []chainVersion{sealed2562("v3", knew), v1}
	both := trust2562{name: "both keys and plaintext manifests trusted", plain: true,
		keys: []string{knew.KMSKeyID, kold.KMSKeyID}}
	for _, read := range []string{chunkOf("v3"), chunkOf("v1")} {
		t.Run(both.name+", "+read, func(t *testing.T) {
			g, err := read2562(t, chain, read, both)
			require.NoError(t, err, "a change of key between two keys trusted")
			require.NoError(t, g.Err())
		})
		for _, trust := range []trust2562{{name: "nothing trusted"},
			{name: "NEW and plaintext manifests trusted", plain: true, keys: []string{knew.KMSKeyID}}} {
			t.Run(trust.name+", "+read, func(t *testing.T) {
				_, err := read2562(t, chain, read, trust)
				require.Error(t, err, "a change of key needs both keys trusted")
				assert.ErrorIs(t, err, ErrManifestKeyNotTrusted)
				assert.NotErrorIs(t, err, ErrDataStoredOver)
				assert.Contains(t, err.Error(), recordedMismatch2575+kold.KMSKeyID)
			})
		}
	}
	t.Run("plain verify, "+both.name, func(t *testing.T) {
		f, c := buildChain(chain)
		require.NoError(t, NewManifestStorageGuard(f, "b", "p", "v3").Chain(c).Trust(true).TrustKeys(both.keys).
			CheckHead(context.Background()))
	})
	for _, over := range []struct {
		name  string
		chain []chainVersion
		seals bool
	}{
		{name: "sealing over v1", chain: []chainVersion{v1}, seals: true},
		{name: "over v3, sealed over v1", chain: chain},
	} {
		t.Run("a writer under NEW, OLD and plaintext manifests trusted, "+over.name, func(t *testing.T) {
			f, c := buildChain(over.chain)
			g := NewManifestStorageGuard(f, "b", "p", over.chain[0].id).Chain(c).Trust(true).
				TrustKeys([]string{kold.KMSKeyID}).WriterKeys([]string{knew.KMSKeyID}).WriterSeals(over.seals)
			require.NoError(t, g.CheckChain(context.Background()), "OLD trusted")
		})
	}
}

// TestManifestStorageGuard_AnAliasVersionsDataStoredAgainUnderItsKeyReadsAsBefore
// pins B1 of PR #2585's security review, probes G3 and G3p. A version
// written before v0.44.0 with --kms-key-id alias/..., whose manifest records
// the alias and is stored outside KMS, its data stored again under the key
// the alias names (recovery's #1000 copy with --sse, or one of #2582's ways
// out, which name the recorded alias), reads as before. #2562 compared the
// recorded alias with the data's key ARN, which never match, so took that data
// as stored over: below v3 sealed under the key, v3 was left unchecked
// whatever is trusted, resolved or not, and alone, the version was refused
// unless --trust-plaintext-manifest was passed.
func TestManifestStorageGuard_AnAliasVersionsDataStoredAgainUnderItsKeyReadsAsBefore(t *testing.T) {
	kds := sealedK2
	pre44 := kmsManifestsSince.Add(-30 * 24 * time.Hour)
	v1 := chainVersion{id: "v1", manifest: storedObject{ObjectEncryption{Algorithm: "AES256"}, pre44},
		data: &storedObject{kds, junkAt2562}, claim: alias2582}
	for _, r := range []struct {
		name string
		r    func() KeyDescriber
	}{
		{name: "the alias resolved", r: func() KeyDescriber {
			return &aliases2582{keys: map[string]string{alias2582: kds.KMSKeyID}}
		}},
		{name: "no KMS client", r: func() KeyDescriber { return nil }},
	} {
		for _, tc := range []struct {
			name  string
			chain []chainVersion
		}{
			{name: "below a version sealed under its key", chain: []chainVersion{sealed2562("v3", kds), v1}},
			{name: "alone", chain: []chainVersion{v1}},
		} {
			t.Run(r.name+", "+tc.name, func(t *testing.T) {
				for _, read := range []string{chunkOf(tc.chain[0].id), chunkOf("v1")} {
					g, err := readAlias2582(t, tc.chain, read, r.r(), false)
					require.NoError(t, err, read)
					require.NoError(t, g.Err())
					assert.Contains(t, strings.Join(g.Notes(), "\n"), "before v0.44.0")
				}
				f, c := buildChain(tc.chain)
				g := NewManifestStorageGuard(f, "b", "p", tc.chain[0].id).Chain(c)
				if k := r.r(); k != nil {
					g.AliasResolver(k)
				}
				require.NoError(t, g.CheckHead(context.Background()), "plain verify")
			})
		}
	}
}

// TestManifestStorageGuard_AManifestHEADThatFailsShowsNoDataStoredOver pins
// N2 of PR #2585's security review. Judging data under a KMS key for being
// stored over takes a HEAD of its version's manifest (#2562), and one that
// failed, a throttle, was taken as stored over: no retry got past
// ErrDataStoredOver, and its ways out said to treat the dataset as tampered
// with. That HEAD's failure is the version's now, as a HEAD of its data that
// failed is, for a retry to get past.
func TestManifestStorageGuard_AManifestHEADThatFailsShowsNoDataStoredOver(t *testing.T) {
	ka, kds := sealedK1, sealedK2
	throttled := sdkHeadError(http.StatusServiceUnavailable, "SlowDown", "Please reduce your request rate")
	v1 := storedOver2562(sealedAt(kds), "", "")
	chain := []chainVersion{sealed2562("v3", ka), v1}
	build := func(chain []chainVersion) (*storageFakeS3, *ReadChain) {
		f, c := buildChain(chain)
		f.headErr = map[string]error{UploadKey("p", "v1", ManifestFileNameGZ): throttled}
		return f, c
	}
	for _, read := range []string{chunkOf("v3"), chunkOf("v1")} {
		t.Run("--trust-plaintext-manifest, "+read, func(t *testing.T) {
			f, c := build(chain)
			g := NewManifestStorageGuard(f, "b", "p", "v3").Chain(c).Trust(true).FailReads()
			_, err := g.GetObject(context.Background(), &s3.GetObjectInput{Bucket: aws.String("b"), Key: aws.String(read)})
			require.Error(t, err, "v1's manifest couldn't be HEADed")
			assert.NotErrorIs(t, err, ErrDataStoredOver, "a HEAD that failed shows nothing stored over")
			assert.ErrorIs(t, err, throttled)
			var ue *ManifestUncheckedError
			require.ErrorAs(t, g.Err(), &ue)
			assert.NotContains(t, err.Error(), "treat the dataset as tampered with")
		})
	}
	t.Run("a writer under Ka sealing over v1", func(t *testing.T) {
		f, c := build([]chainVersion{v1})
		g := NewManifestStorageGuard(f, "b", "p", "v1").Chain(c).Trust(true).WriterKeys([]string{ka.KMSKeyID}).
			WriterSeals(true)
		err := g.CheckChain(context.Background())
		require.Error(t, err, "a writer doesn't build on a version it couldn't judge")
		assert.NotErrorIs(t, err, ErrDataStoredOver)
		assert.ErrorIs(t, err, throttled)
	})
}
