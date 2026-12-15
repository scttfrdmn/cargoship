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

// TestManifestStorageGuard_APlaintextVersionOverAnEncryptedOneIsAKeyChange
// pins #2421's review, item 1. A plaintext version over an encrypted one was
// judged against that version's data, or the key its manifest records, never
// against the key its envelope is sealed under. With a plaintext version
// written before v0.52.0 (an upload --incremental without --encrypt-manifest
// over an encrypted version) whose manifest and data are under K, someone
// who may seal under OTHER could store the encrypted version below it in
// place, naming no data: the walk below an encrypted HEAD stopped at the
// plaintext version's data under the HEAD's key, and the plaintext
// version's check compared it with what the replaced manifest recorded. So
// verify and restore read through it with no flag, and its files dropped
// out of a restore. The plaintext version is now judged against the
// envelope key too, and a mismatch is a change of key, trusted only when
// both keys are, whenever the version was written.
func TestManifestStorageGuard_APlaintextVersionOverAnEncryptedOneIsAKeyChange(t *testing.T) {
	k := ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: "arn:aws:kms:us-west-2:111122223333:key/mine"}
	other := ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: "arn:aws:kms:us-west-2:111122223333:key/other"}
	now := plaintextOverEncryptedSince.Add(time.Hour)
	old := plaintextOverEncryptedSince.Add(-24 * time.Hour) // before v0.52.0, after v0.44.0
	at := func(e ObjectEncryption, when time.Time) storedObject { return storedObject{e, when} }
	data := func(e ObjectEncryption, when time.Time) *storedObject { o := at(e, when); return &o }
	sealed := func(id string, e ObjectEncryption, d *storedObject) chainVersion {
		return chainVersion{id: id, encrypted: true, manifest: at(e, now), data: d}
	}
	plain := chainVersion{id: "v2", manifest: at(k, old), data: data(k, old)}
	claimed := chainVersion{id: "v2", manifest: at(k, old), claim: k.KMSKeyID}

	for _, tc := range []struct {
		name  string
		chain []chainVersion
		read  string
		trust []ObjectEncryption
		// refused is the encrypted version refused, "" for none, sealed
		// under from; above is the plaintext version over it, stored under
		// to.
		refused, above string
		from, to       ObjectEncryption
	}{
		{name: "v1 stored again under another key, naming no data, below a plaintext version written before v0.52.0",
			chain: []chainVersion{sealed("v3", k, data(k, now)), plain, sealed("v1", other, nil)},
			read:  chunkOf("v2"), refused: "v1", above: "v2", from: other, to: k},
		{name: "the same, the plaintext version's key trusted",
			chain: []chainVersion{sealed("v3", k, data(k, now)), plain, sealed("v1", other, nil)},
			read:  chunkOf("v2"), trust: []ObjectEncryption{k}, refused: "v1", above: "v2", from: other, to: k},
		{name: "the same, the other key trusted alone",
			chain: []chainVersion{sealed("v3", k, data(k, now)), plain, sealed("v1", other, nil)},
			read:  chunkOf("v2"), trust: []ObjectEncryption{other}, refused: "v1", above: "v2", from: other, to: k},
		{name: "the same, both keys trusted",
			chain: []chainVersion{sealed("v3", k, data(k, now)), plain, sealed("v1", other, nil)},
			read:  chunkOf("v2"), trust: []ObjectEncryption{k, other}},
		{name: "v1 naming data under the other key",
			chain: []chainVersion{sealed("v3", k, data(k, now)), plain, sealed("v1", other, data(other, now))},
			read:  chunkOf("v2"), trust: []ObjectEncryption{k}, refused: "v1", above: "v2", from: other, to: k},
		{name: "a plaintext HEAD that names no data, and records the key",
			chain: []chainVersion{claimed, sealed("v1", other, data(other, now))},
			read:  chunkOf("v1"), trust: []ObjectEncryption{k}, refused: "v1", above: "v2", from: other, to: k},
		{name: "a plaintext HEAD",
			chain: []chainVersion{plain, sealed("v1", other, nil)},
			read:  chunkOf("v2"), trust: []ObjectEncryption{k}, refused: "v1", above: "v2", from: other, to: k},
		// The genuine shape: a move from OTHER to K by an upload
		// --incremental without --encrypt-manifest before v0.52.0, which
		// stored the plaintext version under its own data key.
		{name: "a key change written before v0.52.0, both keys trusted",
			chain: []chainVersion{sealed("v3", k, data(k, now)), plain, sealed("v1", other, data(other, now))},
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
					assert.Contains(t, joined, "trusted on request (--trust-manifest-key ", what)
					assert.Contains(t, joined, k.KMSKeyID, what)
					assert.Contains(t, joined, other.KMSKeyID, what+": the note names both keys")
					return
				}
				require.Error(t, err, what+": the plaintext version is stored under another key than the version "+
					"below's envelope is sealed under")
				assert.ErrorIs(t, err, ErrManifestKeyNotTrusted, what)
				msg := err.Error()
				for _, s := range []string{"upload " + tc.refused, "upload " + tc.above, tc.from.KMSKeyID, tc.to.KMSKeyID,
					"--trust-manifest-key " + tc.from.KMSKeyID, "--trust-manifest-key " + tc.to.KMSKeyID, "tampered with",
					"a change of key is trusted only when both keys are"} {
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
		})
	}

	// The plaintext version under the key of the version below needs
	// nothing, as before.
	t.Run("the same key", func(t *testing.T) {
		chain := []chainVersion{sealed("v3", k, data(k, now)), plain, sealed("v1", k, data(k, now))}
		f, c := buildChain(chain)
		g := NewManifestStorageGuard(f, "b", "p", "v3").Chain(c)
		require.NoError(t, g.CheckHead(context.Background()))
		assert.Empty(t, g.Notes())
	})

	// A writer given its key judges each encrypted version by it
	// (checkSealedKeys), so it refuses v1 under OTHER, and builds on a
	// plaintext version under its own key over a version under a key it
	// trusts.
	t.Run("a writer", func(t *testing.T) {
		chain := []chainVersion{sealed("v3", k, data(k, now)), plain, sealed("v1", other, nil)}
		f, c := buildChain(chain)
		err := NewManifestStorageGuard(f, "b", "p", "v3").Chain(c).WriterKeys([]string{k.KMSKeyID}).CheckChain(context.Background())
		require.Error(t, err)
		assert.ErrorIs(t, err, ErrManifestKeyNotTrusted)

		f, c = buildChain(chain)
		g := NewManifestStorageGuard(f, "b", "p", "v3").Chain(c).WriterKeys([]string{k.KMSKeyID}).TrustKeys([]string{other.KMSKeyID})
		require.NoError(t, g.CheckChain(context.Background()))
		assert.Contains(t, strings.Join(g.Notes(), "\n"), "trusted on request (--trust-manifest-key "+other.KMSKeyID+")")
	})
}

