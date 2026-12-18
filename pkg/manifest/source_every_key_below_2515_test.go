package manifest

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestManifestStorageGuard_ASealedVersionOverPlaintextOnesIsJudgedByEveryKeyBelow
// pins #2515 for reads. A version sealed over plaintext versions was judged
// by the first data under a KMS key at or below the version it builds on. A
// plaintext version anyone who may write to the bucket stores, with its data
// under the key they seal under, is that data: so a version sealed under
// their key over it, over the dataset's history under its own key, passed
// every read, a key change evidenced only by the planter's objects. Each
// KMS key below, down to an encrypted version, must now be the seal key, or
// both keys trusted (#2415). A dataset's own move to a new key through a
// plaintext version, `sync --kms-key-id K2` and then `sync --kms-key-id K2
// --encrypt-manifest`, looks the same, and needs both keys trusted, as the
// move straight to an encrypted version does.
func TestManifestStorageGuard_ASealedVersionOverPlaintextOnesIsJudgedByEveryKeyBelow(t *testing.T) {
	k0, k1, k2 := sealedK3, sealedK1, sealedK2
	at, data := sealedAt, sealedData
	old := kmsManifestsSince.Add(-30 * 24 * time.Hour)
	sealed := func(id string, k ObjectEncryption) chainVersion {
		return chainVersion{id: id, encrypted: true, manifest: at(k), data: data(k)}
	}
	plain := func(id string, k ObjectEncryption) chainVersion {
		return chainVersion{id: id, manifest: at(k), data: data(k), claim: k.KMSKeyID}
	}
	// threeStep is `sync --kms-key-id K1`, `sync --kms-key-id K2`, then
	// `sync --kms-key-id K2 --encrypt-manifest`.
	threeStep := []chainVersion{sealed("v3", k2), plain("v2", k2), plain("v1", k1)}
	twoMoves := []chainVersion{sealed("v4", k2), plain("v3", k2), plain("v2", k1), plain("v1", k0)}
	moveBack := []chainVersion{sealed("v3", k1), plain("v2", k2), plain("v1", k1)}

	type want struct {
		refused []string // the keys of the data refused, each named in the refusal
		notes   []string // what the notes say
	}
	for _, tc := range []struct {
		name  string
		chain []chainVersion
		trust []string
		want  want
	}{
		{name: "the move through a plaintext version", chain: threeStep,
			want: want{refused: []string{k1.KMSKeyID}}},
		{name: "the move through a plaintext version, the new key trusted", chain: threeStep,
			trust: []string{k2.KMSKeyID}, want: want{refused: []string{k1.KMSKeyID}}},
		{name: "the move through a plaintext version, the old key trusted", chain: threeStep,
			trust: []string{k1.KMSKeyID}, want: want{refused: []string{k1.KMSKeyID}}},
		{name: "the move through a plaintext version, both keys trusted", chain: threeStep,
			trust: []string{k1.KMSKeyID, k2.KMSKeyID},
			want: want{notes: []string{"trusted on request (--trust-manifest-key " + k1.KMSKeyID + " and " +
				k2.KMSKeyID + "): upload v3's encrypted manifest"}}},
		{name: "two moves before encrypting", chain: twoMoves,
			want: want{refused: []string{k1.KMSKeyID}}},
		{name: "two moves before encrypting, the last move's keys trusted", chain: twoMoves,
			trust: []string{k1.KMSKeyID, k2.KMSKeyID}, want: want{refused: []string{k0.KMSKeyID},
				notes: []string{"trusted on request (--trust-manifest-key " + k1.KMSKeyID + " and " + k2.KMSKeyID + ")"}}},
		{name: "two moves before encrypting, every key trusted", chain: twoMoves,
			trust: []string{k0.KMSKeyID, k1.KMSKeyID, k2.KMSKeyID},
			want: want{notes: []string{
				"trusted on request (--trust-manifest-key " + k1.KMSKeyID + " and " + k2.KMSKeyID + ")",
				"trusted on request (--trust-manifest-key " + k0.KMSKeyID + " and " + k2.KMSKeyID + ")"}}},
		// A move back was refused before too, by the first key below.
		{name: "a move back", chain: moveBack, want: want{refused: []string{k2.KMSKeyID}}},
		{name: "a move back, both keys trusted", chain: moveBack, trust: []string{k1.KMSKeyID, k2.KMSKeyID},
			want: want{notes: []string{"trusted on request (--trust-manifest-key " + k2.KMSKeyID + " and " +
				k1.KMSKeyID + ")"}}},
		{name: "every key below the seal key",
			chain: []chainVersion{sealed("v3", k2), plain("v2", k2), plain("v1", k2)}},
		{name: "an encrypted version under the seal key below ends the walk",
			chain: []chainVersion{sealed("v4", k2), plain("v3", k2), sealed("v2", k2), plain("v1", k2)}},
		// Unchanged: data under another key stored, with its manifest, before
		// v0.44.0 is noted, as releases before v0.43.0 stored a --kms-key-id
		// upload's data under the bucket's default key (#946).
		{name: "data stored before v0.44.0 under another key, below data under the seal key",
			chain: []chainVersion{sealed("v3", k2), plain("v2", k2),
				{id: "v1", manifest: storedObject{k1, old}, data: &storedObject{k1, old}}},
			want: want{notes: []string{"stored before v0.44.0"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			f, c := buildChain(tc.chain)
			g := NewManifestStorageGuard(f, "b", "p", tc.chain[0].id).Chain(c).TrustKeys(tc.trust)
			verify := g.CheckHead(ctx)
			verifyNotes := g.Notes()

			f, c = buildChain(tc.chain)
			g = NewManifestStorageGuard(f, "b", "p", tc.chain[0].id).Chain(c).TrustKeys(tc.trust).FailReads()
			_, read := g.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("b"), Key: aws.String(chunkOf(tc.chain[0].id))})
			if read != nil && g.Err() != nil {
				read = g.Err()
			}
			readNotes := g.Notes()

			for _, r := range []struct {
				what  string
				err   error
				notes []string
			}{{"verify", verify, verifyNotes}, {"restore", read, readNotes}} {
				if len(tc.want.refused) == 0 {
					require.NoError(t, r.err, r.what)
				} else {
					require.Error(t, r.err, r.what)
					assert.ErrorIs(t, r.err, ErrManifestKeyNotTrusted, r.what)
					msg := r.err.Error()
					assert.Contains(t, msg, "upload "+tc.chain[0].id+"'s encrypted manifest", r.what)
					for _, k := range tc.want.refused {
						assert.Contains(t, msg, "is stored with SSE-KMS under "+k, r.what)
						assert.Contains(t, msg, "--trust-manifest-key "+k, r.what)
					}
					assert.Contains(t, msg, "a change of key is trusted only when both keys are", r.what)
				}
				joined := strings.Join(r.notes, "\n")
				for _, n := range tc.want.notes {
					assert.Contains(t, joined, n, r.what)
				}
				if len(tc.want.notes) == 0 {
					assert.Empty(t, r.notes, r.what)
				}
			}
		})
	}
}

