package manifest

import (
	"context"
	"errors"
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
// manifest stored under another key than its data, as it did. #2562 took
// that data as stored over, under a key its manifest neither records nor is
// stored under, and left v3 unchecked whatever is trusted, and a writer under
// NEW refused it with OLD trusted. The rule is for a manifest that records no
// key: one that records a key is judged by it.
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
// unless --trust-plaintext-manifest was passed. Round 2, R2-B1: below v3, a
// reader that can't resolve the alias takes that data as showing no key, so
// it reads with the seal key named (TestManifestStorageGuard_AnAliasTheReader
// CantResolveBelowASealedVersionShowsNoKey).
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
				var keys []string
				if r.r() == nil && len(tc.chain) > 1 {
					// Round 2, R2-B1: the seal key named.
					keys = []string{kds.KMSKeyID}
					_, err := readAlias2582(t, tc.chain, chunkOf(tc.chain[0].id), nil, false)
					assert.ErrorIs(t, err, ErrManifestKeyNotTrusted, "nothing shows the key")
				}
				for _, read := range []string{chunkOf(tc.chain[0].id), chunkOf("v1")} {
					g, err := readAlias2582(t, tc.chain, read, r.r(), false, keys...)
					require.NoError(t, err, read)
					require.NoError(t, g.Err())
					assert.Contains(t, strings.Join(g.Notes(), "\n"), "before v0.44.0")
				}
				f, c := buildChain(tc.chain)
				g := NewManifestStorageGuard(f, "b", "p", tc.chain[0].id).Chain(c).TrustKeys(keys)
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

// manifestsToo2585 is the way out of data lost below a sealed version whose
// manifest records no key: store it again under the dataset's KMS key, and
// its manifests too.
const manifestsToo2585 = "under the dataset's KMS key, and its manifests too unless they are stored under it already"

// TestManifestStorageGuard_TheWayOutOfLostDataUnderAManifestThatRecordsNoKeyStoresItToo
// pins a follow-up to PR #2585's security review, round 2. The ways out of a
// version below a sealed one whose data wasn't seen (#2569), or was stored
// over (#2541), said, for a version whose manifest records no key, to store
// that data again "under the dataset's KMS key". Data under a KMS key that S3
// dates after such a manifest, which isn't stored under that key, is stored
// over (#2562): below a manifest outside KMS, that way out was refused in
// turn, whatever is trusted. They say to store its manifests too, and that
// reads.
func TestManifestStorageGuard_TheWayOutOfLostDataUnderAManifestThatRecordsNoKeyStoresItToo(t *testing.T) {
	kds := sealedK2
	outside := storedObject{ObjectEncryption{Algorithm: "AES256"}, sealedNow}
	lost := chainVersion{id: "v1", manifest: outside, foreign: []string{chunkOf("v1")}}
	// v1 after the way out as it was: its data stored again under kds alone.
	dataAgain := chainVersion{id: "v1", manifest: outside, data: &storedObject{kds, junkAt2562}}
	// v1 after the way out as it is: its manifests stored again under kds too.
	both := chainVersion{id: "v1", manifest: storedObject{kds, junkAt2562.Add(time.Hour)},
		data: &storedObject{kds, junkAt2562}}

	for _, tc := range []struct {
		name   string
		v1     chainVersion
		stored bool
	}{
		{name: "its data lost", v1: lost},
		{name: "its data stored again under the dataset's key alone", v1: dataAgain, stored: true},
	} {
		for _, trust := range []trust2562{{name: "nothing trusted"},
			{name: "the key and plaintext manifests trusted", plain: true, keys: []string{kds.KMSKeyID}}} {
			t.Run(tc.name+", "+trust.name, func(t *testing.T) {
				g, err := read2562(t, []chainVersion{sealed2562("v3", kds), tc.v1}, chunkOf("v3"), trust)
				require.Error(t, err)
				var ue *ManifestUncheckedError
				require.ErrorAs(t, g.Err(), &ue)
				assert.Equal(t, tc.stored, errors.Is(err, ErrDataStoredOver))
				assert.Contains(t, err.Error(), manifestsToo2585)
			})
		}
	}
	t.Run("its data lost, a writer sealing over it", func(t *testing.T) {
		f, c := buildChain([]chainVersion{lost})
		g := NewManifestStorageGuard(f, "b", "p", "v1").Chain(c).Trust(true).WriterKeys([]string{kds.KMSKeyID}).
			WriterSeals(true)
		err := g.CheckChain(context.Background())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "store upload v1's missing data objects again, "+manifestsToo2585+
			", or write a full version")
	})
	t.Run("its data and manifests stored again under the dataset's key", func(t *testing.T) {
		chain := []chainVersion{sealed2562("v3", kds), both}
		for _, read := range []string{chunkOf("v3"), chunkOf("v1")} {
			g, err := read2562(t, chain, read, trust2562{})
			require.NoError(t, err, read)
			require.NoError(t, g.Err())
		}
		f, c := buildChain(chain)
		require.NoError(t, NewManifestStorageGuard(f, "b", "p", "v3").Chain(c).CheckHead(context.Background()))
		f, c = buildChain([]chainVersion{both})
		require.NoError(t, NewManifestStorageGuard(f, "b", "p", "v1").Chain(c).WriterKeys([]string{kds.KMSKeyID}).
			WriterSeals(true).CheckChain(context.Background()), "a writer sealing over it")
	})
}
