package manifest

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// sample2586 is chain version id's nth sampled data object (0 is chunkOf).
func sample2586(id string, n int) string {
	return UploadKey("p", id, fmt.Sprintf("shard-0/chunk-%d.tar.zst", n))
}

// genuine2586 is a data object of the dataset under its key kds, stored an
// hour before the dataset's manifests, as genuine data is.
var genuine2586 = storedObject{sealedK2, sealedNow.Add(-time.Hour)}

// sampled2586 is plaintext version v1, its manifest stored as manifest and
// recording claim ("" for none), its first sampled object stored as first,
// and its next sampled objects as rest: nil for one that is missing.
func sampled2586(manifest, first storedObject, claim string, rest ...*storedObject) chainVersion {
	v := chainVersion{id: "v1", manifest: manifest, data: &first, claim: claim, extra: map[string]storedObject{}}
	for n, o := range rest {
		c := sample2586("v1", n+1)
		v.foreign = append(v.foreign, c)
		if o != nil {
			v.extra[c] = *o
		}
	}
	return v
}

// plant2586 is #2586's v1: the planter, who may write to the bucket and use
// their key ka, stored junk under ka over its first sampled object only, after
// its manifest, then its manifest again under ka, after the junk, so the junk
// predates it. Its manifest records claim, ka or no key. rest is how its next
// sampled objects are: the dataset's, under kds, or missing (nil).
func plant2586(claim string, rest ...*storedObject) chainVersion {
	ka := sealedK1
	return sampled2586(storedObject{ka, junkAt2562.Add(time.Hour)}, storedObject{ka, junkAt2562}, claim, rest...)
}

// TestManifestStorageGuard_EachSampledKeyBelowASealedVersionIsJudged pins
// #2586. The walk of v3, sealed under ka over plaintext v1, judged v1 by the
// first of v1's sampled objects it found under a KMS key (ownOf stops there).
// Someone who may write to the bucket and use ka stored junk under ka over
// that object, and v1's manifest again under ka after it: the junk matched
// v3's key, v1's own check passed its manifest stored under the key of that
// data, and v3 read with no flag, though v1's other samples are under the
// dataset's key kds. A sample under another key than the one the walk takes as
// v1's is a change of key now, as #2515 judges one: it reads only with both
// keys trusted.
func TestManifestStorageGuard_EachSampledKeyBelowASealedVersionIsJudged(t *testing.T) {
	ka, kds := sealedK1, sealedK2
	outside := storedObject{ObjectEncryption{Algorithm: "AES256"}, sealedNow.Add(-time.Hour)}
	kdsAt := &genuine2586
	for _, tc := range []struct {
		name string
		v1   chainVersion
		at   string // the sample under kds the refusal names
	}{
		{name: "its manifest records no key, its other samples under kds", v1: plant2586("", kdsAt, kdsAt),
			at: sample2586("v1", 1)},
		{name: "its manifest records ka, its other samples under kds", v1: plant2586(ka.KMSKeyID, kdsAt, kdsAt),
			at: sample2586("v1", 1)},
		{name: "only its last sample under kds, the one before it missing", v1: plant2586("", nil, kdsAt),
			at: sample2586("v1", 2)},
		{name: "only its second sample under kds, its last outside KMS", v1: plant2586("", kdsAt, &outside),
			at: sample2586("v1", 1)},
	} {
		chain := []chainVersion{sealed2562("v3", ka), tc.v1}
		for _, trust := range []trust2562{
			{name: "nothing trusted"},
			{name: "--trust-plaintext-manifest", plain: true},
			{name: "the seal key trusted", keys: []string{ka.KMSKeyID}},
			{name: "the seal key and plaintext manifests trusted", plain: true, keys: []string{ka.KMSKeyID}},
			{name: "kds alone trusted", keys: []string{kds.KMSKeyID}},
		} {
			for _, read := range []string{chunkOf("v3"), chunkOf("v1")} {
				t.Run(tc.name+", "+trust.name+", "+read, func(t *testing.T) {
					_, err := read2562(t, chain, read, trust)
					require.Error(t, err, "v1's samples are under two keys: a change of key, which needs both trusted")
					assert.ErrorIs(t, err, ErrManifestKeyNotTrusted)
					msg := err.Error()
					assert.Contains(t, msg, "upload v3's encrypted manifest")
					assert.Contains(t, msg, "sealed under KMS key "+ka.KMSKeyID)
					assert.Contains(t, msg, "the data of upload v1, the version it builds on, is stored with SSE-KMS under "+
						kds.KMSKeyID+" (object "+tc.at+"), and its data object "+chunkOf("v1")+" under KMS key "+ka.KMSKeyID)
					assert.Contains(t, msg, "--trust-manifest-key "+kds.KMSKeyID)
					assertUnfinished2586(t, msg, ka.KMSKeyID)
				})
			}
		}
		t.Run(tc.name+", both keys trusted", func(t *testing.T) {
			for _, read := range []string{chunkOf("v3"), chunkOf("v1")} {
				g, err := read2562(t, chain, read, trust2562{keys: []string{ka.KMSKeyID, kds.KMSKeyID}})
				require.NoError(t, err, "a change of key between two keys trusted: %s", read)
				require.NoError(t, g.Err())
				assert.Contains(t, strings.Join(g.Notes(), "\n"), "trusted on request (--trust-manifest-key")
			}
		})
		t.Run(tc.name+", plain verify", func(t *testing.T) {
			f, c := buildChain(chain)
			err := NewManifestStorageGuard(f, "b", "p", "v3").Chain(c).CheckHead(context.Background())
			require.Error(t, err, "plain verify judges each key v1's samples show")
			assert.ErrorIs(t, err, ErrManifestKeyNotTrusted)
			assert.Contains(t, err.Error(), kds.KMSKeyID)
		})
	}
}

