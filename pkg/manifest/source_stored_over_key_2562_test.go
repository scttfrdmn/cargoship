package manifest

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// junkAt2562 is when #2562's planter stored junk over a version's data: an
// hour after sealedNow, when the dataset's manifests were stored.
var junkAt2562 = sealedNow.Add(time.Hour)

// storedOver2562 is plaintext version v1 of #2562's plant: its manifest
// stored as manifest, recording claim, and junk under the planter's key ka
// stored over its first sampled object an hour after the dataset's
// manifests. rest says how its other two sampled objects are: "kds", stored
// under the dataset's key an hour before its manifest, as genuine data is;
// "missing"; or "" when it names no others.
func storedOver2562(manifest storedObject, claim, rest string) chainVersion {
	junk := storedObject{sealedK1, junkAt2562}
	v := chainVersion{id: "v1", manifest: manifest, data: &junk, claim: claim}
	if rest == "" {
		return v
	}
	c1 := UploadKey("p", "v1", "shard-0/chunk-1.tar.zst")
	c2 := UploadKey("p", "v1", "shard-0/chunk-2.tar.zst")
	v.foreign = []string{c1, c2}
	if rest == "kds" {
		genuine := storedObject{sealedK2, manifest.written.Add(-time.Hour)}
		v.extra = map[string]storedObject{c1: genuine, c2: genuine}
	}
	return v
}

// sealed2562 is version id, sealed under k, with its own data under k.
func sealed2562(id string, k ObjectEncryption) chainVersion {
	return chainVersion{id: id, encrypted: true, manifest: sealedAt(k), data: sealedData(k)}
}

// trust2562 is what a read of #2562's tests trusts: plaintext manifests
// (--trust-plaintext-manifest), and keys (--trust-manifest-key).
type trust2562 struct {
	name  string
	plain bool
	keys  []string
}

// read2562 reads key through chain, with trust, and returns what it refused.
func read2562(t *testing.T, chain []chainVersion, key string, trust trust2562) (*ManifestStorageGuard, error) {
	t.Helper()
	f, c := buildChain(chain)
	g := NewManifestStorageGuard(f, "b", "p", chain[0].id).Chain(c).Trust(trust.plain).TrustKeys(trust.keys).FailReads()
	_, err := g.GetObject(context.Background(), &s3.GetObjectInput{Bucket: aws.String("b"), Key: aws.String(key)})
	return g, err
}

