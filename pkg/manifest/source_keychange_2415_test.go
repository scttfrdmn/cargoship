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

// TestManifestStorageGuard_AKeyChangeIsTrustedOnlyWithBothKeys pins #2415. A
// read charged a change of key between two versions to the newer one alone:
// the refusal of v2 sealed under K, over v1 sealed under OTHER, was of K, so
// --trust-manifest-key K, the operator's own key, accepted it. Someone who
// may write to the bucket and seal under OTHER could store v1 in place, say
// naming no data, and plain verify, restore and verify --deep read through
// it. A change of key, between two encrypted versions or from the key of
// data a version reads to the key it is sealed under, is now trusted only
// when both keys are; the refusal names both keys and both versions.
func TestManifestStorageGuard_AKeyChangeIsTrustedOnlyWithBothKeys(t *testing.T) {
	k := ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: "arn:aws:kms:us-west-2:111122223333:key/mine"}
	other := ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: "arn:aws:kms:us-west-2:111122223333:key/other"}
	k2 := ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: "arn:aws:kms:us-west-2:111122223333:key/planted"}
	recent := kmsManifestsSince.Add(time.Hour)
	at := func(e ObjectEncryption, when time.Time) storedObject { return storedObject{e, when} }
	data := func(e ObjectEncryption) *storedObject { o := at(e, recent); return &o }
	sealed := func(id string, e ObjectEncryption, d *storedObject) chainVersion {
		return chainVersion{id: id, encrypted: true, manifest: at(e, recent), data: d}
	}

	for _, tc := range []struct {
		name  string
		chain []chainVersion
		read  string // the data object a restore reads
		trust []ObjectEncryption
		// refused is the version refused, "" for none; from and to are the
		// keys of the change it names, and of the versions whose keys they
		// are. links: CheckManifestKeys, which judges no data, refuses it too.
		refused, below string
		from, to       ObjectEncryption
		links          bool
	}{
		{name: "a bottom version sealed under another key, naming no data, the HEAD's key trusted",
			chain: []chainVersion{sealed("v2", k, data(k)), sealed("v1", other, nil)},
			read:  chunkOf("v2"), trust: []ObjectEncryption{k},
			refused: "v2", below: "v1", from: other, to: k, links: true},
		{name: "the same, the other key trusted alone",
			chain: []chainVersion{sealed("v2", k, data(k)), sealed("v1", other, nil)},
			read:  chunkOf("v2"), trust: []ObjectEncryption{other},
			refused: "v2", below: "v1", from: other, to: k, links: true},
		{name: "the same, both keys trusted",
			chain: []chainVersion{sealed("v2", k, data(k)), sealed("v1", other, nil)},
			read:  chunkOf("v2"), trust: []ObjectEncryption{k, other}},
		{name: "a bottom version sealed under another key, naming data under it",
			chain: []chainVersion{sealed("v2", k, data(k)), sealed("v1", other, data(other))},
			read:  chunkOf("v1"), trust: []ObjectEncryption{k},
			refused: "v2", below: "v1", from: other, to: k, links: true},
		{name: "the same, below two versions under the trusted key",
			chain: []chainVersion{sealed("v3", k, data(k)), sealed("v2", k, data(k)), sealed("v1", other, data(other))},
			read:  chunkOf("v1"), trust: []ObjectEncryption{k},
			refused: "v2", below: "v1", from: other, to: k, links: true},
		{name: "a planted HEAD under another key over a version under the trusted key",
			chain: []chainVersion{sealed("v2", k2, nil), sealed("v1", k, data(k))},
			read:  chunkOf("v1"), trust: []ObjectEncryption{k},
			refused: "v2", below: "v1", from: k, to: k2, links: true},
		// A version sealed under K over a plaintext one whose data, and
		// manifest, are under OTHER: the change from the key of the data it
		// reads to its own.
		{name: "an encrypted version over a plaintext one whose data is under another key, its key trusted",
			chain: []chainVersion{sealed("v2", k, nil), {id: "v1", manifest: at(other, recent), data: data(other)}},
			read:  chunkOf("v1"), trust: []ObjectEncryption{k},
			refused: "v2", below: "v1", from: other, to: k},
		{name: "the same, both keys trusted",
			chain: []chainVersion{sealed("v2", k, nil), {id: "v1", manifest: at(other, recent), data: data(other)}},
			read:  chunkOf("v1"), trust: []ObjectEncryption{k, other}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			var trust []string
			for _, e := range tc.trust {
				trust = append(trust, e.KMSKeyID)
			}
			check := func(t *testing.T, what string, err error, notes []string) {
				t.Helper()
				if tc.refused == "" {
					require.NoError(t, err, what)
					joined := strings.Join(notes, "\n")
					assert.Contains(t, joined, "trusted on request", what)
					assert.Contains(t, joined, k.KMSKeyID, what)
					assert.Contains(t, joined, other.KMSKeyID, what+": the note names both keys")
					return
				}
				require.Error(t, err, what+": a change of key needs both keys trusted")
				assert.ErrorIs(t, err, ErrManifestKeyNotTrusted, what)
				msg := err.Error()
				for _, s := range []string{"upload " + tc.refused, "upload " + tc.below, tc.from.KMSKeyID, tc.to.KMSKeyID,
					"--trust-manifest-key " + tc.from.KMSKeyID, "--trust-manifest-key " + tc.to.KMSKeyID, "tampered with"} {
					assert.Contains(t, msg, s, what)
				}
			}

			f, chain := buildChain(tc.chain)
			g := NewManifestStorageGuard(f, "b", "p", tc.chain[0].id).Chain(chain).TrustKeys(trust)
			check(t, "verify", g.CheckHead(ctx), g.Notes())

			f, chain = buildChain(tc.chain)
			g = NewManifestStorageGuard(f, "b", "p", tc.chain[0].id).Chain(chain).TrustKeys(trust).FailReads()
			_, err := g.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("b"), Key: aws.String(tc.read)})
			if tc.refused != "" {
				require.Error(t, err, "a restore must not read through the chain")
				err = g.Err()
			}
			check(t, "restore", err, g.Notes())

			if tc.links || tc.refused == "" {
				_, chain = buildChain(tc.chain)
				notes, err := CheckManifestKeys(context.Background(), nil, chain, trust)
				if !tc.links {
					return
				}
				check(t, "CheckManifestKeys", err, notes)
			}
		})
	}
}