// assertUnfinished2586 checks that msg, a refusal of v1's data under two
// keys, says an in-place re-store of v1's objects under key that isn't
// finished leaves them so, and how past that.
func assertUnfinished2586(t *testing.T, msg, key string) {
	t.Helper()
	assert.Contains(t, msg, "Upload v1's sampled data is under two keys, as a re-store of its objects in place under a "+
		"new key that isn't finished leaves it: if you are storing them again under "+key+", finish it, every object of "+
		"upload v1 under "+key+", its manifest too")
}

// TestManifestStorageGuard_AGenuineVersionUnderTwoKeysNeedsBothTrusted is
// #2586's rule for a genuine version whose data is under two keys, below a
// version sealed under one of them: one dataset prune compacted that names
// its pruned ancestors' objects from both sides of a key rotation (#2495), and
// one a resume before v0.52.0 continued under another key (#1624). Each was
// judged by its first sampled object under a KMS key, so whether it was
// refused depended on which key that one is under. It is a change of key
// between the two now, whichever: it reads with both keys trusted. Its objects
// under the other key are refused as they are read, as before, since its
// plaintext manifest is stored under one key only.
func TestManifestStorageGuard_AGenuineVersionUnderTwoKeysNeedsBothTrusted(t *testing.T) {
	ka, kds := sealedK1, sealedK2
	pre := &storedObject{ka, sealedNow.Add(-time.Hour)}
	pruned := func(objs ...*storedObject) chainVersion {
		v := chainVersion{id: "v1", manifest: sealedAt(ka), claim: ka.KMSKeyID, extra: map[string]storedObject{}}
		for n, o := range objs {
			k := UploadKey("p", fmt.Sprintf("u%d", n), "shard-0/chunk-0.tar.zst")
			v.foreign = append(v.foreign, k)
			v.extra[k] = *o
		}
		return v
	}
	for _, tc := range []struct {
		name string
		v1   chainVersion
		read string // a read of v1's data under ka
	}{
		{name: "a version prune compacted across a rotation", v1: pruned(pre, &genuine2586),
			read: UploadKey("p", "u0", "shard-0/chunk-0.tar.zst")},
		{name: "a version a resume continued under another key", v1: sampled2586(sealedAt(ka), *pre, "", &genuine2586),
			read: chunkOf("v1")},
	} {
		chain := []chainVersion{sealed2562("v3", ka), tc.v1}
		t.Run(tc.name, func(t *testing.T) {
			for _, read := range []string{chunkOf("v3"), tc.read} {
				for _, keys := range [][]string{nil, {ka.KMSKeyID}} {
					_, err := read2562(t, chain, read, trust2562{keys: keys})
					require.Error(t, err, "%s, trusting %v: its data is under two keys", read, keys)
					assert.ErrorIs(t, err, ErrManifestKeyNotTrusted)
					assert.Contains(t, err.Error(), "is stored with SSE-KMS under "+kds.KMSKeyID)
				}
				g, err := read2562(t, chain, read, trust2562{keys: []string{ka.KMSKeyID, kds.KMSKeyID}})
				require.NoError(t, err, "%s: both keys trusted", read)
				require.NoError(t, g.Err())
			}
			f, c := buildChain(chain)
			err := NewManifestStorageGuard(f, "b", "p", "v3").Chain(c).CheckHead(context.Background())
			assert.ErrorIs(t, err, ErrManifestKeyNotTrusted, "plain verify")
			f, c = buildChain(chain)
			require.NoError(t, NewManifestStorageGuard(f, "b", "p", "v3").Chain(c).
				TrustKeys([]string{ka.KMSKeyID, kds.KMSKeyID}).CheckHead(context.Background()))
		})
	}
}

// TestManifestStorageGuard_AWriterJudgesEachSampledKey is #2586 for a writer
// under ka, sealing over the plant's v1 or over v3, sealed under ka over it.
// It judged v1 by the junk under ka, its own key, and sealed over it: a
// version every read refuses now. It judges each key v1's samples show, as a
// read does: kds is refused unless trusted.
func TestManifestStorageGuard_AWriterJudgesEachSampledKey(t *testing.T) {
	ka, kds := sealedK1, sealedK2
	v1 := plant2586("", &genuine2586, &genuine2586)
	for _, over := range []struct {
		name  string
		chain []chainVersion
		seals bool
	}{
		{name: "sealing over v1", chain: []chainVersion{v1}, seals: true},
		{name: "over v3, sealed over v1", chain: []chainVersion{sealed2562("v3", ka), v1}},
	} {
		t.Run(over.name, func(t *testing.T) {
			check := func(keys []string) (*ManifestStorageGuard, error) {
				f, c := buildChain(over.chain)
				g := NewManifestStorageGuard(f, "b", "p", over.chain[0].id).Chain(c).TrustKeys(keys).
					WriterKeys([]string{ka.KMSKeyID}).WriterSeals(over.seals)
				return g, g.CheckChain(context.Background())
			}
			_, err := check(nil)
			require.Error(t, err, "a writer under ka doesn't seal over data of v1 under kds")
			assert.ErrorIs(t, err, ErrManifestKeyNotTrusted)
			assert.Contains(t, err.Error(), "the data of upload v1, "+sample2586("v1", 1)+
				", a plaintext version, is stored under KMS key "+kds.KMSKeyID+", and its data object "+chunkOf("v1")+
				" under KMS key "+ka.KMSKeyID)
			assert.Contains(t, err.Error(), "--trust-manifest-key "+kds.KMSKeyID)
			assertUnfinished2586(t, err.Error(), ka.KMSKeyID)
			g, err := check([]string{kds.KMSKeyID})
			require.NoError(t, err, "kds trusted")
			assert.Contains(t, strings.Join(g.Notes(), "\n"), "trusted on request (--trust-manifest-key "+kds.KMSKeyID+")")
		})
	}
}