// TestManifestStorageGuard_DataStoredOverUnderAKeyShowsNoKey pins #2562. The
// guard judged data outside KMS for being stored over since its version's
// manifest (#2397), and not data under a KMS key. So someone who may write to
// the bucket and use their key Ka stored junk under Ka over v1's first
// sampled object, after v1's manifest, and sealed v3 under Ka over v1: v1's
// data showed Ka, which matched v3's key, and --trust-plaintext-manifest,
// which got past v1's own check of its manifest stored under the dataset's
// key Kds, was all a read took to trust Ka. A v1 written before v0.44.0, whose
// own check only notes it, took no flag at all. Data under a KMS key dated
// after its version's manifest, under a key that manifest neither records nor
// is stored under, was stored over now, and shows nothing, as data outside
// KMS doesn't: the guard samples v1's next objects, and finds Kds, a change
// of key that needs both keys trusted, or, finding none, leaves v3 unchecked,
// whatever is trusted (#2541). Each is refused naming Ka. #2585 review, B1:
// only when v1's manifest records no key. One that records Kds is judged by
// what it records (#2575): data under Ka is a change of key from Kds, which
// reads with both keys trusted, as data stored again under a new key in place
// does. It was left unchecked, whatever is trusted.
func TestManifestStorageGuard_DataStoredOverUnderAKeyShowsNoKey(t *testing.T) {
	ka, kds := sealedK1, sealedK2
	sses3 := ObjectEncryption{Algorithm: "AES256"}
	old := storedObject{sses3, kmsManifestsSince.Add(-30 * 24 * time.Hour)}
	plainOnly := trust2562{name: "--trust-plaintext-manifest alone", plain: true}
	for _, tc := range []struct {
		name string
		v1   chainVersion
		// changed: v1's other samples show Kds, a change of key from Kds to
		// Ka, refused unless both are trusted; otherwise v3 is unchecked.
		// recorded: so does what v1's manifest records (#2575).
		changed, recorded bool
	}{
		{name: "its other samples under the dataset's key, its manifest under that key",
			v1: storedOver2562(sealedAt(kds), "", "kds"), changed: true},
		{name: "its other samples under the dataset's key, its manifest outside KMS",
			v1: storedOver2562(sealedAt(sses3), "", "kds"), changed: true},
		{name: "its other samples missing", v1: storedOver2562(sealedAt(kds), "", "missing")},
		{name: "no other sample", v1: storedOver2562(sealedAt(kds), "", "")},
		{name: "no other sample, its manifest outside KMS", v1: storedOver2562(sealedAt(sses3), "", "")},
		{name: "no other sample, its manifest written before v0.44.0", v1: storedOver2562(old, "", "")},
		{name: "no other sample, its manifest recording the dataset's key",
			v1: storedOver2562(sealedAt(kds), kds.KMSKeyID, ""), changed: true, recorded: true},
	} {
		chain := []chainVersion{sealed2562("v3", ka), tc.v1}
		trusts := []trust2562{plainOnly, {name: "nothing trusted"},
			{name: "--trust-plaintext-manifest and Ka", plain: true, keys: []string{ka.KMSKeyID}}}
		if !tc.changed {
			trusts = append(trusts, trust2562{name: "both keys and plaintext manifests", plain: true,
				keys: []string{ka.KMSKeyID, kds.KMSKeyID}})
		}
		for _, trust := range trusts {
			for _, read := range []string{chunkOf("v3"), chunkOf("v1")} {
				t.Run(tc.name+", "+trust.name+", "+read, func(t *testing.T) {
					g, err := read2562(t, chain, read, trust)
					require.Error(t, err, "v1's data under Ka was stored over since its manifest: it shows nothing")
					if !trust.plain && !tc.changed {
						return // v1's own check refuses it too, which this flag gets past
					}
					msg := err.Error()
					assert.Contains(t, msg, ka.KMSKeyID, "the refusal names Ka")
					if tc.recorded {
						assertRecordedMismatch2575(t, err, "v3", "v1", ka.KMSKeyID, kds.KMSKeyID)
						assert.NotErrorIs(t, err, ErrDataStoredOver, "#2585 review, B1")
						return
					}
					if tc.changed {
						assert.ErrorIs(t, err, ErrManifestKeyNotTrusted)
						assert.Contains(t, msg, "sealed under KMS key "+ka.KMSKeyID)
						assert.Contains(t, msg, "the data of upload v1, the version it builds on, is stored with SSE-KMS under "+
							kds.KMSKeyID)
						return
					}
					var ue *ManifestUncheckedError
					require.ErrorAs(t, g.Err(), &ue, "left unchecked, whatever is trusted: %v", err)
					assert.Equal(t, "v3", ue.UploadID)
					assert.Equal(t, "v1", ue.Below)
					assert.ErrorIs(t, ue.Err, ErrDataStoredOver)
					assert.Contains(t, msg, "upload v1's data object s3://b/"+chunkOf("v1")+" is stored with SSE-KMS under "+
						ka.KMSKeyID+", and S3 dates it after its manifest")
					assert.Contains(t, msg, "no trust flag gets past this")
				})
			}
		}
		if tc.changed {
			t.Run(tc.name+", both keys and plaintext manifests trusted", func(t *testing.T) {
				g, err := read2562(t, chain, chunkOf("v3"),
					trust2562{plain: true, keys: []string{ka.KMSKeyID, kds.KMSKeyID}})
				require.NoError(t, err, "a change of key between two keys trusted")
				require.NoError(t, g.Err())
			})
		}
		t.Run(tc.name+", plain verify", func(t *testing.T) {
			f, c := buildChain(chain)
			g := NewManifestStorageGuard(f, "b", "p", "v3").Chain(c).Trust(true)
			err := g.CheckHead(context.Background())
			require.Error(t, err, "plain verify with --trust-plaintext-manifest")
			assert.Contains(t, err.Error(), ka.KMSKeyID)
		})
	}
}