// TestManifestStorageGuard_CheckChainJudgesEveryKeyBelowAPlaintextVersion
// pins #2515 for writers: a writer judges a version sealed over plaintext
// ones, and the version it would seal over a plaintext HEAD, as a read
// does, by each KMS key below, down to an encrypted version (#2363 review
// 3). Each must be its own key or trusted. Judged by the first, a writer
// under K2 sealed over a plaintext version under K2, over versions under K1,
// with no flag, and each read of what it wrote is refused now. Trusted, a
// key is noted, and no key is judged twice.
func TestManifestStorageGuard_CheckChainJudgesEveryKeyBelowAPlaintextVersion(t *testing.T) {
	k0, k1, k2 := sealedK3, sealedK1, sealedK2
	at, data := sealedAt, sealedData
	sealed := func(id string, k ObjectEncryption) chainVersion {
		return chainVersion{id: id, encrypted: true, manifest: at(k), data: data(k)}
	}
	plain := func(id string, k ObjectEncryption) chainVersion {
		return chainVersion{id: id, manifest: at(k), data: data(k), claim: k.KMSKeyID}
	}
	type refusal struct{ upload, key string }
	for _, tc := range []struct {
		name       string
		chain      []chainVersion
		writerKeys []string
		trustKeys  []string
		refused    []refusal
		notes      []string
	}{
		{name: "the move's encrypting sync, over a plaintext HEAD under its own key",
			chain:      []chainVersion{plain("v2", k2), plain("v1", k1)},
			writerKeys: []string{k2.KMSKeyID}, refused: []refusal{{"v1", k1.KMSKeyID}}},
		{name: "the same, the old key trusted",
			chain:      []chainVersion{plain("v2", k2), plain("v1", k1)},
			writerKeys: []string{k2.KMSKeyID}, trustKeys: []string{k1.KMSKeyID},
			notes: []string{"trusted on request (--trust-manifest-key " + k1.KMSKeyID + "): the data of upload v1"}},
		{name: "a sync after it",
			chain:      []chainVersion{sealed("v3", k2), plain("v2", k2), plain("v1", k1)},
			writerKeys: []string{k2.KMSKeyID}, refused: []refusal{{"v1", k1.KMSKeyID}}},
		{name: "a sync after it, the old key trusted",
			chain:      []chainVersion{sealed("v3", k2), plain("v2", k2), plain("v1", k1)},
			writerKeys: []string{k2.KMSKeyID}, trustKeys: []string{k1.KMSKeyID},
			notes: []string{"trusted on request (--trust-manifest-key " + k1.KMSKeyID + "): the data of upload v1"}},
		{name: "two moves before encrypting",
			chain:      []chainVersion{plain("v3", k2), plain("v2", k1), plain("v1", k0)},
			writerKeys: []string{k2.KMSKeyID}, refused: []refusal{{"v2", k1.KMSKeyID}, {"v1", k0.KMSKeyID}}},
		{name: "two moves before encrypting, the middle key trusted",
			chain:      []chainVersion{plain("v3", k2), plain("v2", k1), plain("v1", k0)},
			writerKeys: []string{k2.KMSKeyID}, trustKeys: []string{k1.KMSKeyID},
			refused: []refusal{{"v1", k0.KMSKeyID}},
			notes:   []string{"trusted on request (--trust-manifest-key " + k1.KMSKeyID + "): the data of upload v2"}},
		{name: "two moves before encrypting, both older keys trusted",
			chain:      []chainVersion{plain("v3", k2), plain("v2", k1), plain("v1", k0)},
			writerKeys: []string{k2.KMSKeyID}, trustKeys: []string{k1.KMSKeyID, k0.KMSKeyID},
			notes: []string{"trusted on request (--trust-manifest-key " + k1.KMSKeyID + "): the data of upload v2",
				"trusted on request (--trust-manifest-key " + k0.KMSKeyID + "): the data of upload v1"}},
		{name: "one key twice below is judged once",
			chain:      []chainVersion{plain("v3", k2), plain("v2", k1), plain("v1", k1)},
			writerKeys: []string{k2.KMSKeyID}, refused: []refusal{{"v2", k1.KMSKeyID}}},
		// A move back was refused before too, by the first key below.
		{name: "a move back",
			chain:      []chainVersion{plain("v2", k2), plain("v1", k1)},
			writerKeys: []string{k1.KMSKeyID}, refused: []refusal{{"v2", k2.KMSKeyID}}},
		{name: "every key below the writer's",
			chain:      []chainVersion{sealed("v3", k2), plain("v2", k2), plain("v1", k2)},
			writerKeys: []string{k2.KMSKeyID}},
		{name: "the walk stops at an encrypted version",
			chain:      []chainVersion{plain("v3", k2), sealed("v2", k2), plain("v1", k1)},
			writerKeys: []string{k2.KMSKeyID}, refused: []refusal{{"v1", k1.KMSKeyID}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, chain := buildChain(tc.chain)
			g := NewManifestStorageGuard(f, "b", "p", tc.chain[0].id).Chain(chain).TrustKeys(tc.trustKeys).
				WriterKeys(tc.writerKeys).WriterSeals(true)
			err := g.CheckChain(context.Background())
			if len(tc.refused) == 0 {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
				assert.ErrorIs(t, err, ErrManifestKeyNotTrusted)
				for _, r := range tc.refused {
					assert.Contains(t, err.Error(), "the data of upload "+r.upload+", "+chunkOf(r.upload))
					assert.Contains(t, err.Error(), "is stored under KMS key "+r.key)
					assert.Contains(t, err.Error(), "--trust-manifest-key "+r.key)
				}
				assert.Len(t, g.refused, len(tc.refused), "one refusal each: %v", err)
			}
			joined := strings.Join(g.Notes(), "\n")
			for _, n := range tc.notes {
				assert.Contains(t, joined, n)
			}
			assert.Len(t, g.Notes(), len(tc.notes), joined)

			// No request beyond those of the plaintext versions' own checks,
			// which a check given no writer key makes.
			nf, nchain := buildChain(tc.chain)
			_ = NewManifestStorageGuard(nf, "b", "p", tc.chain[0].id).Chain(nchain).TrustKeys(tc.trustKeys).
				CheckChain(context.Background())
			assert.Equal(t, nf.heads, f.heads, "HEAD requests")
		})
	}
}