// TestManifestStorageGuard_SamplesUnderOneKeyReadAsBefore is what #2586 keeps.
// A version whose sampled objects found under a KMS key are all under one key
// is judged by it, as before: a genuine in-place rotation, every object of the
// version stored again under the new key, its manifest first, as aws s3 cp
// --recursive copies it, reads with both keys trusted (#2575), and a dataset
// copied under its key with no flag. Data outside KMS beside it shows no key,
// as a resume before v0.51.0 that added --kms-key-id stored it (#1527).
func TestManifestStorageGuard_SamplesUnderOneKeyReadAsBefore(t *testing.T) {
	ka, kds := sealedK1, sealedK2
	again := &storedObject{ka, junkAt2562}
	for _, tc := range []struct {
		name  string
		v1    chainVersion
		trust []string // the keys a read needs trusted; none for no flag
		note  string   // a note the read gives, "" for none
	}{
		{name: "a genuine in-place rotation, every object stored again under the new key",
			v1: sampled2586(storedObject{ka, junkAt2562.Add(-time.Minute)}, *again, kds.KMSKeyID, again,
				again),
			trust: []string{ka.KMSKeyID, kds.KMSKeyID}, note: "trusted on request (--trust-manifest-key"},
		{name: "a dataset copied under its key, every sample under it",
			v1: sampled2586(storedObject{ka, junkAt2562.Add(-time.Hour)}, *again, "", again, again)},
		{name: "its first sample outside KMS, the rest under its key",
			v1: sampled2586(sealedAt(ka), storedObject{ObjectEncryption{Algorithm: "AES256"}, sealedNow.Add(-time.Hour)},
				"", &storedObject{ka, sealedNow.Add(-time.Hour)}, &storedObject{ka, sealedNow.Add(-time.Hour)})},
		// #2598 review, M1: a resume before v0.51.0 that added --kms-key-id
		// stored what it uploaded first outside KMS, under a manifest that
		// records the key (#1527), before #2582's B2 cut-off.
		{name: "its first sample outside KMS before v0.51.0, the rest under the key its manifest records",
			v1: sampled2586(sealedAt(ka), storedObject{ObjectEncryption{Algorithm: "AES256"}, sealedNow.Add(-time.Hour)},
				ka.KMSKeyID, &storedObject{ka, sealedNow.Add(-time.Hour)}, &storedObject{ka, sealedNow.Add(-time.Hour)})},
	} {
		chain := []chainVersion{sealed2562("v3", ka), tc.v1}
		t.Run(tc.name, func(t *testing.T) {
			for _, read := range []string{chunkOf("v3"), chunkOf("v1")} {
				g, err := read2562(t, chain, read, trust2562{keys: tc.trust})
				require.NoError(t, err, read)
				require.NoError(t, g.Err())
				if tc.note == "" {
					assert.Empty(t, g.Notes())
				} else {
					assert.Contains(t, strings.Join(g.Notes(), "\n"), tc.note)
				}
				if tc.trust != nil {
					_, err := read2562(t, chain, read, trust2562{})
					require.Error(t, err, "a change of key needs both keys trusted, as before")
					assert.ErrorIs(t, err, ErrManifestKeyNotTrusted)
				}
			}
			f, c := buildChain(chain)
			err := NewManifestStorageGuard(f, "b", "p", "v3").Chain(c).TrustKeys(tc.trust).CheckHead(context.Background())
			require.NoError(t, err)
		})
	}
}

// TestManifestStorageGuard_AnOldSampleUnderAnotherKeyIsNoted is #2586's walk
// of data under two keys that, with its version's manifest, was stored before
// v0.44.0, when releases stored a --kms-key-id upload's data under the
// bucket's default key (#946): the other key's sample is noted, as data under
// another key than the seal key stored then is (refuseSealedData), and v3
// reads with no flag, as before.
func TestManifestStorageGuard_AnOldSampleUnderAnotherKeyIsNoted(t *testing.T) {
	ka, kds := sealedK1, sealedK2
	pre44 := kmsManifestsSince.Add(-30 * 24 * time.Hour)
	v1 := sampled2586(storedObject{ka, pre44}, storedObject{ka, pre44.Add(-time.Hour)}, "",
		&storedObject{kds, pre44.Add(-time.Hour)})
	chain := []chainVersion{sealed2562("v3", ka), v1}
	for _, read := range []string{chunkOf("v3"), chunkOf("v1")} {
		g, err := read2562(t, chain, read, trust2562{})
		require.NoError(t, err, read)
		require.NoError(t, g.Err())
		notes := strings.Join(g.Notes(), "\n")
		assert.Contains(t, notes, "is sealed under KMS key "+ka.KMSKeyID)
		assert.Contains(t, notes, kds.KMSKeyID)
		assert.Contains(t, notes, "were stored before v0.44.0")
	}
	f, c := buildChain(chain)
	require.NoError(t, NewManifestStorageGuard(f, "b", "p", "v3").Chain(c).CheckHead(context.Background()))
}