// TestManifestStorageGuard_AVersionsOwnDataUnderAnotherKeyTakesItsKey pins
// #2421's review, item 3. An encrypted version whose own data is stored
// under another key than its envelope's was refused as a change of key,
// trusted only with both keys, and worded as a move from the data's key to
// the envelope's, though no version was sealed under the data's key. The
// manifest's checksums cover the data it names, so trusting its key is
// enough: a change of key is a link between versions.
func TestManifestStorageGuard_AVersionsOwnDataUnderAnotherKeyTakesItsKey(t *testing.T) {
	k := ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: "arn:aws:kms:us-west-2:111122223333:key/mine"}
	other := ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: "arn:aws:kms:us-west-2:111122223333:key/other"}
	now := plaintextOverEncryptedSince.Add(time.Hour)
	o := storedObject{other, now}
	chain := []chainVersion{{id: "v1", encrypted: true, manifest: storedObject{k, now}, data: &o}}
	ctx := context.Background()

	f, c := buildChain(chain)
	g := NewManifestStorageGuard(f, "b", "p", "v1").Chain(c).FailReads()
	_, err := g.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("b"), Key: aws.String(chunkOf("v1"))})
	require.Error(t, err)
	msg := g.Err().Error()
	assert.Contains(t, msg, "pass --trust-manifest-key "+k.KMSKeyID)
	assert.NotContains(t, msg, "a change of key", "no version was sealed under the data's key")
	assert.NotContains(t, msg, "--trust-manifest-key "+other.KMSKeyID)

	f, c = buildChain(chain)
	g = NewManifestStorageGuard(f, "b", "p", "v1").Chain(c).TrustKeys([]string{k.KMSKeyID}).FailReads()
	_, err = g.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("b"), Key: aws.String(chunkOf("v1"))})
	require.NoError(t, err, "its key trusted, the version is authentic, and its checksums cover its data")
	assert.Contains(t, strings.Join(g.Notes(), "\n"), "trusted on request (--trust-manifest-key "+k.KMSKeyID+")")
}
