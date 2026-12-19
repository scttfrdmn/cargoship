package manifest

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestManifestStorageGuard_AnAliasTheReaderCantResolveBelowASealedVersionShowsNoKey
// pins R2-B1 of PR #2585's security review, round 2, as the project owner
// decided it on #2562. A version written before v0.44.0, whose manifest is
// outside KMS and records alias/dataset, which names Kds: junk under Ka,
// stored after that manifest, and v3 sealed under Ka over it (probe A10).
// Round 2's option (a) judges a version that records a key by that key
// (#2575), but a reader that can't resolve the alias (no KMS client,
// kms:DescribeKey denied, the alias not found) only notes it, and the
// version's own check only notes a manifest that old: the junk matched v3's
// seal, and v3 read with no flag, #2562's own case. Below a sealed version,
// such data shows no key now: data under a KMS key that S3 dates after a
// manifest not stored under that key, which records an alias the reader
// can't resolve, doesn't match the seal key, which must be named with
// --trust-manifest-key, or the alias resolved. A10 and the genuine G3 (the
// version's data stored again under Kds, v3 sealed under Kds) are the same
// shape with the keys swapped: G3 reads for such a reader with Kds named,
// and with no flag for one that resolves the alias. A writer is judged so
// too. Outside a sealed walk, #2575's note-and-read is as before.
func TestManifestStorageGuard_AnAliasTheReaderCantResolveBelowASealedVersionShowsNoKey(t *testing.T) {
	ka, kds := sealedK1, sealedK2
	pre44 := kmsManifestsSince.Add(-30 * 24 * time.Hour)
	// below is v1 as A10 and G3 have it, its data stored under k after its
	// manifest.
	below := func(k ObjectEncryption) chainVersion {
		return chainVersion{id: "v1", manifest: storedObject{ObjectEncryption{Algorithm: "AES256"}, pre44},
			data: &storedObject{k, junkAt2562}, claim: alias2582}
	}
	a10 := []chainVersion{sealed2562("v3", ka), below(ka)}
	g3 := []chainVersion{sealed2562("v3", kds), below(kds)}
	resolves := func() KeyDescriber { return &aliases2582{keys: map[string]string{alias2582: kds.KMSKeyID}} }
	reads := []string{chunkOf("v3"), chunkOf("v1")}
	assertUnshown := func(t *testing.T, err error, seal ObjectEncryption) {
		t.Helper()
		require.Error(t, err, "the data shows no key")
		assert.ErrorIs(t, err, ErrManifestKeyNotTrusted)
		assert.NotErrorIs(t, err, ErrDataStoredOver, "the seal key named gets past it")
		var ke *ManifestKeyError
		require.True(t, errors.As(err, &ke), "%v", err)
		assert.False(t, ke.keyChange(), "one key, the seal key, gets past it: %+v", ke)
		assert.Equal(t, "v3", ke.UploadID)
		assert.Equal(t, seal.KMSKeyID, ke.Key)
		assert.Contains(t, err.Error(), alias2582)
		assert.Contains(t, err.Error(), "kms:DescribeKey on the alias")
		assert.Contains(t, err.Error(), "--trust-manifest-key "+seal.KMSKeyID)
		// #2585 review round 4, R4-n3: nothing below shows the seal key.
		assert.Contains(t, err.Error(), "Nothing else shows that key is the dataset's")
	}

	for _, cant := range []struct {
		name string
		r    func() KeyDescriber
	}{
		{name: "no KMS client", r: func() KeyDescriber { return nil }},
		{name: "kms:DescribeKey denied", r: func() KeyDescriber { return &aliases2582{err: denied2582} }},
		{name: "the alias not found", r: func() KeyDescriber { return &aliases2582{} }},
	} {
		for _, read := range reads {
			t.Run(cant.name+", A10, nothing trusted, "+read, func(t *testing.T) {
				_, err := readAlias2582(t, a10, read, cant.r(), false)
				assertUnshown(t, err, ka)
			})
			t.Run(cant.name+", A10, plaintext manifests trusted, "+read, func(t *testing.T) {
				_, err := readAlias2582(t, a10, read, cant.r(), true)
				assertUnshown(t, err, ka)
			})
			t.Run(cant.name+", A10, the seal key named, "+read, func(t *testing.T) {
				g, err := readAlias2582(t, a10, read, cant.r(), false, ka.KMSKeyID)
				require.NoError(t, err, "the seal key named is what reads it")
				assert.Contains(t, strings.Join(g.Notes(), "\n"), "trusted on request (--trust-manifest-key "+ka.KMSKeyID)
			})
			t.Run(cant.name+", G3, nothing trusted, "+read, func(t *testing.T) {
				_, err := readAlias2582(t, g3, read, cant.r(), false)
				assertUnshown(t, err, kds)
			})
			t.Run(cant.name+", G3, the seal key named, "+read, func(t *testing.T) {
				_, err := readAlias2582(t, g3, read, cant.r(), false, kds.KMSKeyID)
				require.NoError(t, err)
			})
		}
		t.Run(cant.name+", plain verify", func(t *testing.T) {
			for _, tc := range []struct {
				chain []chainVersion
				seal  ObjectEncryption
			}{{a10, ka}, {g3, kds}} {
				f, c := buildChain(tc.chain)
				g := NewManifestStorageGuard(f, "b", "p", "v3").Chain(c)
				if r := cant.r(); r != nil {
					g.AliasResolver(r)
				}
				assertUnshown(t, g.CheckHead(context.Background()), tc.seal)
				f, c = buildChain(tc.chain)
				g = NewManifestStorageGuard(f, "b", "p", "v3").Chain(c).TrustKeys([]string{tc.seal.KMSKeyID})
				if r := cant.r(); r != nil {
					g.AliasResolver(r)
				}
				require.NoError(t, g.CheckHead(context.Background()))
			}
		})
		t.Run(cant.name+", outside a sealed walk, as before", func(t *testing.T) {
			for _, k := range []ObjectEncryption{ka, kds} {
				g, err := readAlias2582(t, []chainVersion{below(k)}, chunkOf("v1"), cant.r(), false)
				require.NoError(t, err, "as before")
				require.NoError(t, g.Err())
				assert.Contains(t, strings.Join(g.Notes(), "\n"), "before v0.44.0", "its own check's note")
			}
		})
		t.Run(cant.name+", a writer under Kds sealing over G3's v1", func(t *testing.T) {
			check := func(keys ...string) (*ManifestStorageGuard, error) {
				f, c := buildChain([]chainVersion{below(kds)})
				g := NewManifestStorageGuard(f, "b", "p", "v1").Chain(c).TrustKeys(keys).
					WriterKeys([]string{kds.KMSKeyID}).WriterSeals(true)
				if r := cant.r(); r != nil {
					g.AliasResolver(r)
				}
				return g, g.CheckChain(context.Background())
			}
			_, err := check()
			require.Error(t, err, "every read of what it writes would be refused")
			assert.ErrorIs(t, err, ErrManifestKeyNotTrusted)
			assert.Contains(t, err.Error(), alias2582)
			assert.Contains(t, err.Error(), "kms:DescribeKey on the alias")
			assert.Contains(t, err.Error(), "--trust-manifest-key "+kds.KMSKeyID)
			g, err := check(kds.KMSKeyID)
			require.NoError(t, err, "its key named")
			assert.Contains(t, strings.Join(g.Notes(), "\n"), "trusted on request")
		})
	}

	t.Run("a reader that resolves the alias", func(t *testing.T) {
		for _, read := range reads {
			_, err := readAlias2582(t, a10, read, resolves(), false, ka.KMSKeyID)
			require.Error(t, err, "A10 is a change of key from Kds, the key the alias names, to Ka")
			var ke *ManifestKeyError
			require.True(t, errors.As(err, &ke), "%v", err)
			assert.True(t, ke.keyChange())
			g, err := readAlias2582(t, g3, read, resolves(), false)
			require.NoError(t, err, "G3 reads with no flag")
			require.NoError(t, g.Err())
		}
		f, c := buildChain(g3)
		require.NoError(t, NewManifestStorageGuard(f, "b", "p", "v3").Chain(c).AliasResolver(resolves()).
			CheckHead(context.Background()))
		f, c = buildChain([]chainVersion{below(kds)})
		require.NoError(t, NewManifestStorageGuard(f, "b", "p", "v1").Chain(c).AliasResolver(resolves()).
			WriterKeys([]string{kds.KMSKeyID}).WriterSeals(true).CheckChain(context.Background()),
			"a writer under Kds sealing over G3's v1")
	})
	t.Run("its data dated before its manifest, as genuine data is, reads as before", func(t *testing.T) {
		v1 := below(kds)
		v1.data = &storedObject{kds, pre44.Add(-time.Hour)}
		g, err := readAlias2582(t, []chainVersion{sealed2562("v3", kds), v1}, chunkOf("v3"), nil, false)
		require.NoError(t, err)
		require.NoError(t, g.Err())
	})
}