// TestManifestStorageGuard_EachSampleOutsideKMSUnderARecordedKeyShowsNoKey
// pins M1 of PR #2598's security review: #2582's B2 for each sample, not the
// first only. Data outside KMS that S3 dates since v0.52.0, under a manifest
// that records a KMS key, was stored again: no CargoShip writer since stores
// it so, and it shows nothing of the version's key. It left a version sealed
// over it unchecked only when the version was judged by it, none of its
// samples under KMS: one sample under the planter's key ka beside it, the
// junk, after or before it, read with no flag. Each sample so leaves it
// unchecked now, whatever is trusted.
//
// Round 2, R2-B1: and one stored after v1's manifest too. otherKeysOf passed
// over a sample stored over since its manifest (storedOver) before it asked
// outsideRecorded, so a planter who stored v1's manifest again first, and the
// junk outside KMS after it, read with no flag, though the work is the same.
func TestManifestStorageGuard_EachSampleOutsideKMSUnderARecordedKeyShowsNoKey(t *testing.T) {
	ka := sealedK1
	after := keyedResumesSince.Add(24 * time.Hour)
	outside := &storedObject{ObjectEncryption{Algorithm: "AES256"}, after}
	junk := storedObject{ka, after.Add(time.Hour)}
	again := storedObject{ka, after.Add(2 * time.Hour)} // v1's manifest, stored again under ka after the junk
	// R2-B1: junk stored after v1's manifest was stored again.
	late := &storedObject{ObjectEncryption{Algorithm: "AES256"}, after.Add(3 * time.Hour)}
	lateKa := storedObject{ka, after.Add(3 * time.Hour)}
	for _, tc := range []struct {
		name string
		v1   chainVersion
		junk string // the sample under ka
	}{
		{name: "[ka, SSE-S3, SSE-S3]", v1: sampled2586(again, junk, ka.KMSKeyID, outside, outside), junk: chunkOf("v1")},
		{name: "[SSE-S3, ka, SSE-S3]", v1: sampled2586(again, *outside, ka.KMSKeyID, &junk, outside),
			junk: sample2586("v1", 1)},
		{name: "[ka, SSE-S3 after its manifest, SSE-S3 after it]", v1: sampled2586(again, junk, ka.KMSKeyID, late, late),
			junk: chunkOf("v1")},
		{name: "[ka after its manifest, SSE-S3 after it, SSE-S3 after it]",
			v1: sampled2586(again, lateKa, ka.KMSKeyID, late, late), junk: chunkOf("v1")},
		{name: "[SSE-S3 after its manifest, ka, SSE-S3 after it]", v1: sampled2586(again, *late, ka.KMSKeyID, &junk, late),
			junk: sample2586("v1", 1)},
	} {
		chain := []chainVersion{sealed2562("v3", ka), tc.v1}
		unchecked := func(t *testing.T, err error) {
			t.Helper()
			require.Error(t, err, "v1's data outside KMS since v0.52.0 under a recorded key shows no key")
			var ue *ManifestUncheckedError
			require.ErrorAs(t, err, &ue)
			assert.Equal(t, "v1", ue.Below)
			assert.ErrorIs(t, ue.Err, ErrDataOutsideRecordedKey)
		}
		for _, trust := range []trust2562{{name: "nothing trusted"}, {name: "--trust-plaintext-manifest", plain: true},
			{name: "ka trusted", keys: []string{ka.KMSKeyID}},
			{name: "ka and plaintext manifests trusted", plain: true, keys: []string{ka.KMSKeyID}}} {
			for _, read := range []string{chunkOf("v3"), tc.junk} {
				t.Run(tc.name+", "+trust.name+", "+read, func(t *testing.T) {
					g, err := read2562(t, chain, read, trust)
					unchecked(t, err)
					unchecked(t, g.Err())
					msg := err.Error()
					assert.Contains(t, msg, "no trust flag gets past this")
					// R2-B2: the cut-off, and the releases before it that
					// stored such data.
					assert.Contains(t, msg, "No CargoShip writer since v0.52.0 stores a version's own data outside KMS")
					// R3-B1: and a release before v0.52.0 run since, before
					// tampering.
					assert.Contains(t, msg, "or a release before v0.52.0 did, run since v0.52.0 shipped (2026-12-12), by a "+
						"create upload --resume without the upload's --kms-key-id (#1624)")
					assert.Less(t, strings.Index(msg, "a release before v0.52.0 did"), strings.Index(msg, "tampered with"))
				})
			}
		}
		t.Run(tc.name+", plain verify", func(t *testing.T) {
			f, c := buildChain(chain)
			unchecked(t, NewManifestStorageGuard(f, "b", "p", "v3").Chain(c).CheckHead(context.Background()))
		})
		for _, over := range []struct {
			name  string
			chain []chainVersion
			seals bool
		}{
			{name: "a writer under ka sealing over v1", chain: []chainVersion{tc.v1}, seals: true},
			{name: "a writer under ka over v3", chain: chain},
		} {
			t.Run(tc.name+", "+over.name, func(t *testing.T) {
				f, c := buildChain(over.chain)
				err := NewManifestStorageGuard(f, "b", "p", over.chain[0].id).Chain(c).Trust(true).
					TrustKeys([]string{ka.KMSKeyID}).WriterKeys([]string{ka.KMSKeyID}).WriterSeals(over.seals).
					CheckChain(context.Background())
				require.Error(t, err, "a writer doesn't build on it")
				assert.ErrorIs(t, err, ErrManifestUnchecked)
				assert.ErrorIs(t, err, ErrDataOutsideRecordedKey)
				assert.Contains(t, err.Error(), "no flag gets past this")
			})
		}
	}
}