// TestManifestStorageGuard_TrustPlaintextManifestTrustsNoKeyOfDataItsOwnCheckRefuses
// is #2562's other half: --trust-plaintext-manifest trusts no key. Someone
// who stored junk under Ka over v1's data, and v1's manifest again after it,
// outside KMS or under the AWS managed key, which anyone who may write to the
// bucket may use, made the junk predate the manifest, so it isn't stored
// over. v1's own check refuses its manifest for how that data is stored, and
// the flag got past that, but the walk of v3, sealed under Ka over v1, still
// took that data as Ka's evidence. Plain verify, which doesn't make v1's own
// check, passed the plant with no flag. Data a version's own check refuses
// shows nothing of the version's key now, as data outside KMS doesn't (#2404
// review 2): v3's key is refused for it, and --trust-manifest-key Ka gets
// past that.
func TestManifestStorageGuard_TrustPlaintextManifestTrustsNoKeyOfDataItsOwnCheckRefuses(t *testing.T) {
	ka := sealedK1
	awsS3 := ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: "arn:aws:kms:us-west-2:111122223333:key/aws-s3-managed"}
	for _, stored := range []struct {
		name string
		enc  ObjectEncryption
	}{
		{name: "outside KMS", enc: ObjectEncryption{Algorithm: "AES256"}},
		{name: "under the AWS managed key", enc: awsS3},
	} {
		v1 := storedOver2562(storedObject{stored.enc, junkAt2562.Add(time.Hour)}, "", "")
		chain := []chainVersion{sealed2562("v3", ka), v1}
		for _, read := range []string{chunkOf("v3"), chunkOf("v1")} {
			t.Run("v1's manifest stored again "+stored.name+", --trust-plaintext-manifest alone, "+read, func(t *testing.T) {
				_, err := read2562(t, chain, read, trust2562{plain: true})
				require.Error(t, err, "--trust-plaintext-manifest trusts no key")
				assert.ErrorIs(t, err, ErrManifestKeyNotTrusted)
				msg := err.Error()
				assert.Contains(t, msg, "upload v3's encrypted manifest")
				assert.Contains(t, msg, "sealed under KMS key "+ka.KMSKeyID)
				assert.Contains(t, msg, "--trust-manifest-key "+ka.KMSKeyID)
				assert.Contains(t, msg, "upload v1's data is stored with SSE-KMS under "+ka.KMSKeyID, "the refusal says why")
			})
			t.Run("v1's manifest stored again "+stored.name+", Ka and plaintext manifests trusted, "+read, func(t *testing.T) {
				g, err := read2562(t, chain, read, trust2562{plain: true, keys: []string{ka.KMSKeyID}})
				require.NoError(t, err, "Ka named, and v1's manifest trusted")
				require.NoError(t, g.Err())
				notes := strings.Join(g.Notes(), "\n")
				assert.Contains(t, notes, "trusted on request (--trust-manifest-key "+ka.KMSKeyID+")")
				assert.Contains(t, notes, "trusted on request: upload v1's data is stored with SSE-KMS under "+ka.KMSKeyID)
			})
		}
		t.Run("v1's manifest stored again "+stored.name+", plain verify", func(t *testing.T) {
			for _, plain := range []bool{false, true} {
				f, c := buildChain(chain)
				g := NewManifestStorageGuard(f, "b", "p", "v3").Chain(c).Trust(plain)
				err := g.CheckHead(context.Background())
				require.Error(t, err, "plain verify, --trust-plaintext-manifest %t", plain)
				assert.ErrorIs(t, err, ErrManifestDowngrade)
				if plain {
					assert.ErrorIs(t, err, ErrManifestKeyNotTrusted)
					assert.Contains(t, err.Error(), "--trust-manifest-key "+ka.KMSKeyID)
				} else {
					assert.Contains(t, err.Error(), "upload v1's data is stored with SSE-KMS under "+ka.KMSKeyID)
				}
			}
		})
	}
}