// TestManifestStorageGuard_AMatchFurtherBelowDoesntPassDataUnderTheSealKeyThatShowsNone
// pins R3-B1 of PR #2585's security review, round 3, and H2, as the project
// owner decided them on #2562. A version further below whose data is under
// the seal key ended the walk of a version sealed under that key as found,
// before the refusal of data above it that shows no key: a dataset once
// under Ka (v0), A10 or A11 written through alias/dataset over it, junk under
// Ka stored over that version's data after its manifest, and v3 sealed under
// Ka over it, read with no flag (H1, H1b) for a role that can't resolve the
// alias, or with --trust-plaintext-manifest alone (H4). So did A2's shape over
// v0 (H2, and H2a, its manifest recording the alias): its manifest stored
// again outside KMS after the junk, which that flag gets past. Each is
// refused for the seal key now, until --trust-manifest-key names it, or the
// alias is resolved, which judges the version by the key it names. A refusal
// for data outside KMS below is still passed by a match (#2404 review 2,
// #2515; TestManifestStorageGuard_ARotationsFailedHEADIsNamedWhereARetryCanPassIt).
func TestManifestStorageGuard_AMatchFurtherBelowDoesntPassDataUnderTheSealKeyThatShowsNone(t *testing.T) {
	ka, kds := sealedK1, sealedK2
	sses3 := ObjectEncryption{Algorithm: "AES256"}
	pre44 := kmsManifestsSince.Add(-30 * 24 * time.Hour)
	// v0 is the dataset's version under Ka, its manifest stored at at.
	v0 := func(at time.Time) chainVersion {
		return chainVersion{id: "v0", manifest: storedObject{ka, at}, data: &storedObject{ka, at.Add(-time.Hour)}}
	}
	// v1 is the version junk under Ka was stored over, its manifest stored
	// as manifest, recording claim.
	v1 := func(manifest storedObject, claim string) chainVersion {
		return chainVersion{id: "v1", manifest: manifest, data: &storedObject{ka, junkAt2562}, claim: claim}
	}
	after := storedObject{sses3, junkAt2562.Add(time.Hour)} // A2: stored again after the junk
	shapes := []struct {
		name  string
		chain []chainVersion
		plain bool   // --trust-plaintext-manifest is what its own check takes
		alias bool   // its v1 records the alias
		says  string // what the refusal names, beside the seal key
	}{
		{name: "H1", chain: []chainVersion{sealed2562("v3", ka), v1(storedObject{sses3, pre44}, alias2582),
			v0(pre44.Add(-24 * time.Hour))}, alias: true, says: "kms:DescribeKey on the alias"},
		{name: "H1b", chain: []chainVersion{sealed2562("v3", ka), v1(storedObject{sses3, pre44}, alias2582),
			v0(sealedNow.Add(-24 * time.Hour))}, alias: true, says: "kms:DescribeKey on the alias"},
		{name: "H4", chain: []chainVersion{sealed2562("v3", ka), v1(storedObject{kds, sealedNow}, alias2582),
			v0(sealedNow.Add(-24 * time.Hour))}, plain: true, alias: true, says: "kms:DescribeKey on the alias"},
		// Its data isn't dated after its manifest, stored again after it, so
		// the refusal is its own check's, trusted on request.
		{name: "H2", chain: []chainVersion{sealed2562("v3", ka), v1(after, ""), v0(sealedNow.Add(-24 * time.Hour))},
			plain: true, says: "stored with SSE-S3 (AES256)"},
		{name: "H2a", chain: []chainVersion{sealed2562("v3", ka), v1(after, alias2582),
			v0(sealedNow.Add(-24 * time.Hour))}, plain: true, alias: true, says: "stored with SSE-S3 (AES256)"},
	}
	reads := []string{chunkOf("v3"), chunkOf("v1"), chunkOf("v0")}
	assertSealKey := func(t *testing.T, err error, says string) {
		t.Helper()
		require.Error(t, err, "the data under the seal key shows none")
		assert.ErrorIs(t, err, ErrManifestKeyNotTrusted)
		assert.NotErrorIs(t, err, ErrDataStoredOver, "the seal key named gets past it")
		var ke *ManifestKeyError
		require.True(t, errors.As(err, &ke), "%v", err)
		assert.False(t, ke.keyChange(), "one key, the seal key, gets past it: %+v", ke)
		assert.Equal(t, "v3", ke.UploadID)
		assert.Equal(t, ka.KMSKeyID, ke.Key)
		assert.Contains(t, err.Error(), "--trust-manifest-key "+ka.KMSKeyID)
		assert.Contains(t, err.Error(), says)
		// #2585 review round 4, R4-n3: v0 shows the seal key, which doesn't
		// vouch for v1's data.
		assert.Contains(t, err.Error(), "A version further below under that key doesn't vouch for this data")
		assert.NotContains(t, err.Error(), "Nothing else shows that key is the dataset's")
	}
	verify := func(chain []chainVersion, r KeyDescriber, plain bool, keys ...string) error {
		f, c := buildChain(chain)
		g := NewManifestStorageGuard(f, "b", "p", "v3").Chain(c).Trust(plain).TrustKeys(keys)
		if r != nil {
			g.AliasResolver(r)
		}
		return g.CheckHead(context.Background())
	}

	for _, cant := range []struct {
		name string
		r    func() KeyDescriber
	}{
		{name: "no KMS client", r: func() KeyDescriber { return nil }},
		{name: "kms:DescribeKey denied", r: func() KeyDescriber { return &aliases2582{err: denied2582} }},
		{name: "the alias not found", r: func() KeyDescriber { return &aliases2582{} }},
	} {
		for _, sh := range shapes {
			t.Run(cant.name+", "+sh.name, func(t *testing.T) {
				for _, read := range reads {
					_, err := readAlias2582(t, sh.chain, read, cant.r(), false)
					if sh.plain {
						require.Error(t, err, "%s: its own check refuses it", read)
					} else {
						assertSealKey(t, err, sh.says)
					}
					_, err = readAlias2582(t, sh.chain, read, cant.r(), true)
					assertSealKey(t, err, sh.says)
					_, err = readAlias2582(t, sh.chain, read, cant.r(), true, kds.KMSKeyID)
					assertSealKey(t, err, sh.says)
					g, err := readAlias2582(t, sh.chain, read, cant.r(), sh.plain, ka.KMSKeyID)
					require.NoError(t, err, "%s: the seal key named is what reads it", read)
					assert.Contains(t, strings.Join(g.Notes(), "\n"), "trusted on request (--trust-manifest-key "+
						ka.KMSKeyID)
				}
				if !sh.plain {
					assertSealKey(t, verify(sh.chain, cant.r(), false), sh.says)
				}
				assertSealKey(t, verify(sh.chain, cant.r(), true), sh.says)
				require.NoError(t, verify(sh.chain, cant.r(), sh.plain, ka.KMSKeyID))
			})
		}
	}

	// A reader that resolves the alias judges each version that records it
	// by Kds, the key it names: a change of key from Kds to Ka.
	resolves := &aliases2582{keys: map[string]string{alias2582: kds.KMSKeyID}}
	for _, sh := range shapes {
		if !sh.alias {
			continue
		}
		t.Run("a reader that resolves the alias, "+sh.name, func(t *testing.T) {
			for _, read := range reads {
				_, err := readAlias2582(t, sh.chain, read, resolves, true, ka.KMSKeyID)
				require.Error(t, err, read)
				var ke *ManifestKeyError
				require.True(t, errors.As(err, &ke), "%v", err)
				assert.True(t, ke.keyChange(), "%+v", ke)
				_, err = readAlias2582(t, sh.chain, read, resolves, sh.plain, ka.KMSKeyID, kds.KMSKeyID)
				require.NoError(t, err, "%s: both keys trusted", read)
			}
			err := verify(sh.chain, resolves, true, ka.KMSKeyID)
			var ke *ManifestKeyError
			require.True(t, errors.As(err, &ke), "%v", err)
			assert.True(t, ke.keyChange(), "%+v", ke)
			require.NoError(t, verify(sh.chain, resolves, sh.plain, ka.KMSKeyID, kds.KMSKeyID))
		})
	}

	// #2585 review round 4: a deletion-only version below whose manifest a
	// HEAD couldn't check (#2507 review round 2, M1) isn't named as a retry
	// that may pass the refusal: shown under the seal key, it is a match,
	// which doesn't pass data above it that shows no key (M1).
	t.Run("a rotation's failed HEAD isn't a way past it", func(t *testing.T) {
		rotation := UploadKey("p", "v2", ManifestFileNameGZ)
		chain := []chainVersion{sealed2562("v3", ka), deletionOnly2515("v2", ka),
			{id: "v1", manifest: storedObject{sses3, pre44}, data: &storedObject{ka, junkAt2562}, claim: alias2582}}
		for _, failed := range failedHEADs2541 {
			for _, retry := range []bool{false, true} {
				f, c := buildChain(chain)
				if !retry {
					f.headErr = map[string]error{rotation: failed.err}
				}
				g := NewManifestStorageGuard(f, "b", "p", "v3").Chain(c).FailReads()
				_, err := g.GetObject(context.Background(), &s3.GetObjectInput{Bucket: aws.String("b"),
					Key: aws.String(chunkOf("v3"))})
				require.ErrorIs(t, err, ErrManifestKeyNotTrusted, "%s, retry %v", failed.name, retry)
				assert.Contains(t, err.Error(), "kms:DescribeKey on the alias")
				assert.NotContains(t, err.Error(), "But first run it again", "%s, retry %v", failed.name, retry)
				says := "Nothing else shows that key is the dataset's" // the rotation unseen
				if retry {
					says = "A version further below under that key doesn't vouch for this data"
				}
				assert.Contains(t, err.Error(), says, "%s, retry %v", failed.name, retry)
			}
		}
	})

	t.Run("a writer under Ka sealing over H1's or H4's v1", func(t *testing.T) {
		for _, sh := range shapes[:3] {
			check := func(keys ...string) error {
				f, c := buildChain(sh.chain[1:])
				return NewManifestStorageGuard(f, "b", "p", "v1").Chain(c).Trust(sh.plain).TrustKeys(keys).
					WriterKeys([]string{ka.KMSKeyID}).WriterSeals(true).CheckChain(context.Background())
			}
			err := check()
			assert.ErrorIs(t, err, ErrManifestKeyNotTrusted, sh.name)
			assert.Contains(t, err.Error(), "kms:DescribeKey on the alias", sh.name)
			require.NoError(t, check(ka.KMSKeyID), sh.name)
		}
	})
}