// TestManifestStorageGuard_AV051ResumeWithoutItsKeyReadsAsBefore pins R2-B2 of
// PR #2598's security review, round 2. v0.51.x's create upload --resume, run
// without the upload's --kms-key-id, stored the rest of its chunks with
// SSE-S3, while the final manifest, stored under the key, still records it
// (#1624, fixed in v0.52.0). So #2582's B2 cut-off, v0.51.0's release, left a
// genuine v0.51.x upload unchecked, whatever is trusted, below a version
// sealed under its key, once M1 judged each of its samples. The cut-off is
// v0.52.0's release now: such data, stored before it, reads as it did before
// B2, an alias its manifest records that the reader can't resolve noted.
func TestManifestStorageGuard_AV051ResumeWithoutItsKeyReadsAsBefore(t *testing.T) {
	k := sealedK1
	v051 := time.Date(2026, 12, 5, 3, 0, 0, 0, time.UTC) // v0.51.0's release
	for _, at := range []time.Time{v051.Add(time.Hour), plaintextOverEncryptedSince.Add(-2 * time.Hour)} {
		keyed := storedObject{k, at}
		outside := storedObject{ObjectEncryption{Algorithm: "AES256"}, at}
		manifest := storedObject{k, at.Add(time.Hour)} // under the key, as v0.51.x stored it (applyManifestSSE)
		for _, shape := range []struct {
			name  string
			first storedObject
			rest  []*storedObject
			noKey bool // no sample is under K, so none is judged against the alias
		}{
			{name: "[K, SSE-S3, SSE-S3]", first: keyed, rest: []*storedObject{&outside, &outside}},
			{name: "[SSE-S3, K, K]", first: outside, rest: []*storedObject{&keyed, &keyed}},
			{name: "[K, SSE-S3, K]", first: keyed, rest: []*storedObject{&outside, &keyed}},
			// The first three objects its final manifest names all come from
			// the resumed run. (One interrupted before its first partial
			// manifest records no key: v0.51.x's resume started a new one.)
			{name: "[SSE-S3, SSE-S3, SSE-S3]", first: outside, rest: []*storedObject{&outside, &outside}, noKey: true},
		} {
			for _, rec := range []struct {
				name  string
				claim string
				r     KeyDescriber
				note  string // a note the read gives, "" for none
			}{
				{name: "its manifest recording K", claim: k.KMSKeyID},
				{name: "its manifest recording an alias of K", claim: alias2582,
					r: &aliases2582{keys: map[string]string{alias2582: k.KMSKeyID}}},
				{name: "its manifest recording an alias the reader can't resolve", claim: alias2582,
					r: &aliases2582{err: denied2582}, note: alias2582},
			} {
				v1 := sampled2586(manifest, shape.first, rec.claim, shape.rest...)
				chain := []chainVersion{sealed2562("v3", k), v1}
				name := fmt.Sprintf("%s, %s, stored %s", shape.name, rec.name, at.Format(time.RFC3339))
				t.Run(name, func(t *testing.T) {
					for _, read := range []string{chunkOf("v3"), chunkOf("v1")} {
						g, err := readAlias2582(t, chain, read, rec.r, false)
						require.NoError(t, err, "%s: a v0.51.x resume without its key (#1624) reads as before", read)
						require.NoError(t, g.Err())
						if rec.note == "" || shape.noKey {
							assert.Empty(t, g.Notes(), read)
						} else {
							assert.Contains(t, strings.Join(g.Notes(), "\n"), rec.note, read)
						}
					}
					f, c := buildChain(chain)
					g := NewManifestStorageGuard(f, "b", "p", "v3").Chain(c)
					if rec.r != nil {
						g.AliasResolver(rec.r)
					}
					require.NoError(t, g.CheckHead(context.Background()), "plain verify")
					f, c = buildChain([]chainVersion{v1})
					g = NewManifestStorageGuard(f, "b", "p", "v1").Chain(c).WriterKeys([]string{k.KMSKeyID}).WriterSeals(true)
					if rec.r != nil {
						g.AliasResolver(rec.r)
					}
					require.NoError(t, g.CheckChain(context.Background()), "a writer under K sealing over it")
				})
			}
		}
	}
}

// compacted2586 is R3-B1's dataset of PR #2598's security review, round 3,
// as dataset prune leaves it: its first versions written with no key, its
// later ones with sync --kms-key-id K, then a deletion-only sync, v3, which
// records K, and a prune that compacted v3 (MergeChain). Each pruned version
// stored one chunk, under its own upload ID, which a compacted version's
// chunks are sorted by; encs is how those chunks are stored, in that order,
// so the first three are v3's samples, which it names of uploads the chain
// has no version of (readVersion.pruned). Every object is stored after B2's
// cut-off, v3's compacted manifest under K after them. It returns v3, and v4
// sealed under K over it.
func compacted2586(t *testing.T, encs ...ObjectEncryption) (v3 *Manifest, objects map[string]storedObject) {
	t.Helper()
	k := sealedK1
	at := keyedResumesSince.Add(24 * time.Hour)
	objects = map[string]storedObject{}
	var keyed, outside []*Manifest // newest first, as a chain is
	for i, e := range encs {
		id := fmt.Sprintf("20261213-%016x", i+1) // sorted as prune sorts the chunks
		key := UploadKey("p", id, "shard-0/chunk-0.tar.zst")
		m := &Manifest{UploadID: id, Prefix: "p", Files: []FileEntry{{Path: fmt.Sprintf("f%d", i), S3Key: key, ObjectETag: "e", Mode: new(uint32(0o644))}},
			Chunks: []ChunkEntry{{S3Key: key}}}
		objects[key] = storedObject{e, at.Add(time.Duration(i) * time.Minute)}
		if e.KMS() {
			m.Encryption = &EncryptionMetadata{DataKMSKeyID: e.KMSKeyID}
			keyed = append([]*Manifest{m}, keyed...)
		} else {
			outside = append([]*Manifest{m}, outside...)
		}
	}
	deletes := &Manifest{UploadID: "v3", Prefix: "p", DeletedPaths: []string{"gone"},
		Encryption: &EncryptionMetadata{DataKMSKeyID: k.KMSKeyID}}
	chain := append(append([]*Manifest{deletes}, keyed...), outside...) // the move from no key to K
	for i := range chain[:len(chain)-1] {
		chain[i].PreviousManifestID = chain[i+1].UploadID
	}
	v3 = MergeChain(chain)
	v3.PreviousManifestID = "" // as compactVersion writes it
	require.Equal(t, k.KMSKeyID, v3.Encryption.DataKMSKeyID, "it records K, as v3 did")
	require.Len(t, v3.Chunks, len(encs))
	for i, c := range v3.Chunks {
		require.Equal(t, encs[i], objects[c.S3Key].enc, "chunk %d", i)
	}
	objects[UploadKey("p", "v3", ManifestFileNameGZ)] = storedObject{k, at.Add(time.Hour)}
	objects[chunkOf("v4")] = storedObject{k, at.Add(2 * time.Hour)}
	objects[UploadKey("p", "v4", EncryptedManifestFileNameGZ)] = storedObject{k, at.Add(2 * time.Hour)}
	return v3, objects
}