// TestManifestStorageGuard_PlainVerifyHEADsEachPlaintextVersionBelowASealedOne
// pins #2515's cost for plain verify (CheckHead), the one check that didn't
// HEAD each version's data already: below a version sealed over plaintext
// ones it HEADs one data object of each plaintext version, down to the first
// encrypted version, where it stopped at the first under the seal key. A read
// and a writer judge each version, so they HEAD those objects anyway. A
// shorter chain, after a full version or a compaction, takes fewer. #2562:
// and the manifest of each whose data is under the seal key, for that
// version's own check, which a read and a writer make anyway too: data that
// check refuses doesn't match the seal key.
func TestManifestStorageGuard_PlainVerifyHEADsEachPlaintextVersionBelowASealedOne(t *testing.T) {
	k := sealedK2
	at, data := sealedAt, sealedData
	for _, tc := range []struct {
		name  string
		plain int // the plaintext versions below the sealed HEAD
		below bool
	}{
		{name: "one plaintext version", plain: 1},
		{name: "five plaintext versions", plain: 5},
		{name: "five plaintext versions over an encrypted one", plain: 5, below: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			chain := []chainVersion{{id: "v0", encrypted: true, manifest: at(k), data: data(k)}}
			for i := 1; i <= tc.plain; i++ {
				id := fmt.Sprintf("p%d", i)
				chain = append(chain, chainVersion{id: id, manifest: at(k), data: data(k), claim: k.KMSKeyID})
			}
			if tc.below {
				chain = append(chain, chainVersion{id: "e1", encrypted: true, manifest: at(k), data: data(k)},
					chainVersion{id: "e0", encrypted: true, manifest: at(k), data: data(k)})
			}
			f, c := buildChain(chain)
			heads := &headKeys{storageFakeS3: f}
			g := NewManifestStorageGuard(heads, "b", "p", "v0").Chain(c)
			require.NoError(t, g.CheckHead(context.Background()))

			want := []string{chunkOf("v0")}
			for i := 1; i <= tc.plain; i++ {
				// #2421 review: the plaintext version over an encrypted one is
				// judged by that one's key too, with that HEAD of its
				// manifest; nothing below the encrypted version is HEADed.
				id := fmt.Sprintf("p%d", i)
				want = append(want, chunkOf(id), UploadKey("p", id, ManifestFileNameGZ))
			}
			assert.Equal(t, want, heads.keys, "two HEADs per plaintext version, and none below an encrypted one")
		})
	}
}