// TestManifestStorageGuard_DataUnderItsKeyDatedAfterItsManifestReadsAsBefore
// is what #2562 keeps: data under a KMS key dated after its version's
// manifest is evidence of that key still when the manifest records it, or is
// stored under it. A dataset copied under its key (aws s3 sync with
// --sse-kms-key-id) stores its manifests under that key too, after which it
// copies their data; recovery's #946 copy in place stores every object of an
// upload again under its key; and its #1000 copy, with --sse, stores a
// version's chunks again under the key its manifest records, and leaves that
// manifest as it was.
func TestManifestStorageGuard_DataUnderItsKeyDatedAfterItsManifestReadsAsBefore(t *testing.T) {
	ka := sealedK1
	sses3 := ObjectEncryption{Algorithm: "AES256"}
	copied := func(id string) chainVersion {
		return chainVersion{id: id, manifest: sealedAt(ka), data: &storedObject{ka, junkAt2562}}
	}
	pre44 := kmsManifestsSince.Add(-30 * 24 * time.Hour)
	for _, tc := range []struct {
		name  string
		chain []chainVersion
		note  string // a note the read gives, "" for none
	}{
		{name: "a dataset copied under its key", chain: []chainVersion{sealed2562("v3", ka), copied("v1")}},
		{name: "a plaintext chain copied under its key", chain: []chainVersion{copied("v2"), copied("v1")}},
		{name: "a version sealed over a plaintext chain copied under its key",
			chain: []chainVersion{sealed2562("v3", ka), copied("v2"), copied("v1")}},
		{name: "a version's chunks stored again under the key its manifest records",
			chain: []chainVersion{sealed2562("v3", ka), {id: "v1", manifest: storedObject{sses3, pre44},
				data: &storedObject{ka, junkAt2562}, claim: ka.KMSKeyID}},
			note: "before v0.44.0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, read := range []string{chunkOf(tc.chain[0].id), chunkOf("v1")} {
				g, err := read2562(t, tc.chain, read, trust2562{})
				require.NoError(t, err, read)
				require.NoError(t, g.Err())
				if tc.note == "" {
					assert.Empty(t, g.Notes())
				} else {
					assert.Contains(t, strings.Join(g.Notes(), "\n"), tc.note)
				}
			}
			f, c := buildChain(tc.chain)
			require.NoError(t, NewManifestStorageGuard(f, "b", "p", tc.chain[0].id).Chain(c).CheckHead(context.Background()))
		})
	}
}

// TestManifestStorageGuard_AWriterJudgesDataStoredOverUnderItsKey is #2562
// for a writer sealing under Ka, over v1 or over v3, sealed under Ka over
// v1. It judged v1 by the junk under Ka, its own key, and sealed over it,
// with --trust-plaintext-manifest for v1's own check: a version every read
// refuses now. Its walk passes the junk over too, as a read's does: it finds
// Kds, refused unless trusted, or, finding nothing, leaves v1 unchecked,
// which no flag gets past.
func TestManifestStorageGuard_AWriterJudgesDataStoredOverUnderItsKey(t *testing.T) {
	ka, kds := sealedK1, sealedK2
	for _, tc := range []struct {
		name    string
		v1      chainVersion
		changed bool
	}{
		{name: "its other samples under the dataset's key", v1: storedOver2562(sealedAt(kds), "", "kds"), changed: true},
		{name: "its other samples missing", v1: storedOver2562(sealedAt(kds), "", "missing")},
		{name: "no other sample", v1: storedOver2562(sealedAt(kds), "", "")},
	} {
		for _, over := range []struct {
			name  string
			chain []chainVersion
			seals bool
		}{
			{name: "sealing over v1", chain: []chainVersion{tc.v1}, seals: true},
			{name: "over v3, sealed over v1", chain: []chainVersion{sealed2562("v3", ka), tc.v1}},
		} {
			t.Run(tc.name+", "+over.name, func(t *testing.T) {
				check := func(keys []string) (*ManifestStorageGuard, error) {
					f, c := buildChain(over.chain)
					g := NewManifestStorageGuard(f, "b", "p", over.chain[0].id).Chain(c).Trust(true).TrustKeys(keys).
						WriterKeys([]string{ka.KMSKeyID}).WriterSeals(over.seals)
					return g, g.CheckChain(context.Background())
				}
				_, err := check(nil)
				require.Error(t, err, "a writer under Ka doesn't seal over junk under Ka")
				msg := err.Error()
				if tc.changed {
					assert.ErrorIs(t, err, ErrManifestKeyNotTrusted)
					assert.Contains(t, msg, "the data of upload v1, "+UploadKey("p", "v1", "shard-0/chunk-1.tar.zst")+
						", a plaintext version, is stored under KMS key "+kds.KMSKeyID)
					assert.Contains(t, msg, "--trust-manifest-key "+kds.KMSKeyID)
					g, err := check([]string{kds.KMSKeyID})
					require.NoError(t, err, "Kds trusted")
					assert.Contains(t, strings.Join(g.Notes(), "\n"), "trusted on request (--trust-manifest-key "+kds.KMSKeyID+")")
					return
				}
				assert.ErrorIs(t, err, ErrManifestUnchecked)
				assert.Contains(t, msg, "upload v1's data object s3://b/"+chunkOf("v1")+" is stored with SSE-KMS under "+
					ka.KMSKeyID+", and S3 dates it after its manifest")
				assert.Contains(t, msg, "no flag gets past this")
				_, err = check([]string{kds.KMSKeyID})
				require.Error(t, err, "whatever is trusted")
				assert.ErrorIs(t, err, ErrManifestUnchecked)
			})
		}
	}
}