// readChain2586 is the guard of a read of upload top, whose chain is v4
// sealed under K over v3 when top is v4, and v3 alone when it is v3.
func readChain2586(v3 *Manifest, objects map[string]storedObject, top string) *ManifestStorageGuard {
	k := sealedK1
	f := &storageFakeS3{objects: map[string]storedObject{}}
	for key, o := range objects {
		f.objects[key] = o
	}
	srcs := map[string]ManifestSource{"v3": {Bucket: "b", Key: UploadKey("p", "v3", ManifestFileNameGZ)}}
	chain := []*Manifest{v3}
	if top == "v4" {
		v4 := &Manifest{UploadID: "v4", Prefix: "p", PreviousManifestID: "v3",
			Encryption: &EncryptionMetadata{DataKMSKeyID: k.KMSKeyID}, Chunks: []ChunkEntry{{S3Key: chunkOf("v4")}}}
		srcs["v4"] = ManifestSource{Bucket: "b", Key: UploadKey("p", "v4", EncryptedManifestFileNameGZ), Encrypted: true,
			KeyID: k.KMSKeyID}
		chain = []*Manifest{v4, v3}
	}
	return NewManifestStorageGuard(f, "b", "p", top).Chain(NewReadChain("p", chain, srcs))
}

// TestManifestStorageGuard_ACompactedVersionsPrunedDataOutsideKMSShowsNoKey
// pins R3-B1 of PR #2598's security review, round 3. A dataset that moved
// from no key to K, then a deletion-only sync recording K, compacted by
// dataset prune: the compacted version, v3, records K, and names no data of
// its own, so its samples are its pruned ancestors' chunks, some outside KMS.
// B2 (#2582 review round 2), for each sample since M1, left a version sealed
// over it unchecked whatever is trusted, and called it tampering; so was a
// sync --encrypt-manifest over it. B2 judges a version's own data: no
// CargoShip writer since v0.52.0 stores that outside KMS while its manifest
// records a key. Pruned objects were stored by older versions, whose
// records are gone, so they show no key outside KMS, as under a manifest
// that records no key, and the dataset reads as before.
func TestManifestStorageGuard_ACompactedVersionsPrunedDataOutsideKMSShowsNoKey(t *testing.T) {
	k := sealedK1
	sses3 := ObjectEncryption{Algorithm: "AES256"}
	for _, tc := range []struct {
		name string
		encs []ObjectEncryption
	}{
		{name: "[SSE-S3, K, K]", encs: []ObjectEncryption{sses3, k, k}},
		{name: "[K, SSE-S3, K]", encs: []ObjectEncryption{k, sses3, k}},
		{name: "[K, K, SSE-S3]", encs: []ObjectEncryption{k, k, sses3}},
		{name: "[SSE-S3, SSE-S3, K]", encs: []ObjectEncryption{sses3, sses3, k}},
		{name: "[SSE-S3, SSE-S3, SSE-S3], K's chunks after them", encs: []ObjectEncryption{sses3, sses3, sses3, k}},
	} {
		v3, objects := compacted2586(t, tc.encs...)
		t.Run(tc.name, func(t *testing.T) {
			for _, key := range []string{chunkOf("v4"), v3.Chunks[0].S3Key} {
				g := readChain2586(v3, objects, "v4").FailReads()
				_, err := g.GetObject(context.Background(), &s3.GetObjectInput{Bucket: aws.String("b"), Key: aws.String(key)})
				require.NoError(t, err, "%s: a compacted version's pruned data outside KMS shows no key", key)
				require.NoError(t, g.Err())
			}
			require.NoError(t, readChain2586(v3, objects, "v4").CheckHead(context.Background()), "plain verify")
			require.NoError(t, readChain2586(v3, objects, "v3").WriterKeys([]string{k.KMSKeyID}).WriterSeals(true).
				CheckChain(context.Background()), "sync --encrypt-manifest --kms-key-id K over it")
			require.NoError(t, readChain2586(v3, objects, "v4").WriterKeys([]string{k.KMSKeyID}).
				CheckChain(context.Background()), "a writer under K over v4")
		})
	}
	// Only B2's judgement of data outside KMS is exempted: a pruned object
	// under another KMS key beside it is a change of key still.
	t.Run("[K, SSE-S3, Kc]", func(t *testing.T) {
		assertPrunedKeyChange2586(t, k, sealedK2, sses3, sealedK2)
	})
}

// TestManifestStorageGuard_OnlyB2ExemptsPrunedData is the controls of R3-B1:
// a version's own data outside KMS under a manifest that records a key, since
// B2's cut-off, still leaves a version sealed over it unchecked; and a
// compacted version's pruned object under another KMS key than the seal key
// is still a change of key, which needs both trusted (#2586).
func TestManifestStorageGuard_OnlyB2ExemptsPrunedData(t *testing.T) {
	k, kc := sealedK1, sealedK2
	sses3 := ObjectEncryption{Algorithm: "AES256"}
	t.Run("a version's own data outside KMS", func(t *testing.T) {
		at := keyedResumesSince.Add(24 * time.Hour)
		v1 := sampled2586(storedObject{k, at.Add(time.Hour)}, storedObject{sses3, at}, k.KMSKeyID,
			&storedObject{k, at}, &storedObject{k, at})
		_, err := read2562(t, []chainVersion{sealed2562("v3", k), v1}, chunkOf("v3"), trust2562{keys: []string{k.KMSKeyID}})
		require.Error(t, err)
		var ue *ManifestUncheckedError
		require.ErrorAs(t, err, &ue)
		assert.ErrorIs(t, ue.Err, ErrDataOutsideRecordedKey)
	})
	t.Run("a pruned object under another key", func(t *testing.T) {
		assertPrunedKeyChange2586(t, k, kc, kc)
	})
}

// TestManifestStorageGuard_B2ExemptsOnlyPrunedSamples is n1 and n2 of PR
// #2598's security review, round 4: the exemption of a compacted version's
// pruned objects from B2 reaches no version's own data.
func TestManifestStorageGuard_B2ExemptsOnlyPrunedSamples(t *testing.T) {
	k := sealedK1
	sses3 := ObjectEncryption{Algorithm: "AES256"}
	at := keyedResumesSince.Add(24 * time.Hour)
	unchecked := func(t *testing.T, err error) {
		t.Helper()
		require.Error(t, err)
		var ue *ManifestUncheckedError
		require.ErrorAs(t, err, &ue)
		assert.ErrorIs(t, ue.Err, ErrDataOutsideRecordedKey)
	}
	// n2: a kept version prune compacted that names data of its own, under
	// its root, outside KMS under its record of K: own [SSE-S3], pruned
	// [K, K]. It is judged by its own data, which B2 judges.
	t.Run("a compacted version's own data outside KMS", func(t *testing.T) {
		objects := map[string]storedObject{}
		var chain []*Manifest
		for i := range 2 {
			id := fmt.Sprintf("20261213-%016x", i+1)
			key := UploadKey("p", id, "shard-0/chunk-0.tar.zst")
			objects[key] = storedObject{k, at.Add(time.Duration(i) * time.Minute)}
			chain = append([]*Manifest{{UploadID: id, Prefix: "p", Encryption: &EncryptionMetadata{DataKMSKeyID: k.KMSKeyID},
				Files: []FileEntry{{Path: fmt.Sprintf("f%d", i), S3Key: key, ObjectETag: "e", Mode: new(uint32(0o644))}}, Chunks: []ChunkEntry{{S3Key: key}}}}, chain...)
		}
		objects[chunkOf("v3")] = storedObject{sses3, at.Add(30 * time.Minute)}
		chain = append([]*Manifest{{UploadID: "v3", Prefix: "p", Encryption: &EncryptionMetadata{DataKMSKeyID: k.KMSKeyID},
			Files: []FileEntry{{Path: "f3", S3Key: chunkOf("v3")}}, Chunks: []ChunkEntry{{S3Key: chunkOf("v3")}}}}, chain...)
		for i := range chain[:len(chain)-1] {
			chain[i].PreviousManifestID = chain[i+1].UploadID
		}
		v3 := MergeChain(chain)
		v3.PreviousManifestID = ""
		require.Len(t, v3.Chunks, 3, "it names its own chunk and its pruned ancestors'")
		objects[UploadKey("p", "v3", ManifestFileNameGZ)] = storedObject{k, at.Add(time.Hour)}
		objects[chunkOf("v4")] = storedObject{k, at.Add(2 * time.Hour)}
		objects[UploadKey("p", "v4", EncryptedManifestFileNameGZ)] = storedObject{k, at.Add(2 * time.Hour)}

		g := readChain2586(v3, objects, "v4").TrustKeys([]string{k.KMSKeyID}).FailReads()
		require.False(t, g.chain.versions[g.chain.index["v3"]].pruned, "judged by its own data")
		_, err := g.GetObject(context.Background(), &s3.GetObjectInput{Bucket: aws.String("b"), Key: aws.String(chunkOf("v4"))})
		unchecked(t, err)
		unchecked(t, readChain2586(v3, objects, "v4").CheckHead(context.Background()))
		err = readChain2586(v3, objects, "v3").WriterKeys([]string{k.KMSKeyID}).WriterSeals(true).
			CheckChain(context.Background())
		require.Error(t, err, "sync --encrypt-manifest over it")
		assert.ErrorIs(t, err, ErrDataOutsideRecordedKey)
	})
	// n1: per object, not by the version's flag alone. A version's own
	// data, were its samples ever taken for pruned ones, is still judged.
	t.Run("a version's own data, its version marked pruned", func(t *testing.T) {
		v1 := sampled2586(storedObject{k, at.Add(time.Hour)}, storedObject{sses3, at}, k.KMSKeyID,
			&storedObject{k, at}, &storedObject{k, at})
		f, c := buildChain([]chainVersion{sealed2562("v3", k), v1})
		c.versions[c.index["v1"]].pruned = true
		g := NewManifestStorageGuard(f, "b", "p", "v3").Chain(c).TrustKeys([]string{k.KMSKeyID}).FailReads()
		_, err := g.GetObject(context.Background(), &s3.GetObjectInput{Bucket: aws.String("b"), Key: aws.String(chunkOf("v3"))})
		unchecked(t, err)
	})
}

// assertPrunedKeyChange2586 asserts that v4, sealed under k over v3,
// compacted with pruned chunks stored as encs, is refused for kc, a change
// of key, with only k trusted, and reads with k and kc trusted (#2586).
func assertPrunedKeyChange2586(t *testing.T, k, kc ObjectEncryption, encs ...ObjectEncryption) {
	t.Helper()
	v3, objects := compacted2586(t, append([]ObjectEncryption{k}, encs...)...)
	read := func(keys ...string) error {
		g := readChain2586(v3, objects, "v4").TrustKeys(keys).FailReads()
		_, err := g.GetObject(context.Background(), &s3.GetObjectInput{Bucket: aws.String("b"), Key: aws.String(chunkOf("v4"))})
		return err
	}
	err := read(k.KMSKeyID)
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrManifestKeyNotTrusted)
	assert.Contains(t, err.Error(), "is stored with SSE-KMS under "+kc.KMSKeyID)
	require.NoError(t, read(k.KMSKeyID, kc.KMSKeyID), "both keys trusted")
}

// TestManifestStorageGuard_AnUnfinishedReStoreUnderTheOldRecordedKeyTakesBothKeys
// is M2 of PR #2598's security review: the note an unfinished in-place
// re-store gets says that finishing it isn't enough when v1's manifest
// records the old key, kds. Every object stored again under ka then
// disagrees with that record (#2575): it reads with both keys trusted, or
// after a full version.
func TestManifestStorageGuard_AnUnfinishedReStoreUnderTheOldRecordedKeyTakesBothKeys(t *testing.T) {
	ka, kds := sealedK1, sealedK2
	v1 := sampled2586(storedObject{ka, junkAt2562.Add(-time.Minute)}, storedObject{ka, junkAt2562}, kds.KMSKeyID,
		&genuine2586, &genuine2586)
	chain := []chainVersion{sealed2562("v3", ka), v1}
	_, err := read2562(t, chain, chunkOf("v3"), trust2562{})
	require.Error(t, err)
	msg := err.Error()
	assertUnfinished2586(t, msg, ka.KMSKeyID)
	assert.Contains(t, msg, "Its manifest records its data under "+kds.KMSKeyID+", so finishing it isn't enough: "+
		"every object under "+ka.KMSKeyID+" then disagrees with that record, a change of key between the two (#2575), "+
		"which reads with both keys trusted, or after a full version, which builds on none")
	// A writer under ka judges what v1's manifest records first (#2575),
	// which names both keys already.
	f, c := buildChain(chain)
	err = NewManifestStorageGuard(f, "b", "p", "v3").Chain(c).WriterKeys([]string{ka.KMSKeyID}).
		CheckChain(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "is stored under KMS key "+ka.KMSKeyID+", while its manifest records its data under "+
		kds.KMSKeyID)
	_, err = read2562(t, []chainVersion{sealed2562("v3", ka), plant2586("", &genuine2586)}, chunkOf("v3"), trust2562{})
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "so finishing it isn't enough", "a manifest that records no key")
}

// TestManifestStorageGuard_SamplesUnderNoNamedKeyAreOneKey is n1 of PR
// #2598's security review: an S3-compatible store that reports SSE-KMS with
// no key ID for two of v1's samples showed them as two keys. They are judged
// as one, by the first, as before: refused, naming no second object.
func TestManifestStorageGuard_SamplesUnderNoNamedKeyAreOneKey(t *testing.T) {
	ka := sealedK1
	unnamed := storedObject{ObjectEncryption{Algorithm: "aws:kms"}, sealedNow.Add(-time.Hour)}
	v1 := sampled2586(sealedAt(ka), unnamed, "", &unnamed)
	_, err := read2562(t, []chainVersion{sealed2562("v3", ka), v1}, chunkOf("v3"), trust2562{})
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrManifestKeyNotTrusted)
	assert.NotContains(t, err.Error(), "and its data object", "one key S3 doesn't name, not two")
}

// TestManifestStorageGuard_AnAliasRePointedWhileAnUploadRanTakesEveryKey is
// the genuine shape G4 of PR #2598's security review: an upload under
// --kms-key-id alias/dataset whose alias was re-pointed while it ran, from
// kds to ka, stores its data under both, its manifest recording the alias,
// which names ka now. Below a version sealed under ka it is a change of key:
// it reads with both keys trusted, as a resume that changed keys does (G3).
func TestManifestStorageGuard_AnAliasRePointedWhileAnUploadRanTakesEveryKey(t *testing.T) {
	ka, kds := sealedK1, sealedK2
	pre := storedObject{ka, sealedNow.Add(-time.Hour)}
	v1 := sampled2586(sealedAt(ka), pre, alias2582, &genuine2586, &pre)
	chain := []chainVersion{sealed2562("v3", ka), v1}
	r := &aliases2582{keys: map[string]string{alias2582: ka.KMSKeyID}}
	for _, keys := range [][]string{nil, {ka.KMSKeyID}} {
		_, err := readAlias2582(t, chain, chunkOf("v3"), r, false, keys...)
		require.Error(t, err, "trusting %v", keys)
		assert.ErrorIs(t, err, ErrManifestKeyNotTrusted)
		assert.Contains(t, err.Error(), "is stored with SSE-KMS under "+kds.KMSKeyID)
	}
	g, err := readAlias2582(t, chain, chunkOf("v3"), r, false, ka.KMSKeyID, kds.KMSKeyID)
	require.NoError(t, err, "both keys trusted")
	require.NoError(t, g.Err())
}

// TestManifestStorageGuard_AFailedHEADOfALaterSampleLeavesItUnchecked pins
// what #2586's comparison costs a genuine single-key version (GS4 of PR
// #2598's security review): a 503 on the HEAD of its second sample, which
// ownOf didn't make before, leaves the version sealed over it unchecked
// whatever is trusted, as a failed HEAD below a sealed version does (#2541).
// The refusal says what a failure that repeats shows; the commands say to
// run them again. Once the HEAD succeeds, it reads with no flag.
func TestManifestStorageGuard_AFailedHEADOfALaterSampleLeavesItUnchecked(t *testing.T) {
	ka := sealedK1
	pre := storedObject{ka, sealedNow.Add(-time.Hour)}
	chain := []chainVersion{sealed2562("v3", ka), sampled2586(sealedAt(ka), pre, "", &pre, &pre)}
	unavailable := sdkHeadError(http.StatusServiceUnavailable, "ServiceUnavailable", "Service Unavailable")
	for _, keys := range [][]string{nil, {ka.KMSKeyID}} {
		f, c := buildChain(chain)
		f.headErr = map[string]error{sample2586("v1", 1): unavailable}
		g := NewManifestStorageGuard(f, "b", "p", "v3").Chain(c).TrustKeys(keys).FailReads()
		_, err := g.GetObject(context.Background(), &s3.GetObjectInput{Bucket: aws.String("b"),
			Key: aws.String(chunkOf("v3"))})
		require.Error(t, err, "trusting %v", keys)
		var ue *ManifestUncheckedError
		require.ErrorAs(t, err, &ue)
		assert.Equal(t, "v1", ue.Below)
		assert.ErrorIs(t, err, unavailable)
		assert.Contains(t, err.Error(), "If the failure repeats")
	}
	g, err := read2562(t, chain, chunkOf("v3"), trust2562{})
	require.NoError(t, err, "the HEAD succeeds")
	require.NoError(t, g.Err())
}
